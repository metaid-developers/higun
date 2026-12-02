package indexer

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/metaid/utxo_indexer/config"
)

const (
	defaultQueryCacheMaxEntries   = 1024
	defaultQueryCacheMaxBytes     = 128 << 20 // 128 MiB
	defaultHeavyMaxConcurrency    = 4
	defaultHeavyMaxWaitMS         = 2000
	defaultHeavyRetryAfterSeconds = 2
)

// ErrHeavyQueryBusy is returned when a heavy address query waits longer than
// the configured queue timeout for a concurrency slot.
var ErrHeavyQueryBusy = errors.New("heavy address query concurrency limit reached")

// AddressQueryMeta carries execution metadata for observability and headers.
type AddressQueryMeta struct {
	RowBytes            int
	Heavy               bool
	CacheHit            bool
	Coalesced           bool
	ValidationChecked   int
	ValidationSkipped   int
	ValidationCacheHits int
}

// AddressQueryStats is a point-in-time snapshot of query guard counters.
type AddressQueryStats struct {
	SingleflightEnabled bool    `json:"singleflight_enabled"`
	CacheEnabled        bool    `json:"cache_enabled"`
	HeavyLimiterEnabled bool    `json:"heavy_limiter_enabled"`
	HeavyInFlight       int64   `json:"heavy_in_flight"`
	HeavyWaiting        int64   `json:"heavy_waiting"`
	HeavyRejectedTotal  int64   `json:"heavy_rejected_total"`
	HeavyAcquiredTotal  int64   `json:"heavy_acquired_total"`
	CacheHitsTotal      int64   `json:"cache_hits_total"`
	CacheMissesTotal    int64   `json:"cache_misses_total"`
	CacheHitRatio       float64 `json:"cache_hit_ratio"`
	CacheEntries        int64   `json:"cache_entries"`
	CacheBytes          int64   `json:"cache_bytes"`
	CacheEvictionsTotal int64   `json:"cache_evictions_total"`
	CoalescedHitsTotal  int64   `json:"coalesced_hits_total"`
}

type flightCall struct {
	key        string
	address    string
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	stale      bool
	val        any
	meta       AddressQueryMeta
	err        error
	panicVal   any
	cacheBytes int64
}

type queryCacheEntry struct {
	key       string
	address   string
	value     any
	meta      AddressQueryMeta
	sizeBytes int64
	expiresAt time.Time
}

type queryResultCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	maxBytes   int64
	curBytes   int64
	ll         *list.List
	entries    map[string]*list.Element
	byAddress  map[string]map[string]*list.Element

	hits      atomic.Int64
	misses    atomic.Int64
	evictions atomic.Int64
	entryCnt  atomic.Int64
	byteCnt   atomic.Int64
}

func newQueryResultCache(ttl time.Duration, maxEntries int, maxBytes int64) *queryResultCache {
	if maxEntries <= 0 {
		maxEntries = defaultQueryCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultQueryCacheMaxBytes
	}
	return &queryResultCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		ll:         list.New(),
		entries:    make(map[string]*list.Element),
		byAddress:  make(map[string]map[string]*list.Element),
	}
}

func (c *queryResultCache) get(key string) (any, AddressQueryMeta, bool) {
	if c == nil || c.ttl <= 0 {
		return nil, AddressQueryMeta{}, false
	}
	now := time.Now()
	c.mu.Lock()
	elem, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		c.misses.Add(1)
		return nil, AddressQueryMeta{}, false
	}
	ent := elem.Value.(*queryCacheEntry)
	if now.After(ent.expiresAt) {
		c.removeElementLocked(elem)
		c.mu.Unlock()
		c.misses.Add(1)
		return nil, AddressQueryMeta{}, false
	}
	c.ll.MoveToFront(elem)
	val := ent.value
	meta := ent.meta
	c.mu.Unlock()
	c.hits.Add(1)
	return val, meta, true
}

