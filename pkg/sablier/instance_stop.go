package sablier

import (
	"context"
	"log/slog"
)

// stopSource is what made Sablier stop an instance. It is logged with each
// stop, so that every stop can be traced back to what caused it.
type stopSource string

const (
	// stopSourceStartup is the stop of the unregistered instances at startup
	// (provider.auto-stop-on-startup).
	stopSourceStartup stopSource = "startup"
	// stopSourceReconciliation is the periodic scan for instances started
	// outside of Sablier.
	stopSourceReconciliation stopSource = "reconciliation"
	// stopSourceStartedEvent is a start event for an instance Sablier did not
	// start.
	stopSourceStartedEvent stopSource = "started-event"
	// stopSourceExpiration is the expiration of the instance's session.
	stopSourceExpiration stopSource = "expiration"
	// stopSourceAntiAffinity is an instance forced idle because an instance of
	// an anti-affine group became active.
	stopSourceAntiAffinity stopSource = "anti-affinity"
	// stopSourceUndoStart is a start undone because the instance was meant to
	// stop while it was starting.
	stopSourceUndoStart stopSource = "undo-start"
)

// stopInstance stops name through p and logs the stop at info level with its
// source and attrs. Every stop Sablier triggers goes through it, so each stop
// is logged once at info level. Failures are returned for the caller to log.
func stopInstance(ctx context.Context, p Provider, logger *slog.Logger, name string, source stopSource, attrs ...slog.Attr) error {
	if err := p.InstanceStop(ctx, name); err != nil {
		return err
	}
	attrs = append([]slog.Attr{slog.String("instance", name), slog.String("source", string(source))}, attrs...)
	logger.LogAttrs(ctx, slog.LevelInfo, "instance stopped", attrs...)
	return nil
}
