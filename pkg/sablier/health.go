package sablier

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/sablierapp/sablier/pkg/store"
)

// HealthState is the state of an instance as an external health check should
// see it: an instance that is down because nobody uses it is not a failure.
type HealthState string

const (
	// HealthReady means the instance is running and ready.
	HealthReady HealthState = "ready"
	// HealthIdle means the instance is not running, and a request starts it.
	HealthIdle HealthState = "idle"
	// HealthStarting means the instance is starting and not ready yet.
	HealthStarting HealthState = "starting"
	// HealthFailing means the instance should be available but is not.
	HealthFailing HealthState = "failing"
)

// InstanceHealth is the health of one instance.
type InstanceHealth struct {
	Name    string
	State   HealthState
	Message string
	// Optional marks an instance requested with the "optional:" name prefix.
	// It never makes the report unhealthy.
	Optional bool
}

// HealthReport is the health of the requested instances, in request order.
type HealthReport struct {
	Instances []InstanceHealth
}

// Healthy reports whether no gating instance is failing.
func (r *HealthReport) Healthy() bool {
	return !slices.ContainsFunc(r.Instances, func(i InstanceHealth) bool {
		return !i.Optional && i.State == HealthFailing
	})
}

// InstancesHealth reports the health of the named instances. It never starts
// an instance nor extends a session, so it can be polled.
//
// Some proxies stop routing to an unhealthy target, and a stopped instance only
// starts again when a request reaches Sablier. A failed start or a crash is
// therefore reported for failureReportDuration at most, then the instance is
// idle again.
func (s *Sablier) InstancesHealth(ctx context.Context, names []string) (*HealthReport, error) {
	return s.instancesHealth(ctx, names, s.rejectUnlabeledRequests)
}

// GroupHealth is InstancesHealth for the members of group.
func (s *Sablier) GroupHealth(ctx context.Context, group string) (*HealthReport, error) {
	names, ok := s.groups.Get(group)
	if !ok || len(names) == 0 {
		return nil, ErrGroupNotFound{Group: group, AvailableGroups: s.groups.Keys()}
	}
	slices.Sort(names)
	return s.instancesHealth(ctx, names, false)
}

func (s *Sablier) instancesHealth(ctx context.Context, names []string, rejectUnlabeled bool) (*HealthReport, error) {
	if len(names) == 0 {
		return nil, errors.New("names cannot be empty")
	}
	report := &HealthReport{Instances: make([]InstanceHealth, len(names))}
	var checks errgroup.Group
	for i, requested := range names {
		name, optional := strings.CutPrefix(requested, OptionalPrefix)
		if name == "" {
			return nil, errors.New("instance name cannot be empty")
		}
		checks.Go(func() error {
			health, err := s.instanceHealth(ctx, s.instanceName(ctx, name), rejectUnlabeled)
			health.Optional = optional
			report.Instances[i] = health
			return err
		})
	}
	if err := checks.Wait(); err != nil {
		return nil, err
	}
	return report, nil
}

func (s *Sablier) instanceHealth(ctx context.Context, name string, rejectUnlabeled bool) (InstanceHealth, error) {
	// Read the session before inspecting: when the session expires in between,
	// the instance is seen stopped with a session, so it is read again below.
	session, active, err := s.activeSession(ctx, name)
	if err != nil {
		return InstanceHealth{}, err
	}

	// Also read before inspecting: a start that lands in between would make the
	// inspected state look like a failure.
	start := s.startOutcome(name)

	info, err := s.provider.InstanceInspect(ctx, name)
	if err != nil {
		s.l.WarnContext(ctx, "health: cannot inspect instance", slog.String("instance", name), slog.Any("error", err))
		return InstanceHealth{Name: name, State: HealthFailing, Message: "the instance cannot be inspected"}, nil
	}
	if rejectUnlabeled && !info.IsEnabled() {
		return InstanceHealth{}, ErrInstanceNotManaged{Name: name}
	}

	health := func(state HealthState, message string) (InstanceHealth, error) {
		if state != HealthStarting {
			s.clearStartingSince(name)
		}
		return InstanceHealth{Name: name, State: state, Message: message}, nil
	}

	// While suppressed, the instance is stopped before its session is deleted.
	if group := s.antiAffinityHold(ctx, name); group != "" && info.Status != InstanceStatusReady {
		return health(HealthIdle, fmt.Sprintf("paused while group %q is active (anti-affinity)", group))
	}

	if start.pending {
		// The start is bounded by InstanceStartTimeout.
		return health(HealthStarting, "")
	}

	down := info.NotStarted || info.Status == InstanceStatusStopped || info.Status == InstanceStatusError
	if active && start.failed && !fullyStarted(info) {
		if start.failedRecently {
			return health(HealthFailing, "the last start failed")
		}
		if down {
			// The next request starts the instance again.
			return health(HealthIdle, "")
		}
	}
	if info.NotStarted {
		return health(HealthIdle, "")
	}

	switch info.Status {
	case InstanceStatusReady:
		return health(HealthReady, "")
	case InstanceStatusCompleted:
		return health(HealthIdle, "")
	case InstanceStatusStarting:
		if info.CurrentReplicas > 0 {
			// Some replicas are ready and serve the traffic.
			return health(HealthStarting, info.Message)
		}
		if start.stoppedUnexpectedly {
			// Restarted by the provider, and not ready since.
			return health(HealthFailing, "the instance stopped unexpectedly and is not ready again")
		}
		if active && session.Status == InstanceStatusReady {
			return health(HealthFailing, withDetail("the instance was ready and is not anymore", info.Message))
		}
		if s.startingFor(name) > s.InstanceStartTimeout {
			return InstanceHealth{
				Name: name, State: HealthFailing,
				Message: withDetail(fmt.Sprintf("the instance is not ready after %s", s.InstanceStartTimeout), info.Message),
			}, nil
		}
		return health(HealthStarting, info.Message)
	}

	// The instance is down, cleanly (stopped) or not (error).
	if active {
		_, active, err = s.activeSession(ctx, name)
		if err != nil {
			return InstanceHealth{}, err
		}
	}
	if active {
		return health(HealthFailing, withDetail("the instance is down while its session is active", info.Message))
	}
	if start.stoppedUnexpectedly && info.Status == InstanceStatusError {
		return health(HealthFailing, withDetail("the instance stopped unexpectedly", info.Message))
	}
	// An error status is expected here: many programs exit with a non-zero
	// code (137, 143) when Sablier stops them.
	return health(HealthIdle, "")
}

