package sablier

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sablierapp/sablier/pkg/provider"
	"gotest.tools/v3/assert"
)

func healthOf(t *testing.T, s *Sablier, name string) HealthState {
	t.Helper()
	report, err := s.InstancesHealth(context.Background(), []string{name})
	assert.NilError(t, err)
	assert.Equal(t, len(report.Instances), 1)
	h := report.Instances[0]
	assert.Equal(t, report.Healthy(), h.State != HealthFailing)
	return h.State
}

func TestInstancesHealth(t *testing.T) {
	tests := []struct {
		name string
		// session is the status stored in the session, empty for no session.
		session InstanceStatus
		status  InstanceStatus
		// notStarted and replicas complete the inspected instance.
		notStarted bool
		replicas   int32
		want       HealthState
	}{
		{name: "stopped by sablier", status: InstanceStatusStopped, want: HealthIdle},
		{name: "stopped by sablier with a non-zero exit code", status: InstanceStatusError, want: HealthIdle},
		{name: "one-shot completed", status: InstanceStatusCompleted, want: HealthIdle},
		{name: "created and never started", status: InstanceStatusStarting, notStarted: true, want: HealthIdle},
		{name: "running without session", status: InstanceStatusReady, want: HealthReady},
		{name: "starting without session", status: InstanceStatusStarting, want: HealthStarting},
		{name: "ready", session: InstanceStatusReady, status: InstanceStatusReady, want: HealthReady},
		{name: "ready, session not refreshed", session: InstanceStatusStarting, status: InstanceStatusReady, want: HealthReady},
		{name: "starting", session: InstanceStatusStarting, status: InstanceStatusStarting, want: HealthStarting},
		{name: "not ready anymore", session: InstanceStatusReady, status: InstanceStatusStarting, want: HealthFailing},
		{name: "some replicas not ready", session: InstanceStatusReady, status: InstanceStatusStarting, replicas: 2, want: HealthStarting},
		{name: "error during session", session: InstanceStatusReady, status: InstanceStatusError, want: HealthFailing},
		{name: "down during session", session: InstanceStatusReady, status: InstanceStatusStopped, want: HealthFailing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, st, p := setupAntiAffinity(t)
			p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: tt.status, NotStarted: tt.notStarted, CurrentReplicas: tt.replicas}}
			if tt.session != "" {
				_ = st.Put(context.Background(), InstanceInfo{Name: "web", Status: tt.session}, time.Minute)
			}

			assert.Equal(t, healthOf(t, s, "web"), tt.want)

			assert.Equal(t, len(p.snapshotStarted()), 0, "a health check must not start the instance")
			_, active, err := s.activeSession(context.Background(), "web")
			assert.NilError(t, err)
			assert.Equal(t, active, tt.session != "", "a health check must not create a session")
		})
	}
}

func TestInstancesHealth_UnexpectedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		ctx := context.Background()
		p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusError}}

		st.session("web")
		assert.NilError(t, s.RemoveInstance(ctx, "web"))
		assert.Equal(t, healthOf(t, s, "web"), HealthFailing)

		// The failure must not last, or a proxy would never send the request
		// that starts the instance again.
		time.Sleep(s.DefaultSessionDuration)
		assert.Equal(t, healthOf(t, s, "web"), HealthIdle)

		// The stop event that follows an expiration is not a crash.
		assert.NilError(t, s.RemoveInstance(ctx, "web"))
		assert.Equal(t, healthOf(t, s, "web"), HealthIdle)
	})
}

func TestInstancesHealth_StartLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := setupAntiAffinity(t)
		ctx := context.Background()
		p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusStopped}}
		release := make(chan struct{})
		p.onStart = func(string) { <-release }
		p.startErr = errors.New("boom")

		_, err := s.InstanceRequest(ctx, "web", time.Minute)
		assert.NilError(t, err)
		synctest.Wait()
		assert.Equal(t, healthOf(t, s, "web"), HealthStarting)

		close(release)
		synctest.Wait()
		assert.Equal(t, healthOf(t, s, "web"), HealthFailing)

		// The session expires: the next request starts the instance again.
		assert.NilError(t, s.sessions.Delete(ctx, "web"))
		s.OnInstanceExpired(ctx)("web")
		synctest.Wait()
		assert.Equal(t, healthOf(t, s, "web"), HealthIdle)
	})
}

