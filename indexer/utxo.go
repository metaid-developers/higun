package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mattn/go-colorable"
	"github.com/metaid/utxo_indexer/common"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/diagnostics"
	"github.com/metaid/utxo_indexer/inscription"
	"github.com/metaid/utxo_indexer/storage"
	"github.com/metaid/utxo_indexer/syslogs"
	"github.com/schollz/progressbar/v3"
)

// BlockchainClient interface for accessing blockchain data during warmup
type BlockchainClient interface {
	GetBlock(height int64) (*Block, error)
}

type ConfirmedUTXOValidator interface {
	IsUnspent(txID string, index uint32) (bool, error)
}

type ConfirmedUTXODetailValidator interface {
	ValidateUTXO(txID string, index uint32, address string, amount uint64) (bool, error)
}

type ConfirmedUTXOContextValidator interface {
	IsUnspentContext(ctx context.Context, txID string, index uint32) (bool, error)
}

type ConfirmedUTXODetailContextValidator interface {
	ValidateUTXOContext(ctx context.Context, txID string, index uint32, address string, amount uint64) (bool, error)
}

// UTXOValidationItem describes one confirmed UTXO to validate against the node.
type UTXOValidationItem struct {
	TxID    string
	Index   uint32
	Address string
	Amount  uint64
}

// ConfirmedUTXOBatchValidator optionally validates a batch of confirmed UTXOs
// in a single JSON-RPC batch call.
type ConfirmedUTXOBatchValidator interface {
	ValidateUTXOsBatch(ctx context.Context, items []UTXOValidationItem) ([]bool, error)
}

type UTXOIndexer struct {
	utxoStore               *storage.PebbleStore
	addressStore            *storage.PebbleStore
	spendStore              *storage.PebbleStore
	balanceStore            *storage.PebbleStore
	rankStore               *storage.PebbleStore
	carrierStore            *storage.PebbleStore
	carrierGate             *storage.BloomGate
	swapStore               *storage.PebbleStore // MVC swap whitelist index (docs/swap-pool-data-requirements.md R4a)
	orderbookStore          *storage.PebbleStore // MVC orderbook V2 contract-family index
	metaStore               *storage.MetaStore
	bootstrapBalanceIndexFn func() error
	mu                      sync.RWMutex
	bar                     *progressbar.ProgressBar
	params                  config.IndexerParams
	mempoolManager          MempoolManager   // Use interface type instead of interface{}
	blockchainClient        BlockchainClient // RPC client for warmup
	utxoValidator              ConfirmedUTXOValidator
	validateConfirmedUTXOs     bool
	utxoValidationWorkers      int
	utxoValidationMu           sync.RWMutex
	utxoValidationCache        *utxoValidationCache
	utxoValidationMaxPerReq    int
	utxoValidationRPCBatchSize int
	utxoValidationRPCCalls     atomic.Int64
	utxoValidationSkippedTotal atomic.Int64
	spendNodeResolver          ConfirmedSpendNodeResolver // node fallback for unresolvable spend inputs
	// Memory UTXO cache for performance
	memUTXO         sync.Map // key: "txid:index" -> value: "address@amount@blockTime"
	memUTXOCount    int64    // Number of UTXOs in memory
	memHits         int64    // Memory cache hits
	dbHits          int64    // Database query hits
	memUTXOMaxCount int64    // Maximum number of UTXOs to cache (default: 5 million)

	// richListRefreshing is 1 while a background scan is running; 0 otherwise.
	// Used to ensure only one scan runs at a time (CAS, never blocks callers).
	richListRefreshing atomic.Int32
	reindexing         atomic.Bool
	reindexBalanceMu   sync.Mutex
	reindexDeltas      map[string]confirmedBalanceDelta

	// balanceApplyMu serializes confirmed balance delta application between
	// live indexing and the concurrent reorg-rollback goroutine.
	balanceApplyMu sync.Mutex

	// balancePatrol is set by StartBalancePatrol and surfaced via
	// /balance/patrol/status.
	balancePatrol *BalancePatrol

	// patrolDrops accumulates the outpoints the /utxos spentness validator
	// dropped, for the balance patrol's priority sampling. Initialized with
	// the indexer; only consumed when the patrol is enabled.
	patrolDrops *patrolDropQueue

	// queryGuard coordinates address query coalescing, short-TTL caching, and
	// heavy-row concurrency limiting (nil when all guard options are disabled).
	queryGuardMu sync.RWMutex
	queryGuard   *AddressQueryGuard

	// balanceReplayGuard is armed at construction and consumed by the first
	// non-reindex delta application: the block processed right after a
	// restart may have had its deltas applied before the crash that lost the
	// last_indexed_height update, so its balances must be rebuilt from
	// history (idempotent) instead of re-applying deltas (double-counting).
	balanceReplayGuard atomic.Bool

	// Error and diagnostics counters
	memParseErrors        int64 // count of memUTXO parse failures (Fix 3)
	unresolvedDBPoints    int64 // count of dbQueryPoints not found in dbResult (Fix 4)
	spendFallbackResolved int64 // spend inputs attributed via node fallback
	spendFallbackFailures int64 // spend node fallback RPC failures
	spendFallbackSkipped  int64 // spend inputs left unresolved by the fallback cap
}

var workers = 1

var batchSize = 1000
var CleanedHeight int64 // Used to record cleanup height

func memoryCheckpointCgroupRoot() string {
	if config.GlobalConfig == nil {
		return ""
	}
	return config.GlobalConfig.MemoryBudget.CgroupRoot
}

func NewUTXOIndexer(params config.IndexerParams, utxoStore, addressStore *storage.PebbleStore, metaStore *storage.MetaStore, spendStore *storage.PebbleStore) *UTXOIndexer {
	maxCount := int64(config.GlobalConfig.MemUTXOMaxCount)
	if maxCount <= 0 {
		maxCount = 3000000 // Default: 3M (~480MB)
	}
	idx := &UTXOIndexer{
		params:          params,
		utxoStore:       utxoStore,
		addressStore:    addressStore,
		metaStore:       metaStore,
		spendStore:      spendStore,
		memUTXOMaxCount: maxCount,
		patrolDrops:     newPatrolDropQueue(),
	}
	// The first block indexed after this process starts may have already had
	// its balance deltas applied before the previous run died; route it
	// through the idempotent history rebuild (see balanceReplayGuard).
	idx.balanceReplayGuard.Store(true)
	return idx
}

// ArmBalanceReplayGuard enables the one-shot post-restart guard that routes
// the next non-reindex delta application through a history rebuild instead
// of incremental deltas. Called at construction time; see
// balanceReplayGuard.
func (i *UTXOIndexer) ArmBalanceReplayGuard() {
	if i == nil {
		return
	}
	i.balanceReplayGuard.Store(true)
}

func (i *UTXOIndexer) SetBalanceStores(balanceStore, rankStore *storage.PebbleStore) {
	i.balanceStore = balanceStore
	i.rankStore = rankStore
}

// SetCarrierStore enables inscription carrier tracking. When unset, no
// carrier records are written or served.
func (i *UTXOIndexer) SetCarrierStore(store *storage.PebbleStore) {
	i.carrierStore = store
}

// SetCarrierGate attaches the in-memory bloom gate over the carrier store;
// nil keeps every lookup falling through to the store.
func (i *UTXOIndexer) SetCarrierGate(gate *storage.BloomGate) {
	i.carrierGate = gate
}

func (i *UTXOIndexer) SetConfirmedUTXOValidator(validator ConfirmedUTXOValidator, enabled bool, workers int) {
	if workers <= 0 {
		workers = 8
	}
	if workers > 32 {
		workers = 32
	}
	i.utxoValidator = validator
	i.validateConfirmedUTXOs = enabled
	i.utxoValidationWorkers = workers
}

func (i *UTXOIndexer) ConfigureAddressQueryGuard(cfg config.AddressQueryConfig) {
	if i == nil {
		return
	}
	guard := NewAddressQueryGuard(cfg)
	i.queryGuardMu.Lock()
	i.queryGuard = guard
	i.queryGuardMu.Unlock()
}

func (i *UTXOIndexer) getAddressQueryGuard() *AddressQueryGuard {
	if i == nil {
		return nil
	}
	i.queryGuardMu.RLock()
	g := i.queryGuard
	i.queryGuardMu.RUnlock()
	return g
}

func (i *UTXOIndexer) AddressQueryStats() AddressQueryStats {
	return i.getAddressQueryGuard().Stats()
}

func (i *UTXOIndexer) InvalidateAddressQueryCache(address string) {
	if g := i.getAddressQueryGuard(); g != nil {
		g.InvalidateAddress(address)
	}
}

func (i *UTXOIndexer) InvalidateAllAddressQueryCache() {
	if g := i.getAddressQueryGuard(); g != nil {
		g.InvalidateAll()
	}
}

