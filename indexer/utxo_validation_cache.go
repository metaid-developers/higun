package indexer

import (
	"container/list"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultValidationCacheMaxEntries = 200000
	defaultValidationUnspentTTLMS    = 60000   // 60s fallback TTL (event-invalidated on mempool/block spend)
	defaultValidationSpentTTLMS      = 3600000 // 1h for terminal spent state (cleared on reorg)
)

// UTXOValidationCacheConfig configures the confirmed UTXO gettxout validation
// cache, per-request validation cap, and JSON-RPC batch size.
type UTXOValidationCacheConfig struct {
	CacheEnabled    bool
	MaxEntries      int
	UnspentTTLMS    int
	SpentTTLMS      int
	MaxPerRequest   int
	RPCBatchSize    int
}

// UTXOValidationStats is a point-in-time snapshot of gettxout validation counters.
type UTXOValidationStats struct {
	CacheEnabled   bool  `json:"cache_enabled"`
	CacheHits      int64 `json:"cache_hits_total"`
	CacheMisses    int64 `json:"cache_misses_total"`
	CacheEntries   int64 `json:"cache_entries"`
	RPCCallsTotal  int64 `json:"rpc_calls_total"`
	SkippedTotal   int64 `json:"skipped_total"`
	MaxPerRequest  int   `json:"max_per_request"`
	RPCBatchSize   int   `json:"rpc_batch_size"`
}

type validationCacheEntry struct {
	key       string
	unspent   bool
	address   string
	amount    uint64
	expiresAt time.Time
}

type utxoValidationCache struct {
	mu         sync.Mutex
	maxEntries int
	unspentTTL time.Duration
	spentTTL   time.Duration
	ll         *list.List
	entries    map[string]*list.Element

	hits     atomic.Int64
	misses   atomic.Int64
	entryCnt atomic.Int64
}

func newUTXOValidationCache(maxEntries, unspentTTLMS, spentTTLMS int) *utxoValidationCache {
	if maxEntries <= 0 {
		maxEntries = defaultValidationCacheMaxEntries
	}
	if unspentTTLMS <= 0 {
		unspentTTLMS = defaultValidationUnspentTTLMS
	}
	if spentTTLMS <= 0 {
		spentTTLMS = defaultValidationSpentTTLMS
	}
	return &utxoValidationCache{
		maxEntries: maxEntries,
		unspentTTL: time.Duration(unspentTTLMS) * time.Millisecond,
		spentTTL:   time.Duration(spentTTLMS) * time.Millisecond,
		ll:         list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func validationOutpointKey(txID string, vout uint32) string {
	return txID + ":" + strconv.FormatUint(uint64(vout), 10)
}

func (c *utxoValidationCache) get(txID string, vout uint32, address string, amount uint64) (unspent bool, ok bool) {
	if c == nil {
		return false, false
	}
	key := validationOutpointKey(txID, vout)
	now := time.Now()

	c.mu.Lock()
	elem, exists := c.entries[key]
	if !exists {
		c.mu.Unlock()
		c.misses.Add(1)
		return false, false
	}
	ent := elem.Value.(*validationCacheEntry)
	if now.After(ent.expiresAt) {
		c.removeElementLocked(elem)
		c.mu.Unlock()
		c.misses.Add(1)
		return false, false
	}
	if ent.address != address || ent.amount != amount {
		c.mu.Unlock()
		c.misses.Add(1)
		return false, false
	}
	c.ll.MoveToFront(elem)
	res := ent.unspent
	c.mu.Unlock()
	c.hits.Add(1)
	return res, true
}

func (c *utxoValidationCache) set(txID string, vout uint32, address string, amount uint64, unspent bool) {
	if c == nil {
		return
	}
	key := validationOutpointKey(txID, vout)
	ttl := c.unspentTTL
	if !unspent {
		ttl = c.spentTTL
	}
	expiresAt := time.Now().Add(ttl)

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, exists := c.entries[key]; exists {
		ent := elem.Value.(*validationCacheEntry)
		ent.unspent = unspent
		ent.address = address
		ent.amount = amount
		ent.expiresAt = expiresAt
		c.ll.MoveToFront(elem)
		return
	}
	for c.ll.Len() >= c.maxEntries && c.ll.Len() > 0 {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
	}
	ent := &validationCacheEntry{
		key:       key,
		unspent:   unspent,
		address:   address,
		amount:    amount,
		expiresAt: expiresAt,
	}
	elem := c.ll.PushFront(ent)
	c.entries[key] = elem
	c.entryCnt.Store(int64(len(c.entries)))
}

func (c *utxoValidationCache) invalidateOutPoint(txID string, vout uint32) {
	if c == nil || txID == "" {
		return
	}
	c.invalidateOutPointKey(validationOutpointKey(txID, vout))
}

func (c *utxoValidationCache) invalidateOutPointKey(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	if elem, exists := c.entries[key]; exists {
		c.removeElementLocked(elem)
	}
	c.mu.Unlock()
}

func (c *utxoValidationCache) invalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.ll.Init()
	c.entries = make(map[string]*list.Element)
	c.entryCnt.Store(0)
	c.mu.Unlock()
}

func (c *utxoValidationCache) removeElementLocked(elem *list.Element) {
	ent := elem.Value.(*validationCacheEntry)
	c.ll.Remove(elem)
	delete(c.entries, ent.key)
	c.entryCnt.Store(int64(len(c.entries)))
}
