package cache

import (
	"context"
	"slices"
	"sync"
)

// Prio is the priority of a rendition request competing for the store's
// generation slots (TC-08).
type Prio uint8

const (
	// PrioInteractive is a request the user is waiting on: an on-screen grid
	// cell, the viewer, a web page. It is the default for Path.
	PrioInteractive Prio = iota
	// PrioBackground is bulk work nobody is looking at: the warm-up, the face
	// pass, pv-scan. A waiting interactive request is always served first.
	PrioBackground
)

// prioSem is a counting semaphore with two FIFO wait queues. A released slot
// goes to the oldest interactive waiter if there is one, else to the oldest
// background waiter, so an on-screen cell waits for at most one in-flight
// generation instead of queueing behind every warm-up goroutine (TC-08). A
// plain buffered channel serves its waiters in no particular order.
type prioSem struct {
	mu      sync.Mutex
	size    int
	free    int
	waiters [2][]chan struct{}
}

func newPrioSem(n int) *prioSem {
	return &prioSem{size: n, free: n}
}

// Cap returns the number of slots.
func (s *prioSem) Cap() int { return s.size }

// acquire takes a slot, blocking until one is free. A request never jumps a
// waiter of its own or a higher priority.
func (s *prioSem) acquire(p Prio) {
	_ = s.acquireCtx(context.Background(), p, nil)
}

// acquireCtx is acquire that gives up when ctx ends, returning ctx.Err() and
// holding no slot. A background request also watches promote: once it closes
// (an interactive caller now waits on this work, B-11) the request moves to
// the tail of the interactive queue, so it no longer waits behind every
// background waiter. A nil promote never fires.
func (s *prioSem) acquireCtx(ctx context.Context, p Prio, promote <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p == PrioBackground && isClosed(promote) {
		p = PrioInteractive
	}
	s.mu.Lock()
	if s.free > 0 && len(s.waiters[PrioInteractive]) == 0 && (p == PrioInteractive || len(s.waiters[PrioBackground]) == 0) {
		s.free--
		s.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	s.waiters[p] = append(s.waiters[p], ch)
	s.mu.Unlock()
	if p == PrioInteractive {
		promote = nil
	}
	for {
		select {
		case <-ch: // the releaser handed its slot straight to us
			return nil
		case <-promote:
			promote = nil
			if s.move(ch, PrioBackground, PrioInteractive) {
				p = PrioInteractive
			}
		case <-ctx.Done():
			s.mu.Lock()
			removed := s.drop(ch, p)
			s.mu.Unlock()
			if !removed {
				// release handed us the slot as ctx ended: pass it on.
				<-ch
				s.release()
			}
			return ctx.Err()
		}
	}
}

// move shifts the queued waiter ch from queue from to the tail of queue to. It
// reports false when ch is no longer queued (it was just handed a slot).
func (s *prioSem) move(ch chan struct{}, from, to Prio) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.drop(ch, from) {
		return false
	}
	s.waiters[to] = append(s.waiters[to], ch)
	return true
}

// drop removes ch from queue p, reporting whether it was there. s.mu held.
func (s *prioSem) drop(ch chan struct{}, p Prio) bool {
	i := slices.Index(s.waiters[p], ch)
	if i < 0 {
		return false
	}
	s.waiters[p] = slices.Delete(s.waiters[p], i, i+1)
	return true
}

// isClosed reports whether ch is closed; a nil ch never is.
func isClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// release returns a slot, handing it to the next waiter in priority order.
func (s *prioSem) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p := range s.waiters {
		if q := s.waiters[p]; len(q) > 0 {
			ch := q[0]
			q[0] = nil
			s.waiters[p] = q[1:]
			close(ch)
			return
		}
	}
	s.free++
}