func (i *UTXOIndexer) ConfigureUTXOValidationCache(cfg UTXOValidationCacheConfig) {
	if i == nil {
		return
	}
	var cache *utxoValidationCache
	if cfg.CacheEnabled {
		cache = newUTXOValidationCache(cfg.MaxEntries, cfg.UnspentTTLMS, cfg.SpentTTLMS)
	}
	maxPerReq := cfg.MaxPerRequest
	if maxPerReq < 0 {
		maxPerReq = 0
	}
	batchSz := cfg.RPCBatchSize
	if batchSz < 0 {
		batchSz = 0
	}
	i.utxoValidationMu.Lock()
	i.utxoValidationCache = cache
	i.utxoValidationMaxPerReq = maxPerReq
	i.utxoValidationRPCBatchSize = batchSz
	i.utxoValidationMu.Unlock()
}

func (i *UTXOIndexer) getUTXOValidationSettings() (*utxoValidationCache, int, int) {
	if i == nil {
		return nil, 0, 0
	}
	i.utxoValidationMu.RLock()
	cache := i.utxoValidationCache
	maxPerReq := i.utxoValidationMaxPerReq
	batchSz := i.utxoValidationRPCBatchSize
	i.utxoValidationMu.RUnlock()
	return cache, maxPerReq, batchSz
}

func (i *UTXOIndexer) InvalidateValidationOutPoint(txID string, vout uint32) {
	cache, _, _ := i.getUTXOValidationSettings()
	if cache != nil {
		cache.invalidateOutPoint(txID, vout)
	}
}

func (i *UTXOIndexer) InvalidateValidationOutPointKey(key string) {
	cache, _, _ := i.getUTXOValidationSettings()
	if cache != nil {
		cache.invalidateOutPointKey(key)
	}
}

func (i *UTXOIndexer) InvalidateAllValidationCache() {
	cache, _, _ := i.getUTXOValidationSettings()
	if cache != nil {
		cache.invalidateAll()
	}
}

func (i *UTXOIndexer) UTXOValidationStats() UTXOValidationStats {
	cache, maxPerReq, batchSz := i.getUTXOValidationSettings()
	stats := UTXOValidationStats{
		CacheEnabled:  cache != nil,
		RPCCallsTotal: i.utxoValidationRPCCalls.Load(),
		SkippedTotal:  i.utxoValidationSkippedTotal.Load(),
		MaxPerRequest: maxPerReq,
		RPCBatchSize:  batchSz,
	}
	if cache != nil {
		stats.CacheHits = cache.hits.Load()
		stats.CacheMisses = cache.misses.Load()
		stats.CacheEntries = cache.entryCnt.Load()
	}
	return stats
}

func (i *UTXOIndexer) ValidateConfirmedUTXO(txID string, index uint32, address string, amount uint64) (bool, error) {
	return i.ValidateConfirmedUTXOContext(context.Background(), txID, index, address, amount)
}

func (i *UTXOIndexer) ValidateConfirmedUTXOContext(ctx context.Context, txID string, index uint32, address string, amount uint64) (bool, error) {
	if i == nil || !i.validateConfirmedUTXOs || i.utxoValidator == nil {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if detailCtxValidator, ok := i.utxoValidator.(ConfirmedUTXODetailContextValidator); ok {
		return detailCtxValidator.ValidateUTXOContext(ctx, txID, index, address, amount)
	}
	if detailValidator, ok := i.utxoValidator.(ConfirmedUTXODetailValidator); ok {
		return detailValidator.ValidateUTXO(txID, index, address, amount)
	}
	if ctxValidator, ok := i.utxoValidator.(ConfirmedUTXOContextValidator); ok {
		return ctxValidator.IsUnspentContext(ctx, txID, index)
	}
	return i.utxoValidator.IsUnspent(txID, index)
}

// func (i *UTXOIndexer) optimizeConcurrency(dataSize int) int {
// 	// Dynamically adjust concurrency based on data size and system resources
// 	// Use fewer goroutines for small data, limit max concurrency for large data
// 	optimalWorkers := i.workers

// 	if dataSize < 1000 {
// 		// Use fewer goroutines for small data
// 		optimalWorkers = min(i.workers, 2)
// 	} else if dataSize > 10000 {
// 		// Limit max goroutines for large data
// 		maxWorkers := runtime.NumCPU() * 2 // Or set a fixed upper limit
// 		optimalWorkers = min(i.workers, maxWorkers)
// 	}

//		return optimalWorkers
//	}
func (i *UTXOIndexer) InitProgressBar(totalBlocks, startHeight int) {
	remainingBlocks := totalBlocks - startHeight
	if remainingBlocks <= 0 {
		remainingBlocks = 1 // Set to at least 1 to avoid errors
	}
	i.bar = progressbar.NewOptions(remainingBlocks,
		progressbar.OptionSetWriter(colorable.NewColorableStdout()),
		progressbar.OptionEnableColorCodes(true),
		progressbar.OptionSetWidth(50),
		progressbar.OptionSetDescription("Indexing blocks..."),
		progressbar.OptionSetTheme(progressbar.Theme{
			Saucer:        "[green]=[reset]",
			SaucerHead:    "[green]>[reset]",
			SaucerPadding: " ",
			BarStart:      "[",
			BarEnd:        "]",
		}),
		progressbar.OptionSetRenderBlankState(false), // Don't show blank state
		progressbar.OptionShowCount(),                // Show count (e.g., 1/3)
		progressbar.OptionShowIts(),                  // Show iterations
		progressbar.OptionOnCompletion(func() {
			fmt.Fprint(colorable.NewColorableStdout(), "\nDone!\n")
		}),
		//progressbar.OptionSetFormat("%s %s %d/%d (%.2f ops/s)"), // Custom format: progress bar + progress + speed
	)
}

// SetMempoolCleanedHeight 设置内存池清理高度
// 只应在处理最新区块时调用，避免在同步历史区块时频繁清理内存池
func (i *UTXOIndexer) SetMempoolCleanedHeight(height int64) {
	i.mu.Lock()
	defer i.mu.Unlock()
	CleanedHeight = height
	i.metaStore.Set([]byte("last_mempool_clean_height"), []byte(strconv.FormatInt(height, 10)))
}

// WarmupMemoryUTXO preloads recent UTXOs into memory cache by fetching recent blocks via RPC
func (i *UTXOIndexer) WarmupMemoryUTXO(currentHeight int) {
	log.Printf("[MemUTXO] Starting memory cache warmup from height %d...", currentHeight)
	startTime := time.Now()

	targetCount := int(i.memUTXOMaxCount)
	if targetCount <= 0 {
		log.Printf("[MemUTXO] Warmup skipped: cache disabled (maxCount=%d)", targetCount)
		return
	}

	if i.blockchainClient == nil {
		log.Printf("[MemUTXO] Warmup skipped: blockchain client not set")
		return
	}

	log.Printf("[MemUTXO] Loading up to %d recent UTXOs via RPC (reverse scan from height %d)...", targetCount, currentHeight)

	loaded := 0
	blocksFetched := 0
	for height := currentHeight; height > 0 && loaded < targetCount; height-- {
		block, err := i.blockchainClient.GetBlock(int64(height))
		if err != nil {
			log.Printf("[MemUTXO] Warning: Failed to fetch block at height %d: %v", height, err)
			break
		}

		blocksFetched++
		// Only process outputs (income), skip inputs (spend) for faster warmup
		for _, tx := range block.Transactions {
			for idx, out := range tx.Outputs {
				if loaded >= targetCount {
					break
				}
				key := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(idx)}, ":")
				value := common.ConcatBytesOptimized([]string{out.Address, out.Amount, strconv.Itoa(block.Height)}, "@")
				i.memUTXO.Store(key, value)
				loaded++
				atomic.AddInt64(&i.memUTXOCount, 1) // 同步更新计数器
			}
			if loaded >= targetCount {
				break
			}
		}

		// Progress log every 100 blocks
		if blocksFetched%100 == 0 {
			log.Printf("[MemUTXO] Warmup progress: %d blocks, %d UTXOs loaded (%.1f%%)",
				blocksFetched, loaded, float64(loaded)*100/float64(targetCount))
		}
	}

	// Count is already updated by atomic operations in the loop above

	elapsed := time.Since(startTime)
	log.Printf("[MemUTXO] Warmup completed: Loaded %d UTXOs from %d recent blocks in %.2fs (%.0f UTXOs/s, %.1f blocks/s)",
		loaded, blocksFetched, elapsed.Seconds(),
		float64(loaded)/elapsed.Seconds(), float64(blocksFetched)/elapsed.Seconds())
	log.Printf("[MemUTXO] Expected initial hit rate: 70-80%% for recent blocks")
}

