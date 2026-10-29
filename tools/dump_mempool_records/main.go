package main

import (
	"flag"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/metaid/utxo_indexer/storage"
)

// dump_mempool_records prints mempool_income / mempool_spend ledger entries,
// optionally filtered by address prefix, with the embedded record time rendered
// as UTC. Read-only; run it against a COPY of the data directory while the
// indexer is live (Pebble takes an exclusive lock on the original).
func main() {
	var (
		dataDir  = flag.String("data-dir", "data", "data directory containing mempool_income/ and mempool_spend/ (use a copy of a live dir)")
		address  = flag.String("address", "", "address prefix filter; empty dumps everything")
		incomeDB = flag.String("income", "", "override mempool_income path (defaults to <data-dir>/mempool_income)")
		spendDB  = flag.String("spend", "", "override mempool_spend path (defaults to <data-dir>/mempool_spend)")
	)
	flag.Parse()

	incomePath := *incomeDB
	if incomePath == "" {
		incomePath = *dataDir + "/mempool_income"
	}
	spendPath := *spendDB
	if spendPath == "" {
		spendPath = *dataDir + "/mempool_spend"
	}

	dump := func(label, path string) {
		db, err := storage.NewSimpleDB(path)
		if err != nil {
			log.Fatalf("open %s: %v", path, err)
		}
		defer db.Close()

		count := 0
		err = db.IterateKeyValues(func(key, value []byte) error {
			k := string(key)
			if *address != "" && !strings.HasPrefix(k, *address) {
				return nil
			}
			ts := int64(0)
			if idx := strings.LastIndex(k, "_"); idx >= 0 {
				ts, _ = strconv.ParseInt(k[idx+1:], 10, 64)
			}
			fmt.Printf("%s key=%s value=%s time=%s\n", label, k, string(value), time.Unix(ts, 0).UTC().Format(time.RFC3339))
			count++
			return nil
		})
		if err != nil {
			log.Fatalf("iterate %s: %v", path, err)
		}
		fmt.Printf("%s total: %d\n", label, count)
	}

	dump("income", incomePath)
	dump("spend", spendPath)
}
