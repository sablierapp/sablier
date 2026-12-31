package sablier_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/neilotoole/slogt"
	"github.com/sablierapp/sablier/pkg/provider"
	"github.com/sablierapp/sablier/pkg/provider/providertest"
	"github.com/sablierapp/sablier/pkg/sablier"
	"github.com/sablierapp/sablier/pkg/store"
	"github.com/sablierapp/sablier/pkg/store/inmemory"
	"go.uber.org/mock/gomock"

	"gotest.tools/v3/assert"
)

func TestSessionState_IsReady(t *testing.T) {
	type fields struct {
		Instances map[string]sablier.InstanceInfoWithError
		Error     error
	}
	tests := []struct {
		name   string
		fields fields
		want   bool
	}{
		{
			name: "all instances are ready",
			fields: fields{
				Instances: createMap([]sablier.InstanceInfo{
					{Name: "nginx", Status: sablier.InstanceStatusReady},
					{Name: "apache", Status: sablier.InstanceStatusReady},
				}),
			},
			want: true,
		},
		{
			name: "one instance is not ready",
			fields: fields{
				Instances: createMap([]sablier.InstanceInfo{
					{Name: "nginx", Status: sablier.InstanceStatusReady},
					{Name: "apache", Status: sablier.InstanceStatusStarting},
				}),
			},
			want: false,
		},
		{
			name: "no instances specified",
			fields: fields{
				Instances: createMap([]sablier.InstanceInfo{}),
			},
			want: true,
		},
		{
			name: "one instance has an error",
			fields: fields{
				Instances: createMap([]sablier.InstanceInfo{
					{Name: "nginx-error", Status: sablier.InstanceStatusError, Message: "connection timeout"},
					{Name: "apache", Status: sablier.InstanceStatusReady},
				}),
			},
			want: false,
		},
		{
			name: "ready instance within ReadyAfter grace period is not ready",
			fields: fields{
				Instances: createMap([]sablier.InstanceInfo{
					func() sablier.InstanceInfo {
						now := time.Now()
						return sablier.InstanceInfo{
							Name:       "nginx",
							Status:     sablier.InstanceStatusReady,
							ReadyAfter: time.Hour,
							ReadyAt:    &now,
						}
					}(),
				}),
			},
			want: false,
		},
		{
			name: "ready instance with elapsed ReadyAfter grace period is ready",
			fields: fields{
				Instances: createMap([]sablier.InstanceInfo{
					func() sablier.InstanceInfo {
						past := time.Now().Add(-2 * time.Second)
						return sablier.InstanceInfo{
							Name:       "nginx",
							Status:     sablier.InstanceStatusReady,
							ReadyAfter: time.Second,
							ReadyAt:    &past,
						}
					}(),
				}),
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &sablier.SessionState{
				Instances: tt.fields.Instances,
			}
			if got := s.IsReady(); got != tt.want {
				t.Errorf("SessionState.IsReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

func createMap(instances []sablier.InstanceInfo) map[string]sablier.InstanceInfoWithError {
	states := make(map[string]sablier.InstanceInfoWithError)

	for _, v := range instances {
		states[v.Name] = sablier.InstanceInfoWithError{
			Instance: v,
			Error:    nil,
		}
	}

	return states
}

func TestSessionsManager(t *testing.T) {
	t.Run("RemoveInstance", func(t *testing.T) {
		manager, store, _ := setupSablier(t)
		store.EXPECT().Delete(gomock.Any(), "test")
		err := manager.RemoveInstance(t.Context(), "test")
		assert.NilError(t, err)
	})
}

func TestRequestSession_RejectsUnlabeledInstances(t *testing.T) {
	manager, sessions, provider := setupSablier(t)
	manager.WithRejectUnlabeledRequests(true)
	ctx := t.Context()

	stoppedInfo := sablier.InstanceInfo{
		Name:            "nginx",
		CurrentReplicas: 0,
		DesiredReplicas: 1,
		Status:          sablier.InstanceStatusStopped,
	}

	sessions.EXPECT().Get(ctx, "nginx").Return(sablier.InstanceInfo{}, store.ErrKeyNotFound)
	provider.EXPECT().InstanceInspect(gomock.Any(), "nginx").Return(stoppedInfo, nil)

	session, err := manager.RequestSession(ctx, []string{"nginx"}, time.Minute)
	assert.NilError(t, err)

	notManaged, ok := errors.AsType[sablier.ErrInstanceNotManaged](session.Instances["nginx"].Error)
	assert.Assert(t, ok)
	assert.Equal(t, notManaged.Name, "nginx")
}

// The "optional:" prefix is stripped before the name reaches the store and
// the provider, the session entry is keyed by the clean name, and the entry
// carries the Optional flag so it never gates readiness.
func TestRequestSession_OptionalPrefix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, sessions, provider := setupSablier(t)
		ctx := t.Context()
		startCalled := make(chan struct{})

		stoppedInfo := sablier.InstanceInfo{
			Name:            "nginx",
			CurrentReplicas: 0,
			DesiredReplicas: 1,
			Status:          sablier.InstanceStatusStopped,
		}
		notReady := stoppedInfo
		notReady.Status = sablier.InstanceStatusStarting

		sessions.EXPECT().Get(ctx, "nginx").Return(sablier.InstanceInfo{}, store.ErrKeyNotFound)
		provider.EXPECT().InstanceInspect(gomock.Any(), "nginx").Return(stoppedInfo, nil)
		provider.EXPECT().InstanceStart(gomock.Any(), "nginx").DoAndReturn(func(_ any, _ string) error {
			close(startCalled)
			return nil
		})
		sessions.EXPECT().Put(ctx, notReady, time.Minute).Return(nil)

		session, err := manager.RequestSession(ctx, []string{sablier.OptionalPrefix + "nginx"}, time.Minute)
		assert.NilError(t, err)

		entry, ok := session.Instances["nginx"]
		assert.Assert(t, ok, "session entry must be keyed by the clean name")
		assert.Assert(t, entry.Optional)
		// The instance is only starting, but as the sole (optional) member it
		// cannot gate the session.
		assert.Assert(t, session.IsReady())

		select {
		case <-startCalled:
		case <-time.After(5 * time.Second):
			t.Fatal("InstanceStart was never called asynchronously")
		}

		// The start goroutine logs through t: let it finish before the test ends.
		synctest.Wait()
	})
}

func TestRequestSessionGroup_DoesNotRejectUnlabeledInstances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, sessions, provider := setupSablier(t)
		manager.WithRejectUnlabeledRequests(true)
		manager.SetGroups(map[string][]string{"default": {"nginx"}})
		ctx := t.Context()
		startCalled := make(chan struct{})

		stoppedInfo := sablier.InstanceInfo{
			Name:            "nginx",
			CurrentReplicas: 0,
			DesiredReplicas: 1,
			Status:          sablier.InstanceStatusStopped,
		}
		notReady := stoppedInfo
		notReady.Status = sablier.InstanceStatusStarting

		sessions.EXPECT().Get(ctx, "nginx").Return(sablier.InstanceInfo{}, store.ErrKeyNotFound)
		provider.EXPECT().InstanceInspect(gomock.Any(), "nginx").Return(stoppedInfo, nil)
		provider.EXPECT().InstanceStart(gomock.Any(), "nginx").DoAndReturn(func(_ any, _ string) error {
			close(startCalled)
			return nil
		})
		sessions.EXPECT().Put(ctx, notReady, time.Minute).Return(nil)

		session, err := manager.RequestSessionGroup(ctx, "default", time.Minute)
		assert.NilError(t, err)
		assert.NilError(t, session.Instances["nginx"].Error)

		select {
		case <-startCalled:
		case <-time.After(5 * time.Second):
			t.Fatal("InstanceStart was never called asynchronously")
		}

		// The start goroutine logs through t: let it finish before the test ends.
		synctest.Wait()
	})
}

