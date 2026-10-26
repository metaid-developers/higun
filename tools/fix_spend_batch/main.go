package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

// fix_spend_batch appends many spend records at once, grouping them by
// address so each address's spend row is rewritten exactly once. Input is a
// records file with lines of "address,outpoint@blockTime@spenderTxid" (one
// record per line, '#' comments allowed). Records already present verbatim
// are skipped; the whole row is deduplicated and sorted, so the run is
// idempotent. Like fix_single_spend it needs the pebble store exclusively
// (stop the indexer container first).
func main() {
	var (
		recordsFile = flag.String("records-file", "", "path to records file (address,record per line)")
		dataDir     = flag.String("data-dir", "data", "Pebble data directory")
		shardCount  = flag.Int("shards", 4, "Pebble shard count")
		cpuCores    = flag.Int("cpu", 1, "CPU cores for storage tuning")
		memoryGB    = flag.Int("memory", 2, "memory GB for storage tuning")
		dryRun      = flag.Bool("dry-run", false, "report what would be written without writing")
	)
	flag.Parse()
	if *recordsFile == "" {
		log.Fatalf("-records-file is required")
	}

	content, err := os.ReadFile(*recordsFile)
	if err != nil {
		log.Fatalf("read records file: %v", err)
	}
	byAddress := map[string][]string{}
	for lineno, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		addr, record, ok := strings.Cut(line, ",")
		if !ok || addr == "" || !strings.Contains(record, "@") {
			log.Fatalf("line %d: want address,outpoint@blockTime@spenderTxid, got %q", lineno+1, line)
		}
		byAddress[addr] = append(byAddress[addr], record)
	}

	cfg := &config.Config{
		Chain: config.ChainMVC, Network: "mainnet", DataDir: *dataDir,
		ShardCount: *shardCount, CPUCores: *cpuCores, MemoryGB: *memoryGB,
	}
	config.GlobalConfig = cfg
	params := config.AutoConfigure(config.SystemResources{
		CPUCores: *cpuCores, MemoryGB: *memoryGB, ShardCount: *shardCount, HighPerf: false,
	})

	spendStore, err := storage.NewPebbleStore(params, *dataDir, storage.StoreTypeSpend, *shardCount)
	if err != nil {
		log.Fatalf("open spend store: %v", err)
	}
	defer spendStore.Close()

	added, err := applyRecords(spendStore, byAddress, *dryRun)
	if err != nil {
		log.Fatalf("apply: %v", err)
	}
	fmt.Printf("done: addresses=%d records_added=%d dry_run=%v\n", len(byAddress), added, *dryRun)
}

// applyRecords merges records into each address's spend row with a single
// read-dedupe-rewrite per address. Returns the number of records added.
func applyRecords(spendStore *storage.PebbleStore, byAddress map[string][]string, dryRun bool) (int, error) {
	totalAdded := 0
	for addr, records := range byAddress {
		existing, err := spendStore.Get([]byte(addr))
		if err != nil && err != storage.ErrNotFound {
			return 0, fmt.Errorf("read spend store for %s: %w", addr, err)
		}
		current := make([]string, 0, len(existing)/40+len(records))
		seen := make(map[string]struct{}, len(existing)/40+len(records))
		for _, r := range strings.Split(string(existing), ",") {
			if r == "" {
				continue
			}
			if _, ok := seen[r]; ok {
				continue
			}
			seen[r] = struct{}{}
			current = append(current, r)
		}
		before := len(current)
		for _, rec := range records {
			if _, ok := seen[rec]; ok {
				continue
			}
			seen[rec] = struct{}{}
			current = append(current, rec)
		}
		added := len(current) - before
		if added == 0 {
			log.Printf("%s: nothing to add (%d records all present)", addr, len(records))
			continue
		}
		if dryRun {
			log.Printf("%s: would add %d records (row %d -> %d)", addr, added, before, len(current))
			totalAdded += added
			continue
		}
		slices.Sort(current)
		if err := spendStore.Set([]byte(addr), []byte(","+strings.Join(current, ","))); err != nil {
			return 0, fmt.Errorf("write spend store for %s: %w", addr, err)
		}
		log.Printf("%s: added %d records (row %d -> %d)", addr, added, before, len(current))
		totalAdded += added
	}
	return totalAdded, nil
}
