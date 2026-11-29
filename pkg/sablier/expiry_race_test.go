package sablier

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sablierapp/sablier/pkg/store"
	"gotest.tools/v3/assert"
)

// expireSession does what the store does when a session expires: the key goes
// first, then the expiration callback runs.
func expireSession(t *testing.T, s *Sablier, st *fakeAAStore, name string) {
	t.Helper()
	ctx := context.Background()
	assert.NilError(t, st.Delete(ctx, name))
	s.OnInstanceExpired(ctx)(name)
}

// startedOnce requests name and waits until its start has landed.
func startedOnce(t *testing.T, s *Sablier, name string) {
	t.Helper()
	_, err := s.instanceRequest(context.Background(), name, time.Hour, false)
	assert.NilError(t, err)
	synctest.Wait()
}

// A request that arrives just after a session expired, while the expiration's
// stop is still in flight, starts the instance again. Its start must land after
// that stop: the other way round, the stop scales the instance down while the
// new session is active, and nothing starts it again.
func TestExpired_RequestDuringTheStop_StartsAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")

		stopping := make(chan struct{})
		release := make(chan struct{})
		p.mu.Lock()
		p.onStop = func(string) {
			close(stopping)
			<-release
		}
		p.mu.Unlock()
		expireSession(t, s, st, "hub")
		<-stopping

		_, err := s.instanceRequest(ctx, "hub", time.Hour, false)
		assert.NilError(t, err)
		synctest.Wait()
		close(release)
		synctest.Wait()

		assert.DeepEqual(t, p.snapshotOps(), []string{"start hub", "stop hub", "start hub"})
		_, err = st.Get(ctx, "hub")
		assert.NilError(t, err, "the new request's session must stay")
	})
}

// The provider reports the expiration's stop as a stop event, possibly after a
// newer request started the instance again (the Kubernetes provider inspects
// the instance first, behind its client rate limiter, seconds later). That
// event is about the expired session: it must not delete the new one, or the
// instance runs with no session and is never stopped.
func TestExpired_StopEventAfterANewStart_KeepsTheNewSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		expireSession(t, s, st, "hub")
		synctest.Wait()
		startedOnce(t, s, "hub")

		assert.NilError(t, s.RemoveInstance(ctx, "hub")) // the expiration's stop, reported late
		synctest.Wait()

		_, err := st.Get(ctx, "hub")
		assert.NilError(t, err, "a stale stop event must not delete the new session")
		assert.DeepEqual(t, p.snapshotOps(), []string{"start hub", "stop hub", "start hub"})
	})
}

// The same stale event can arrive while the new start is still in progress. It
// must not mark that start as stopped on purpose, or the start is undone and
// the instance stays down while its session is active.
func TestExpired_StopEventDuringANewStart_DoesNotUndoIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		expireSession(t, s, st, "hub")
		synctest.Wait()

		starting := make(chan struct{})
		release := make(chan struct{})
		p.mu.Lock()
		p.onStart = func(string) {
			close(starting)
			<-release
		}
		p.mu.Unlock()
		_, err := s.instanceRequest(ctx, "hub", time.Hour, false)
		assert.NilError(t, err)
		<-starting
		assert.NilError(t, s.RemoveInstance(ctx, "hub")) // the expiration's stop, reported late
		close(release)
		synctest.Wait()

		assert.DeepEqual(t, p.snapshotOps(), []string{"start hub", "stop hub", "start hub"})
		_, err = st.Get(ctx, "hub")
		assert.NilError(t, err, "a stale stop event must not delete the new session")
	})
}

// Only the stop event the expiration caused is stale: a later stop from outside
// Sablier still ends the new session.
func TestExpired_LaterStopEvent_StillEndsTheSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, _ := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		expireSession(t, s, st, "hub")
		synctest.Wait()
		startedOnce(t, s, "hub")

		assert.NilError(t, s.RemoveInstance(ctx, "hub")) // stale: the expiration's stop
		assert.NilError(t, s.RemoveInstance(ctx, "hub")) // someone scales it down

		_, err := st.Get(ctx, "hub")
		assert.ErrorIs(t, err, store.ErrKeyNotFound, "a stop from outside must still end the session")
	})
}

