package sablier

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OptionalPrefix marks a requested instance name as best-effort. An optional
// instance is started and kept alive with the session exactly like any other
// member, but its readiness and errors never gate the session: a slow or
// failing optional instance cannot hold back the waiting page or fail a
// blocking request. The marker travels inside the name itself so reverse-proxy
// plugins forward it without changes; no workload name can collide with it
// because Docker, Swarm, Podman and Kubernetes names cannot contain a colon.
const OptionalPrefix = "optional:"

type InstanceInfoWithError struct {
	Instance InstanceInfo `json:"instance"`
	Error    error        `json:"error"`
	// Optional marks a best-effort instance, requested with the "optional:"
	// name prefix. Its readiness and errors are ignored by SessionState.
	Optional bool `json:"optional,omitempty"`
}

func (s *Sablier) RequestSession(ctx context.Context, names []string, duration time.Duration) (sessionState *SessionState, err error) {
	return s.requestSession(ctx, names, duration, s.rejectUnlabeledRequests, nil)
}

// groupRequest is what a request for a group keeps across its polls.
type groupRequest struct {
	group string
	// names are the members it requests: the group's members when it began,
	// or, once every one of them is gone, the members that replaced them.
	names []string
	// gone are the members it found gone (see GoneChecker), and left out
	// until their groups are set again (by a container that took the name),
	// each with the seq of its groups when it was dropped.
	gone map[string]uint64
	// deadline, if set, bounds its gone checks and its group lookups: a
	// blocking request's timeout.
	deadline time.Time
}

func newGroupRequest(group string, names []string) *groupRequest {
	return &groupRequest{group: group, names: names, gone: map[string]uint64{}}
}

// leftOut reports whether name is a member gr found gone, and no container
// has taken its name in gr's group since.
func (s *Sablier) leftOut(gr *groupRequest, name string) bool {
	seq, gone := gr.gone[name]
	if !gone {
		return false
	}
	s.groupSyncMu.Lock()
	defer s.groupSyncMu.Unlock()
	return !s.groupsChangedSince(name, seq) || !slices.Contains(s.groups.GroupsOf(name), gr.group)
}

// requestSession requests every instance in names, or, for a group request
// (gr), in gr.names: there, a member that fails because it is gone is
// dropped from its groups and left out of the session instead of failing it.
// Once every member is gone, the group's members now are requested instead.
func (s *Sablier) requestSession(ctx context.Context, names []string, duration time.Duration, rejectUnlabeled bool, gr *groupRequest) (sessionState *SessionState, err error) {
	s.l.DebugContext(ctx, "requesting session", slog.Any("names", names), slog.Duration("duration", duration))
	if len(names) == 0 {
		return nil, fmt.Errorf("names cannot be empty")
	}

	sessionState = &SessionState{
		Instances: map[string]InstanceInfoWithError{},
	}

	if gr == nil {
		s.requestInstances(ctx, ctx, sessionState, names, duration, rejectUnlabeled, nil)
		return sessionState, nil
	}

	checkCtx := ctx
	if !gr.deadline.IsZero() {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithDeadline(ctx, gr.deadline)
		defer cancel()
	}

	// A few rounds at most: a member that replaced a gone one can be gone too.
	for round := 0; round < 4 && ctx.Err() == nil; round++ {
		var todo []string
		for _, member := range gr.names {
			if name, _ := strings.CutPrefix(member, OptionalPrefix); !s.leftOut(gr, name) {
				todo = append(todo, member)
			}
		}
		s.requestInstances(ctx, checkCtx, sessionState, todo, duration, rejectUnlabeled, gr)
		if len(sessionState.Instances) > 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Every member is gone: request those that replaced them, if any.
		members, ok := s.lookupGroup(checkCtx, gr.group)
		if !ok {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, s.groupNotFound(gr.group)
		}
		gr.names = members
	}
	if len(sessionState.Instances) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, s.groupNotFound(gr.group)
	}

	return sessionState, nil
}