func (c *queryResultCache) set(key, address string, value any, meta AddressQueryMeta, sizeBytes int64) {
	if c == nil || c.ttl <= 0 {
		return
	}
	if sizeBytes <= 0 {
		sizeBytes = 256
	}
	if sizeBytes > c.maxBytes {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.entries[key]; ok {
		c.removeElementLocked(elem)
	}
	for (c.ll.Len() >= c.maxEntries || c.curBytes+sizeBytes > c.maxBytes) && c.ll.Len() > 0 {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
		c.evictions.Add(1)
	}

	ent := &queryCacheEntry{
		key:       key,
		address:   address,
		value:     value,
		meta:      meta,
		sizeBytes: sizeBytes,
		expiresAt: now.Add(c.ttl),
	}
	elem := c.ll.PushFront(ent)
	c.entries[key] = elem
	if address != "" {
		addrMap := c.byAddress[address]
		if addrMap == nil {
			addrMap = make(map[string]*list.Element)
			c.byAddress[address] = addrMap
		}
		addrMap[key] = elem
	}
	c.curBytes += sizeBytes
	c.entryCnt.Store(int64(len(c.entries)))
	c.byteCnt.Store(c.curBytes)
}

func (c *queryResultCache) invalidateAddress(address string) {
	if c == nil || address == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	addrMap, ok := c.byAddress[address]
	if !ok {
		return
	}
	for _, elem := range addrMap {
		c.removeElementLocked(elem)
	}
	delete(c.byAddress, address)
}

func (c *queryResultCache) invalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.entries = make(map[string]*list.Element)
	c.byAddress = make(map[string]map[string]*list.Element)
	c.curBytes = 0
	c.entryCnt.Store(0)
	c.byteCnt.Store(0)
}

func (c *queryResultCache) removeElementLocked(elem *list.Element) {
	ent := elem.Value.(*queryCacheEntry)
	c.ll.Remove(elem)
	delete(c.entries, ent.key)
	if ent.address != "" {
		if addrMap, ok := c.byAddress[ent.address]; ok {
			delete(addrMap, ent.key)
			if len(addrMap) == 0 {
				delete(c.byAddress, ent.address)
			}
		}
	}
	c.curBytes -= ent.sizeBytes
	if c.curBytes < 0 {
		c.curBytes = 0
	}
	c.entryCnt.Store(int64(len(c.entries)))
	c.byteCnt.Store(c.curBytes)
}

type heavyQueryLimiter struct {
	thresholdBytes    int
	sem               chan struct{}
	maxWait           time.Duration
	retryAfterSeconds int

	inFlight      atomic.Int64
	waiting       atomic.Int64
	rejectedTotal atomic.Int64
	acquiredTotal atomic.Int64
}

func newHeavyQueryLimiter(thresholdBytes, maxConcurrency, maxWaitMS, retryAfterSeconds int) *heavyQueryLimiter {
	if thresholdBytes <= 0 {
		return nil
	}
	if maxConcurrency <= 0 {
		maxConcurrency = defaultHeavyMaxConcurrency
	}
	if maxWaitMS <= 0 {
		maxWaitMS = defaultHeavyMaxWaitMS
	}
	if retryAfterSeconds <= 0 {
		retryAfterSeconds = defaultHeavyRetryAfterSeconds
	}
	return &heavyQueryLimiter{
		thresholdBytes:    thresholdBytes,
		sem:               make(chan struct{}, maxConcurrency),
		maxWait:           time.Duration(maxWaitMS) * time.Millisecond,
		retryAfterSeconds: retryAfterSeconds,
	}
}

func (l *heavyQueryLimiter) acquire(ctx context.Context) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Fast path: grab slot immediately if available.
	select {
	case l.sem <- struct{}{}:
		l.inFlight.Add(1)
		l.acquiredTotal.Add(1)
		return l.makeRelease(), nil
	default:
	}

	l.waiting.Add(1)
	defer l.waiting.Add(-1)

	timer := time.NewTimer(l.maxWait)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()

	select {
	case l.sem <- struct{}{}:
		l.inFlight.Add(1)
		l.acquiredTotal.Add(1)
		return l.makeRelease(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		l.rejectedTotal.Add(1)
		return nil, ErrHeavyQueryBusy
	}
}

func (l *heavyQueryLimiter) makeRelease() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			<-l.sem
			l.inFlight.Add(-1)
		})
	}
}

// AddressQueryGuard coordinates R1 (singleflight + bounded short-TTL LRU cache
// with immediate invalidation) and R2 (heavy-row concurrency limiting).
type AddressQueryGuard struct {
	singleflightEnabled bool
	retryAfterSeconds   int

	mu            sync.Mutex // lock order: mu -> cache.mu
	activeFlights map[string]*flightCall
	flightsByAddr map[string]map[*flightCall]struct{}

	cache *queryResultCache
	heavy *heavyQueryLimiter

	coalescedHits atomic.Int64
}