// PrintMemoryStats prints memory UTXO cache statistics
func (i *UTXOIndexer) PrintMemoryStats() {
	totalQueries := atomic.LoadInt64(&i.memHits) + atomic.LoadInt64(&i.dbHits)
	hitRate := float64(0)
	if totalQueries > 0 {
		hitRate = float64(atomic.LoadInt64(&i.memHits)) * 100 / float64(totalQueries)
	}
	log.Printf("[MemUTXO Stats] Hit rate: %.1f%% (mem:%d, db:%d), Cache size: %d UTXOs, Unresolved: %d, MemParseErr: %d",
		hitRate, atomic.LoadInt64(&i.memHits), atomic.LoadInt64(&i.dbHits),
		atomic.LoadInt64(&i.memUTXOCount), atomic.LoadInt64(&i.unresolvedDBPoints),
		atomic.LoadInt64(&i.memParseErrors))
}

func (i *UTXOIndexer) IndexBlock(block *Block, allBlock *Block, updateHeight bool, blockTimeStr string, reindex bool) (inCnt int, outCnt int, addressNum int, err error) {
	if block == nil {
		return 0, 0, 0, fmt.Errorf("cannot index nil block")
	}
	txCount := len(block.Transactions)

	// Set global worker count and batch size
	workers = config.GlobalConfig.Workers
	batchSize = config.GlobalConfig.BatchSize

	// Validate block
	if err := block.Validate(); err != nil {
		return 0, 0, 0, fmt.Errorf("invalid block: %w", err)
	}

	// Since batch processing is already done in the convertBlock stage, complex large block processing logic is no longer needed here.
	// Reindex store cleanup must happen once before the range starts; deleting per block would drop earlier UTXOs for repeated addresses.

	var balanceDeltas map[string]confirmedBalanceDelta
	if i.balanceStore != nil {
		balanceDeltas = make(map[string]confirmedBalanceDelta)
	}

	// Phase 1: Index all outputs
	tIncome := time.Now()
	if cnt, addressCnt, err := i.indexIncome(block, allBlock, blockTimeStr, balanceDeltas, reindex); err != nil {
		errMsg := syslogs.ErrLog{
			Height:       block.Height,
			BlockHash:    block.BlockHash,
			ErrType:      "ProcessIncome",
			Timestamp:    time.Now().Unix(),
			ErrorMessage: err.Error(),
		}
		syslogs.InsertErrLog(errMsg)
		return 0, 0, 0, fmt.Errorf("failed to index outputs: %w", err)
	} else {
		outCnt = cnt
		addressNum = addressCnt
	}
	incomeTime := time.Since(tIncome)
	log.Print(diagnostics.FormatCheckpoint(diagnostics.Checkpoint{
		Height:      block.Height,
		Phase:       "after_income",
		TxCount:     txCount,
		OutputCount: outCnt,
		ElapsedMS:   incomeTime.Milliseconds(),
		Snapshot:    diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot()),
	}))
	//存储utxo归档文件
	SaveBlockFile("utxo", allBlock, true)
	// After phase 1 is complete, some memory can be released
	block.AddressIncome = nil
	// Phase 1.5: record inscription carriers on this block's outputs, before
	// any spend of the same block reads them for inheritance.
	i.processCarriers(block)
	//log.Println("==>i.processSpend")
	// Phase 2: Process all inputs
	tSpend := time.Now()
	if cnt, err := i.processSpend(block, allBlock, blockTimeStr, balanceDeltas, reindex); err != nil {
		errMsg := syslogs.ErrLog{
			Height:       block.Height,
			BlockHash:    block.BlockHash,
			ErrType:      "ProcessSpend",
			Timestamp:    time.Now().Unix(),
			ErrorMessage: err.Error(),
		}
		syslogs.InsertErrLog(errMsg)
		return 0, 0, 0, fmt.Errorf("failed to process inputs: %w", err)
	} else {
		inCnt = cnt
	}
	spendTime := time.Since(tSpend)
	log.Print(diagnostics.FormatCheckpoint(diagnostics.Checkpoint{
		Height:      block.Height,
		Phase:       "after_spend",
		TxCount:     txCount,
		InputCount:  inCnt,
		OutputCount: outCnt,
		ElapsedMS:   spendTime.Milliseconds(),
		Snapshot:    diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot()),
	}))

	tBalance := time.Now()
	if err := i.updateConfirmedBalanceIndexes(balanceDeltas, reindex); err != nil {
		errMsg := syslogs.ErrLog{
			Height:       block.Height,
			BlockHash:    block.BlockHash,
			ErrType:      "ApplyBalanceIndexDeltas",
			Timestamp:    time.Now().Unix(),
			ErrorMessage: err.Error(),
		}
		go syslogs.InsertErrLog(errMsg)
		return 0, 0, 0, fmt.Errorf("failed to update confirmed balance indexes: %w", err)
	}
	log.Print(diagnostics.FormatCheckpoint(diagnostics.Checkpoint{
		Height:      block.Height,
		Phase:       "after_balance_index",
		TxCount:     txCount,
		InputCount:  inCnt,
		OutputCount: outCnt,
		ElapsedMS:   time.Since(tBalance).Milliseconds(),
		Snapshot:    diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot()),
	}))
	// After phase 2 is complete, release transaction data
	block.Transactions = nil

	//存储spend归档文件
	SaveBlockFile("spend", allBlock, true)

	// If it's a partial batch of a large block, don't update the index height, wait for the last batch
	if !block.IsPartialBlock && updateHeight {
		// 区块处理完成，确保所有数据持久化到磁盘
		tSync := time.Now()

		// 数据一致性策略：每30个区块做一次完整同步（降低IO等待）
		// - Pebble的WAL机制保证：即使不Sync，数据也会写入WAL日志
		// - 崩溃恢复时WAL会重放未落盘的数据
		// - 每30块Sync可减少磁盘IO，降低CPU等待时间
		// - 代价：崩溃后最多重新索引29个区块（可接受）
		shouldSync := block.Height%30 == 0

		if shouldSync {
			// 完整同步：先同步数据Store，确保UTXO/地址/花费数据落盘
			i.utxoStore.Sync()
			i.addressStore.Sync()
			i.spendStore.Sync()
			if i.balanceStore != nil {
				i.balanceStore.Sync()
			}
			if i.rankStore != nil {
				i.rankStore.Sync()
			}
		}

		// 更新索引高度（每个区块都更新，依赖WAL保护）
		heightStr := strconv.Itoa(block.Height)
		err := i.metaStore.Set([]byte("last_indexed_height"), []byte(heightStr))
		if err != nil {
			errMsg := syslogs.ErrLog{
				Height:       block.Height,
				BlockHash:    block.BlockHash,
				ErrType:      "MetaStoreLastIndexed",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			return 0, 0, 0, fmt.Errorf("failed to update last indexed height: %w", err)
		}

		// MetaStore也遵循同样策略：每10块Sync一次
		// 注意：这意味着崩溃可能丢失最近9块的进度记录，需要重新索引
		// 但由于WAL的存在，实际数据不会丢失，只是需要重新处理
		if shouldSync {
			i.metaStore.Sync()
		}

		syncTime := time.Since(tSync)
		log.Print(diagnostics.FormatCheckpoint(diagnostics.Checkpoint{
			Height:      block.Height,
			Phase:       "after_height_update",
			TxCount:     txCount,
			InputCount:  inCnt,
			OutputCount: outCnt,
			ElapsedMS:   syncTime.Milliseconds(),
			Snapshot:    diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot()),
		}))

		// 定期强制GC和内存统计（每100个区块）
		if block.Height%100 == 0 {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			log.Printf("[Memory] Height %d: Alloc=%dMB, TotalAlloc=%dMB, Sys=%dMB, NumGC=%d, MemUTXO=%d",
				block.Height, m.Alloc/1024/1024, m.TotalAlloc/1024/1024, m.Sys/1024/1024, m.NumGC, atomic.LoadInt64(&i.memUTXOCount))

			// 如果内存超过6GB，强制GC（降低阈值）
			if m.Alloc > 6*1024*1024*1024 {
				log.Printf("[Memory] WARNING: Memory usage exceeds 6GB (%.2fGB), forcing GC...", float64(m.Alloc)/1024/1024/1024)
				runtime.GC()
				runtime.ReadMemStats(&m)
				log.Printf("[Memory] After GC: Alloc=%.2fGB", float64(m.Alloc)/1024/1024/1024)
			}
		}

		// 只在每10个区块才同步metaStore
		if shouldSync {
			i.metaStore.Sync()
		}

		//最后再存储下File（异步执行，不阻塞主流程）
		go SaveBlockFile("utxo", allBlock, false)
		go SaveBlockFile("spend", allBlock, false)

		// Update progress bar
		if i.bar != nil {
			i.bar.Add(1)
		}

		// 只在Spend操作超过1秒时打印详细性能日志
		if spendTime.Seconds() > 1.0 {
			log.Printf("[Perf-Index-Slow] Height %d: Income=%.3fs, Spend=%.3fs, Sync=%.3fs (InCnt=%d, OutCnt=%d, Addr=%d)",
				block.Height, incomeTime.Seconds(), spendTime.Seconds(), syncTime.Seconds(), inCnt, outCnt, addressNum)
		}

		// 只在每100个区块强制GC一次，避免频繁GC影响性能
		if block.Height%100 == 0 {
			log.Printf("[Memory] Height %d: Forcing GC...", block.Height)
			gcStart := time.Now()
			runtime.GC()
			log.Print(diagnostics.FormatCheckpoint(diagnostics.Checkpoint{
				Height:      block.Height,
				Phase:       "after_gc",
				TxCount:     txCount,
				InputCount:  inCnt,
				OutputCount: outCnt,
				ElapsedMS:   time.Since(gcStart).Milliseconds(),
				Snapshot:    diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot()),
			}))
		}
	}
	// Finally release the block object
	block = nil
	return inCnt, outCnt, addressNum, nil
}
func SaveBlockFile(fileType string, allBlock *Block, isPart bool) {
	// 检查是否启用区块文件归档
	if allBlock == nil || config.GlobalConfig == nil || !config.GlobalConfig.BlockFilesEnabled {
		return
	}
	if fileType == "utxo" && allBlock.UtxoData == nil {
		return
	}
	if fileType == "spend" && allBlock.SpendData == nil {
		return
	}
	if isPart {
		if fileType == "utxo" {
			//log.Println("--->cur utxo size:", len(allBlock.UtxoData), len(allBlock.IncomeData))
			if len(allBlock.UtxoData) <= 200000 {
				return
			}
		}
		if fileType == "spend" {
			cnt := 0
			for _, v := range allBlock.SpendData {
				cnt += len(v)
			}
			//log.Println("--->cur spend size:", cnt)
			if cnt <= 200000 {
				return
			}
		}
	}
	//log.Println("------------> SaveBlockFile", fileType)
	fblock := BlockToFBlock(allBlock, fileType)
	if fileType == "utxo" {
		err := SaveFBlockPart(fblock, fileType, allBlock.UtxoPartIndex)
		if err != nil {
			fmt.Println("<=== SaveFBlock Error ===>", err)
			errMsg := syslogs.ErrLog{
				Height:       allBlock.Height,
				BlockHash:    allBlock.BlockHash,
				ErrType:      "SaveFBlock",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
		}
		//释放内存
		fblock = nil
		allBlock.UtxoData = make(map[string][]string)
		allBlock.UtxoPartIndex += 1
		allBlock.IncomeData = make(map[string][]string)
	} else if fileType == "spend" {
		err := SaveFBlockPart(fblock, fileType, allBlock.SpendPartIndex)
		if err != nil {
			fmt.Println("<=== SaveFBlock Error ===>", err)
			errMsg := syslogs.ErrLog{
				Height:       allBlock.Height,
				BlockHash:    allBlock.BlockHash,
				ErrType:      "SaveFBlock",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
		}
		//释放内存
		fblock = nil
		allBlock.SpendData = make(map[string][]string)
		allBlock.SpendPartIndex += 1
	}
}
func (i *UTXOIndexer) indexIncome(block *Block, allBlock *Block, blockTimeStr string, balanceDeltas map[string]confirmedBalanceDelta, reindex bool) (cnt int, addressNum int, err error) {
	// Set reasonable batch size based on memory conditions
	//const batchSize = 1000
	workers = config.GlobalConfig.Workers
	batchSize = config.GlobalConfig.BatchSize
	// Calculate the number of batches to process
	txCount := len(block.Transactions)
	batchCount := (txCount + batchSize - 1) / batchSize
	blockHeight := int64(block.Height)
	// Process in batches
	for batchIndex := 0; batchIndex < batchCount; batchIndex++ {
		start := batchIndex * batchSize
		end := start + batchSize
		if end > txCount {
			end = txCount
		}

		if err = i.storeTxIDAliases(block.Transactions[start:end]); err != nil {
			errMsg := syslogs.ErrLog{
				Height:       block.Height,
				BlockHash:    block.BlockHash,
				ErrType:      "TxAliasStoreBulkSet",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			return 0, 0, err
		}

		// Create temporary maps for current batch
		//addressIncomeMap := make(map[string][]string)
		//txMap := make(map[string][]string)
		currBatchSize := end - start
		addressIncomeMap := make(map[string][]string, currBatchSize*3) // Assume each transaction has an average of 2 outputs
		txMap := make(map[string][]string, currBatchSize)

		// Only process transactions in current batch
		var mempoolIncomeKeys []string
		var inCnt = 0
		var swapPointRows, swapIncomeRows map[string][]string
		var swapIncomeDelKeys []string
		if i.swapStore != nil {
			swapPointRows = make(map[string][]string, 4)
			swapIncomeRows = make(map[string][]string, 4)
		}
		var obPointRows, obIncomeRows map[string][]string
		var obIncomeDelKeys []string
		var obCreatedEvents []OrderbookEvent
		if i.orderbookStore != nil {
			obPointRows = make(map[string][]string, 4)
			obIncomeRows = make(map[string][]string, 4)
		}
		for i := start; i < end; i++ {
			tx := block.Transactions[i]
			for x, out := range tx.Outputs {
				if out.Address == "" {
					out.Address = "errAddress"
				}
				if out.Amount == "" {
					out.Amount = "0"
				}
				inCnt++
				amount, amountErr := strconv.ParseInt(out.Amount, 10, 64)
				v := common.ConcatBytesOptimized([]string{out.Address, out.Amount, blockTimeStr, strconv.Itoa(x)}, "@")
				txMap[tx.ID] = append(txMap[tx.ID], v)
				// Swap whitelist hit: record the outpoint, its scripthash
				// ledger income row, and the mempool records confirmation
				// retires.
				if out.ScriptHex != "" && swapPointRows != nil {
					if scriptHash := swapScriptHashOf(out.ScriptHex); scriptHash != "" {
						point := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(x)}, ":")
						incomeDelKey := accumulateSwapIncome(swapIncomeUpdate{
							Point:      point,
							ScriptHash: scriptHash,
							Amount:     out.Amount,
							Height:     strconv.FormatInt(blockHeight, 10),
							ScriptHex:  out.ScriptHex,
						}, swapPointRows, swapIncomeRows)
						swapIncomeDelKeys = append(swapIncomeDelKeys, incomeDelKey)
					}
				}
				// Orderbook contract-family hit: record outpoint, codehash income
				// ledger row, mempool retirement key, and incremental event.
				if out.ScriptHex != "" && obPointRows != nil {
					if codeHash := MatchOrderbookScriptHex(out.ScriptHex); codeHash != "" {
						point := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(x)}, ":")
						obDelKey := accumulateOrderbookIncome(obIncomeUpdate{
							Point:     point,
							Codehash:  codeHash,
							Amount:    out.Amount,
							Height:    strconv.FormatInt(blockHeight, 10),
							ScriptHex: out.ScriptHex,
						}, obPointRows, obIncomeRows)
						obIncomeDelKeys = append(obIncomeDelKeys, obDelKey)
						var sats uint64
						if amountErr == nil && amount > 0 {
							sats = uint64(amount)
						}
						obCreatedEvents = append(obCreatedEvents, OrderbookEvent{
							Type:      "created",
							Codehash:  codeHash,
							TxID:      tx.ID,
							Vout:      x,
							Satoshis:  sats,
							ScriptHex: out.ScriptHex,
							Height:    blockHeight,
							Mempool:   false,
							Timestamp: block.BlockTime,
						})
					}
				}
				// 只在BlockFilesEnabled时才累积到allBlock（避免内存泄露）
				if config.GlobalConfig.BlockFilesEnabled {
					allBlock.UtxoData[tx.ID] = append(allBlock.UtxoData[tx.ID], v)
				}
				// Use pre-allocated slices to reduce memory reallocation
				if _, exists := addressIncomeMap[out.Address]; !exists {
					// Pre-allocate a slice with reasonable capacity
					addressIncomeMap[out.Address] = make([]string, 0, 4) // Assume most addresses have less than 4 outputs
				}
				if out.Address != "errAddress" {
					if amountErr == nil {
						addConfirmedBalanceDelta(balanceDeltas, out.Address, amount, 1)
					}
					v := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(x), out.Amount, blockTimeStr}, "@")
					addressIncomeMap[out.Address] = append(addressIncomeMap[out.Address], v)
					// 只在BlockFilesEnabled时才累积到allBlock（避免内存泄露）
					if config.GlobalConfig.BlockFilesEnabled {
						allBlock.IncomeData[out.Address] = append(allBlock.IncomeData[out.Address], v)
					}
				}
				// Whether to clean up mempool income records
				if !reindex && blockHeight > CleanedHeight {
					// If it's a partial batch of a large block, record mempool income
					txPoint := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(x)}, ":")
					// if out.Address == "19egopKjkPDphD9THoj6qbqG13Pf5DcCnj" {
					// 	log.Printf("Found special address %s in block %d, txpoint %s", out.Address, blockHeight, txPoint)
					// }
					mempoolIncomeKeys = append(mempoolIncomeKeys, common.ConcatBytesOptimized([]string{out.Address, txPoint}, "_"))
				}
			}
		}

		// Process current batch
		//workers := 1
		if reindex {
			if err = i.utxoStore.DeleteMapKeys(&txMap); err != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "UtxoStoreDeleteReindex",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: err.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				return 0, 0, err
			}
		}
		// The utxoStore row of a txid is a complete snapshot of that tx's
		// outputs, so replace it wholesale: merging onto a stale or
		// mempool-contaminated row shifts positional entries and historically
		// misattributed spends (2026-10 incident).
		if err = i.utxoStore.BulkSetMapConcurrent(&txMap, workers); err != nil {
			errMsg := syslogs.ErrLog{
				Height:       block.Height,
				BlockHash:    block.BlockHash,
				ErrType:      "UtxoStoreBulkMerge",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			return 0, 0, err
		} else {
			cnt = inCnt
		}

		// Store UTXOs in memory cache for fast lookup (with capacity limit)
		currentCount := atomic.LoadInt64(&i.memUTXOCount)

		// Eviction strategy: when cache reaches capacity, evict oldest UTXOs (by block height) to make room
		// This implements FIFO: oldest blocks' UTXOs are removed first
		if currentCount >= i.memUTXOMaxCount {
			evictCount := int64(float64(i.memUTXOMaxCount) * 0.10) // Remove 10%
			log.Printf("[MemUTXO] Cache full (%d/%d), evicting %d oldest entries (FIFO)",
				currentCount, i.memUTXOMaxCount, evictCount)

			// Collect entries with their block heights for sorting
			type utxoEntry struct {
				key    interface{}
				height int64
			}
			var entries []utxoEntry
			currentBlockHeight := int64(block.Height)

			// Sample entries to find oldest ones (avoid full scan for performance)
			// We'll scan more entries than needed to ensure we find old ones
			sampleSize := int(evictCount * 3) // Sample 3x the evict count
			sampledCount := 0
			i.memUTXO.Range(func(key, value interface{}) bool {
				if sampledCount >= sampleSize {
					return false // Stop sampling
				}
				valueStr := value.(string)
				// Parse block height from value: "address@amount@blockHeight"
				parts := strings.Split(valueStr, "@")
				if len(parts) >= 3 {
					height, err := strconv.ParseInt(parts[2], 10, 64)
					if err == nil {
						entries = append(entries, utxoEntry{key: key, height: height})
					}
				}
				sampledCount++
				return true
			})

			// Sort by height (oldest first) and delete the oldest ones
			if len(entries) > 0 {
				// Simple selection of oldest entries without full sort
				var evictedCount int64
				minHeightThreshold := currentBlockHeight - 10000 // Anything older than 10k blocks is definitely old

				// First pass: delete very old entries
				for _, entry := range entries {
					if entry.height < minHeightThreshold {
						i.memUTXO.Delete(entry.key)
						evictedCount++
						if evictedCount >= evictCount {
							break
						}
					}
				}

				// Second pass: if not enough deleted, delete by random sampling from remaining
				if evictedCount < evictCount {
					remaining := evictCount - evictedCount
					evictionProb := float64(remaining) / float64(len(entries)-int(evictedCount))
					for _, entry := range entries {
						if entry.height >= minHeightThreshold && rand.Float64() < evictionProb {
							i.memUTXO.Delete(entry.key)
							evictedCount++
							if evictedCount >= evictCount {
								break
							}
						}
					}
				}

				atomic.AddInt64(&i.memUTXOCount, -evictedCount)
				log.Printf("[MemUTXO] Evicted %d entries (FIFO), new count: %d", evictedCount, atomic.LoadInt64(&i.memUTXOCount))
			}
		}

		// Now store new UTXOs
		for txID, outputs := range txMap {
			for idx := range outputs {
				if atomic.LoadInt64(&i.memUTXOCount) >= i.memUTXOMaxCount {
					break // Stop adding once limit is reached
				}
				memKey := common.ConcatBytesOptimized([]string{txID, strconv.Itoa(idx)}, ":")
				i.memUTXO.Store(memKey, outputs[idx])
				atomic.AddInt64(&i.memUTXOCount, 1)
			}
		}

		if err = i.addressStore.BulkMergeMapConcurrent(&addressIncomeMap, workers); err != nil {
			errMsg := syslogs.ErrLog{
				Height:       block.Height,
				BlockHash:    block.BlockHash,
				ErrType:      "AddressStoreBulkMerge",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			return 0, 0, err
		} else {
			addressNum = len(addressIncomeMap)
			if g := i.getAddressQueryGuard(); g != nil {
				for addr := range addressIncomeMap {
					g.InvalidateAddress(addr)
				}
			}
		}
		if len(mempoolIncomeKeys) > 0 && i.mempoolManager != nil && !reindex && blockHeight > CleanedHeight {
			//log.Printf("Deleting %d mempool income records for block height %d,first key:%s", len(mempoolIncomeKeys), blockHeight, mempoolIncomeKeys[0])
			err := i.mempoolManager.BatchDeleteIncom(mempoolIncomeKeys)
			if err != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "MempoolBatchDeleteIncom",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: err.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				log.Printf("Failed to delete mempool income records: %v", err)
			}
			mempoolIncomeKeys = nil // Clean up memory
		}

		// Swap whitelist index: persist this batch's confirmed outpoints and
		// income rows, then retire the matching mempool swap records.
		if i.swapStore != nil && (len(swapPointRows) > 0 || len(swapIncomeRows) > 0) {
			if len(swapPointRows) > 0 {
				if err := i.swapStore.BulkSetMapConcurrent(&swapPointRows, workers); err != nil {
					errMsg := syslogs.ErrLog{
						Height:       block.Height,
						BlockHash:    block.BlockHash,
						ErrType:      "SwapPointBulkSet",
						Timestamp:    time.Now().Unix(),
						ErrorMessage: err.Error(),
					}
					syslogs.InsertErrLog(errMsg)
					return 0, 0, fmt.Errorf("failed to write swap point rows: %w", err)
				}
			}
			if len(swapIncomeRows) > 0 {
				if err := i.swapStore.BulkMergeMapConcurrent(&swapIncomeRows, workers); err != nil {
					errMsg := syslogs.ErrLog{
						Height:       block.Height,
						BlockHash:    block.BlockHash,
						ErrType:      "SwapIncomeBulkMerge",
						Timestamp:    time.Now().Unix(),
						ErrorMessage: err.Error(),
					}
					syslogs.InsertErrLog(errMsg)
					return 0, 0, fmt.Errorf("failed to merge swap income rows: %w", err)
				}
			}
		}
		if len(swapIncomeDelKeys) > 0 && i.mempoolManager != nil && !reindex && blockHeight > CleanedHeight {
			if err := i.mempoolManager.BatchDeleteSwapIncome(swapIncomeDelKeys); err != nil {
				log.Printf("Failed to delete mempool swap income records: %v", err)
			}
			for _, delKey := range swapIncomeDelKeys {
				if idx := strings.IndexByte(delKey, '_'); idx > 0 {
					if err := i.mempoolManager.DeleteSwapPoint(delKey[idx+1:]); err != nil {
						log.Printf("Failed to delete mempool swap point %s: %v", delKey[idx+1:], err)
					}
				}
			}
		}
		swapPointRows = nil
		swapIncomeRows = nil
		swapIncomeDelKeys = nil

		// Orderbook contract-family index: persist confirmed outpoints & income
		// rows, retire mempool orderbook records, and emit incremental events.
		if i.orderbookStore != nil && (len(obPointRows) > 0 || len(obIncomeRows) > 0) {
			if len(obPointRows) > 0 {
				if err := i.orderbookStore.BulkSetMapConcurrent(&obPointRows, workers); err != nil {
					errMsg := syslogs.ErrLog{
						Height:       block.Height,
						BlockHash:    block.BlockHash,
						ErrType:      "OrderbookPointBulkSet",
						Timestamp:    time.Now().Unix(),
						ErrorMessage: err.Error(),
					}
					syslogs.InsertErrLog(errMsg)
					return 0, 0, fmt.Errorf("failed to write orderbook point rows: %w", err)
				}
			}
			if len(obIncomeRows) > 0 {
				if err := i.orderbookStore.BulkMergeMapConcurrent(&obIncomeRows, workers); err != nil {
					errMsg := syslogs.ErrLog{
						Height:       block.Height,
						BlockHash:    block.BlockHash,
						ErrType:      "OrderbookIncomeBulkMerge",
						Timestamp:    time.Now().Unix(),
						ErrorMessage: err.Error(),
					}
					syslogs.InsertErrLog(errMsg)
					return 0, 0, fmt.Errorf("failed to merge orderbook income rows: %w", err)
				}
			}
		}
		if len(obIncomeDelKeys) > 0 && i.mempoolManager != nil && !reindex && blockHeight > CleanedHeight {
			if om, ok := i.mempoolManager.(OrderbookMempoolManager); ok {
				if err := om.BatchDeleteOrderbookIncome(obIncomeDelKeys); err != nil {
					log.Printf("Failed to delete mempool orderbook income records: %v", err)
				}
				for _, delKey := range obIncomeDelKeys {
					if idx := strings.IndexByte(delKey, '_'); idx > 0 {
						if err := om.DeleteOrderbookPoint(delKey[idx+1:]); err != nil {
							log.Printf("Failed to delete mempool orderbook point %s: %v", delKey[idx+1:], err)
						}
					}
				}
			}
		}
		if !reindex && len(obCreatedEvents) > 0 {
			for _, ev := range obCreatedEvents {
				RecordOrderbookEvent(ev)
			}
		}
		obPointRows = nil
		obIncomeRows = nil
		obIncomeDelKeys = nil
		obCreatedEvents = nil

		// Immediately clean up memory for current batch
		for k := range txMap {
			delete(txMap, k)
		}
		for k := range addressIncomeMap {
			delete(addressIncomeMap, k)
		}
		txMap = nil
		addressIncomeMap = nil

		//log.Printf("Indexed finish block %d batch %d/%d: processed %d transactions, total inputs %d, unique addresses %d", block.Height, batchIndex+1, batchCount, currBatchSize, cnt, addressNum)
		// Optional: Force garbage collection
		// runtime.GC()
	}
	//log.Printf("finish income index")
	return cnt, addressNum, nil
}

