package indexer

import (
	"fmt"
	"log"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/diagnostics"
)

// carrierBackfillHeightKey tracks backfill progress in the meta store so an
// interrupted run resumes where it stopped.
const carrierBackfillHeightKey = "carrier_backfill_height"

// CarrierBackfillDefaultStart is the height of the first ordinal inscription
// (Dec 2022); nothing before it can be a carrier, so defaulting here avoids
// walking the chain's first 750k blocks for nothing.
const CarrierBackfillDefaultStart int64 = 767430

// carrierBackfillProgressEvery controls how often progress is persisted.
const carrierBackfillProgressEvery int64 = 10

// carrierBackfillPause enforces a duty-cycle gap between blocks so the walk
// cannot starve live indexing: the full-speed run pinned the 2-core
// production host at ~200% CPU and pushed the runtime against its Go memory
// limit, falling ~60 blocks behind the chain before being paused
// (2026-11-01). With the bloom gate and batched writes the per-block cost is
// small; 5s leaves headroom for page-cache reclaim on the 12GiB host, which
// OOM-killed the container at 2s (2026-11-02 night). Tests zero it.
var carrierBackfillPause = 5 * time.Second

// carrierBackfillMemPercent reports container memory pressure as a percentage
// of the cgroup limit (page cache included — that is what the kernel OOM
// killer budgets). Tests override it.
var carrierBackfillMemPercent = func() float64 {
	snapshot := diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot())
	if snapshot.Cgroup.LimitBytes == 0 {
		return 0
	}
	return float64(snapshot.Cgroup.CurrentBytes) * 100 / float64(snapshot.Cgroup.LimitBytes)
}

// carrierBackfillMemCeiling is the self-pause threshold: at 85% of the
// cgroup limit the walk aborts (progress persists, resume is one curl)
// instead of gambling on the OOM killer, which took the container down at
// 23:42 on 2026-11-02.
const carrierBackfillMemCeiling = 85.0

// carrierBackfillRunning is 1 while a backfill walk is in flight; CAS keeps
// it single-owner, mirroring richListRefreshing.
var carrierBackfillRunning atomic.Int32

// StartCarrierBackfill walks historical blocks in order and runs
// processCarriers on each, so UTXOs created before the feature shipped get
// their inscription carrier marks. It resumes from the recorded progress key
// when one exists, otherwise from startHeight (<=0 picks the default). The
// walk runs in a goroutine and stops at the current last indexed height;
// new blocks keep being marked by the live indexing path.
//
// Records created during the walk overwrite identical live records for
// already-deployed heights, which is idempotent. Inheritance only covers
// carriers from startHeight onward: earlier carriers (if any) are unknown,
// and their descendants fall back to the <=546-sat dust heuristic.
func (i *UTXOIndexer) StartCarrierBackfill(startHeight int64) (bool, error) {
	if config.GlobalConfig == nil || config.GlobalConfig.RPC.Chain != "btc" {
		return false, fmt.Errorf("carrier backfill only applies to the BTC chain")
	}
	if i.carrierStore == nil {
		return false, fmt.Errorf("carrier store is not configured")
	}
	if i.blockchainClient == nil {
		return false, fmt.Errorf("blockchain client is not configured")
	}
	if !carrierBackfillRunning.CompareAndSwap(0, 1) {
		return false, nil
	}

	effective, err := i.resolveBackfillStart(startHeight)
	if err != nil {
		carrierBackfillRunning.Store(0)
		return false, err
	}

	go func() {
		defer carrierBackfillRunning.Store(0)
		log.Printf("[CarrierBackfill] starting from height %d", effective)
		startedAt := time.Now()
		for h := effective; ; h++ {
			lastIndexed, err := i.GetLastIndexedHeight()
			if err != nil {
				log.Printf("[CarrierBackfill] aborting: read last indexed height: %v", err)
				return
			}
			if h > int64(lastIndexed) {
				break
			}
			block, err := i.blockchainClient.GetBlock(h)
			if err != nil {
				// Progress stays at the previous height, so a retry resumes
				// here (e.g. a pruned node that needs reconfiguration).
				log.Printf("[CarrierBackfill] aborting at height %d: fetch block: %v", h, err)
				return
			}
			i.processCarriers(block)
			if h%carrierBackfillProgressEvery == 0 {
				i.saveBackfillProgress(h)
				if pressure := carrierBackfillMemPercent(); pressure > carrierBackfillMemCeiling {
					log.Printf("[CarrierBackfill] aborting at height %d: cgroup memory %.0f%% > %.0f%% ceiling (self-pause; resume when memory recovers)", h, pressure, carrierBackfillMemCeiling)
					return
				}
			}
			if carrierBackfillPause > 0 {
				time.Sleep(carrierBackfillPause)
			}
		}
		i.saveBackfillProgress(i.lastBackfillProgressTarget())
		log.Printf("[CarrierBackfill] finished heights %d..%d in %s",
			effective, i.lastBackfillProgressTarget(), time.Since(startedAt).Round(time.Second))
	}()
	return true, nil
}

// resolveBackfillStart picks the first height to walk: recorded progress+1 on
// resume, otherwise the requested start (or the default).
func (i *UTXOIndexer) resolveBackfillStart(startHeight int64) (int64, error) {
	if progress, ok := i.loadBackfillProgress(); ok && progress > 0 {
		return progress + 1, nil
	}
	if startHeight <= 0 {
		startHeight = CarrierBackfillDefaultStart
	}
	if err := i.saveBackfillProgress(startHeight - 1); err != nil {
		return 0, err
	}
	return startHeight, nil
}

func (i *UTXOIndexer) loadBackfillProgress() (int64, bool) {
	raw, err := i.metaStore.Get([]byte(carrierBackfillHeightKey))
	if err != nil || len(raw) == 0 {
		return 0, false
	}
	progress, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return progress, true
}

func (i *UTXOIndexer) saveBackfillProgress(height int64) error {
	return i.metaStore.Set([]byte(carrierBackfillHeightKey), []byte(strconv.FormatInt(height, 10)))
}

// lastBackfillProgressTarget reports the highest height the current walk aims
// to cover, for logs and status.
func (i *UTXOIndexer) lastBackfillProgressTarget() int64 {
	lastIndexed, err := i.GetLastIndexedHeight()
	if err != nil {
		return 0
	}
	return int64(lastIndexed)
}

// ResetCarrierBackfill clears the recorded progress so the next start walks
// from the requested height again. Refused while a walk is running.
func (i *UTXOIndexer) ResetCarrierBackfill() error {
	if !carrierBackfillRunning.CompareAndSwap(0, 1) {
		return fmt.Errorf("carrier backfill is running")
	}
	defer carrierBackfillRunning.Store(0)
	db := i.metaStore
	if err := db.Delete([]byte(carrierBackfillHeightKey)); err != nil {
		return fmt.Errorf("clear backfill progress: %w", err)
	}
	return nil
}

// CarrierBackfillStatus reports whether a walk is running, the persisted
// progress height, and the current last indexed height.
func (i *UTXOIndexer) CarrierBackfillStatus() (running bool, progress int64, lastIndexed int64) {
	running = carrierBackfillRunning.Load() == 1
	progress, _ = i.loadBackfillProgress()
	last, err := i.GetLastIndexedHeight()
	if err == nil {
		lastIndexed = int64(last)
	}
	return running, progress, lastIndexed
}
