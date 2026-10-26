package main

import (
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

func newTestStore(t *testing.T) *storage.PebbleStore {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{Chain: config.ChainMVC, Network: "mainnet", DataDir: dir, ShardCount: 1}
	config.GlobalConfig = cfg
	params := config.AutoConfigure(config.SystemResources{CPUCores: 1, MemoryGB: 1, ShardCount: 1, HighPerf: false})
	store, err := storage.NewPebbleStore(params, dir, storage.StoreTypeSpend, 1)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestApplyRecordsAddsSortsAndDedupes(t *testing.T) {
	store := newTestStore(t)
	addr := "1M1AYMf9GqrNGjzJpCqNDP2hvj6ywPsw1G"
	seed := ",old:9@99@oldspender,aaa:0@100@spenderA"
	if err := store.Set([]byte(addr), []byte(seed)); err != nil {
		t.Fatal(err)
	}

	added, err := applyRecords(store, map[string][]string{
		addr: {"aaa:0@100@spenderA", "zzz:1@200@spenderZ", "mmm:2@150@spenderM"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if added != 2 {
		t.Fatalf("added = %d, want 2 (duplicate skipped)", added)
	}
	got, err := store.Get([]byte(addr))
	if err != nil {
		t.Fatal(err)
	}
	want := ",aaa:0@100@spenderA,mmm:2@150@spenderM,old:9@99@oldspender,zzz:1@200@spenderZ"
	if string(got) != want {
		t.Fatalf("row mismatch:\n got %s\nwant %s", got, want)
	}
}

func TestApplyRecordsIdempotent(t *testing.T) {
	store := newTestStore(t)
	addr := "1KPafWjEqr4Xxebq4zyuoV6CmaUG6jZdQp"
	recs := map[string][]string{addr: {"txa:0@1@sp1"}}
	if _, err := applyRecords(store, recs, false); err != nil {
		t.Fatal(err)
	}
	added, err := applyRecords(store, recs, false)
	if err != nil {
		t.Fatal(err)
	}
	if added != 0 {
		t.Fatalf("second run added %d, want 0", added)
	}
	got, _ := store.Get([]byte(addr))
	if !strings.Contains(string(got), "txa:0@1@sp1") {
		t.Fatalf("record missing after rerun: %s", got)
	}
}

func TestApplyRecordsNewAddress(t *testing.T) {
	store := newTestStore(t)
	addr := "1FreshAddr0000000000000000000000000"
	added, err := applyRecords(store, map[string][]string{addr: {"txb:2@5@sp2"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if added != 1 {
		t.Fatalf("added = %d, want 1", added)
	}
	got, _ := store.Get([]byte(addr))
	if string(got) != ",txb:2@5@sp2" {
		t.Fatalf("row = %q, want leading comma + record", got)
	}
}

func TestApplyRecordsDryRun(t *testing.T) {
	store := newTestStore(t)
	addr := "1DryRunAddr00000000000000000000000"
	added, err := applyRecords(store, map[string][]string{addr: {"txc:0@1@sp3"}}, true)
	if err != nil || added != 1 {
		t.Fatalf("dry-run added=%d err=%v, want 1/nil", added, err)
	}
	if _, err := store.Get([]byte(addr)); err != storage.ErrNotFound {
		t.Fatalf("dry-run must not write, got err=%v", err)
	}
}