func parseMemUTXODetail(value string) (detail storage.UTXODetail, ok bool) {
	firstAt := strings.IndexByte(value, '@')
	if firstAt <= 0 {
		return storage.UTXODetail{}, false
	}
	secondAt := strings.IndexByte(value[firstAt+1:], '@')
	if secondAt < 0 {
		return storage.UTXODetail{}, false
	}
	amountStart := firstAt + 1
	amountEnd := amountStart + secondAt
	amount, err := strconv.ParseInt(value[amountStart:amountEnd], 10, 64)
	if err != nil {
		return storage.UTXODetail{}, false
	}
	return storage.UTXODetail{
		Address: value[:firstAt],
		Amount:  amount,
	}, true
}

// mempoolRowPrefix mirrors the mempool package's mempoolTxRowPrefix; the
// indexer cannot import mempool (it would cycle through blockchain).
const mempoolRowPrefix = "mem:"

const zeroTxid = "0000000000000000000000000000000000000000000000000000000000000000"

// processCarriers records which outputs of the block carry inscriptions. It
// runs between the income and spend phases so chained reveals inside one
// block resolve in order. Records are keyed by outpoint and are never deleted
// on spend: spent outpoints simply stop being listed, and a reorg that
// resurrects a spent outpoint finds its record intact. DoDelete removes the
// records of rolled-back blocks. Only the BTC chain produces reveals, so
// other chains skip the phase entirely.
func (i *UTXOIndexer) processCarriers(block *Block) {
	if i.carrierStore == nil || config.GlobalConfig == nil || config.GlobalConfig.RPC.Chain != "btc" {
		return
	}
	// Carrier records accumulate per block and flush in ONE batched write:
	// per-record Sets with pebble.Sync cost ~20k fsyncs on inscription-spam
	// blocks (2026-11-01). Within-block inheritance is served from
	// blockCarriers until the batch lands.
	blockCarriers := make(map[string][]inscription.Entry)
	batch := make(map[string][]string)
	for _, tx := range block.Transactions {
		if len(tx.Inputs) > 0 && strings.HasPrefix(tx.Inputs[0].TxPoint, zeroTxid+":") {
			continue // coinbase: no meaningful carrier lineage
		}
		inputEntries := make([][]inscription.Entry, len(tx.Inputs))
		anyCarrier := false
		for idx, in := range tx.Inputs {
			point := in.TxPoint
			if entries, ok := blockCarriers[point]; ok {
				inputEntries[idx] = entries
				anyCarrier = true
				continue
			}
			if !i.carrierGate.MightContain(point) {
				continue
			}
			inputEntries[idx] = i.GetCarrierEntries([]string{point})[point]
			if len(inputEntries[idx]) > 0 {
				anyCarrier = true
			}
		}
		if len(tx.Reveals) == 0 && !anyCarrier {
			continue
		}
		inputAmounts := i.resolveInputAmounts(tx)
		outputAmounts := make([]int64, len(tx.Outputs))
		for idx, out := range tx.Outputs {
			amount, err := strconv.ParseInt(out.Amount, 10, 64)
			if err != nil {
				amount = -1
			}
			outputAmounts[idx] = amount
		}
		perOutput := inscription.ComputeOutputCarriers(tx.ID, tx.Reveals, inputEntries, inputAmounts, outputAmounts)
		for idx, entries := range perOutput {
			if len(entries) == 0 {
				continue
			}
			key := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(idx)}, ":")
			blockCarriers[key] = entries
			batch[key] = []string{inscription.EncodeEntries(entries)}
		}
	}
	if len(batch) == 0 {
		return
	}
	if err := i.carrierStore.BulkSetMapConcurrent(&batch, 1); err != nil {
		log.Printf("[Carrier] batch store failed for block %d: %v", block.Height, err)
	}
	// Gate additions are unconditional: a key whose write failed becomes a
	// harmless false positive (lookup misses) instead of a missed carrier.
	for k := range batch {
		i.carrierGate.Add(k)
	}
}

