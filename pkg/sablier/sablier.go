package sablier

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/sablierapp/sablier/pkg/metrics"
)

type Sablier struct {
	provider Provider
	sessions Store

	groups *groupRegistry

	// groupSyncMu serialises the changes made to groups, and guards
	// groupEvents: when each instance's groups were last set (see groupMark).
	// A reconciliation leaves alone the instances changed after it began
	// listing, as its listing may predate the change, and a group request
	// keeps a member whose groups were set while it checked it was gone.
	groupSyncMu sync.Mutex
	groupSeq    uint64
	groupEvents map[string]groupMark

	// antiAffinity is the reverse index antagonist-group -> instances that back
	// off from it, built from the sablier.anti-affinity label. It is kept in
	// sync alongside groups by GroupWatch.
	antiAffinity *groupRegistry

	// affinityMu guards suppressed and serialises anti-affinity reconciliations
	// so concurrent activations/expirations cannot race each other.
	affinityMu sync.Mutex
	// suppressed is the set of instances Sablier has currently forced idle
	// because of an active antagonist group. Only instances recorded here are
	// restored when their antagonists become inactive, so an instance that was
	// already idle before suppression is never spuriously started.
	suppressed map[string]struct{}

	pendingMu     sync.Mutex
	pendingStarts map[string]*pendingStart
	// failedStarts holds instances whose last start failed, so a request for
	// their still-active session starts them again (see retryFailedStart).
	// Guarded by pendingMu.
	failedStarts map[string]*failedStart
	// depStarts single-flights InstanceStart calls issued for depends_on
	// dependencies, so concurrent requests that share a dependency (e.g. two
	// group members that both depend on the same database) never start it twice.
	depStarts map[string]*depStart

	// BlockingRefreshFrequency is the maximum interval between two readiness
	// checks of a blocking request. Defaults to 5 seconds.
	BlockingRefreshFrequency time.Duration

	// InstanceStartTimeout is the maximum time allowed for an async InstanceStart
	// call before it is cancelled. Defaults to 5 minutes.
	InstanceStartTimeout time.Duration

	// ExternallyStartedScanInterval is how often WatchAndStopExternallyStarted and
	// WatchAndWarmExternallyStarted perform a full reconciliation scan. Defaults to 30 seconds.
	ExternallyStartedScanInterval time.Duration

	// DefaultSessionDuration is the session duration used when seeding sessions
	// for externally started instances (WatchAndWarmExternallyStarted).
	// Defaults to 5 minutes.
	DefaultSessionDuration time.Duration

	// RunningHoursRefreshFrequency is how often running-hours windows are
	// reconciled. Defaults to 30 seconds.
	RunningHoursRefreshFrequency time.Duration

	// ActivityReconcileInterval is how often WatchActivity lists the running
	// instances to correct its watch set, as a safety net for missed events.
	// Defaults to 30 seconds.
	ActivityReconcileInterval time.Duration

	// rejectUnlabeledRequests blocks direct named requests unless sablier.enable=true.
	rejectUnlabeledRequests bool

	// verifyEnabledOnExpiration re-checks sablier.enable before stopping expired instances.
	verifyEnabledOnExpiration bool

	metrics metrics.Recorder
	tracer  trace.Tracer

	l *slog.Logger
}

func New(logger *slog.Logger, store Store, provider Provider) *Sablier {
	return &Sablier{
		provider:                      provider,
		sessions:                      store,
		groups:                        newGroupRegistry(),
		groupEvents:                   map[string]groupMark{},
		antiAffinity:                  newGroupRegistry(),
		suppressed:                    map[string]struct{}{},
		pendingStarts:                 map[string]*pendingStart{},
		failedStarts:                  map[string]*failedStart{},
		depStarts:                     map[string]*depStart{},
		l:                             logger,
		metrics:                       metrics.Noop{},
		tracer:                        otel.Tracer("github.com/sablierapp/sablier"),
		BlockingRefreshFrequency:      5 * time.Second,
		InstanceStartTimeout:          5 * time.Minute,
		ExternallyStartedScanInterval: 30 * time.Second,
		DefaultSessionDuration:        5 * time.Minute,
		RunningHoursRefreshFrequency:  30 * time.Second,
		ActivityReconcileInterval:     30 * time.Second,
	}
}

// WithRejectUnlabeledRequests makes direct named requests require sablier.enable=true.
func (s *Sablier) WithRejectUnlabeledRequests(reject bool) {
	s.rejectUnlabeledRequests = reject
}

// WithVerifyEnabledOnExpiration makes Sablier re-check sablier.enable before stopping expired instances.
func (s *Sablier) WithVerifyEnabledOnExpiration(verify bool) {
	s.verifyEnabledOnExpiration = verify
}