// TestRequestSessionGroup_MultipleGroupsFiltering verifies that requesting a session
// for one group does NOT start instances from other groups, even when instances belong
// to multiple groups.
func TestRequestSessionGroup_MultipleGroupsFiltering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, sessions, provider := setupSablier(t)
		// Setup: team-a has [frontend, shared-api], team-b has [backend, shared-api]
		manager.SetGroups(map[string][]string{
			"team-a": {"frontend", "shared-api"},
			"team-b": {"backend", "shared-api"},
		})
		ctx := t.Context()

		stoppedInfo := func(name string) sablier.InstanceInfo {
			return sablier.InstanceInfo{
				Name:            name,
				CurrentReplicas: 0,
				DesiredReplicas: 1,
				Status:          sablier.InstanceStatusStopped,
			}
		}

		startingInfo := func(name string) sablier.InstanceInfo {
			return sablier.InstanceInfo{
				Name:            name,
				CurrentReplicas: 0,
				DesiredReplicas: 1,
				Status:          sablier.InstanceStatusStarting,
			}
		}

		// Expect only frontend and shared-api to be started (from team-a), NOT backend.
		// InstanceStart is called asynchronously in a goroutine; use a WaitGroup so
		// we don't exit the test before both calls have been observed.
		var startWg sync.WaitGroup
		startWg.Add(2)
		for _, name := range []string{"frontend", "shared-api"} {
			sessions.EXPECT().Get(ctx, name).Return(sablier.InstanceInfo{}, store.ErrKeyNotFound)
			provider.EXPECT().InstanceInspect(gomock.Any(), name).Return(stoppedInfo(name), nil)
			provider.EXPECT().InstanceStart(gomock.Any(), name).DoAndReturn(func(_ any, _ string) error {
				startWg.Done()
				return nil
			})
			sessions.EXPECT().Put(ctx, startingInfo(name), time.Minute).Return(nil)
		}

		// backend should NOT be called at all
		sessions.EXPECT().Get(ctx, "backend").Times(0)
		provider.EXPECT().InstanceInspect(gomock.Any(), "backend").Times(0)
		provider.EXPECT().InstanceStart(gomock.Any(), "backend").Times(0)

		session, err := manager.RequestSessionGroup(ctx, "team-a", time.Minute)
		assert.NilError(t, err)

		// Verify only team-a instances are in the session
		_, hasFrontend := session.Instances["frontend"]
		_, hasSharedAPI := session.Instances["shared-api"]
		_, hasBackend := session.Instances["backend"]

		assert.Assert(t, hasFrontend, "frontend should be in session")
		assert.Assert(t, hasSharedAPI, "shared-api should be in session")
		assert.Assert(t, !hasBackend, "backend should NOT be in session")

		// Wait for both async InstanceStart goroutines to complete so gomock can
		// verify all expected calls were made before the test exits.
		done := make(chan struct{})
		go func() { startWg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("InstanceStart goroutines did not complete in time")
		}

		// The start goroutine logs through t: let it finish before the test ends.
		synctest.Wait()
	})
}