func TestInstancesHealth_NeverReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusStarting}}
		_ = st.Put(context.Background(), InstanceInfo{Name: "web", Status: InstanceStatusStarting}, time.Hour)

		assert.Equal(t, healthOf(t, s, "web"), HealthStarting)
		time.Sleep(s.InstanceStartTimeout + time.Second)
		assert.Equal(t, healthOf(t, s, "web"), HealthFailing)
		assert.Equal(t, healthOf(t, s, "web"), HealthFailing)

		p.inspect["web"] = InstanceInfo{Name: "web", Status: InstanceStatusReady}
		assert.Equal(t, healthOf(t, s, "web"), HealthReady)
	})
}

func TestInstancesHealth_AntiAffinity(t *testing.T) {
	s, st, p := setupAntiAffinity(t)
	p.inspect = map[string]InstanceInfo{"nextcloud": {Name: "nextcloud", Status: InstanceStatusError}}
	s.SetGroups(map[string][]string{"streaming": {"plex"}})
	s.SyncInstanceAntiAffinity("nextcloud", []string{"streaming"})
	st.session("plex")
	st.session("nextcloud") // stopped, and its session not deleted yet

	assert.Equal(t, healthOf(t, s, "nextcloud"), HealthIdle)
}

func TestInstancesHealth_InspectError(t *testing.T) {
	s, _, p := setupAntiAffinity(t)
	p.inspectErr = map[string]error{"gone": errors.New("no such container")}
	assert.Equal(t, healthOf(t, s, "gone"), HealthFailing)

	p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusReady}}
	report, err := s.InstancesHealth(context.Background(), []string{"web", "optional:gone"})
	assert.NilError(t, err)
	assert.Assert(t, report.Healthy(), "an optional instance must not gate the report")
}

func TestInstancesHealth_RejectsUnlabeled(t *testing.T) {
	s, _, p := setupAntiAffinity(t)
	s.WithRejectUnlabeledRequests(true)
	p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusReady}}

	_, err := s.InstancesHealth(context.Background(), []string{"web"})
	assert.ErrorIs(t, err, ErrInstanceNotManaged{Name: "web"})
}

func TestGroupHealth(t *testing.T) {
	s, st, p := setupAntiAffinity(t)
	ctx := context.Background()
	s.SetGroups(map[string][]string{"app": {"web", "db"}})
	st.session("web")
	p.inspect = map[string]InstanceInfo{
		"web": {Name: "web", Status: InstanceStatusReady},
		"db":  {Name: "db", Status: InstanceStatusStopped},
	}

	report, err := s.GroupHealth(ctx, "app")
	assert.NilError(t, err)
	assert.Assert(t, report.Healthy())
	assert.Equal(t, report.Instances[0].Name, "db")
	assert.Equal(t, report.Instances[1].State, HealthReady)

	_, err = s.GroupHealth(ctx, "nope")
	var notFound ErrGroupNotFound
	assert.Assert(t, errors.As(err, &notFound))
}

func TestInstancesHealth_StopBySablierIsNotACrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		ctx := context.Background()
		p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusError}}

		// A request creates a session while the expired instance shuts down.
		s.OnInstanceExpired(ctx)("web")
		synctest.Wait()
		st.session("web")
		assert.NilError(t, s.RemoveInstance(ctx, "web"))
		assert.Equal(t, healthOf(t, s, "web"), HealthIdle)

		// A later stop is a crash again.
		st.session("web")
		assert.NilError(t, s.RemoveInstance(ctx, "web"))
		assert.Equal(t, healthOf(t, s, "web"), HealthFailing)
	})
}

