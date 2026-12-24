package sablier_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sablierapp/sablier/pkg/provider"
	"github.com/sablierapp/sablier/pkg/sablier"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"
)

func TestGroupWatch_ContextDone(t *testing.T) {
	s, _, p := setupSablier(t)

	ctx, cancel := context.WithCancel(t.Context())

	eventsC := make(chan sablier.InstanceEvent)
	errC := make(chan error, 1)
	p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
		Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
	}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
	p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

	cancel()

	done := make(chan struct{})
	go func() {
		s.GroupWatch(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("group watch did not stop on context cancellation")
	}
}

func TestGroupWatch_CreatedEvent_AddsToGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventCreated,
			Info: sablier.InstanceInfo{Name: "nginx", Groups: []string{"web"}},
		}
		synctest.Wait()

		assert.Assert(t, containsInstance(s.Groups(), "web", "nginx"), "nginx should be in group web after created event")
	})
}

func TestGroupWatch_RemovedEvent_RemovesFromGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"web": {"nginx"}})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventRemoved,
			Info: sablier.InstanceInfo{Name: "nginx"},
		}
		synctest.Wait()

		assert.Assert(t, !containsInstance(s.Groups(), "web", "nginx"), "nginx should no longer be in group web after removed event")
	})
}

func TestGroupWatch_UpdatedEvent_MovesGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"web": {"nginx"}})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventUpdated,
			Info: sablier.InstanceInfo{Name: "nginx", Groups: []string{"api"}},
		}
		synctest.Wait()

		groups := s.Groups()
		assert.Assert(t, !containsInstance(groups, "web", "nginx") && containsInstance(groups, "api", "nginx"),
			"nginx should have moved from group web to group api after updated event")
	})
}

func TestGroupWatch_ReconciliationUpdatesGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)

		ctx, cancel := context.WithCancel(t.Context())

		called := make(chan struct{}, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: make(chan sablier.InstanceEvent), Err: make(chan error, 1)})

		p.EXPECT().InstanceGroups(gomock.Any()).DoAndReturn(func(context.Context) (map[string][]string, error) {
			select {
			case called <- struct{}{}:
			default:
			}
			return map[string][]string{"g": {"a", "b"}}, nil
		}).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		select {
		case <-called:
			// at least one reconciliation happened (startup call)
		case <-time.After(3 * time.Second):
			t.Fatal("group watch did not call InstanceGroups")
		}
		synctest.Wait()

		assert.Assert(t, containsInstance(s.Groups(), "g", "a") && containsInstance(s.Groups(), "g", "b"),
			"expected groups to be populated via reconciliation")
	})
}

// TestGroupWatch_ReadsEventsDuringReconciliation verifies that a periodic
// reconciliation in progress does not stop the event stream from being read.
// Providers send events from their watchers, which stay blocked until the
// event is read.
func TestGroupWatch_ReadsEventsDuringReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent) // unbuffered, like the providers
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: make(chan error, 1)})

		// The startup call returns at once; the periodic one stays in the
		// provider until the watcher stops.
		calls := 0
		p.EXPECT().InstanceGroups(gomock.Any()).DoAndReturn(func(ctx context.Context) (map[string][]string, error) {
			calls++
			if calls == 1 {
				return map[string][]string{}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		// Let the 30 second ticker fire and the reconciliation block.
		time.Sleep(31 * time.Second)
		synctest.Wait()
		assert.Equal(t, calls, 2, "periodic reconciliation should be in progress")

		select {
		case eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventCreated,
			Info: sablier.InstanceInfo{Name: "nginx", Groups: []string{"web"}},
		}:
		case <-time.After(5 * time.Second):
			t.Fatal("event not read while a reconciliation is in progress")
		}
		synctest.Wait()

		assert.Assert(t, containsInstance(s.Groups(), "web", "nginx"), "nginx should be in group web after created event")
	})
}

func TestGroupWatch_EventStreamClosed_FallsBackToReconciliation(t *testing.T) {
	s, _, p := setupSablier(t)

	ctx, cancel := context.WithCancel(t.Context())

	eventsC := make(chan sablier.InstanceEvent)
	errC := make(chan error, 1)
	close(eventsC) // simulate immediate stream closure

	p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
		Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
	}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})

	called := make(chan struct{}, 1)
	p.EXPECT().InstanceGroups(gomock.Any()).DoAndReturn(func(context.Context) (map[string][]string, error) {
		select {
		case called <- struct{}{}:
		default:
		}
		return map[string][]string{"g": {"x"}}, nil
	}).AnyTimes()

	startGroupWatch(t, s, ctx, cancel)

	select {
	case <-called:
	case <-time.After(3 * time.Second):
		t.Fatal("group watch did not call InstanceGroups after stream closure")
	}
}