func TestSessionsManager_RequestReadySessionCancelledByUser(t *testing.T) {
	t.Run("request ready session is cancelled by user", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		manager, store, provider := setupSablier(t)
		store.EXPECT().Get(gomock.Any(), gomock.Any()).Return(sablier.InstanceInfo{Name: "apache", Status: sablier.InstanceStatusStarting}, nil).AnyTimes()
		store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

		provider.EXPECT().InstanceInspect(gomock.Any(), gomock.Any()).Return(sablier.InstanceInfo{Name: "apache", Status: sablier.InstanceStatusStarting}, nil)

		errchan := make(chan error)
		go func() {
			_, err := manager.RequestReadySession(ctx, []string{"apache"}, time.Minute, time.Minute)
			errchan <- err
		}()

		// Cancel the call
		cancel()

		assert.Error(t, <-errchan, "request cancelled by user: context canceled")
	})
}

func TestSessionsManager_RequestReadySessionCancelledByTimeout(t *testing.T) {

	t.Run("request ready session is cancelled by timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			manager, store, provider := setupSablier(t)
			store.EXPECT().Get(gomock.Any(), gomock.Any()).Return(sablier.InstanceInfo{Name: "apache", Status: sablier.InstanceStatusStarting}, nil).AnyTimes()
			store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			provider.EXPECT().InstanceInspect(gomock.Any(), gomock.Any()).Return(sablier.InstanceInfo{Name: "apache", Status: sablier.InstanceStatusStarting}, nil).AnyTimes()

			errchan := make(chan error)
			go func() {
				_, err := manager.RequestReadySession(t.Context(), []string{"apache"}, time.Minute, time.Second)
				errchan <- err
			}()

			err := <-errchan
			timeoutErr, ok := errors.AsType[sablier.ErrTimeout](err)
			assert.Assert(t, ok)
			assert.Equal(t, time.Second, timeoutErr.Duration)
		})
	})
}

func TestSessionsManager_RequestReadySession(t *testing.T) {

	t.Run("request ready session is ready", func(t *testing.T) {
		manager, store, _ := setupSablier(t)
		store.EXPECT().Get(gomock.Any(), gomock.Any()).Return(sablier.InstanceInfo{Name: "apache", Status: sablier.InstanceStatusReady}, nil).AnyTimes()
		store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

		errchan := make(chan error)
		go func() {
			_, err := manager.RequestReadySession(context.Background(), []string{"apache"}, time.Minute, time.Second)
			errchan <- err
		}()

		assert.NilError(t, <-errchan)
	})
}