func (i *UTXOIndexer) resolveInputAmounts(tx *Transaction) []int64 {
	amounts := make([]int64, len(tx.Inputs))
	for idx, in := range tx.Inputs {
		amounts[idx] = -1
		colon := strings.LastIndexByte(in.TxPoint, ':')
		if colon <= 0 || colon == len(in.TxPoint)-1 {
			continue
		}
		vout, err := strconv.Atoi(in.TxPoint[colon+1:])
		if err != nil {
			continue
		}
		if v, hit := i.memUTXO.Load(in.TxPoint); hit {
			if detail, ok := parseMemUTXODetail(v.(string)); ok {
				amounts[idx] = detail.Amount
				continue
			}
		}
		amounts[idx] = i.lookupRowAmount(in.TxPoint[:colon], vout)
	}
	return amounts
}

// lookupRowAmount resolves an input amount from the confirmed utxoStore row
// or, for inputs still unconfirmed, from the mempool-owned row.
func (i *UTXOIndexer) lookupRowAmount(txid string, vout int) int64 {
	if row, err := i.utxoStore.Get([]byte(txid)); err == nil && len(row) > 0 {
		if _, amount, ok := storage.ExtractUtxoRowEntry(row, vout); ok {
			return amount
		}
	}
	if row, err := i.utxoStore.Get([]byte(mempoolRowPrefix + txid)); err == nil && len(row) > 0 {
		if _, amount, ok := storage.ExtractUtxoRowEntry(row, vout); ok {
			return amount
		}
	}
	return -1
}

