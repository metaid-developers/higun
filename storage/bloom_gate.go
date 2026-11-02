package storage

import (
	"fmt"
	"sync"

	"github.com/cespare/xxhash/v2"
)

// BloomGate is an in-memory bloom filter over a PebbleStore's key set. It
// exists because the carrier store grows to tens of millions of outpoints
// (2023 inscription-spam era) while nearly every lookup is a miss; without
// the gate each miss re-reads sstable index blocks and costs tens of
// milliseconds, which compounds to minutes per block across every input.
//
// Semantics: MightContain(key)==false means the key is definitely absent
// (skip the store Get); true means maybe (do the Get). Keys deleted from the
// store (reorg) stay as harmless false positives. Adds issued while a build
// is still running are buffered and folded in at publish time, so a key
// written during the initial scan can never be lost.
type BloomGate struct {
	mu        sync.RWMutex
	bits      []uint64
	nBits     uint64
	published bool
	pending   []string

	numKeys uint64
}

// BloomGateBitsPerKey trades memory against false-positive rate; 12 bits/key
// with k=8 hashes puts false positives around 0.02%.
const BloomGateBitsPerKey = 12

// NewBloomGate returns an unpublished gate. Until BuildFrom publishes it,
// MightContain returns true for everything (conservative: callers fall
// through to the store).
func NewBloomGate() *BloomGate {
	return &BloomGate{}
}

// BuildFrom scans the store's keys (two passes: count, then fill) and
// publishes the filter. Keys added during the scan arrive via Add's pending
// buffer and are folded in before publication.
func (g *BloomGate) BuildFrom(store *PebbleStore) error {
	if store == nil {
		return fmt.Errorf("bloom gate: nil store")
	}
	var count uint64
	err := store.IterateKeys(func(string, []byte) bool {
		count++
		return true
	})
	if err != nil {
		return fmt.Errorf("bloom gate: count scan: %w", err)
	}
	nBits := count * BloomGateBitsPerKey
	if nBits < 1<<16 { // floor so tiny stores still get a usable filter
		nBits = 1 << 16
	}
	fresh := &BloomGate{nBits: nBits, bits: make([]uint64, (nBits+63)/64), numKeys: count}
	err = store.IterateKeys(func(key string, _ []byte) bool {
		fresh.add(key)
		return true
	})
	if err != nil {
		return fmt.Errorf("bloom gate: fill scan: %w", err)
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	for _, key := range g.pending { // keys written while this build ran
		fresh.add(key)
	}
	// Field-by-field swap: the struct embeds a mutex and must not be copied.
	g.bits = fresh.bits
	g.nBits = fresh.nBits
	g.numKeys = fresh.numKeys
	g.pending = g.pending[:0]
	g.published = true
	return nil
}

// Add records a key written to the store. Before publication the key is
// buffered; afterwards it is set in the live filter. A nil gate is a no-op.
func (g *BloomGate) Add(key string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.published {
		g.pending = append(g.pending, key)
		return
	}
	g.add(key)
}

// MightContain reports whether key may exist in the store. A nil or
// unpublished gate always returns true so callers keep doing real Gets.
func (g *BloomGate) MightContain(key string) bool {
	if g == nil {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.published {
		return true
	}
	h1 := xxhash.Sum64String(key)
	h2 := h1 | 1
	for i := uint64(0); i < 8; i++ {
		idx := (h1 + i*h2) % g.nBits
		if g.bits[idx/64]&(1<<(idx%64)) == 0 {
			return false
		}
	}
	return true
}

// NumKeys reports the store key count the filter was built from.
func (g *BloomGate) NumKeys() uint64 {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.numKeys
}

func (g *BloomGate) add(key string) {
	h1 := xxhash.Sum64String(key)
	h2 := h1 | 1
	for i := uint64(0); i < 8; i++ {
		idx := (h1 + i*h2) % g.nBits
		g.bits[idx/64] |= 1 << (idx % 64)
	}
}
