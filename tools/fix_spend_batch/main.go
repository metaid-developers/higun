package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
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
//
// With -clear-balance the tracked address_balance row of every address in the
// records file is deleted (together with its rank entry) so /balance
// recomputes from the repaired stores; the same semantics as
// repair_shifted_spends -clear-balance, scoped to the records-file addresses.
func main() {
	var (
		recordsFile = flag.String("records-file", "", "path to records file (address,record per line)")
		dataDir     = flag.String("data-dir", "data", "Pebble data directory")
		shardCount  = flag.Int("shards", 4, "Pebble shard count")
		cpuCores    = flag.Int("cpu", 1, "CPU cores for storage tuning")
		memoryGB    = flag.Int("memory", 2, "memory GB for storage tuning")
		dryRun      = flag.Bool("dry-run", false, "report what would be written without writing")
		clearBals   = flag.Bool("clear-balance", false, "also delete tracked address_balance rows (and rank entries) for the records-file addresses")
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

	if *clearBals {
		if *dryRun {
			fmt.Println("clear-balance: skipped under -dry-run")
		} else if err := clearTrackedBalanceRows(params, *dataDir, *shardCount, byAddress); err != nil {
			log.Fatalf("clear-balance: %v", err)
		}
	}

	fmt.Printf("done: addresses=%d records_added=%d dry_run=%v\n", len(byAddress), added, *dryRun)
}

// clearTrackedBalanceRows deletes the tracked balance row and the rank entry
// of every given address so /balance and /rich-list recompute from the
// repaired stores. The rank key matches indexer.balanceRankKey.
func clearTrackedBalanceRows(params config.IndexerParams, dataDir string, shardCount int, byAddress map[string][]string) error {
	balanceStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeAddressBalance, shardCount)
	if err != nil {
		return fmt.Errorf("open balance store: %w", err)
	}
	defer balanceStore.Close()
	rankStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeBalanceRank, shardCount)
	if err != nil {
		return fmt.Errorf("open rank store: %w", err)
	}
	defer rankStore.Close()

	addrs := make([]string, 0, len(byAddress))
	for addr := range byAddress {
		addrs = append(addrs, addr)
	}
	slices.Sort(addrs)

	for _, addr := range addrs {
		raw, err := balanceStore.Get([]byte(addr))
		if errors.Is(err, storage.ErrNotFound) {
			log.Printf("%s: no tracked balance row", addr)
			continue
		} else if err != nil {
			return fmt.Errorf("read balance row for %s: %w", addr, err)
		}
		var row struct {
			BalanceSatoshi int64 `json:"balance_satoshi"`
			UTXOCount      int64 `json:"utxo_count"`
		}
		if jsonErr := json.Unmarshal(raw, &row); jsonErr != nil {
			return fmt.Errorf("parse balance row for %s: %w", addr, jsonErr)
		}
		if err := balanceStore.Delete([]byte(addr)); err != nil {
			return fmt.Errorf("delete balance row for %s: %w", addr, err)
		}
		log.Printf("%s: cleared balance row (balance=%d utxo_count=%d)", addr, row.BalanceSatoshi, row.UTXOCount)
		if row.BalanceSatoshi > 0 {
			rankKey := fmt.Sprintf("%019d:%s", uint64(math.MaxInt64)-uint64(row.BalanceSatoshi), addr)
			if err := rankStore.Delete([]byte(rankKey)); err != nil {
				return fmt.Errorf("delete rank entry for %s: %w", addr, err)
			}
			log.Printf("%s: cleared rank entry %s", addr, rankKey)
		}
	}
	return nil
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