// GetCarrierEntries returns inscription entries for the given outpoints,
// keyed by outpoint; outpoints without records are absent from the result.
func (i *UTXOIndexer) GetCarrierEntries(outpoints []string) map[string][]inscription.Entry {
	res := make(map[string][]inscription.Entry, len(outpoints))
	if i == nil || i.carrierStore == nil {
		return res
	}
	for _, p := range outpoints {
		if !i.carrierGate.MightContain(p) {
			continue
		}
		raw, err := i.carrierStore.Get([]byte(p))
		if err != nil || len(raw) == 0 {
			continue
		}
		if entries := inscription.DecodeEntriesBounded(string(raw)); len(entries) > 0 {
			res[p] = entries
		}
	}
	return res
}

// buildSpendRecordSegments converts resolved spend points into (a) mempool
// spend delete keys — "address_outpoint_" so the record-key prefix
// "address_outpoint_<ts>" matches exactly and sibling vouts (P:1 vs P:10) are
// never caught by the prefix scan — and (b) spendStore record segments
// "outpoint@blockTime@spendingTxID", substituting the canonical (public-txid)
// outpoint for points resolved through ConfirmedSpendCanonicalizer so the
// record matches how the income rows are keyed.
func buildSpendRecordSegments(addressResult map[string][]string, pointTxMap map[string]string, canonicalRewrites map[string]string, blockTimeStr string) (deleteKeys []string, spendRows map[string][]string) {
	spendRows = make(map[string][]string, len(addressResult))
	for k, v := range addressResult {
		for idx := range v {
			outpoint := v[idx]
			deleteKeys = append(deleteKeys, common.ConcatBytesOptimized([]string{k, outpoint, ""}, "_"))
			recordPoint := outpoint
			if canonical, ok := canonicalRewrites[outpoint]; ok {
				recordPoint = canonical
			}
			spendRows[k] = append(spendRows[k], common.ConcatBytesOptimized([]string{recordPoint, blockTimeStr, pointTxMap[outpoint]}, "@"))
		}
	}
	return deleteKeys, spendRows
}

