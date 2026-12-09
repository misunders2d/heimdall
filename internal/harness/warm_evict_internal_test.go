package harness

import (
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

// Capped eviction spares a worker with pending native background work, as
// idle expiry does: the oldest truly idle worker goes instead.
func TestPerHarnessCapSparesBackgroundWork(t *testing.T) {
	p := NewPool(WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 1}})
	entry := func(chat string, idle time.Time, busy bool) *warmEntry {
		exited := make(chan struct{})
		close(exited) // already gone: retiring it signals nothing
		r := &Run{harness: "agy", exited: exited, done: make(chan struct{})}
		w := &worker{current: r, root: r, exited: exited}
		if busy {
			w.background = &passiveTurn{source: r, done: make(chan struct{})}
		}
		r.worker = w
		key := warmKey{Conv: core.ConvKey{Interface: "telegram", Chat: chat}, Who: "o", Harness: "agy"}
		e := &warmEntry{key: key, run: r, idle: idle, retired: make(chan struct{})}
		p.entries[key] = e
		return e
	}
	now := time.Now()
	busy := entry("1", now.Add(-2*time.Minute), true)
	idle := entry("2", now.Add(-time.Minute), false)
	p.evictOver("agy", 1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries[busy.key] != busy {
		t.Fatal("worker with background work evicted")
	}
	if p.entries[idle.key] != nil {
		t.Fatal("idle worker kept over the cap")
	}
	select {
	case <-busy.retired:
		t.Fatal("busy worker retired")
	default:
	}
}
