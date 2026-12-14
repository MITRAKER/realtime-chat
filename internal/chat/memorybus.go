package chat

import (
	"context"
	"log/slog"
	"sync"
)

// memoryBusBuffer is how many events one subscriber may fall behind before
// MemoryBus drops events for it, the way Redis drops a subscriber that
// can't keep up.
const memoryBusBuffer = 4096

// MemoryBus connects hubs in the same process. Tests use it to run a
// cluster of servers without Redis; internal/cluster has the real one.
type MemoryBus struct {
	mu   sync.Mutex
	subs map[chan Event]bool
}

// NewMemoryBus returns a bus with no subscribers.
func NewMemoryBus() *MemoryBus {
	return &MemoryBus{subs: make(map[chan Event]bool)}
}

// Publish hands e to every subscriber without waiting.
func (b *MemoryBus) Publish(_ context.Context, e Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
			slog.Warn("memory bus: subscriber too slow, event dropped", "kind", e.Kind)
		}
	}
	return nil
}

// Subscribe delivers events until ctx ends.
func (b *MemoryBus) Subscribe(ctx context.Context, ready func(), deliver func(Event)) error {
	ch := make(chan Event, memoryBusBuffer)
	b.mu.Lock()
	b.subs[ch] = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}()
	ready()
	// jpl:loop returns when ctx ends.
	for {
		select {
		case e := <-ch:
			deliver(e)
		case <-ctx.Done():
			return nil
		}
	}
}

// subscribers says how many subscriptions are open.
func (b *MemoryBus) subscribers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}
