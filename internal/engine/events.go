package engine

import (
	"sync"
	"sync/atomic"
)

// Subscription receives events. Its channel closes when the subscriber is
// dropped for falling behind, or on Close.
type Subscription struct {
	b       *bus
	ch      chan Event
	dropped atomic.Bool
	once    sync.Once
}

// C delivers events in order.
func (s *Subscription) C() <-chan Event { return s.ch }

// Dropped reports whether the subscription was closed because the
// subscriber fell behind (the client should reconnect and reload).
func (s *Subscription) Dropped() bool { return s.dropped.Load() }

// Close ends the subscription. Safe to call more than once.
func (s *Subscription) Close() {
	s.b.mu.Lock()
	delete(s.b.subs, s)
	s.b.mu.Unlock()
	s.close()
}

func (s *Subscription) close() { s.once.Do(func() { close(s.ch) }) }

// bus fans events out without ever blocking the publisher.
type bus struct {
	mu     sync.Mutex
	subs   map[*Subscription]struct{}
	closed bool
}

func newBus() *bus { return &bus{subs: map[*Subscription]struct{}{}} }

func (b *bus) subscribe(buffer int) *Subscription {
	if buffer < 16 {
		buffer = 16
	}
	s := &Subscription{b: b, ch: make(chan Event, buffer)}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		s.close()
		return s
	}
	b.subs[s] = struct{}{}
	return s
}

// publish delivers e to every subscriber with room; a full subscriber is
// dropped.
func (b *bus) publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		select {
		case s.ch <- e:
		default:
			s.dropped.Store(true)
			delete(b.subs, s)
			s.close()
		}
	}
}

func (b *bus) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for s := range b.subs {
		s.close()
	}
	b.subs = map[*Subscription]struct{}{}
}

// notifier runs tasks in order on one goroutine, so callbacks from the
// supervisor and deployer (which may hold their locks) never block on
// database reads or subscribers.
type notifier struct {
	mu    sync.Mutex
	cond  *sync.Cond
	tasks []func()
	dirty map[string]bool // site views waiting to be rebuilt
	stop  bool
	done  chan struct{}
}

func newNotifier() *notifier {
	n := &notifier{dirty: map[string]bool{}, done: make(chan struct{})}
	n.cond = sync.NewCond(&n.mu)
	go n.loop()
	return n
}

func (n *notifier) do(f func()) {
	n.mu.Lock()
	if !n.stop {
		n.tasks = append(n.tasks, f)
		n.cond.Signal()
	}
	n.mu.Unlock()
}

// siteChanged queues one site refresh, coalescing repeats.
func (n *notifier) siteChanged(name string, refresh func(string)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stop || n.dirty[name] {
		return
	}
	n.dirty[name] = true
	n.tasks = append(n.tasks, func() {
		n.mu.Lock()
		delete(n.dirty, name)
		n.mu.Unlock()
		refresh(name)
	})
	n.cond.Signal()
}

func (n *notifier) loop() {
	defer close(n.done)
	for {
		n.mu.Lock()
		for len(n.tasks) == 0 && !n.stop {
			n.cond.Wait()
		}
		if len(n.tasks) == 0 && n.stop {
			n.mu.Unlock()
			return
		}
		f := n.tasks[0]
		n.tasks = n.tasks[1:]
		n.mu.Unlock()
		f()
	}
}

// close runs what is queued, then stops.
func (n *notifier) close() {
	n.mu.Lock()
	n.stop = true
	n.cond.Signal()
	n.mu.Unlock()
	<-n.done
}
