package storage

import (
	"fmt"
	"testing"

	"github.com/metaid/utxo_indexer/config"
)

func TestBloomGateDefinitelyNotPresentSkipsMisses(t *testing.T) {
	store, err := NewPebbleStore(config.IndexerParams{}, t.TempDir(), StoreTypeCarrier, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	defer store.Close()

	for i := 0; i < 100; i++ {
		key := fmt.Sprintf("tx%03d:0", i)
		if err := store.Set([]byte(key), []byte(fmt.Sprintf("tx%03di0@ordinal@0", i))); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}

	gate := NewBloomGate()
	if err := gate.BuildFrom(store); err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	if got := gate.NumKeys(); got != 100 {
		t.Fatalf("NumKeys = %d, want 100", got)
	}

	// Known keys: every seeded key must be a maybe (no false negatives).
	for i := 0; i < 100; i++ {
		if !gate.MightContain(fmt.Sprintf("tx%03d:0", i)) {
			t.Fatalf("seeded key tx%03d:0 reported absent", i)
		}
	}
	// Absent keys: false positives should be rare at 12 bits/key.
	fp := 0
	for i := 0; i < 10000; i++ {
		if gate.MightContain(fmt.Sprintf("absent-tx-%d:1", i)) {
			fp++
		}
	}
	if fp > 30 { // expected ~2 at 0.02%; 30 leaves generous headroom
		t.Fatalf("false positives = %d/10000, too high", fp)
	}

	// Keys added after publication must be visible.
	if err := store.Set([]byte("late:0"), []byte("latei0@ordinal@0")); err != nil {
		t.Fatalf("seed late: %v", err)
	}
	gate.Add("late:0")
	if !gate.MightContain("late:0") {
		t.Fatal("post-publish Add not visible")
	}
}

func TestBloomGateBuffersAddsDuringBuild(t *testing.T) {
	store, err := NewPebbleStore(config.IndexerParams{}, t.TempDir(), StoreTypeCarrier, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	defer store.Close()

	gate := NewBloomGate()
	// Simulate a write racing the scan: recorded before BuildFrom publishes.
	if err := store.Set([]byte("racer:1"), []byte("raceri1@ordinal@0")); err != nil {
		t.Fatalf("seed racer: %v", err)
	}
	gate.Add("racer:1") // unpublished: buffered

	if err := gate.BuildFrom(store); err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	if !gate.MightContain("racer:1") {
		t.Fatal("key written during build was lost from the filter")
	}
}

func TestBloomGateNilAndUnpublishedFallThrough(t *testing.T) {
	var nilGate *BloomGate
	if !nilGate.MightContain("anything") {
		t.Fatal("nil gate must fall through")
	}
	unpublished := NewBloomGate()
	if !unpublished.MightContain("anything") {
		t.Fatal("unpublished gate must fall through")
	}
}