func withDetail(message, detail string) string {
	if detail == "" {
		return message
	}
	return message + ": " + detail
}

// activeSession returns the session of name, and whether there is one.
func (s *Sablier) activeSession(ctx context.Context, name string) (InstanceInfo, bool, error) {
	session, err := s.sessions.Get(ctx, name)
	if errors.Is(err, store.ErrKeyNotFound) {
		return InstanceInfo{}, false, nil
	}
	if err != nil {
		return InstanceInfo{}, false, fmt.Errorf("cannot retrieve instance from store: %w", err)
	}
	return session, true, nil
}

// failureReportDuration is the maximum time a failed start or a crash is
// reported, however long the sessions are.
const failureReportDuration = 5 * time.Minute

// startOutcome is what Sablier knows of the last start of an instance.
type startOutcome struct {
	pending             bool // a start is in progress
	failed              bool // the last start failed
	failedRecently      bool // it failed less than failureReportDuration ago
	stoppedUnexpectedly bool // it recently stopped during its session
}

func (s *Sablier) startOutcome(name string) startOutcome {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	ps, starting := s.pendingStarts[name]
	fs, failed := s.failedStarts[name]
	return startOutcome{
		pending:             starting && !startDone(ps),
		failed:              failed,
		failedRecently:      failed && time.Since(fs.failedAt) < failureReportDuration,
		stoppedUnexpectedly: s.stoppedUnexpectedlyLocked(name),
	}
}

// stoppedUnexpectedlyLocked must be called with pendingMu held.
func (s *Sablier) stoppedUnexpectedlyLocked(name string) bool {
	until, ok := s.unexpectedStops[name]
	if ok && !time.Now().Before(until) {
		delete(s.unexpectedStops, name)
		return false
	}
	return ok
}

// expectedStopWindow is how long after a stop by Sablier the stop event may
// arrive. It bounds the stops that send no event, such as a pause.
const expectedStopWindow = time.Minute

// expectStop records that Sablier is about to stop name, so that the stop event
// is not taken for a crash. A session may exist when the event arrives: an
// anti-affinity suppression deletes it after the stop, and a request may create
// one while the instance shuts down. The caller must call the returned function
// once the stop is done, however long it takes.
func (s *Sablier) expectStop(name string) (stopped func()) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	s.expectedStops[name] = time.Time{}

	return func() {
		s.pendingMu.Lock()
		defer s.pendingMu.Unlock()
		// The entry is gone if the stop event already arrived.
		if _, ok := s.expectedStops[name]; ok {
			s.expectedStops[name] = time.Now().Add(expectedStopWindow)
		}
	}
}

// recordUnexpectedStop records that name stopped while its session was active.
// Sablier removes that session, so InstancesHealth could not tell a crash from
// an idle instance otherwise. The record lasts as long as a default session,
// up to failureReportDuration, and every further stop of a crash-looping instance renews it. Must be called
// before the session is deleted.
func (s *Sablier) recordUnexpectedStop(ctx context.Context, name string) {
	_, err := s.sessions.Get(ctx, name)

	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	until, expected := s.expectedStops[name]
	delete(s.expectedStops, name)
	if expected && (until.IsZero() || time.Now().Before(until)) {
		return
	}
	if err == nil || s.stoppedUnexpectedlyLocked(name) {
		s.unexpectedStops[name] = time.Now().Add(min(s.DefaultSessionDuration, failureReportDuration))
	}
}

// startingFor returns for how long InstancesHealth has seen name starting.
func (s *Sablier) startingFor(name string) time.Duration {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	since, ok := s.startingSince[name]
	if !ok {
		s.startingSince[name] = time.Now()
		return 0
	}
	return time.Since(since)
}

func (s *Sablier) clearStartingSince(name string) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	delete(s.startingSince, name)
}

func (s *Sablier) clearUnexpectedStop(name string) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	delete(s.unexpectedStops, name)
}

// resetHealth forgets what was observed of name, when Sablier starts it or its
// session expires.
func (s *Sablier) resetHealth(name string) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	delete(s.unexpectedStops, name)
	delete(s.startingSince, name)
}