func TestGroupWatch_ProviderErrorDoesNotUpdateGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"existing": {"x"}})

		ctx, cancel := context.WithCancel(t.Context())

		called := make(chan struct{}, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: make(chan sablier.InstanceEvent), Err: make(chan error, 1)})

		p.EXPECT().InstanceGroups(gomock.Any()).DoAndReturn(func(context.Context) (map[string][]string, error) {
			select {
			case called <- struct{}{}:
			default:
			}
			return nil, errors.New("provider down")
		}).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		select {
		case <-called:
			cancel()
		case <-time.After(3 * time.Second):
			t.Fatal("group watch did not poll provider")
		}

		synctest.Wait()
		assert.DeepEqual(t, s.Groups(), map[string][]string{"existing": {"x"}})
	})
}

func TestGroupWatch_UpdatedEvent_LostLabel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"web": {"nginx"}})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventUpdated,
			Info: sablier.InstanceInfo{Name: "nginx", Groups: nil},
		}
		synctest.Wait()

		assert.Assert(t, !containsInstance(s.Groups(), "web", "nginx"), "nginx should no longer be in group web after losing its label")
	})
}

func TestGroupWatch_CreatedEvent_MovesToGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"web": {"nginx"}})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventCreated,
			Info: sablier.InstanceInfo{Name: "nginx", Groups: []string{"api"}},
		}
		synctest.Wait()

		groups := s.Groups()
		assert.Assert(t, !containsInstance(groups, "web", "nginx") && containsInstance(groups, "api", "nginx"),
			"nginx should have moved from group web to group api after created event")
	})
}

func TestGroupWatch_UpdatedEvent_GroupUnchanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"web": {"nginx"}})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventUpdated,
			Info: sablier.InstanceInfo{Name: "nginx", Groups: []string{"web"}},
		}

		// Wait until the event is processed, then make sure that the state did not change.
		synctest.Wait()
		groups := s.Groups()
		assert.Assert(t, containsInstance(groups, "web", "nginx"), "nginx should still be in group web")
		assert.Equal(t, len(groups["web"]), 1, "nginx should appear exactly once in group web")
	})
}

func TestGroupWatch_ReconciliationMovesGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"web": {"nginx"}})

		ctx, cancel := context.WithCancel(t.Context())

		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: make(chan sablier.InstanceEvent), Err: make(chan error, 1)})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{"api": {"nginx"}}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)
		synctest.Wait()

		groups := s.Groups()
		assert.Assert(t, !containsInstance(groups, "web", "nginx") && containsInstance(groups, "api", "nginx"),
			"nginx should have moved from group web to group api via reconciliation")
	})
}

func TestGroupWatch_ReconciliationRemovesFromGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"web": {"nginx"}})

		ctx, cancel := context.WithCancel(t.Context())

		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: make(chan sablier.InstanceEvent), Err: make(chan error, 1)})
		// Provider no longer reports nginx in any group.
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)
		synctest.Wait()

		assert.Assert(t, !containsInstance(s.Groups(), "web", "nginx"), "nginx should have been removed from group web via reconciliation")
	})
}

// TestGroupWatch_CreatedEvent_MultipleGroups verifies that an instance whose
// Groups field lists two groups is added to both groups simultaneously.
func TestGroupWatch_CreatedEvent_MultipleGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		// shared-api belongs to both team-a and team-b.
		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventCreated,
			Info: sablier.InstanceInfo{Name: "shared-api", Groups: []string{"team-a", "team-b"}},
		}
		synctest.Wait()

		groups := s.Groups()
		assert.Assert(t, containsInstance(groups, "team-a", "shared-api") &&
			containsInstance(groups, "team-b", "shared-api"),
			"shared-api should appear in both team-a and team-b after created event")
	})
}

// TestGroupWatch_UpdatedEvent_AddsSecondGroup verifies that updating an instance
// to add a second group leaves the first group intact and adds to the new one.
func TestGroupWatch_UpdatedEvent_AddsSecondGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{"team-a": {"shared-api"}})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		// Label updated from "team-a" to "team-a,team-b".
		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventUpdated,
			Info: sablier.InstanceInfo{Name: "shared-api", Groups: []string{"team-a", "team-b"}},
		}
		synctest.Wait()

		groups := s.Groups()
		assert.Assert(t, containsInstance(groups, "team-a", "shared-api") &&
			containsInstance(groups, "team-b", "shared-api"),
			"shared-api should be in both team-a and team-b after update")
	})
}

// TestGroupWatch_RemovedEvent_RemovesFromAllGroups verifies that removing an
// instance that belonged to multiple groups drops it from every group.
func TestGroupWatch_RemovedEvent_RemovesFromAllGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SetGroups(map[string][]string{
			"team-a": {"shared-api", "frontend"},
			"team-b": {"shared-api", "backend"},
		})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		errC := make(chan error, 1)
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: errC})
		// Provider reflects the post-removal state: shared-api is gone; frontend and backend remain.
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{
			"team-a": {"frontend"},
			"team-b": {"backend"},
		}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventRemoved,
			Info: sablier.InstanceInfo{Name: "shared-api"},
		}
		synctest.Wait()

		groups := s.Groups()
		assert.Assert(t, !containsInstance(groups, "team-a", "shared-api") &&
			!containsInstance(groups, "team-b", "shared-api"),
			"shared-api should be removed from both team-a and team-b after removed event")

		// Other instances should be unaffected.
		assert.Assert(t, containsInstance(groups, "team-a", "frontend") &&
			containsInstance(groups, "team-b", "backend"),
			"frontend and backend should still be in their respective groups")
	})
}