// setupSablierWithInMemoryStore uses a real session store, so each poll of a
// blocking request reads the state that the previous poll wrote.
func setupSablierWithInMemoryStore(t *testing.T) (*sablier.Sablier, *providertest.MockProvider) {
	t.Helper()
	p := providertest.NewMockProvider(gomock.NewController(t))
	p.EXPECT().InstanceDependencies(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	return sablier.New(slogt.New(t), inmemory.NewInMemory(), p), p
}

// A running instance must not wait a full refresh interval before the blocking
// request returns. See https://github.com/sablierapp/sablier/issues/282
func TestRequestReadySession_RunningInstanceDoesNotWaitRefreshFrequency(t *testing.T) {
	manager, provider := setupSablierWithInMemoryStore(t)
	manager.BlockingRefreshFrequency = 5 * time.Second

	running := sablier.InstanceInfo{Name: "whoami", CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}
	provider.EXPECT().InstanceInspect(gomock.Any(), "whoami").Return(running, nil).AnyTimes()
	provider.EXPECT().InstanceStart(gomock.Any(), "whoami").Return(nil)

	begin := time.Now()
	session, err := manager.RequestReadySession(t.Context(), []string{"whoami"}, time.Minute, 30*time.Second)
	elapsed := time.Since(begin)

	assert.NilError(t, err)
	assert.Assert(t, session.IsReady())
	assert.Assert(t, elapsed < time.Second, "blocking request took %s", elapsed)
}

func TestRequestReadySession_ChecksAtLeastEveryRefreshFrequency(t *testing.T) {
	manager, provider := setupSablierWithInMemoryStore(t)
	manager.BlockingRefreshFrequency = 20 * time.Millisecond

	begin := time.Now()
	readyAt := begin.Add(1550 * time.Millisecond)
	provider.EXPECT().InstanceInspect(gomock.Any(), "whoami").DoAndReturn(func(_ context.Context, name string) (sablier.InstanceInfo, error) {
		if time.Now().Before(readyAt) {
			return sablier.InstanceInfo{Name: name, CurrentReplicas: 0, DesiredReplicas: 1, Status: sablier.InstanceStatusStarting}, nil
		}
		return sablier.InstanceInfo{Name: name, CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}, nil
	}).AnyTimes()
	provider.EXPECT().InstanceStart(gomock.Any(), "whoami").Return(nil)

	session, err := manager.RequestReadySession(t.Context(), []string{"whoami"}, time.Minute, 5*time.Second)
	elapsed := time.Since(begin)

	assert.NilError(t, err)
	assert.Assert(t, session.IsReady())
	assert.Assert(t, elapsed < 2100*time.Millisecond, "blocking request took %s", elapsed)
}

// The start is released between two backoff checks. The request must return
// when the start completes, not at the next backoff check.
func TestRequestReadySession_ChecksAgainWhenStartCompletes(t *testing.T) {
	manager, provider := setupSablierWithInMemoryStore(t)
	manager.BlockingRefreshFrequency = 5 * time.Second

	release := make(chan struct{})
	running := sablier.InstanceInfo{Name: "whoami", CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}
	provider.EXPECT().InstanceInspect(gomock.Any(), "whoami").Return(running, nil).AnyTimes()
	provider.EXPECT().InstanceStart(gomock.Any(), "whoami").DoAndReturn(func(context.Context, string) error {
		<-release
		return nil
	})

	type result struct {
		session *sablier.SessionState
		err     error
	}
	results := make(chan result, 1)
	go func() {
		session, err := manager.RequestReadySession(t.Context(), []string{"whoami"}, time.Minute, 30*time.Second)
		results <- result{session, err}
	}()

	time.Sleep(1600 * time.Millisecond)
	close(release)
	releasedAt := time.Now()

	select {
	case r := <-results:
		assert.NilError(t, r.err)
		assert.Assert(t, r.session.IsReady())
		assert.Assert(t, time.Since(releasedAt) < 750*time.Millisecond, "blocking request returned %s after the start completed", time.Since(releasedAt))
	case <-time.After(10 * time.Second):
		t.Fatal("blocking request did not return")
	}
}

// An instance that stays starting must not cause a busy loop of readiness checks.
func TestRequestReadySession_DoesNotBusyLoop(t *testing.T) {
	tests := []struct {
		name             string
		refreshFrequency time.Duration
	}{
		{name: "after the start completes", refreshFrequency: 5 * time.Second},
		{name: "with a zero refresh frequency", refreshFrequency: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, provider := setupSablierWithInMemoryStore(t)
			manager.BlockingRefreshFrequency = tt.refreshFrequency

			var mu sync.Mutex
			inspects := 0
			starting := sablier.InstanceInfo{Name: "whoami", CurrentReplicas: 0, DesiredReplicas: 1, Status: sablier.InstanceStatusStarting}
			provider.EXPECT().InstanceInspect(gomock.Any(), "whoami").DoAndReturn(func(context.Context, string) (sablier.InstanceInfo, error) {
				mu.Lock()
				defer mu.Unlock()
				inspects++
				return starting, nil
			}).AnyTimes()
			provider.EXPECT().InstanceStart(gomock.Any(), "whoami").Return(nil)

			_, err := manager.RequestReadySession(t.Context(), []string{"whoami"}, time.Minute, 450*time.Millisecond)

			_, ok := errors.AsType[sablier.ErrTimeout](err)
			assert.Assert(t, ok, "expected ErrTimeout, got %v", err)
			mu.Lock()
			defer mu.Unlock()
			assert.Assert(t, inspects < 10, "InstanceInspect was called %d times in 450ms", inspects)
		})
	}
}

// goneProvider adds GoneChecker to the mock: gone holds the instances that
// no longer exist, and onCheck runs as each one is checked.
type goneProvider struct {
	*providertest.MockProvider
	mu      sync.Mutex
	gone    map[string]bool
	onCheck func(name string)
	// hang makes InstanceGone wait for its context, as an unresponsive daemon.
	hang bool
}