// WithMetrics installs a Recorder. Defaults to metrics.Noop until called.
func (s *Sablier) WithMetrics(r metrics.Recorder) {
	if r == nil {
		r = metrics.Noop{}
	}
	s.metrics = r
}

// Groups returns a defensive copy of the current group→instances map.
// Safe for concurrent use; intended for the metrics GroupLockCollector.
func (s *Sablier) Groups() map[string][]string {
	return s.groups.Snapshot()
}

// Sablier is the source of active-session snapshots for the expiry collector.
var _ metrics.SessionSource = (*Sablier)(nil)

// SessionsSnapshot returns a point-in-time view of every active session for the
// metrics SessionExpiryCollector. It is non-destructive: it enumerates the store
// without renewing any session's timeout. The group label is taken from the
// instance's first group, or "" when it belongs to none.
func (s *Sablier) SessionsSnapshot() []metrics.SessionEntry {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var out []metrics.SessionEntry
	err := s.sessions.Range(ctx, func(info InstanceInfo, expiresAt time.Time) {
		group := ""
		if len(info.Groups) > 0 {
			group = info.Groups[0]
		}
		out = append(out, metrics.SessionEntry{
			Instance:  info.Name,
			Group:     group,
			ExpiresAt: expiresAt,
		})
	})
	if err != nil {
		// Enumeration failed partway through, so out only holds a subset of the
		// live sessions. Emitting that subset would make the missing sessions
		// look expired; drop the whole snapshot instead, so a scrape is
		// all-or-nothing.
		s.l.Warn("could not snapshot sessions for metrics", slog.Any("error", err))
		return nil
	}
	return out
}

// SetGroups replaces the entire group registry. Changes are logged with a diff.
func (s *Sablier) SetGroups(groups map[string][]string) {
	s.groupSyncMu.Lock()
	defer s.groupSyncMu.Unlock()
	old, changed := s.groups.Set(groups)
	for _, m := range []map[string][]string{old, groups} {
		for _, instances := range m {
			for _, inst := range instances {
				s.markGroups(inst)
			}
		}
	}
	if changed {
		s.l.Info("set groups",
			slog.Any("old", old),
			slog.Any("new", groups),
			slog.Any("diff", cmp.Diff(old, groups)),
		)
	}
}

// GroupsForInstance returns all groups the instance currently belongs to.
func (s *Sablier) GroupsForInstance(name string) []string {
	return s.groups.GroupsOf(name)
}

// SyncInstanceGroups sets the instance's group memberships to exactly newGroups,
// adding and removing as needed. Returns the added and removed group names.
func (s *Sablier) SyncInstanceGroups(instance string, newGroups []string) (added, removed []string) {
	s.groupSyncMu.Lock()
	defer s.groupSyncMu.Unlock()
	s.markGroups(instance)
	return s.groups.Sync(instance, newGroups)
}

// RemoveInstanceFromAllGroups removes instance from all groups it belongs to.
// Returns the list of groups it was removed from.
func (s *Sablier) RemoveInstanceFromAllGroups(instance string) []string {
	s.groupSyncMu.Lock()
	defer s.groupSyncMu.Unlock()
	s.markGroups(instance)
	return s.groups.Remove(instance)
}

func (s *Sablier) RemoveInstance(ctx context.Context, name string) error {
	// The instance was stopped from outside Sablier: do not start it again
	// because of an earlier failed start, and do not let a start in progress
	// undo the stop.
	s.markStoppedOnPurpose(name)
	return s.sessions.Delete(ctx, name)
}

// groupMark records when an instance's groups were last set: seq orders the
// changes (a clock may not tell them apart), at is when, to forget old marks.
type groupMark struct {
	seq uint64
	at  time.Time
}

// markGroups records that instance's groups were set now. groupSyncMu must be
// held.
func (s *Sablier) markGroups(instance string) {
	s.groupSeq++
	s.groupEvents[instance] = groupMark{seq: s.groupSeq, at: time.Now()}
}

// markGroupsAsOf records instance's groups as they were at seq, an earlier
// groupSequence. groupSyncMu must be held.
func (s *Sablier) markGroupsAsOf(instance string, seq uint64) {
	s.groupEvents[instance] = groupMark{seq: seq, at: time.Now()}
}

// groupsChangedSince reports whether instance's groups were set after seq.
// groupSyncMu must be held.
func (s *Sablier) groupsChangedSince(instance string, seq uint64) bool {
	m, ok := s.groupEvents[instance]
	return ok && m.seq > seq
}

// nextGroupSeq returns a new seq, for a listing or check about to begin:
// changes made later have a greater one, and so do later listings and checks.
func (s *Sablier) nextGroupSeq() uint64 {
	s.groupSyncMu.Lock()
	defer s.groupSyncMu.Unlock()
	s.groupSeq++
	return s.groupSeq
}