func (i *UTXOIndexer) processSpend(block *Block, allBlock *Block, blockTimeStr string, balanceDeltas map[string]confirmedBalanceDelta, reindex bool) (cnt int, err error) {
	workers = config.GlobalConfig.Workers
	batchSize = config.GlobalConfig.BatchSize
	blockHeight := int64(block.Height)
	// Collect all transaction points
	type InputInfo struct {
		Point string
		TxID  string
	}
	var allInputs []InputInfo
	var inCnt = 0
	for _, tx := range block.Transactions {
		for _, in := range tx.Inputs {
			allInputs = append(allInputs, InputInfo{Point: in.TxPoint, TxID: tx.ID})
			inCnt += 1
		}
	}

	// Calculate batches
	totalPoints := len(allInputs)
	//log.Println(">>>[processSpend] totalPoints:", totalPoints)
	batchCount := (totalPoints + batchSize - 1) / batchSize

	// Process in batches
	for batchIndex := 0; batchIndex < batchCount; batchIndex++ {
		start := batchIndex * batchSize
		end := start + batchSize
		if end > totalPoints {
			end = totalPoints
		}

		// Transaction points for current batch
		batchInputs := allInputs[start:end]
		var batchPoints []string
		pointTxMap := make(map[string]string)
		for _, in := range batchInputs {
			batchPoints = append(batchPoints, in.Point)
			pointTxMap[in.Point] = in.TxID
		}

		var deleteKeys []string
		//log.Printf(">>>[processSpend] QueryUTXOAddresses,size: %d", len(batchPoints))
		// Query current batch - first check memory, then database
		tQuery := time.Now()

		// Step 1: Check memory cache first (优化：减少字符串操作)
		addressResult := make(map[string][]string, len(batchPoints)/4) // 预分配
		dbQueryPoints := make([]string, 0, len(batchPoints)/2)         // 预估50%命中率
		// canonicalRewrites maps a wire outpoint (node txid) to the public-txid
		// form used by confirmed income rows; spend records are written under
		// the canonical form so history-based balance netting can match pairs.
		var canonicalRewrites map[string]string

		for _, point := range batchPoints {
			if value, ok := i.memUTXO.Load(point); ok {
				// Memory hit
				atomic.AddInt64(&i.memHits, 1)
				valueStr := value.(string)
				if detail, ok := parseMemUTXODetail(valueStr); ok {
					addressResult[detail.Address] = append(addressResult[detail.Address], point)
					addConfirmedBalanceDelta(balanceDeltas, detail.Address, -detail.Amount, -1)
				} else {
					// Parse failure: log, count, fallback to DB query
					atomic.AddInt64(&i.memParseErrors, 1)
					if count := atomic.LoadInt64(&i.memParseErrors); count%100 == 1 {
						log.Printf("[MemUTXO] Parse failure (count=%d): point=%s value=%q",
							count, point, valueStr)
					}
					dbQueryPoints = append(dbQueryPoints, point)
				}

				// Delete from memory after spending
				i.memUTXO.Delete(point)
				atomic.AddInt64(&i.memUTXOCount, -1)
			} else {
				// Memory miss, need to query database
				atomic.AddInt64(&i.dbHits, 1)
				dbQueryPoints = append(dbQueryPoints, point)
			}
		}

		tMemQuery := time.Since(tQuery)

		// Step 2: Query database for missed points
		var dbResult map[string]storage.UTXODetail
		tDbQuery := time.Now()
		if len(dbQueryPoints) > 0 {
			dbResult, err = i.utxoStore.QueryUTXODetails(&dbQueryPoints)
			if err != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "UtxoStoreQueryAddresses",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: err.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				return 0, fmt.Errorf("failed to query UTXO addresses: %w", err)
			}
			// Merge database results
			for outpoint, detail := range dbResult {
				addressResult[detail.Address] = append(addressResult[detail.Address], outpoint)
				addConfirmedBalanceDelta(balanceDeltas, detail.Address, -detail.Amount, -1)
			}
			// Detect outpoints not found in dbResult
			unresolvedCount := len(dbQueryPoints) - len(dbResult)
			if unresolvedCount > 0 {
				foundPoints := make(map[string]bool, len(dbResult))
				for op := range dbResult {
					foundPoints[op] = true
				}
				var unresolvedPoints []string
				for _, op := range dbQueryPoints {
					if !foundPoints[op] {
						unresolvedPoints = append(unresolvedPoints, op)
					}
				}
				atomic.AddInt64(&i.unresolvedDBPoints, int64(unresolvedCount))
				total := atomic.LoadInt64(&i.unresolvedDBPoints)
				if unresolvedCount > 10 || total%100 == 0 {
					log.Printf("[UTXO] WARNING: %d unresolved dbQueryPoints at height=%d (total=%d)",
						unresolvedCount, block.Height, total)
					sampleCount := 0
					for _, op := range unresolvedPoints {
						if sampleCount < 3 {
							log.Printf("[UTXO]   Example unresolved: %s", op)
							sampleCount++
						}
					}
				}
				// Node-side fallback: attribute the spend from the parent tx
				// so polluted rows stop minting phantom confirmed balances.
				// reindex runs skip it: rows are rebuilt from block data there
				// and a full replay would flood the node with RPCs.
				if !reindex {
					fallbackResolved, rewrites := i.resolveUnresolvedSpendInputs(unresolvedPoints, addressResult, balanceDeltas, int64(block.Height))
					if fallbackResolved > 0 {
						unresolvedCount -= fallbackResolved
					}
					for orig, canonical := range rewrites {
						if canonicalRewrites == nil {
							canonicalRewrites = make(map[string]string, len(rewrites))
						}
						canonicalRewrites[orig] = canonical
					}
				}
			}
		}
		dbQueryTime := time.Since(tDbQuery)
		queryTime := time.Since(tQuery)

		// Swap whitelist spends: route each resolved point to its scripthash
		// spend ledger. Points without a swap p: row resolve to nothing.
		var swapSpendRows map[string][]string
		var swapSpendDelKeys []string
		if i.swapStore != nil && len(batchPoints) > 0 {
			swapPoints, swapErr := i.resolveSwapPointsBatch(batchPoints, workers)
			if swapErr != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "SwapPointResolve",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: swapErr.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				return 0, fmt.Errorf("failed to resolve swap points: %w", swapErr)
			}
			if len(swapPoints) > 0 {
				swapSpendRows = make(map[string][]string, len(swapPoints))
				for point, scriptHash := range swapPoints {
					delKey := accumulateSwapSpend(swapSpendUpdate{
						Point:      point,
						ScriptHash: scriptHash,
						Spender:    pointTxMap[point],
						Height:     strconv.FormatInt(blockHeight, 10),
					}, swapSpendRows)
					swapSpendDelKeys = append(swapSpendDelKeys, delKey)
				}
			}
		}

		// Orderbook contract-family spends: route each resolved point to its
		// codehash spend ledger.
		var obSpendRows map[string][]string
		var obSpendDelKeys []string
		var obSpentEvents []OrderbookEvent
		if i.orderbookStore != nil && len(batchPoints) > 0 {
			obPoints, obErr := i.resolveOrderbookPointsBatch(batchPoints, workers)
			if obErr != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "OrderbookPointResolve",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: obErr.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				return 0, fmt.Errorf("failed to resolve orderbook points: %w", obErr)
			}
			if len(obPoints) > 0 {
				obSpendRows = make(map[string][]string, len(obPoints))
				for point, codeHash := range obPoints {
					spender := pointTxMap[point]
					delKey := accumulateOrderbookSpend(obSpendUpdate{
						Point:    point,
						Codehash: codeHash,
						Spender:  spender,
						Height:   strconv.FormatInt(blockHeight, 10),
					}, obSpendRows)
					obSpendDelKeys = append(obSpendDelKeys, delKey)
					prevTxid, prevVout, _ := parseOutpoint(point)
					obSpentEvents = append(obSpentEvents, OrderbookEvent{
						Type:      "spent",
						Codehash:  codeHash,
						TxID:      prevTxid,
						Vout:      prevVout,
						SpentBy:   spender,
						Height:    blockHeight,
						Mempool:   false,
						Timestamp: block.BlockTime,
					})
				}
			}
		}

		//add time
		deleteKeys, spendRows := buildSpendRecordSegments(addressResult, pointTxMap, canonicalRewrites, blockTimeStr)
		//log.Printf(">>>[processSpend] finish QueryUTXOAddresses")
		// 只在BlockFilesEnabled时才累积到allBlock（避免内存泄露）
		if config.GlobalConfig.BlockFilesEnabled {
			for k, v := range spendRows {
				allBlock.SpendData[k] = append(allBlock.SpendData[k], v...)
			}
		}
		// Process results for current batch
		//workers := 1
		if err := i.spendStore.BulkMergeMapConcurrent(&spendRows, workers); err != nil {
			errMsg := syslogs.ErrLog{
				Height:       block.Height,
				BlockHash:    block.BlockHash,
				ErrType:      "SpendStoreBulkMerge",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			return 0, fmt.Errorf("failed to merge address results: %w", err)
		} else {
			cnt = inCnt
			if g := i.getAddressQueryGuard(); g != nil {
				for addr := range spendRows {
					g.InvalidateAddress(addr)
				}
			}
		}

		// Swap spend ledger rows + retire the matching mempool swap spends.
		if len(swapSpendRows) > 0 {
			if err := i.swapStore.BulkMergeMapConcurrent(&swapSpendRows, workers); err != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "SwapSpendBulkMerge",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: err.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				return 0, fmt.Errorf("failed to merge swap spend rows: %w", err)
			}
		}
		if len(swapSpendDelKeys) > 0 && i.mempoolManager != nil && !reindex && blockHeight > CleanedHeight {
			if err := i.mempoolManager.BatchDeleteSwapSpend(swapSpendDelKeys); err != nil {
				log.Printf("Failed to delete mempool swap spend records: %v", err)
			}
		}
		swapSpendRows = nil
		swapSpendDelKeys = nil

		// Orderbook spend ledger rows + retire matching mempool orderbook spends.
		if len(obSpendRows) > 0 {
			if err := i.orderbookStore.BulkMergeMapConcurrent(&obSpendRows, workers); err != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "OrderbookSpendBulkMerge",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: err.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				return 0, fmt.Errorf("failed to merge orderbook spend rows: %w", err)
			}
		}
		if len(obSpendDelKeys) > 0 && i.mempoolManager != nil && !reindex && blockHeight > CleanedHeight {
			if om, ok := i.mempoolManager.(OrderbookMempoolManager); ok {
				if err := om.BatchDeleteOrderbookSpend(obSpendDelKeys); err != nil {
					log.Printf("Failed to delete mempool orderbook spend records: %v", err)
				}
			}
		}
		if !reindex && len(obSpentEvents) > 0 {
			for _, ev := range obSpentEvents {
				RecordOrderbookEvent(ev)
			}
		}
		obSpendRows = nil
		obSpendDelKeys = nil
		obSpentEvents = nil

		// 只在第一个batch且数据库查询超过0.5秒时打印详细信息
		if batchIndex == 0 && dbQueryTime.Seconds() > 0.5 {
			totalQueries := atomic.LoadInt64(&i.memHits) + atomic.LoadInt64(&i.dbHits)
			hitRate := float64(0)
			if totalQueries > 0 {
				hitRate = float64(atomic.LoadInt64(&i.memHits)) * 100 / float64(totalQueries)
			}
			log.Printf("[Perf-Spend-Slow] Height %d: Query=%.3fs (Mem=%.3fs, DB=%.3fs), DBQueries=%d, MemHit=%.1f%%, MemUTXO=%d",
				block.Height, queryTime.Seconds(), tMemQuery.Seconds(), dbQueryTime.Seconds(),
				len(dbQueryPoints), hitRate, atomic.LoadInt64(&i.memUTXOCount))
		}
		//log.Println(">>>[processSpend] finish update db")
		// Whether to clean up mempool spend records
		if !reindex && blockHeight > CleanedHeight && i.mempoolManager != nil {
			//log.Printf("Deleting %d mempool spend records for block height %d,CleanHeight:%d", len(batchPoints), blockHeight, CleanedHeight)
			err := i.mempoolManager.BatchDeleteSpend(deleteKeys)
			if err != nil {
				errMsg := syslogs.ErrLog{
					Height:       block.Height,
					BlockHash:    block.BlockHash,
					ErrType:      "BatchDeleteSpend",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: err.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				log.Printf("Failed to delete mempool spend records: %v", err)
			}
		}
		// Invalidate any cached "unspent" validation verdicts for spent outpoints.
		if valCache, _, _ := i.getUTXOValidationSettings(); valCache != nil {
			for _, pt := range batchPoints {
				valCache.invalidateOutPointKey(pt)
			}
		}
		// Clean up current batch
		for k := range addressResult {
			delete(addressResult, k)
		}
		addressResult = nil

		// This batch is complete, release memory
		batchPoints = nil

	}

	// Clean up all transaction points
	allInputs = nil
	//log.Println("==>finish processing batch")
	return inCnt, nil
}

