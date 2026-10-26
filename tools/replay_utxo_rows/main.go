package main

import (
	"errors"
	"flag"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

// replay_utxo_rows repairs mempool-era polluted utxoStore rows. Rows written by
// the pre-2026-10 mempool path carry 3-field entries (address@amount@time, no
// vout), which shifts positional owner resolution in processSpend and silently
// drops or mis-attributes spends. The confirmed indexer now writes complete
// 4-field snapshots (address@amount@blockTime@vout); this tool rebuilds the
// same snapshot for affected txids from the node's getrawtransaction so future
// spend attribution resolves by explicit vout.
//
// Modes:
//
//	default  read-only scan: report how many utxo rows still lack vout entries
//	-apply   fetch each affected tx from the node and rewrite its row as a
//	         complete snapshot (requires the indexer container to be stopped;
//	         the pebble store needs an exclusive lock)
//
// Safety: only rows with NO vout-bearing entry are rewritten; healthy rows and
// mempool-only txs are left untouched. Rebuilding is idempotent.
func main() {
	var (
		dataDir    = flag.String("data-dir", "data", "Pebble data directory")
		shardCount = flag.Int("shards", 4, "Pebble shard count")
		cpuCores   = flag.Int("cpu", 1, "CPU cores for storage tuning")
		memoryGB   = flag.Int("memory", 2, "memory GB for storage tuning")
		chain      = flag.String("chain", "mvc", "chain name")
		network    = flag.String("network", "mainnet", "network name")
		rpcHost    = flag.String("rpc-host", "", "node RPC host")
		rpcPort    = flag.String("rpc-port", "", "node RPC port")
		rpcUser    = flag.String("rpc-user", "", "node RPC user")
		rpcPass    = flag.String("rpc-pass", "", "node RPC password")
		txidsFlag  = flag.String("txids", "", "comma-separated txids to replay (skips the full scan)")
		txidsFile  = flag.String("txids-file", "", "file with one txid per line to replay (skips the full scan)")
		apply      = flag.Bool("apply", false, "rewrite rows (default: report only)")
		limit      = flag.Int("limit", 0, "stop after N rewrites (0 = no limit)")
		workers    = flag.Int("workers", 4, "concurrent node fetches during -apply")
	)
	flag.Parse()

	cfg := &config.Config{
		Chain:      *chain,
		Network:    *network,
		DataDir:    *dataDir,
		ShardCount: *shardCount,
		CPUCores:   *cpuCores,
		MemoryGB:   *memoryGB,
		RPC:        config.RPCConfig{Chain: *chain, Host: *rpcHost, Port: *rpcPort, User: *rpcUser, Password: *rpcPass},
	}
	if err := cfg.ValidateChain(); err != nil {
		log.Fatalf("validate config: %v", err)
	}
	config.GlobalConfig = cfg
	if params, err := cfg.GetChainParams(); err != nil {
		log.Fatalf("chain params: %v", err)
	} else {
		config.GlobalNetwork = params
	}

	indexerParams := config.AutoConfigure(config.SystemResources{
		CPUCores: *cpuCores, MemoryGB: *memoryGB, ShardCount: *shardCount, HighPerf: false,
	})

	openOpts := storage.PebbleOpenOptions{
		ReadOnly:                    !*apply,
		CacheSizeBytes:              16 << 20,
		MemTableSizeBytes:           32 << 20,
		MemTableStopWritesThreshold: 2,
		MaxConcurrentCompactions:    1,
		MaxOpenFiles:                2048,
	}
	utxoStore, err := storage.NewPebbleStoreWithOptions(indexerParams, *dataDir, storage.StoreTypeUTXO, *shardCount, openOpts)
	if err != nil {
		log.Fatalf("open utxo store: %v", err)
	}
	defer utxoStore.Close()

	// Phase 1: collect polluted txids.
	var candidates []string
	if *txidsFlag != "" || *txidsFile != "" {
		for _, t := range strings.Split(*txidsFlag, ",") {
			if t = strings.TrimSpace(t); t != "" {
				candidates = append(candidates, t)
			}
		}
		if *txidsFile != "" {
			content, err := os.ReadFile(*txidsFile)
			if err != nil {
				log.Fatalf("read -txids-file: %v", err)
			}
			for _, line := range strings.Split(string(content), "\n") {
				if t := strings.TrimSpace(line); t != "" {
					candidates = append(candidates, t)
				}
			}
		}
	} else {
		candidates = scanPollutedTxids(utxoStore, *shardCount)
	}
	log.Printf("polluted (vout-less) utxo rows: %d", len(candidates))

	if !*apply {
		for i, t := range candidates {
			if i >= 20 {
				log.Printf("  ... and %d more (rerun with -apply to repair)", len(candidates)-i)
				break
			}
			log.Printf("  %s", t)
		}
		return
	}

	// Phase 2: fetch each tx from the node and rewrite its row.
	client, err := blockchain.NewClient(cfg)
	if err != nil {
		log.Fatalf("create blockchain client: %v", err)
	}

	var (
		mu        sync.Mutex
		rewritten int
		skipped   int
		failed    int
	)
	jobs := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for txid := range jobs {
				if row, err := utxoStore.Get([]byte(txid)); err == nil && rowHasVoutEntries(row) {
					log.Printf("SKIP %s: row already has vout entries", txid)
					mu.Lock()
					skipped++
					mu.Unlock()
					continue
				}
				detail, err := client.GetTransactionDetail(txid)
				if err != nil {
					if errors.Is(err, blockchain.ErrTransactionNotFound) {
						log.Printf("SKIP %s: not found on chain (mempool-era only)", txid)
					} else {
						log.Printf("FAIL %s: %v", txid, err)
					}
					mu.Lock()
					failed++
					mu.Unlock()
					continue
				}
				if !detail.Confirmed {
					log.Printf("SKIP %s: not confirmed", txid)
					mu.Lock()
					skipped++
					mu.Unlock()
					continue
				}
				row := buildUtxoRow(detail)
				if err := utxoStore.Set([]byte(txid), []byte(row)); err != nil {
					log.Printf("FAIL %s: write row: %v", txid, err)
					mu.Lock()
					failed++
					mu.Unlock()
					continue
				}
				mu.Lock()
				rewritten++
				n := rewritten
				mu.Unlock()
				if n%1000 == 0 {
					log.Printf("progress: %d rewritten", n)
				}
			}
		}()
	}
	start := time.Now()
	submitted := 0
	for _, txid := range candidates {
		if *limit > 0 && submitted >= *limit {
			break
		}
		jobs <- txid
		submitted++
	}
	close(jobs)
	wg.Wait()
	log.Printf("done: rewritten=%d skipped=%d failed=%d candidates=%d elapsed=%v", rewritten, skipped, failed, len(candidates), time.Since(start))
}