func (p *goneProvider) InstanceGone(ctx context.Context, name string) (bool, error) {
	if p.onCheck != nil {
		p.onCheck(name)
	}
	if p.hang {
		<-ctx.Done()
		return false, ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gone[name], nil
}

func setupSablierWithGoneProvider(t *testing.T, gone ...string) (*sablier.Sablier, *goneProvider) {
	t.Helper()
	m := providertest.NewMockProvider(gomock.NewController(t))
	m.EXPECT().InstanceDependencies(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	p := &goneProvider{MockProvider: m, gone: map[string]bool{}}
	for _, name := range gone {
		p.gone[name] = true
	}
	return sablier.New(slogt.New(t), inmemory.NewInMemory(), p), p
}

var readyNew = sablier.InstanceInfo{Name: "new", CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}

// A deployer that replaces a container stops it, then removes it. Requests
// for its group in between find it gone; they must go on with the other
// members, and drop it from the group, rather than fail.
func TestRequestReadySessionGroup_DropsMemberThatIsGone(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "old")
	manager.SetGroups(map[string][]string{"web": {"old", "new"}})

	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "old").Return(sablier.InstanceInfo{}, errors.New("cannot inspect container: No such container: old")).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "old").Return(errors.New("cannot inspect container: No such container: old")).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	assert.Assert(t, session.IsReady())
	_, hasOld := session.Instances["old"]
	assert.Assert(t, !hasOld, "a gone member is left out of the session")
	assert.DeepEqual(t, manager.Groups()["web"], []string{"new"})
}

// The stopped container is started again while it is being removed: the
// start fails, and the next check drops it instead of failing the request.
func TestRequestReadySessionGroup_DropsMemberWhoseStartFoundItGone(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "old")
	manager.SetGroups(map[string][]string{"web": {"old", "new"}})

	stopped := sablier.InstanceInfo{Name: "old", CurrentReplicas: 0, DesiredReplicas: 1, Status: sablier.InstanceStatusStopped}
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "old").Return(stopped, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "old").Return(errors.New("container is marked for removal and cannot be started")).Times(1)

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	assert.Assert(t, session.IsReady())
	assert.DeepEqual(t, manager.Groups()["web"], []string{"new"})
}

// A member that fails while it still exists, here because a dependency is
// gone, keeps its place and its error.
func TestRequestReadySessionGroup_KeepsFailingMemberThatExists(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "db")
	manager.SetGroups(map[string][]string{"web": {"app", "new"}})

	stopped := sablier.InstanceInfo{Name: "app", CurrentReplicas: 0, DesiredReplicas: 1, Status: sablier.InstanceStatusStopped}
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "app").Return(stopped, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").Return(errors.New(`cannot start dependency "db": No such container: db`)).AnyTimes()

	_, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.ErrorContains(t, err, `cannot start dependency "db"`)
	assert.DeepEqual(t, manager.Groups()["web"], []string{"app", "new"})
}

// The container that replaces a gone member can join while the gone one is
// checked: the same request goes on with it.
func TestRequestReadySessionGroup_RequestsMemberThatJoinedWhileCheckingGone(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "old")
	manager.SetGroups(map[string][]string{"web": {"old"}})
	p.onCheck = func(string) { manager.SyncInstanceGroups("new", []string{"web"}) }

	p.EXPECT().InstanceInspect(gomock.Any(), "old").Return(sablier.InstanceInfo{}, errors.New("No such container: old")).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "old").Return(errors.New("No such container: old")).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	_, hasNew := session.Instances["new"]
	assert.Assert(t, hasNew, "the member that joined is requested")
	assert.DeepEqual(t, manager.Groups()["web"], []string{"new"})
}

// A group whose every member is gone is gone too, as a later request finds.
func TestRequestReadySessionGroup_EveryMemberGone(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "old")
	manager.SetGroups(map[string][]string{"web": {"old"}})

	p.EXPECT().InstanceInspect(gomock.Any(), "old").Return(sablier.InstanceInfo{}, errors.New("No such container: old")).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "old").Return(errors.New("No such container: old")).AnyTimes()

	_, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	var notFound sablier.ErrGroupNotFound
	assert.Assert(t, errors.As(err, &notFound), "got %v", err)
	assert.Equal(t, len(manager.Groups()["web"]), 0)
}

// A container with the same name can replace a gone member while it is
// checked: the replacement keeps its place in the group. The failure, which
// may be its predecessor's, stands, as without a GoneChecker.
func TestRequestReadySessionGroup_KeepsSameNameReplacement(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "app")

	eventsC := make(chan sablier.InstanceEvent)
	p.EXPECT().InstanceEvents(gomock.Any(), gomock.Any()).Return(sablier.InstanceEventStream{Events: eventsC, Err: make(chan error, 1)})
	p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{"web": {"app", "new"}}, nil).AnyTimes()
	ctx, cancel := context.WithCancel(t.Context())
	startGroupWatch(t, manager, ctx, cancel)
	for len(manager.Groups()["web"]) != 2 {
		time.Sleep(time.Millisecond)
	}

	p.onCheck = func(string) {
		eventsC <- sablier.InstanceEvent{Type: provider.InstanceEventCreated, Info: sablier.InstanceInfo{Name: "app", Groups: []string{"web"}}}
		eventsC <- sablier.InstanceEvent{Type: provider.InstanceEventCreated, Info: sablier.InstanceInfo{Name: "other"}} // handled once the first is
	}
	p.EXPECT().InstanceInspect(gomock.Any(), "app").Return(sablier.InstanceInfo{}, errors.New("No such container: app")).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").Return(errors.New("No such container: app")).AnyTimes()

	_, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.ErrorContains(t, err, "No such container")
	assert.Assert(t, slices.Contains(manager.Groups()["web"], "app"), "the replacement keeps its place: %v", manager.Groups())
}

