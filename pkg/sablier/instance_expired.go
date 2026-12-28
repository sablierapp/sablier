package sablier

import (
	"context"
	"log/slog"

	"github.com/sablierapp/sablier/pkg/metrics"
)

// OnInstanceExpired returns a store-expiration callback that stops the
// instance via the provider and records the corresponding metrics.
//
// recorder may be metrics.Noop{} when metrics are disabled — call sites
// must always pass a non-nil recorder.
func OnInstanceExpired(ctx context.Context, provider Provider, recorder metrics.Recorder, logger *slog.Logger) func(string) {
	stop := onInstanceExpired(ctx, provider, recorder, logger, false)
	return func(key string) { stop(key, nil) }
}

func (s *Sablier) OnInstanceExpired(ctx context.Context) func(string) {
	base := onInstanceExpired(ctx, s.provider, s.metrics, s.l, s.verifyEnabledOnExpiration)
	return func(key string) {
		// Stops the instance unless a request already came after the
		// expiration (see own_stop.go); marks a start in progress as stopped on
		// purpose.
		if finish, stop := s.beginExpiryStop(ctx, key); stop {
			base(key, finish)
		} else {
			s.l.InfoContext(ctx, "instance expired, not stopping: a newer request wants it", slog.String("instance", key))
		}
		// The expired session may have been the last one keeping a group active;
		// restore any instance we forced idle because of an anti-affinity to it.
		// The store key is already gone by the time this callback runs, so the
		// reconcile sees the group as inactive.
		s.triggerAntiAffinityReconcile(ctx)
	}
}

// onInstanceExpired returns the stop of an expired instance. done, when set, is
// called once the stop returned or was skipped, with whether it was made.
func onInstanceExpired(ctx context.Context, provider Provider, recorder metrics.Recorder, logger *slog.Logger, verifyEnabled bool) func(key string, done func(stopped bool)) {
	return func(_key string, done func(stopped bool)) {
		go func(key string) {
			stopped := false
			if done != nil {
				defer func() { done(stopped) }()
			}
			logger.InfoContext(ctx, "instance expired", slog.String("instance", key))
			if verifyEnabled {
				info, err := provider.InstanceInspect(ctx, key)
				if err != nil {
					logger.WarnContext(ctx, "instance expired could not be inspected before stop", slog.String("instance", key), slog.Any("error", err))
					return
				}
				if !info.IsEnabled() {
					logger.WarnContext(ctx, "instance expired but is not managed by sablier, skipping stop", slog.String("instance", key))
					return
				}
			}
			err := provider.InstanceStop(ctx, key)
			stopped = err == nil
			if err != nil {
				logger.ErrorContext(ctx, "instance expired could not be stopped from provider", slog.String("instance", key), slog.Any("error", err))
			}
			recorder.RecordInstanceStop(key, "expired")
			recorder.RecordInactiveInstance(key)
			recorder.DiscardReadyWait(key)
		}(_key)
	}
}
