package sablier

import (
	"context"
	"sync"
	"time"
)

// An expiration races with the request that arrives as the session expires.
// That request finds no session and starts the instance again, while the
// expiration stops it in a goroutine, and the provider reports that stop as a
// stop event later on (the Kubernetes provider inspects the instance first,
// behind its client rate limiter, seconds later). Without ordering, the start
// can land before the stop, leaving the instance down while its new session is
// active, or the late stop event deletes the new session, leaving it running
// with no session, never to be stopped.
//
// The rule is that the request that came after the expiration wins:
//   - an expiration does not stop an instance that already has a newer session
//     or a newer start (beginExpiryStop);
//   - a start dispatched while Sablier's own stop of the instance is in flight
//     waits for that stop, so it lands after it (supersedeOwnStopLocked);
//   - the stop event of a stop that a newer start superseded is about the old
//     session and is ignored (staleOwnStopEvent).

// ownStopEventWindow bounds how long a stop Sablier made waits for its stop
// event. A stop that changed nothing (the instance was already down) produces
// no event; past this window a stop event is taken as a stop from outside.
const ownStopEventWindow = 2 * time.Minute

// ownStop is a stop of an instance that Sablier made itself.
type ownStop struct {
	done chan struct{} // closed once the provider's InstanceStop returned
	at   time.Time
	// superseded is set when a start of the instance was dispatched after this
	// stop: the stop event it causes is then about the old session.
	superseded bool
}

// beginOwnStopLocked records that Sablier is stopping name. The returned func
// must be called once the provider's InstanceStop returned, with whether the
// stop was made: a stop that was skipped or failed is forgotten, it causes no
// stop event. Records past ownStopEventWindow are dropped on the way. Must be
// called with pendingMu held.
func (s *Sablier) beginOwnStopLocked(name string) func(stopped bool) {
	for n, old := range s.ownStops {
		if time.Since(old.at) > ownStopEventWindow {
			delete(s.ownStops, n)
		}
	}
	stop := &ownStop{done: make(chan struct{}), at: time.Now()}
	s.ownStops[name] = stop
	var once sync.Once
	return func(stopped bool) {
		once.Do(func() {
			s.pendingMu.Lock()
			if !stopped && s.ownStops[name] == stop {
				delete(s.ownStops, name)
			}
			s.pendingMu.Unlock()
			close(stop.done)
		})
	}
}

func (s *Sablier) beginOwnStop(name string) func(stopped bool) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return s.beginOwnStopLocked(name)
}

// supersedeOwnStopLocked is called when a start of name is dispatched. It marks
// a recent stop Sablier made of name as superseded and returns a channel that
// is closed once that stop returned, for the start to wait on (nil when there
// is none). Must be called with pendingMu held.
func (s *Sablier) supersedeOwnStopLocked(name string) <-chan struct{} {
	stop, ok := s.ownStops[name]
	if !ok {
		return nil
	}
	if time.Since(stop.at) > ownStopEventWindow {
		delete(s.ownStops, name)
		return nil
	}
	stop.superseded = true
	return stop.done
}

// staleOwnStopEvent reports whether a stop event for name is the one of a stop
// Sablier made itself that a newer start superseded. It consumes the record:
// only one stop event is ever taken as stale.
func (s *Sablier) staleOwnStopEvent(name string) bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	stop, ok := s.ownStops[name]
	if !ok {
		return false
	}
	delete(s.ownStops, name)
	return stop.superseded && time.Since(stop.at) <= ownStopEventWindow
}

// recordSessionWrite records that a session of name was just written: for an
// expiration of name deciding whether to stop it, and for the start in
// progress for it (if any), which now has its session.
func (s *Sablier) recordSessionWrite(name string) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if _, ok := s.expiring[name]; ok {
		s.expiring[name] = true
	}
	if ps, ok := s.pendingStarts[name]; ok && !startDone(ps) {
		ps.sessionWritten = true
	}
}

// beginExpiryStop decides whether the expiration of name's session stops it.
// It does not when a request already came after the expiration: the instance
// has a session again, a session was written since the expiration began, or a
// start is in progress whose session is not written yet (the start of the
// expired session itself wrote its session long ago). Otherwise it marks a
// start in progress as stopped on purpose and records the stop as Sablier's
// own; the returned func must be called once the stop returned.
func (s *Sablier) beginExpiryStop(ctx context.Context, name string) (func(stopped bool), bool) {
	s.pendingMu.Lock()
	s.expiring[name] = false
	s.pendingMu.Unlock()
	_, err := s.sessions.Get(ctx, name)
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	written := s.expiring[name]
	delete(s.expiring, name)
	if err == nil || written {
		return nil, false
	}
	if ps, ok := s.pendingStarts[name]; ok && !startDone(ps) && !ps.sessionWritten {
		return nil, false
	}
	s.markStoppedOnPurposeLocked(name)
	return s.beginOwnStopLocked(name), true
}
