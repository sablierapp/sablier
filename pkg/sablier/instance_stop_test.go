package sablier_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sablierapp/sablier/pkg/metrics"
	"github.com/sablierapp/sablier/pkg/provider"
	"github.com/sablierapp/sablier/pkg/provider/providertest"
	"github.com/sablierapp/sablier/pkg/sablier"
	"github.com/sablierapp/sablier/pkg/store"
	"github.com/sablierapp/sablier/pkg/store/storetest"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"
)

// syncBuffer is a bytes.Buffer safe to write from the goroutines that stop
// instances and to read from the test.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// setupSablierWithLogs is setupSablier with a logger that writes every level
// to the returned buffer.
func setupSablierWithLogs(t *testing.T) (*sablier.Sablier, *storetest.MockStore, *providertest.MockProvider, *syncBuffer) {
	t.Helper()
	ctrl := gomock.NewController(t)
	p := providertest.NewMockProvider(ctrl)
	s := storetest.NewMockStore(ctrl)
	p.EXPECT().InstanceDependencies(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return sablier.New(logger, s, p), s, p, logs
}

// assertStopLogged checks that the stop of instance is logged once at info
// level with its source.
func assertStopLogged(t *testing.T, logs, instance, source string) {
	t.Helper()
	line := `level=INFO msg="instance stopped" instance=` + instance + ` source=` + source
	assert.Equal(t, strings.Count(logs, line), 1, logs)
}

func TestStopAllUnregisteredInstances_LogsStartupSource(t *testing.T) {
	s, sessions, p, logs := setupSablierWithLogs(t)
	ctx := t.Context()

	p.EXPECT().InstanceList(ctx, provider.InstanceListOptions{All: false}).
		Return([]sablier.InstanceConfiguration{{Name: "instance1"}}, nil)
	sessions.EXPECT().Get(ctx, "instance1").Return(sablier.InstanceInfo{}, store.ErrKeyNotFound)
	p.EXPECT().InstanceStop(ctx, "instance1").Return(nil)

	assert.NilError(t, s.StopAllUnregisteredInstances(ctx))

	assertStopLogged(t, logs.String(), "instance1", "startup")
	assert.Assert(t, strings.Contains(logs.String(), `level=DEBUG msg="stopped unregistered instance"`), logs.String())
	assert.Assert(t, !strings.Contains(logs.String(), `level=INFO msg="stopped unregistered instance"`), logs.String())
}

func TestWatchAndStopExternallyStarted_LogsReconciliationSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, sessions, p, logs := setupSablierWithLogs(t)
		s.ExternallyStartedScanInterval = 30 * time.Second
		ctx, cancel := context.WithCancel(t.Context())

		p.EXPECT().InstanceEvents(gomock.Any(), gomock.Any()).
			Return(sablier.InstanceEventStream{Events: make(chan sablier.InstanceEvent), Err: make(chan error)})
		p.EXPECT().InstanceList(gomock.Any(), provider.InstanceListOptions{All: false}).
			Return([]sablier.InstanceConfiguration{{Name: "external"}}, nil)
		sessions.EXPECT().Get(gomock.Any(), "external").Return(sablier.InstanceInfo{}, store.ErrKeyNotFound)
		p.EXPECT().InstanceStop(gomock.Any(), "external").Return(nil)

		done := make(chan struct{})
		go func() {
			s.WatchAndStopExternallyStarted(ctx)
			close(done)
		}()

		// One scan only: the next tick is after the cancel.
		time.Sleep(45 * time.Second)
		synctest.Wait()
		cancel()
		<-done

		assertStopLogged(t, logs.String(), "external", "reconciliation")
	})
}

func TestWatchAndStopExternallyStarted_LogsStartedEventSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, sessions, p, logs := setupSablierWithLogs(t)
		s.ExternallyStartedScanInterval = 24 * time.Hour
		ctx, cancel := context.WithCancel(t.Context())

		eventsC := make(chan sablier.InstanceEvent, 1)
		eventsC <- sablier.InstanceEvent{
			Type: provider.InstanceEventStarted,
			Info: sablier.InstanceInfo{Name: "nginx", Enabled: "true"},
		}
		p.EXPECT().InstanceEvents(gomock.Any(), gomock.Any()).
			Return(sablier.InstanceEventStream{Events: eventsC, Err: make(chan error)})
		sessions.EXPECT().Get(gomock.Any(), "nginx").Return(sablier.InstanceInfo{}, store.ErrKeyNotFound)
		p.EXPECT().InstanceStop(gomock.Any(), "nginx").Return(nil)

		done := make(chan struct{})
		go func() {
			s.WatchAndStopExternallyStarted(ctx)
			close(done)
		}()

		synctest.Wait()
		cancel()
		<-done

		assertStopLogged(t, logs.String(), "nginx", "started-event")
	})
}

func TestOnInstanceExpired_LogsExpirationSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p, logs := setupSablierWithLogs(t)
		p.EXPECT().InstanceStop(gomock.Any(), "i1").Return(nil)

		logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		sablier.OnInstanceExpired(t.Context(), p, metrics.Noop{}, logger)("i1")
		synctest.Wait()

		assertStopLogged(t, logs.String(), "i1", "expiration")
	})
}