// NewAddressQueryGuard constructs an AddressQueryGuard from cfg. If all guard
// features are disabled in cfg, it returns nil so callers pay zero overhead.
func NewAddressQueryGuard(cfg config.AddressQueryConfig) *AddressQueryGuard {
	if !cfg.SingleflightEnabled && cfg.CacheTTLMS <= 0 && cfg.HeavyRowThresholdBytes <= 0 {
		return nil
	}
	retryAfter := cfg.RetryAfterSeconds
	if retryAfter <= 0 {
		retryAfter = defaultHeavyRetryAfterSeconds
	}
	g := &AddressQueryGuard{
		singleflightEnabled: cfg.SingleflightEnabled,
		retryAfterSeconds:   retryAfter,
		activeFlights:       make(map[string]*flightCall),
		flightsByAddr:       make(map[string]map[*flightCall]struct{}),
	}
	if cfg.CacheTTLMS > 0 {
		g.cache = newQueryResultCache(
			time.Duration(cfg.CacheTTLMS)*time.Millisecond,
			cfg.CacheMaxEntries,
			cfg.CacheMaxBytes,
		)
	}
	if cfg.HeavyRowThresholdBytes > 0 {
		g.heavy = newHeavyQueryLimiter(
			cfg.HeavyRowThresholdBytes,
			cfg.HeavyMaxConcurrency,
			cfg.HeavyMaxWaitMS,
			retryAfter,
		)
	}
	return g
}

func (g *AddressQueryGuard) HeavyThresholdBytes() int {
	if g == nil || g.heavy == nil {
		return 0
	}
	return g.heavy.thresholdBytes
}

func (g *AddressQueryGuard) RetryAfterSeconds() int {
	if g == nil || g.retryAfterSeconds <= 0 {
		return defaultHeavyRetryAfterSeconds
	}
	return g.retryAfterSeconds
}

func (g *AddressQueryGuard) AcquireHeavy(ctx context.Context) (func(), error) {
	if g == nil || g.heavy == nil {
		return func() {}, nil
	}
	return g.heavy.acquire(ctx)
}

// Do executes fn with cache lookup and optional context-aware singleflight
// coalescing. The returned value MUST be cloned by the caller if mutable.
func (g *AddressQueryGuard) Do(
	ctx context.Context,
	key string,
	address string,
	estimateBytes func(any) int64,
	fn func(execCtx context.Context) (any, AddressQueryMeta, error),
) (any, AddressQueryMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, AddressQueryMeta{}, err
	}
	if g == nil {
		return fn(ctx)
	}

	if g.cache != nil {
		if val, meta, ok := g.cache.get(key); ok {
			meta.CacheHit = true
			return val, meta, nil
		}
	}

	if !g.singleflightEnabled {
		// Still track staleness against concurrent invalidations when caching.
		if g.cache == nil {
			return fn(ctx)
		}
		call := &flightCall{
			key:     key,
			address: address,
			done:    make(chan struct{}),
		}
		g.mu.Lock()
		g.registerAddrFlightLocked(call)
		g.mu.Unlock()

		val, meta, err := fn(ctx)

		g.mu.Lock()
		g.unregisterAddrFlightLocked(call)
		if err == nil && !call.stale && g.cache != nil {
			var size int64
			if estimateBytes != nil {
				size = estimateBytes(val)
			}
			g.cache.set(key, address, val, meta, size)
		}
		g.mu.Unlock()
		return val, meta, err
	}

	g.mu.Lock()
	// Re-check cache under lock in case a leader just finished before we locked.
	if g.cache != nil {
		if val, meta, ok := g.cache.get(key); ok {
			g.mu.Unlock()
			meta.CacheHit = true
			return val, meta, nil
		}
	}
	if existing, ok := g.activeFlights[key]; ok {
		existing.waiters++
		g.mu.Unlock()
		g.coalescedHits.Add(1)
		return g.waitForFlight(ctx, existing, true)
	}

	sharedCtx, cancel := context.WithCancel(context.Background())
	call := &flightCall{
		key:     key,
		address: address,
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	g.activeFlights[key] = call
	g.registerAddrFlightLocked(call)
	g.mu.Unlock()

	go func() {
		defer cancel()
		var (
			val      any
			meta     AddressQueryMeta
			err      error
			panicVal any
		)
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicVal = r
				}
			}()
			val, meta, err = fn(sharedCtx)
		}()

		var size int64
		if panicVal == nil && err == nil && estimateBytes != nil {
			size = estimateBytes(val)
		}

		g.mu.Lock()
		call.val = val
		call.meta = meta
		call.err = err
		call.panicVal = panicVal
		call.cacheBytes = size
		if g.activeFlights[key] == call {
			delete(g.activeFlights, key)
		}
		g.unregisterAddrFlightLocked(call)
		if panicVal == nil && err == nil && !call.stale && g.cache != nil {
			g.cache.set(key, address, val, meta, size)
		}
		close(call.done)
		g.mu.Unlock()
	}()

	return g.waitForFlight(ctx, call, false)
}