// scanPollutedTxids iterates every utxo row and returns txids whose row has no
// vout-bearing entry (the mempool-era 3-field format). Shards are scanned
// strictly one at a time and values are materialized one by one: the store
// contains multi-hundred-MB merged rows, and concurrent materialization on a
// small production host caused memory exhaustion (2026-10-26 incident). Run
// under GOMEMLIMIT and nice/ionice when scanning next to a live indexer.
func scanPollutedTxids(utxoStore *storage.PebbleStore, shardCount int) []string {
	var out []string
	for shardIdx, shard := range utxoStore.GetShards() {
		n := 0
		started := time.Now()
		iter, err := shard.NewIter(nil)
		if err != nil {
			log.Printf("ERROR: shard %d iter: %v", shardIdx, err)
			continue
		}
		for iter.First(); iter.Valid(); iter.Next() {
			n++
			if rowHasVoutEntries(iter.Value()) {
				continue
			}
			out = append(out, string(iter.Key()))
			if len(out)%50000 == 0 {
				log.Printf("shard %d: %d rows scanned, %d polluted so far", shardIdx, n, len(out))
			}
		}
		iter.Close()
		log.Printf("shard %d: %d rows scanned, %d polluted, elapsed %v", shardIdx, n, len(out), time.Since(started))
	}
	sort.Strings(out)
	return out
}

// buildUtxoRow rebuilds the complete-snapshot row for a confirmed tx, matching
// the indexer's serialization: "," + "address@amount@blockTime@vout" joined by
// commas, one entry per output, errAddress for undecodable scripts.
func buildUtxoRow(detail *blockchain.TxDetail) string {
	blockTime := "0"
	if detail.BlockTime != nil {
		blockTime = strconv.FormatInt(*detail.BlockTime, 10)
	}
	entries := make([]string, 0, len(detail.Outputs))
	for _, out := range detail.Outputs {
		address := out.Address
		if address == "" {
			address = "errAddress"
		}
		entries = append(entries, address+"@"+strconv.FormatUint(out.Satoshi, 10)+"@"+blockTime+"@"+strconv.Itoa(int(out.Vout)))
	}
	return "," + strings.Join(entries, ",")
}

// rowHasVoutEntries reports whether any entry carries a vout field (4th field).
func rowHasVoutEntries(row []byte) bool {
	seps := 0
	for _, b := range row {
		switch b {
		case '@':
			seps++
			if seps >= 3 {
				return true
			}
		case ',':
			seps = 0
		}
	}
	return false
}