// A stop that produced no event (the instance was already down) must not hide
// a stop event that comes much later.
func TestExpired_StopWithoutEvent_DoesNotHideALaterStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, _ := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		expireSession(t, s, st, "hub")
		synctest.Wait()
		startedOnce(t, s, "hub")

		time.Sleep(10 * time.Minute)
		assert.NilError(t, s.RemoveInstance(ctx, "hub"))

		_, err := st.Get(ctx, "hub")
		assert.ErrorIs(t, err, store.ErrKeyNotFound, "a stop event long after the expiration is not stale")
	})
}

// The store runs the expiration callback in a goroutine, so it can run after
// the request that found the session expired has dispatched its start. That
// start is for the new session: the expiration must neither stop the instance
// nor undo the start.
func TestExpired_CallbackAfterTheNewRequestStarted_DoesNotStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		assert.NilError(t, st.Delete(ctx, "hub"))

		starting := make(chan struct{})
		release := make(chan struct{})
		p.mu.Lock()
		p.onStart = func(string) {
			close(starting)
			<-release
		}
		p.mu.Unlock()
		_, err := s.instanceRequest(ctx, "hub", time.Hour, false)
		assert.NilError(t, err)
		<-starting
		s.OnInstanceExpired(ctx)("hub")
		close(release)
		synctest.Wait()

		assert.DeepEqual(t, p.snapshotOps(), []string{"start hub", "start hub"})
		_, err = st.Get(ctx, "hub")
		assert.NilError(t, err, "the new request's session must stay")
	})
}

// Same, when the callback runs only after the new start landed.
func TestExpired_CallbackAfterTheNewStartLanded_DoesNotStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		assert.NilError(t, st.Delete(ctx, "hub"))
		startedOnce(t, s, "hub")

		s.OnInstanceExpired(ctx)("hub")
		synctest.Wait()

		assert.DeepEqual(t, p.snapshotOps(), []string{"start hub", "start hub"})
		_, err := st.Get(ctx, "hub")
		assert.NilError(t, err, "the new request's session must stay")
	})
}

// A dependency (depends_on) is started outside the group's pending starts. It
// must also wait for a stop Sablier is making of it, or that stop scales the
// dependency down after it was started for the new session.
func TestExpired_DependencyStartWaitsForTheStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp := newFakeDepProvider()
		s := newDepSablier(t, fp)
		finish := s.beginOwnStop("db")

		done := make(chan error, 1)
		go func() { done <- s.ensureDependencyStarted(context.Background(), "db") }()
		synctest.Wait()
		assert.Equal(t, fp.count("db"), 0, "the dependency must not start while its stop is in flight")

		finish(true)
		assert.NilError(t, <-done)
		assert.Equal(t, fp.count("db"), 1)
	})
}

// With verifyEnabledOnExpiration, an expiration skips the stop of an instance
// that is no longer labeled. A stop that never happened must not be recorded as
// Sablier's own, or it would hide a genuine stop event later.
func TestExpired_SkippedStop_DoesNotHideALaterStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		s.WithVerifyEnabledOnExpiration(true)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		expireSession(t, s, st, "hub") // hub is not labeled: the stop is skipped
		synctest.Wait()
		assert.DeepEqual(t, p.snapshotStopped(), []string(nil))
		startedOnce(t, s, "hub")

		assert.NilError(t, s.RemoveInstance(ctx, "hub")) // someone scales it down

		_, err := st.Get(ctx, "hub")
		assert.ErrorIs(t, err, store.ErrKeyNotFound, "a stop from outside must end the session")
	})
}

// The bookkeeping goes away once it has served: nothing is kept per instance.
func TestExpired_LeavesNoState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, _ := setupAntiAffinity(t)
		ctx := context.Background()
		startedOnce(t, s, "hub")
		expireSession(t, s, st, "hub")
		synctest.Wait()
		startedOnce(t, s, "hub")
		assert.NilError(t, s.RemoveInstance(ctx, "hub")) // the stale event consumes hub's record

		startedOnce(t, s, "web")
		expireSession(t, s, st, "web") // a stop that never gets an event
		synctest.Wait()
		time.Sleep(ownStopEventWindow + time.Second)
		finish := s.beginOwnStop("db") // any later stop sweeps records past the window
		finish(true)

		s.pendingMu.Lock()
		defer s.pendingMu.Unlock()
		assert.DeepEqual(t, keysOf(s.ownStops), []string{"db"})
		assert.Equal(t, len(s.expiring), 0)
	})
}

func keysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