func (i *UTXOIndexer) GetLastIndexedHeight() (int, error) {
	// Get last indexed height from meta store
	heightBytes, err := i.metaStore.Get([]byte("last_indexed_height"))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			log.Println("No previous height found, starting from genesis")
			return 0, nil
		}
		log.Printf("Error reading last height: %v", err)
		return 0, err
	}

	height, err := strconv.Atoi(string(heightBytes))
	if err != nil {
		log.Printf("Invalid height format: %s, error: %v", heightBytes, err)
		return 0, fmt.Errorf("invalid height format: %w", err)
	}

	//log.Printf("Successfully read last indexed height: %d", height)
	return height, nil
}

type Block struct {
	Height         int                  `json:"height"`
	BlockHash      string               `json:"block_hash"`
	BlockTime      int64                `json:"block_time"`
	Transactions   []*Transaction       `json:"transactions"`
	AddressIncome  map[string][]*Income `json:"address_income"`
	UtxoData       map[string][]string  `json:"utxo_data"`
	IncomeData     map[string][]string  `json:"income_data"`
	SpendData      map[string][]string  `json:"spend_data"`
	UtxoPartIndex  int                  `json:"utxo_part_index"`
	SpendPartIndex int                  `json:"spend_part_index"`
	IsPartialBlock bool                 `json:"-"` // Mark whether it is a partial block for batch processing
	// MVC swap whitelist rows created by this block, used by reorg rollback
	// (DoDelete) to retire exactly what indexIncome wrote. Not archived in
	// blockfiles: the chain-rebuilt rollback path is the primary and only
	// consumer.
	SwapIncomeData      map[string][]string
	SwapSpendData       map[string][]string
	SwapPointKeys       []string
	OrderbookIncomeData map[string][]string
	OrderbookSpendData  map[string][]string
	OrderbookPointKeys  []string
}

func (b *Block) Validate() error {
	if b.Height < 0 {
		return fmt.Errorf("invalid block height: %d", b.Height)
	}
	return nil
}

type Transaction struct {
	ID      string
	NodeID  string
	Inputs  []*Input
	Outputs []*Output
	// Reveals lists inscription envelopes found in this tx's witness (BTC
	// only, filled by the BTC adapter); nil for other chains and envelope-free
	// transactions.
	Reveals []inscription.Reveal
}
type Income struct {
	TxID  string
	Index string
	Value string
}
type Input struct {
	TxPoint string
}

type Output struct {
	Address string
	Amount  string
	// ScriptHex is set only when the output's locking script hits the MVC
	// swap whitelist (swap_matcher.go); empty for every regular output, so
	// the block pipeline carries no extra payload for them.
	ScriptHex string
}

// SetMempoolManager sets the mempool manager
func (i *UTXOIndexer) SetMempoolManager(mgr MempoolManager) {
	i.mempoolManager = mgr
}

func (i *UTXOIndexer) ResetConfirmedHistoryForReindex() error {
	stores := []struct {
		name  string
		store *storage.PebbleStore
	}{
		{name: "address", store: i.addressStore},
		{name: "spend", store: i.spendStore},
		{name: "balance", store: i.balanceStore},
		{name: "rank", store: i.rankStore},
		{name: "swap", store: i.swapStore},
		{name: "orderbook", store: i.orderbookStore},
	}

	for _, item := range stores {
		if err := clearStore(item.store); err != nil {
			return fmt.Errorf("clear %s store: %w", item.name, err)
		}
	}
	if i.orderbookStore != nil {
		TriggerOrderbookEventReset()
	}

	i.memUTXO.Range(func(key, _ interface{}) bool {
		i.memUTXO.Delete(key)
		return true
	})
	atomic.StoreInt64(&i.memUTXOCount, 0)

	i.InvalidateAllAddressQueryCache()
	i.InvalidateAllValidationCache()

	if i.metaStore != nil {
		if err := i.setBalanceIndexReady(false); err != nil {
			return fmt.Errorf("mark balance index not ready: %w", err)
		}
	}
	return nil
}

func (i *UTXOIndexer) BeginReindex() bool {
	if !i.reindexing.CompareAndSwap(false, true) {
		return false
	}
	i.resetReindexBalanceDeltas()
	return true
}

func (i *UTXOIndexer) EndReindex() {
	if err := i.flushReindexBalanceDeltas(); err != nil {
		log.Printf("[BalanceIndex] failed to flush reindex balance deltas: %v", err)
	}
	i.reindexing.Store(false)
}

func (i *UTXOIndexer) IsReindexing() bool {
	return i.reindexing.Load()
}

// SetBlockchainClient sets the blockchain client for warmup
func (i *UTXOIndexer) SetBlockchainClient(client BlockchainClient) {
	i.blockchainClient = client
}

// GetUtxoStore returns the UTXO storage object
func (i *UTXOIndexer) GetUtxoStore() *storage.PebbleStore {
	return i.utxoStore
}
