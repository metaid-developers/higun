package indexer

import (
	"strconv"
	"testing"
	"time"
)

func TestPatrolDropQueueDedupesAndRefreshesSeenAt(t *testing.T) {
	q := newPatrolDropQueue()
	t0 := time.Now()
	t1 := t0.Add(time.Minute)

	if !q.add(ValidatorDrop{Address: "a", TxID: "tx1", Vout: 0, SeenAt: t0}) {
		t.Fatalf("first add should be new")
	}
	if q.add(ValidatorDrop{Address: "a", TxID: "tx1", Vout: 0, SeenAt: t1}) {
		t.Fatalf("duplicate add should not be new")
	}
	if q.depth() != 1 {
		t.Fatalf("expected depth 1, got %d", q.depth())
	}
	_, drops, ok := q.takeAddress(10)
	if !ok || len(drops) != 1 {
		t.Fatalf("expected 1 drop, got ok=%v len=%d", ok, len(drops))
	}
	if !drops[0].SeenAt.Equal(t1) {
		t.Fatalf("expected SeenAt refreshed to t1, got %v", drops[0].SeenAt)
	}
	if q.depth() != 0 {
		t.Fatalf("expected empty queue after take, got %d", q.depth())
	}
}

func TestPatrolDropQueueCooldownSuppressesReAdd(t *testing.T) {
	q := newPatrolDropQueue()
	now := time.Now()
	if !q.add(ValidatorDrop{Address: "a", TxID: "tx1", Vout: 0, SeenAt: now}) {
		t.Fatalf("add failed")
	}
	q.takeAddress(10)
	q.adjudicate("a", "tx1:0", verdictPhantom, now)

	if q.add(ValidatorDrop{Address: "a", TxID: "tx1", Vout: 0, SeenAt: now.Add(time.Hour)}) {
		t.Fatalf("re-add within cooldown must be suppressed")
	}
	if q.depth() != 0 {
		t.Fatalf("expected depth 0 during cooldown, got %d", q.depth())
	}
	if !q.add(ValidatorDrop{Address: "a", TxID: "tx1", Vout: 0, SeenAt: now.Add(25 * time.Hour)}) {
		t.Fatalf("re-add after cooldown should queue")
	}
	if q.depth() != 1 {
		t.Fatalf("expected depth 1 after cooldown expiry, got %d", q.depth())
	}
}

func TestPatrolDropQueueCapsPerAddress(t *testing.T) {
	q := newPatrolDropQueue()
	for i := 0; i < q.maxPerAddress; i++ {
		if !q.add(ValidatorDrop{Address: "hot", TxID: "tx" + strconv.Itoa(i), Vout: 0, SeenAt: time.Now()}) {
			t.Fatalf("add %d failed", i)
		}
	}
	if q.add(ValidatorDrop{Address: "hot", TxID: "overflow", Vout: 0, SeenAt: time.Now()}) {
		t.Fatalf("per-address cap must reject")
	}
	if q.depth() != q.maxPerAddress {
		t.Fatalf("expected depth %d, got %d", q.maxPerAddress, q.depth())
	}
}

func TestPatrolDropQueueEvictsOldestWhenFull(t *testing.T) {
	// 21 addresses x 1000 entries = 21000 adds against a 20000 total cap:
	// the oldest address (addr0) must be evicted first, depth pinned at cap
	q := newPatrolDropQueue()
	for a := 0; a < 21; a++ {
		for i := 0; i < 1000; i++ {
			drop := ValidatorDrop{Address: "addr" + strconv.Itoa(a), TxID: "tx" + strconv.Itoa(i), Vout: 0, SeenAt: time.Now()}
			if !q.add(drop) && a == 0 {
				t.Fatalf("adds before cap must succeed (addr0 #%d failed)", i)
			}
			if q.depth() > q.maxTotal {
				t.Fatalf("depth %d exceeds cap", q.depth())
			}
		}
	}
	if q.depth() != q.maxTotal {
		t.Fatalf("expected depth pinned at cap %d, got %d", q.maxTotal, q.depth())
	}
	got, drops, ok := q.takeAddress(q.maxPerAddress)
	if !ok || got != "addr1" || len(drops) != q.maxPerAddress {
		t.Fatalf("expected FIFO front addr1 with %d drops, got %q / %d / ok=%v", q.maxPerAddress, got, len(drops), ok)
	}
}

func TestPatrolDropQueueTakeAddressFIFOAcrossAddresses(t *testing.T) {
	q := newPatrolDropQueue()
	now := time.Now()
	for _, a := range []string{"first", "second", "third"} {
		if !q.add(ValidatorDrop{Address: a, TxID: "tx", Vout: 0, SeenAt: now}) {
			t.Fatalf("add failed for %s", a)
		}
	}
	got, _, _ := q.takeAddress(10)
	if got != "first" {
		t.Fatalf("expected FIFO address 'first', got %q", got)
	}
	got, _, _ = q.takeAddress(10)
	if got != "second" {
		t.Fatalf("expected 'second', got %q", got)
	}
	got, _, _ = q.takeAddress(10)
	if got != "third" {
		t.Fatalf("expected 'third', got %q", got)
	}
	if _, _, ok := q.takeAddress(10); ok {
		t.Fatalf("expected empty queue")
	}
}

func TestPatrolDropQueueIgnoresErrAddress(t *testing.T) {
	q := newPatrolDropQueue()
	if q.add(ValidatorDrop{Address: "errAddress", TxID: "tx", Vout: 0, SeenAt: time.Now()}) {
		t.Fatalf("errAddress drops must be ignored")
	}
	if q.add(ValidatorDrop{Address: "", TxID: "tx", Vout: 0, SeenAt: time.Now()}) {
		t.Fatalf("empty-address drops must be ignored")
	}
	if q.depth() != 0 {
		t.Fatalf("expected depth 0, got %d", q.depth())
	}
}