// A member dropped as gone stays out of the polls that follow, though the
// provider may still list it as starting while it is removed.
func TestRequestReadySessionGroup_DroppedMemberStaysOutOfLaterPolls(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "old")
	manager.SetGroups(map[string][]string{"web": {"old", "slow"}})

	var mu sync.Mutex
	dropped := false
	p.onCheck = func(string) { mu.Lock(); dropped = true; mu.Unlock() }
	removing := sablier.InstanceInfo{Name: "old", DesiredReplicas: 1, Status: sablier.InstanceStatusStarting}
	p.EXPECT().InstanceInspect(gomock.Any(), "old").DoAndReturn(func(context.Context, string) (sablier.InstanceInfo, error) {
		mu.Lock()
		defer mu.Unlock()
		if dropped {
			t.Error("old is requested again after it was dropped")
		}
		return removing, nil
	}).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "old").Return(errors.New("container is marked for removal and cannot be started")).AnyTimes()
	starting := sablier.InstanceInfo{Name: "slow", DesiredReplicas: 1, Status: sablier.InstanceStatusStarting}
	readySlow := sablier.InstanceInfo{Name: "slow", CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}
	gomock.InOrder(
		p.EXPECT().InstanceInspect(gomock.Any(), "slow").Return(starting, nil).Times(3),
		p.EXPECT().InstanceInspect(gomock.Any(), "slow").Return(readySlow, nil).AnyTimes(),
	)
	p.EXPECT().InstanceStart(gomock.Any(), "slow").Return(nil).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	_, hasOld := session.Instances["old"]
	assert.Assert(t, !hasOld, "the dropped member is not requested again")
}

// The removed event of a gone member can arrive while it is checked: it is
// gone all the same, and the request goes on without it.
func TestRequestReadySessionGroup_DropsMemberRemovedWhileChecked(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "old")

	eventsC := make(chan sablier.InstanceEvent)
	p.EXPECT().InstanceEvents(gomock.Any(), gomock.Any()).Return(sablier.InstanceEventStream{Events: eventsC, Err: make(chan error, 1)})
	p.EXPECT().InstanceGroups(gomock.Any()).Return(map[string][]string{"web": {"old", "new"}}, nil).AnyTimes()
	ctx, cancel := context.WithCancel(t.Context())
	startGroupWatch(t, manager, ctx, cancel)
	for len(manager.Groups()["web"]) != 2 {
		time.Sleep(time.Millisecond)
	}

	p.onCheck = func(string) {
		eventsC <- sablier.InstanceEvent{Type: provider.InstanceEventRemoved, Info: sablier.InstanceInfo{Name: "old"}}
		eventsC <- sablier.InstanceEvent{Type: provider.InstanceEventCreated, Info: sablier.InstanceInfo{Name: "other"}} // handled once the first is
	}
	p.EXPECT().InstanceInspect(gomock.Any(), "old").Return(sablier.InstanceInfo{}, errors.New("No such container: old")).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "old").Return(errors.New("No such container: old")).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	_, hasOld := session.Instances["old"]
	assert.Assert(t, !hasOld)
	assert.DeepEqual(t, manager.Groups()["web"], []string{"new"})
}

// A member that joins while a gone one is checked can be gone too, replaced
// in turn: the request goes on with the latest.
func TestRequestReadySessionGroup_FollowsSuccessiveReplacements(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "old", "mid")
	manager.SetGroups(map[string][]string{"web": {"old"}})
	p.onCheck = func(name string) {
		switch name {
		case "old":
			manager.SyncInstanceGroups("mid", []string{"web"})
		case "mid":
			manager.SyncInstanceGroups("new", []string{"web"})
		}
	}
	for _, name := range []string{"old", "mid"} {
		gone := errors.New("No such container: " + name)
		p.EXPECT().InstanceInspect(gomock.Any(), name).Return(sablier.InstanceInfo{}, gone).AnyTimes()
		p.EXPECT().InstanceStart(gomock.Any(), name).Return(gone).AnyTimes()
	}
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	_, hasNew := session.Instances["new"]
	assert.Assert(t, hasNew, "the latest member is requested: %v", session.Instances)
	assert.DeepEqual(t, manager.Groups()["web"], []string{"new"})
}