// lookupGroup returns group's members. A group can be empty for a moment
// while its last member is replaced, such as during a Docker rename (a removal
// then an update): it looks again a few times before it reports none.
func (s *Sablier) lookupGroup(ctx context.Context, group string) ([]string, bool) {
	for attempt := 0; ; attempt++ {
		if members, ok := s.groups.Get(group); ok {
			return members, true
		}
		if attempt == 3 {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *Sablier) groupNotFound(group string) error {
	s.l.Warn("group not found", slog.String("group", group), slog.Any("available_groups", s.groups.Keys()))
	return ErrGroupNotFound{Group: group, AvailableGroups: s.groups.Keys()}
}

// requestInstances requests names at once into sessionState. For a group
// request (gr), it leaves out the members that are gone, and adds them to
// gr.gone; checkCtx bounds the gone checks.
func (s *Sablier) requestInstances(ctx, checkCtx context.Context, sessionState *SessionState, names []string, duration time.Duration, rejectUnlabeled bool, gr *groupRequest) {
	var wg sync.WaitGroup
	mx := sync.Mutex{}

	wg.Add(len(names))

	for i := range names {
		name, optional := strings.CutPrefix(names[i], OptionalPrefix)
		go func(name string, optional bool) {
			defer wg.Done()
			state, err := s.instanceRequest(ctx, name, duration, rejectUnlabeled)
			if err != nil && gr != nil {
				if dropped, seq := s.dropIfGone(checkCtx, name, gr.group, err); dropped {
					mx.Lock()
					gr.gone[name] = seq
					mx.Unlock()
					return
				}
			}
			mx.Lock()
			defer mx.Unlock()
			sessionState.Instances[name] = InstanceInfoWithError{
				Instance: state,
				Error:    err,
				Optional: optional,
			}
		}(name, optional)
	}

	wg.Wait()
}

// dropIfGone is called when a request for name, a group member, failed with
// cause. If the provider says name is gone, it removes name from every group,
// as its removed event would, and reports that it is to be left out of the
// session.
//
// A removed event can come after the requests that find the instance gone (a
// container a deployer stops and then removes is first seen stopped and
// started again), and a reconciliation can add an instance back after it was
// removed: neither must fail the requests of the instance's group. The error
// itself does not say whose it is (a dependency's, or a stale one), so the
// provider is asked about name itself.
//
// If name joined group again while it was checked, a container with the same
// name may have replaced it: the failure then stands, as without a
// GoneChecker, rather than drop the replacement.
func (s *Sablier) dropIfGone(ctx context.Context, name, group string, cause error) (dropped bool, seq uint64) {
	checker, ok := s.provider.(GoneChecker)
	if !ok {
		return false, 0
	}
	checkedSeq := s.nextGroupSeq()
	gone, err := checker.InstanceGone(ctx, name)
	if err != nil {
		s.l.DebugContext(ctx, "cannot tell whether a failed group member is gone", slog.String("instance", name), slog.Any("error", err))
		return false, 0
	}
	if !gone {
		return false, 0
	}

	s.groupSyncMu.Lock()
	if s.groupsChangedSince(name, checkedSeq) {
		// Its groups were set while it was checked: by its removed event, or
		// another request that found it gone, if it is not in group now; else
		// by a container with the same name that replaced it in group.
		inGroup := slices.Contains(s.groups.GroupsOf(name), group)
		seq := s.groupEvents[name].seq
		s.groupSyncMu.Unlock()
		return !inGroup, seq
	}
	// As of the check: a listing that began after it may hold a replacement.
	s.markGroupsAsOf(name, checkedSeq)
	removed := s.groups.Remove(name)
	s.groupSyncMu.Unlock()

	for _, g := range removed {
		s.l.InfoContext(ctx, "instance removed from group",
			slog.String("instance", name),
			slog.String("group", g),
			slog.String("reason", "gone"),
			slog.Any("error", cause),
		)
	}
	return true, checkedSeq
}

func (s *Sablier) RequestSessionGroup(ctx context.Context, group string, duration time.Duration) (sessionState *SessionState, err error) {
	s.l.DebugContext(ctx, "requesting session for group", slog.String("group", group), slog.Duration("duration", duration))
	if len(group) == 0 {
		return nil, fmt.Errorf("group is mandatory")
	}

	names, ok := s.groups.Get(group)
	if !ok {
		s.l.WarnContext(ctx, "group not found", slog.String("group", group), slog.Any("available_groups", s.groups.Keys()))
		return nil, ErrGroupNotFound{
			Group:           group,
			AvailableGroups: s.groups.Keys(),
		}
	}

	if len(names) == 0 {
		return nil, fmt.Errorf("group has no member")
	}

	return s.requestSession(ctx, names, duration, false, newGroupRequest(group, names))
}

func (s *Sablier) RequestReadySession(ctx context.Context, names []string, duration time.Duration, timeout time.Duration) (*SessionState, error) {
	return s.requestReadySession(ctx, names, duration, timeout, s.rejectUnlabeledRequests, nil)
}

// blockingFirstRecheck is the wait before the first new readiness check of a
// blocking request. Each next wait is two times longer, up to BlockingRefreshFrequency.
const blockingFirstRecheck = 100 * time.Millisecond

func (s *Sablier) requestReadySession(ctx context.Context, names []string, duration time.Duration, timeout time.Duration, rejectUnlabeled bool, gr *groupRequest) (*SessionState, error) {
	s.l.DebugContext(ctx, "requesting ready session", slog.Any("names", names), slog.Duration("duration", duration), slog.Duration("timeout", timeout))
	// A group request counts its timeout from its start, and its gone checks
	// and group lookups end with it.
	deadline := time.Now().Add(timeout)
	if gr != nil {
		gr.deadline = deadline
	}
	session, err := s.requestSession(ctx, names, duration, rejectUnlabeled, gr)
	if gr != nil && ctx.Err() == nil && !time.Now().Before(deadline) {
		return nil, ErrTimeout{Duration: timeout}
	}
	if err != nil {
		return nil, err
	}

	if session.IsReady() {
		return session, nil
	}

	if err := session.InstanceErrors(); err != nil {
		return nil, err
	}

	// A zero or negative frequency makes the timer fire at once, in a busy loop.
	maxDelay := s.BlockingRefreshFrequency
	if maxDelay <= 0 {
		maxDelay = blockingFirstRecheck
	}
	delay := min(blockingFirstRecheck, maxDelay)
	timer := time.NewTimer(delay)
	// Buffered capacity 1: the goroutine can complete its send even when the
	// outer select has already chosen a different case (timeout, cancellation).
	// Without the buffer the goroutine would block forever on the channel send.
	readiness := make(chan *SessionState, 1)
	errch := make(chan error, 1)
	quit := make(chan struct{})

	// last publishes the most recent not-ready session so the timeout branch can
	// report which instances were still pending, and why. Each poll produces a
	// fresh SessionState, so the loaded value is never mutated concurrently.
	var last atomic.Pointer[SessionState]
	last.Store(session)

	requested := names
	if gr != nil {
		requested = gr.names
	}
	started := s.startsDone(requested)
	go func() {
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				delay = min(delay*2, maxDelay)
			case <-started:
				started = nil // disable this select case
			case <-quit:
				return
			}
			session, err := s.requestSession(ctx, names, duration, rejectUnlabeled, gr)
			if gr != nil && !time.Now().Before(deadline) {
				return // the timeout is reached: the wait below reports it
			}
			if err != nil {
				errch <- err
				return
			}
			if session.IsReady() {
				readiness <- session
				return
			}
			if err := session.InstanceErrors(); err != nil {
				errch <- err
				return
			}
			last.Store(session)
			if gr != nil && !slices.Equal(gr.names, requested) {
				// Its members were all gone, and replaced: wait for the starts
				// of the new ones, and check again soon.
				requested = gr.names
				started = s.startsDone(requested)
				delay = min(blockingFirstRecheck, maxDelay)
			}
			timer.Reset(delay)
		}
	}()

	wait := timeout
	if gr != nil {
		wait = time.Until(deadline)
	}
	select {
	case <-ctx.Done():
		s.l.DebugContext(ctx, "request cancelled", slog.Any("reason", ctx.Err()))
		close(quit)
		if ctx.Err() != nil {
			return nil, fmt.Errorf("request cancelled by user: %w", ctx.Err())
		}
		return nil, fmt.Errorf("request cancelled by user")
	case status := <-readiness:
		close(quit)
		return status, nil
	case err := <-errch:
		close(quit)
		return nil, err
	case <-time.After(wait):
		close(quit)
		timeoutErr := ErrTimeout{Duration: timeout}
		if ls := last.Load(); ls != nil {
			timeoutErr.Instances = ls.NotReadyInstances()
		}
		return nil, timeoutErr
	}
}

func (s *Sablier) RequestReadySessionGroup(ctx context.Context, group string, duration time.Duration, timeout time.Duration) (sessionState *SessionState, err error) {
	s.l.DebugContext(ctx, "requesting ready session for group", slog.String("group", group), slog.Duration("duration", duration), slog.Duration("timeout", timeout))
	if len(group) == 0 {
		return nil, fmt.Errorf("group is mandatory")
	}

	names, ok := s.groups.Get(group)
	if !ok {
		s.l.WarnContext(ctx, "group not found", slog.String("group", group), slog.Any("available_groups", s.groups.Keys()))
		return nil, ErrGroupNotFound{
			Group:           group,
			AvailableGroups: s.groups.Keys(),
		}
	}

	if len(names) == 0 {
		return nil, fmt.Errorf("group has no member")
	}

	return s.requestReadySession(ctx, names, duration, timeout, false, newGroupRequest(group, names))
}
