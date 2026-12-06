package cache

import "sync"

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
	s.mu.Lock()
	if s.free > 0 && len(s.waiters[PrioInteractive]) == 0 && (p == PrioInteractive || len(s.waiters[PrioBackground]) == 0) {
		s.free--
		s.mu.Unlock()
		return
	}
	ch := make(chan struct{})
	s.waiters[p] = append(s.waiters[p], ch)
	s.mu.Unlock()
	<-ch // the releaser handed its slot straight to us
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