// A container with the same name can take a gone member's name in another
// group while it is checked: the request goes on without it, and the
// replacement keeps its own group.
func TestRequestReadySessionGroup_DropsMemberReplacedInAnotherGroup(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "app")
	manager.SetGroups(map[string][]string{"web": {"app", "new"}})
	p.onCheck = func(string) { manager.SyncInstanceGroups("app", []string{"api"}) }

	p.EXPECT().InstanceInspect(gomock.Any(), "app").Return(sablier.InstanceInfo{}, errors.New("No such container: app")).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").Return(errors.New("No such container: app")).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	_, hasApp := session.Instances["app"]
	assert.Assert(t, !hasApp)
	assert.DeepEqual(t, manager.Groups(), map[string][]string{"web": {"new"}, "api": {"app"}})
}

// A same-name replacement set through SyncInstanceGroups, rather than an
// event, keeps its place too.
func TestRequestReadySessionGroup_KeepsReplacementSetDirectly(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "app")
	manager.SetGroups(map[string][]string{"web": {"app", "new"}})
	p.onCheck = func(string) { manager.SyncInstanceGroups("app", []string{"web"}) }

	p.EXPECT().InstanceInspect(gomock.Any(), "app").Return(sablier.InstanceInfo{}, errors.New("No such container: app")).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").Return(errors.New("No such container: app")).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "new").Return(readyNew, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "new").Return(nil).AnyTimes()

	_, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.ErrorContains(t, err, "No such container")
	assert.Assert(t, slices.Contains(manager.Groups()["web"], "app"), "the replacement keeps its place: %v", manager.Groups())
}

// Docker Compose recreates a container under a temporary name, removes the
// old one, then gives the new one the old name: the request follows it, back
// to the name it dropped.
func TestRequestReadySessionGroup_FollowsComposeRecreate(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "app", "tmp_app")
	manager.SetGroups(map[string][]string{"web": {"app"}})

	var mu sync.Mutex
	renamed := false
	p.onCheck = func(name string) {
		switch name {
		case "app":
			manager.SyncInstanceGroups("tmp_app", []string{"web"})
		case "tmp_app":
			manager.RemoveInstanceFromAllGroups("tmp_app")
			manager.SyncInstanceGroups("app", []string{"web"})
			mu.Lock()
			renamed = true
			mu.Unlock()
			p.mu.Lock()
			p.gone["app"] = false
			p.mu.Unlock()
		}
	}
	isRenamed := func() bool { mu.Lock(); defer mu.Unlock(); return renamed }
	readyApp := sablier.InstanceInfo{Name: "app", CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}
	p.EXPECT().InstanceInspect(gomock.Any(), "app").DoAndReturn(func(context.Context, string) (sablier.InstanceInfo, error) {
		if isRenamed() {
			return readyApp, nil
		}
		return sablier.InstanceInfo{}, errors.New("No such container: app")
	}).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").DoAndReturn(func(context.Context, string) error {
		if isRenamed() {
			return nil
		}
		return errors.New("No such container: app")
	}).AnyTimes()
	p.EXPECT().InstanceInspect(gomock.Any(), "tmp_app").Return(sablier.InstanceInfo{}, errors.New("No such container: tmp_app")).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "tmp_app").Return(errors.New("No such container: tmp_app")).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	assert.Equal(t, session.Instances["app"].Instance.Status, sablier.InstanceStatusReady)
}

// A request cancelled while its last member is found gone reports the
// cancellation, not a missing group.
func TestRequestSessionGroup_ReportsCancellationWhenMembersAreGone(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "app")
	manager.SetGroups(map[string][]string{"web": {"app"}})

	p.EXPECT().InstanceInspect(gomock.Any(), "app").Return(sablier.InstanceInfo{}, errors.New("No such container: app")).AnyTimes()
	started := make(chan struct{})
	p.EXPECT().InstanceStart(gomock.Any(), "app").DoAndReturn(func(context.Context, string) error {
		close(started)
		return errors.New("No such container: app")
	}).Times(1)

	// A first request dispatches the start; it fails meanwhile.
	_, err := manager.RequestSession(t.Context(), []string{"app"}, time.Minute)
	assert.NilError(t, err)
	<-started
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	p.onCheck = func(string) { cancel() }
	_, err = manager.RequestSessionGroup(ctx, "web", time.Minute)
	assert.Assert(t, errors.Is(err, context.Canceled), "got %v", err)
}