func (g *AddressQueryGuard) waitForFlight(ctx context.Context, call *flightCall, coalesced bool) (any, AddressQueryMeta, error) {
	select {
	case <-call.done:
		if call.panicVal != nil {
			return nil, AddressQueryMeta{}, fmt.Errorf("address query panic: %v", call.panicVal)
		}
		meta := call.meta
		meta.Coalesced = coalesced
		return call.val, meta, call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters <= 0 {
			if g.activeFlights[call.key] == call {
				delete(g.activeFlights, call.key)
			}
			g.unregisterAddrFlightLocked(call)
			if call.cancel != nil {
				call.cancel()
			}
		}
		g.mu.Unlock()
		return nil, AddressQueryMeta{}, ctx.Err()
	}
}

func (g *AddressQueryGuard) registerAddrFlightLocked(call *flightCall) {
	if call.address == "" {
		return
	}
	m := g.flightsByAddr[call.address]
	if m == nil {
		m = make(map[*flightCall]struct{})
		g.flightsByAddr[call.address] = m
	}
	m[call] = struct{}{}
}

func (g *AddressQueryGuard) unregisterAddrFlightLocked(call *flightCall) {
	if call.address == "" {
		return
	}
	if m, ok := g.flightsByAddr[call.address]; ok {
		delete(m, call)
		if len(m) == 0 {
			delete(g.flightsByAddr, call.address)
		}
	}
}

// InvalidateAddress evicts cached results for address and marks any active
// in-flight queries for address as stale so they will neither accept new
// waiters nor write pre-mutation results into the cache.
func (g *AddressQueryGuard) InvalidateAddress(address string) {
	if g == nil || address == "" {
		return
	}
	g.mu.Lock()
	if m, ok := g.flightsByAddr[address]; ok {
		for call := range m {
			call.stale = true
			if g.activeFlights[call.key] == call {
				delete(g.activeFlights, call.key)
			}
		}
		delete(g.flightsByAddr, address)
	}
	if g.cache != nil {
		g.cache.invalidateAddress(address)
	}
	g.mu.Unlock()
}

// InvalidateAll clears all cached results and detaches all in-flight queries.
func (g *AddressQueryGuard) InvalidateAll() {
	if g == nil {
		return
	}
	g.mu.Lock()
	for _, m := range g.flightsByAddr {
		for call := range m {
			call.stale = true
		}
	}
	for _, call := range g.activeFlights {
		call.stale = true
	}
	g.activeFlights = make(map[string]*flightCall)
	g.flightsByAddr = make(map[string]map[*flightCall]struct{})
	if g.cache != nil {
		g.cache.invalidateAll()
	}
	g.mu.Unlock()
}

// Stats returns a point-in-time snapshot of guard metrics.
func (g *AddressQueryGuard) Stats() AddressQueryStats {
	if g == nil {
		return AddressQueryStats{}
	}
	st := AddressQueryStats{
		SingleflightEnabled: g.singleflightEnabled,
		CacheEnabled:        g.cache != nil,
		HeavyLimiterEnabled: g.heavy != nil,
		CoalescedHitsTotal:  g.coalescedHits.Load(),
	}
	if g.heavy != nil {
		st.HeavyInFlight = g.heavy.inFlight.Load()
		st.HeavyWaiting = g.heavy.waiting.Load()
		st.HeavyRejectedTotal = g.heavy.rejectedTotal.Load()
		st.HeavyAcquiredTotal = g.heavy.acquiredTotal.Load()
	}
	if g.cache != nil {
		hits := g.cache.hits.Load()
		misses := g.cache.misses.Load()
		st.CacheHitsTotal = hits
		st.CacheMissesTotal = misses
		if total := hits + misses; total > 0 {
			st.CacheHitRatio = float64(hits) / float64(total)
		}
		st.CacheEntries = g.cache.entryCnt.Load()
		st.CacheBytes = g.cache.byteCnt.Load()
		st.CacheEvictionsTotal = g.cache.evictions.Load()
	}
	return st
}

func cloneUTXOs(in []UTXO) []UTXO {
	if len(in) == 0 {
		return nil
	}
	out := make([]UTXO, len(in))
	copy(out, in)
	for idx := range out {
		if len(out[idx].InscriptionIds) > 0 {
			ids := make([]string, len(out[idx].InscriptionIds))
			copy(ids, out[idx].InscriptionIds)
			out[idx].InscriptionIds = ids
		}
		if len(out[idx].InscriptionTypes) > 0 {
			types := make([]string, len(out[idx].InscriptionTypes))
			copy(types, out[idx].InscriptionTypes)
			out[idx].InscriptionTypes = types
		}
	}
	return out
}

func estimateUTXOsBytes(v any) int64 {
	utxos, ok := v.([]UTXO)
	if !ok {
		return 256
	}
	// ~160 bytes per UTXO struct + txid/index strings.
	return int64(len(utxos))*160 + 256
}

func estimateBalanceBytes(_ any) int64 {
	return 256
}
