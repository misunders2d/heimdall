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

func evictEntry(p *Pool, chat string, idle time.Time) *warmEntry {
	exited := make(chan struct{})
	close(exited)
	r := &Run{harness: "agy", exited: exited, done: make(chan struct{})}
	r.worker = &worker{current: r, root: r, exited: exited}
	key := warmKey{Conv: core.ConvKey{Interface: "telegram", Chat: chat}, Who: "o", Harness: "agy"}
	e := &warmEntry{key: key, run: r, idle: idle, retired: make(chan struct{})}
	p.entries[key] = e
	return e
}

// A turn is pooled (Warm returns) before the cap evicts: eviction waits for
// another worker's lock, whose holder may itself wait for this turn's
// router to acknowledge a background-work start.
func TestPerHarnessCapEvictionDoesNotHoldPooled(t *testing.T) {
	p := NewPool(WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 1}})
	victim := evictEntry(p, "1", time.Now().Add(-time.Minute))
	victim.run.worker.mu.Lock() // its worker waits on the router meanwhile
	locked := true
	defer func() {
		if locked {
			victim.run.worker.mu.Unlock()
		}
	}()
	exited := make(chan struct{})
	r := &Run{harness: "agy", exited: exited, done: make(chan struct{})}
	r.worker = &worker{current: r, root: r, exited: exited}
	close(r.done) // answered cleanly
	defer close(exited)
	p.watch(r, warmKey{Conv: core.ConvKey{Interface: "telegram", Chat: "2"}, Who: "o", Harness: "agy"}, [32]byte{}, time.Now(), 0, time.Minute)
	select {
	case <-r.pooled:
	case <-time.After(3 * time.Second):
		t.Fatal("pooling waited for another worker's lock (deadlock with the router)")
	}
	victim.run.worker.mu.Unlock()
	locked = false
	deadline := time.Now().Add(3 * time.Second)
	for {
		p.mu.Lock()
		gone := p.entries[victim.key] == nil
		p.mu.Unlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cap not enforced after the lock was free")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The count is checked again when the oldest worker is locked: a claim
// meanwhile that already brought the harness within its cap spares it.
func TestPerHarnessCapRecountsBeforeEvicting(t *testing.T) {
	p := NewPool(WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 1}})
	now := time.Now()
	oldest := evictEntry(p, "1", now.Add(-2*time.Minute))
	other := evictEntry(p, "2", now.Add(-time.Minute))
	oldest.run.worker.mu.Lock()
	done := make(chan struct{})
	go func() { p.evictOver("agy", 1); close(done) }()
	time.Sleep(100 * time.Millisecond) // evictOver counted 2 and waits for the lock
	p.mu.Lock()
	delete(p.entries, other.key) // a turn claimed the other worker
	p.mu.Unlock()
	oldest.run.worker.mu.Unlock()
	<-done
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries[oldest.key] != oldest {
		t.Fatal("evicted although the cap already held")
	}
}