// A container that takes a dropped member's name in another group only is
// not requested for this one.
func TestRequestReadySessionGroup_LeavesOutNameTakenInAnotherGroup(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "app")
	manager.SetGroups(map[string][]string{"web": {"app", "slow"}})

	var mu sync.Mutex
	dropped, replaced := false, false
	p.onCheck = func(string) { mu.Lock(); dropped = true; mu.Unlock() }
	p.EXPECT().InstanceInspect(gomock.Any(), "app").DoAndReturn(func(context.Context, string) (sablier.InstanceInfo, error) {
		mu.Lock()
		defer mu.Unlock()
		if replaced {
			t.Error("app, now in api only, is requested for web")
		}
		return sablier.InstanceInfo{}, errors.New("No such container: app")
	}).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").Return(errors.New("No such container: app")).AnyTimes()
	starting := sablier.InstanceInfo{Name: "slow", DesiredReplicas: 1, Status: sablier.InstanceStatusStarting}
	readySlow := sablier.InstanceInfo{Name: "slow", CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}
	polls := 0
	p.EXPECT().InstanceInspect(gomock.Any(), "slow").DoAndReturn(func(context.Context, string) (sablier.InstanceInfo, error) {
		mu.Lock()
		defer mu.Unlock()
		polls++
		if dropped && !replaced {
			// A container named app joins api, after app was dropped from web.
			replaced = true
			mu.Unlock()
			manager.SyncInstanceGroups("app", []string{"api"})
			mu.Lock()
		}
		if polls < 5 {
			return starting, nil
		}
		return readySlow, nil
	}).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "slow").Return(nil).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	_, hasApp := session.Instances["app"]
	assert.Assert(t, !hasApp)
}

// A group can be empty for a moment while its last member is renamed, a
// removal then an update: the request waits for the renamed member.
func TestRequestReadySessionGroup_WaitsOutRenameOfLastMember(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t, "tmp_app")
	manager.SetGroups(map[string][]string{"web": {"tmp_app"}})
	p.onCheck = func(string) {
		manager.RemoveInstanceFromAllGroups("tmp_app")
		go func() {
			time.Sleep(50 * time.Millisecond)
			manager.SyncInstanceGroups("app", []string{"web"})
		}()
	}

	p.EXPECT().InstanceInspect(gomock.Any(), "tmp_app").Return(sablier.InstanceInfo{}, errors.New("No such container: tmp_app")).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "tmp_app").Return(errors.New("No such container: tmp_app")).AnyTimes()
	readyApp := sablier.InstanceInfo{Name: "app", CurrentReplicas: 1, DesiredReplicas: 1, Status: sablier.InstanceStatusReady}
	p.EXPECT().InstanceInspect(gomock.Any(), "app").Return(readyApp, nil).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").Return(nil).AnyTimes()

	session, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 10*time.Second)
	assert.NilError(t, err)
	assert.Equal(t, session.Instances["app"].Instance.Status, sablier.InstanceStatusReady)
}

// A gone check that does not answer ends with the blocking request's timeout.
func TestRequestReadySessionGroup_GoneCheckEndsWithTimeout(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t)
	manager.SetGroups(map[string][]string{"web": {"app"}})

	p.EXPECT().InstanceInspect(gomock.Any(), "app").Return(sablier.InstanceInfo{}, errors.New("No such container: app")).AnyTimes()
	started := make(chan struct{})
	p.EXPECT().InstanceStart(gomock.Any(), "app").DoAndReturn(func(context.Context, string) error {
		close(started)
		return errors.New("No such container: app")
	}).Times(1)

	// A first request dispatches the start; it fails meanwhile.
	_, err := manager.RequestSession(t.Context(), []string{"app"}, time.Minute)
	assert.NilError(t, err)
	<-started
	time.Sleep(50 * time.Millisecond)

	p.hang = true
	done := make(chan error, 1)
	go func() {
		_, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 200*time.Millisecond)
		done <- err
	}()
	select {
	case err := <-done:
		var timeout sablier.ErrTimeout
		assert.Assert(t, errors.As(err, &timeout), "got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the request outlived its timeout")
	}
}

// A gone check that does not answer, on a later poll, ends with the blocking
// request's timeout too.
func TestRequestReadySessionGroup_GoneCheckOnLaterPollEndsWithTimeout(t *testing.T) {
	manager, p := setupSablierWithGoneProvider(t)
	manager.SetGroups(map[string][]string{"web": {"app"}})
	p.hang = true

	// The first request takes half the timeout.
	p.EXPECT().InstanceInspect(gomock.Any(), "app").DoAndReturn(func(context.Context, string) (sablier.InstanceInfo, error) {
		time.Sleep(150 * time.Millisecond)
		return sablier.InstanceInfo{}, errors.New("No such container: app")
	}).AnyTimes()
	p.EXPECT().InstanceStart(gomock.Any(), "app").Return(errors.New("No such container: app")).Times(1)

	start := time.Now()
	_, err := manager.RequestReadySessionGroup(t.Context(), "web", time.Minute, 300*time.Millisecond)
	var timeout sablier.ErrTimeout
	assert.Assert(t, errors.As(err, &timeout), "got %v", err)
	assert.Assert(t, time.Since(start) < 2*time.Second, "took %v", time.Since(start))
	time.Sleep(100 * time.Millisecond) // the poll's check ends with the deadline too; let it log first
}