// TestGroupWatch_ReconciliationMultipleGroups verifies that reconciliation via
// InstanceGroups correctly places an instance into multiple groups.
func TestGroupWatch_ReconciliationMultipleGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)

		ctx, cancel := context.WithCancel(t.Context())

		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: make(chan sablier.InstanceEvent), Err: make(chan error, 1)})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{
			"team-a": {"frontend", "shared-api"},
			"team-b": {"backend", "shared-api"},
		}, nil).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)
		synctest.Wait()

		groups := s.Groups()
		assert.Assert(t, containsInstance(groups, "team-a", "shared-api") &&
			containsInstance(groups, "team-b", "shared-api") &&
			containsInstance(groups, "team-a", "frontend") &&
			containsInstance(groups, "team-b", "backend"),
			"reconciliation should populate all instances across multiple groups")
	})
}

// TestGroupWatch_EventDuringReconciliation verifies that an event sent while a
// periodic reconciliation is in progress is read without waiting for it, and is
// applied after the snapshot it raced with, so the snapshot cannot overwrite it.
func TestGroupWatch_EventDuringReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent) // unbuffered, like the providers
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: make(chan error, 1)})

		// The startup reconciliation returns at once; the periodic one waits for
		// release and then returns a snapshot taken before nginx was created.
		entered := make(chan struct{})
		release := make(chan struct{})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil)
		p.EXPECT().InstanceGroups(gomock.Any()).DoAndReturn(func(ctx context.Context) (map[string][]string, error) {
			close(entered)
			<-release
			return map[string][]string{}, nil
		})
		p.EXPECT().InstanceGroups(gomock.Any()).DoAndReturn(func(ctx context.Context) (map[string][]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		select {
		case <-entered:
		case <-time.After(31 * time.Second):
			t.Fatal("periodic reconciliation did not start")
		}

		select {
		case eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventCreated,
			Info: sablier.InstanceInfo{Name: "nginx", Groups: []string{"web"}},
		}:
		case <-time.After(5 * time.Second):
			t.Fatal("created event not read while a reconciliation is in progress")
		}
		synctest.Wait()

		close(release)
		synctest.Wait()

		assert.Assert(t, containsInstance(s.Groups(), "web", "nginx"), "nginx should stay in group web after the older snapshot is applied")
	})
}

// TestGroupWatch_AntiAffinityRecreatedDuringRebuild verifies that when the only
// anti-affinity instance is recreated while the periodic rebuild lists
// instances, its events are applied after the older list, so the index keeps it.
func TestGroupWatch_AntiAffinityRecreatedDuringRebuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupSablier(t)
		s.SyncInstanceAntiAffinity("x", []string{"web"})

		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent) // unbuffered, like the providers
		p.EXPECT().InstanceEvents(gomock.Any(), provider.InstanceEventsOptions{
			Types: []provider.InstanceEventType{provider.InstanceEventCreated, provider.InstanceEventUpdated, provider.InstanceEventRemoved},
		}).Return(sablier.InstanceEventStream{Events: eventsC, Err: make(chan error, 1)})
		p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{}, nil).AnyTimes()

		// The periodic rebuild waits for release and then returns a list taken
		// while x was being recreated, so it does not include x.
		entered := make(chan struct{})
		release := make(chan struct{})
		p.EXPECT().InstanceList(gomock.Any(), provider.InstanceListOptions{All: true}).DoAndReturn(func(ctx context.Context, _ provider.InstanceListOptions) ([]sablier.InstanceConfiguration, error) {
			close(entered)
			<-release
			return nil, nil
		})
		p.EXPECT().InstanceList(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ provider.InstanceListOptions) ([]sablier.InstanceConfiguration, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}).AnyTimes()

		startGroupWatch(t, s, ctx, cancel)

		select {
		case <-entered:
		case <-time.After(31 * time.Second):
			t.Fatal("periodic anti-affinity rebuild did not start")
		}

		for _, event := range []sablier.InstanceEvent{
			{Type: provider.InstanceEventRemoved, Info: sablier.InstanceInfo{Name: "x"}},
			{Type: provider.InstanceEventCreated, Info: sablier.InstanceInfo{Name: "x", AntiAffinity: []string{"web"}}},
		} {
			select {
			case eventsC <- event:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s event not read while the rebuild is in progress", event.Type)
			}
		}

		close(release)
		synctest.Wait()

		assert.DeepEqual(t, s.RemoveInstanceAntiAffinity("x"), []string{"web"})
	})
}

// startGroupWatch launches s.GroupWatch in a goroutine and registers a
// t.Cleanup that cancels the context and waits for GroupWatch to exit.
// This prevents "Log called after test finished" panics from the slogt logger.
func startGroupWatch(t *testing.T, s *sablier.Sablier, ctx context.Context, cancel context.CancelFunc) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		s.GroupWatch(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
}

// containsInstance reports whether group contains instance.
func containsInstance(groups map[string][]string, group, instance string) bool {
	return slices.Contains(groups[group], instance)
}