func TestInstancesHealth_SuppressionIsNotACrash(t *testing.T) {
	s, st, p := setupAntiAffinity(t)
	ctx := context.Background()
	p.inspect = map[string]InstanceInfo{"nextcloud": {Name: "nextcloud", Status: InstanceStatusError}}
	st.session("nextcloud")

	s.suppressForAntiAffinity(ctx, "nextcloud")
	st.session("nextcloud") // the stop event may arrive before the deletion
	assert.NilError(t, s.RemoveInstance(ctx, "nextcloud"))
	assert.Equal(t, healthOf(t, s, "nextcloud"), HealthIdle)
}

// startingProvider completes the start in progress during the inspection.
type startingProvider struct {
	*fakeAAProvider
	finishStart func()
}

func (p *startingProvider) InstanceInspect(ctx context.Context, name string) (InstanceInfo, error) {
	info, err := p.fakeAAProvider.InstanceInspect(ctx, name)
	p.finishStart()
	return info, err
}

func TestInstancesHealth_StartLandsDuringInspect(t *testing.T) {
	s, st, p := setupAntiAffinity(t)
	p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusStopped}}
	_ = st.Put(context.Background(), InstanceInfo{Name: "web", Status: InstanceStatusStarting}, time.Minute)
	ps := &pendingStart{done: make(chan struct{})}
	s.pendingStarts["web"] = ps
	s.provider = &startingProvider{fakeAAProvider: p, finishStart: func() { close(ps.done) }}

	assert.Equal(t, healthOf(t, s, "web"), HealthStarting)
}

func TestInstancesHealth_FailedStartWithLongSession(t *testing.T) {
	for _, info := range []InstanceInfo{
		{Name: "web", Status: InstanceStatusStarting, NotStarted: true},
		{Name: "web", Status: InstanceStatusError},
	} {
		synctest.Test(t, func(t *testing.T) {
			s, _, p := setupAntiAffinity(t)
			p.inspect = map[string]InstanceInfo{"web": info}
			p.startErr = errors.New("port is already allocated")

			_, err := s.InstanceRequest(context.Background(), "web", 12*time.Hour)
			assert.NilError(t, err)
			synctest.Wait()
			assert.Equal(t, healthOf(t, s, "web"), HealthFailing)

			time.Sleep(failureReportDuration)
			assert.Equal(t, healthOf(t, s, "web"), HealthIdle)
		})
	}
}

func TestInstancesHealth_CrashWithLongDefaultSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		s.DefaultSessionDuration = 12 * time.Hour
		p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusError}}
		st.session("web")
		assert.NilError(t, s.RemoveInstance(context.Background(), "web"))
		assert.Equal(t, healthOf(t, s, "web"), HealthFailing)

		time.Sleep(failureReportDuration)
		assert.Equal(t, healthOf(t, s, "web"), HealthIdle)
	})
}

func TestInstancesHealth_SlowStopIsNotACrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, st, p := setupAntiAffinity(t)
		p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusError}}

		stopped := s.expectStop("web")
		time.Sleep(2 * expectedStopWindow)
		st.session("web")
		assert.NilError(t, s.RemoveInstance(context.Background(), "web"))
		stopped()
		assert.Equal(t, healthOf(t, s, "web"), HealthIdle)

		// The event already arrived: the next stop is a crash.
		st.session("web")
		assert.NilError(t, s.RemoveInstance(context.Background(), "web"))
		assert.Equal(t, healthOf(t, s, "web"), HealthFailing)
	})
}

func TestInstancesHealth_RecreatedInstance(t *testing.T) {
	s, st, p := setupAntiAffinity(t)
	ctx := context.Background()
	p.inspect = map[string]InstanceInfo{"web": {Name: "web", Status: InstanceStatusStarting}}
	st.session("web")
	assert.NilError(t, s.RemoveInstance(ctx, "web"))
	assert.Equal(t, healthOf(t, s, "web"), HealthFailing)

	s.handleGroupEvent(ctx, InstanceEvent{Type: provider.InstanceEventRemoved, Info: InstanceInfo{Name: "web"}})
	assert.Equal(t, healthOf(t, s, "web"), HealthStarting)
}
