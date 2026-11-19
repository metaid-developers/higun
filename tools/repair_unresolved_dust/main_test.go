package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

// fakeNode answers spentness queries from fixed tables; anything not listed
// behaves as an unknown tx (anomaly, skipped).
type fakeNode struct {
	spent   map[string]bool  // "txid:vout" -> spent (gettxout null, tx known)
	live    map[string]int64 // "txid:vout" -> satoshi value (gettxout hit)
	unknown map[string]bool  // "txid" -> tx entirely unknown to the node
	errs    map[string]error // "txid:vout" -> forced rpc error
}

func (f *fakeNode) utxoSpent(txID string, vout int) (bool, bool, int64, error) {
	key := txID + ":" + strconv.Itoa(vout)
	if err, ok := f.errs[key]; ok {
		return false, false, 0, err
	}
	if v, ok := f.live[key]; ok {
		return true, true, v, nil
	}
	if f.spent[key] {
		return false, true, 0, nil
	}
	if f.unknown[txID] {
		return false, false, 0, nil
	}
	return false, false, 0, nil
}

type repairTestEnv struct {
	addressStore *storage.PebbleStore
	spendStore   *storage.PebbleStore
	metaStore    *storage.MetaStore
	dataDir      string
}

func newRepairTestEnv(t *testing.T) *repairTestEnv {
	t.Helper()
	dataDir := t.TempDir()
	cfg := &config.Config{Chain: config.ChainMVC, Network: "mainnet", DataDir: dataDir, ShardCount: 1}
	config.GlobalConfig = cfg
	params := config.AutoConfigure(config.SystemResources{CPUCores: 1, MemoryGB: 2, ShardCount: 1, HighPerf: false})

	addressStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeIncome, 1)
	if err != nil {
		t.Fatalf("open income store: %v", err)
	}
	t.Cleanup(func() { addressStore.Close() })
	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, 1)
	if err != nil {
		t.Fatalf("open spend store: %v", err)
	}
	t.Cleanup(func() { spendStore.Close() })
	metaStore, err := storage.NewMetaStore(dataDir)
	if err != nil {
		t.Fatalf("open meta store: %v", err)
	}
	t.Cleanup(func() { metaStore.Close() })
	return &repairTestEnv{addressStore: addressStore, spendStore: spendStore, metaStore: metaStore, dataDir: dataDir}
}

const addrA = "1TestAddressAAAAAAAAAAAAAAAAAAAAAAAAAA"
const publicAliased = "publictxid111111111111111111111111111111111111111111111111111111111"
const nodeAliased = "nodetxid11111111111111111111111111111111111111111111111111111111111"

func TestScanAddressClassifiesCandidatesAndAnomalies(t *testing.T) {
	env := newRepairTestEnv(t)
	// income: spent (needs 补录), live (skip), aliased spent (needs 补录 via
	// alias resolution), unknown tx (anomaly skip), plus one already-covered
	// spend set entry
	income := "spenttx@1@700@1700000000,livetx@1@300@1700000001," +
		publicAliased + "@0@500@1700000002,unknowntx@1@900@1700000003,coveredtx@1@100@1700000004"
	if err := env.addressStore.Set([]byte(addrA), []byte(income)); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	if err := env.metaStore.Set([]byte("tx_alias:"+publicAliased), []byte(nodeAliased)); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
	spend := ",coveredtx:1@1700000100@1Indexer"
	if err := env.spendStore.Set([]byte(addrA), []byte(spend)); err != nil {
		t.Fatalf("seed spend: %v", err)
	}

	node := &fakeNode{
		spent:   map[string]bool{"spenttx:1": true, nodeAliased + ":0": true},
		live:    map[string]int64{"livetx:1": 300},
		unknown: map[string]bool{"unknowntx": true},
	}

	res := scanAddress(node, env.metaStore, []byte(income), []byte(spend), addrA)

	if res.stats.IncomeCount != 5 {
		t.Fatalf("expected income=5, got %d", res.stats.IncomeCount)
	}
	if res.stats.SpentKnown != 1 {
		t.Fatalf("expected spent_known=1, got %d", res.stats.SpentKnown)
	}
	if res.stats.Candidates != 2 {
		t.Fatalf("expected 2 candidates (spent + aliased spent), got %d: %+v", res.stats.Candidates, res.cands)
	}
	if res.stats.UnspentReal != 1 {
		t.Fatalf("expected 1 real unspent, got %d", res.stats.UnspentReal)
	}
	if res.stats.Anomalies != 1 {
		t.Fatalf("expected 1 anomaly (unknown tx), got %d", res.stats.Anomalies)
	}
	// candidates keep the PUBLIC outpoint form so records match income rows
	got := map[string]candidate{}
	for _, c := range res.cands {
		got[c.Outpoint] = c
	}
	c1, ok := got["spenttx:1"]
	if !ok || c1.Amount != 700 || c1.BlockTime != 1700000000 {
		t.Fatalf("expected candidate spenttx:1 amount=700, got %+v", c1)
	}
	if c2, ok := got[publicAliased+":0"]; !ok || c2.Amount != 500 {
		t.Fatalf("expected aliased candidate under public outpoint, got %+v", c2)
	}
	if _, ok := got["coveredtx:1"]; ok {
		t.Fatalf("expected covered outpoint excluded from candidates")
	}
}

func TestScanAddressCountsRPCErrorsWithoutCandidates(t *testing.T) {
	env := newRepairTestEnv(t)
	income := "ethtx@1@111@1700000000"
	if err := env.addressStore.Set([]byte(addrA), []byte(income)); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	node := &fakeNode{errs: map[string]error{"ethtx:1": errors.New("rpc timeout")}}

	res := scanAddress(node, env.metaStore, []byte(income), nil, addrA)
	if res.stats.RPCErrors != 1 || res.stats.Candidates != 0 {
		t.Fatalf("expected rpc_errors=1 candidates=0, got %+v", res.stats)
	}
}

func TestWriteSpendRecordsIdempotent(t *testing.T) {
	env := newRepairTestEnv(t)
	existing := "oldtx:5@1700000000@1Spender"
	if err := env.spendStore.Set([]byte(addrA), []byte(","+existing)); err != nil {
		t.Fatalf("seed spend: %v", err)
	}

	records := []string{
		"newtx:1@1700000001@" + markerDefault,
		existing, // identical segment already present
		"newtx:1@1700000001@1OtherSpender", // same outpoint, different spender
	}
	added, err := writeSpendRecords(env.spendStore, map[string][]string{addrA: records}, false)
	if err != nil {
		t.Fatalf("writeSpendRecords: %v", err)
	}
	if added != 2 {
		t.Fatalf("expected 2 added (new marker + differing spender segment), got %d", added)
	}

	// rerun is a no-op
	added2, err := writeSpendRecords(env.spendStore, map[string][]string{addrA: records}, false)
	if err != nil {
		t.Fatalf("writeSpendRecords rerun: %v", err)
	}
	if added2 != 0 {
		t.Fatalf("expected idempotent rerun (0 added), got %d", added2)
	}

	raw, err := env.spendStore.Get([]byte(addrA))
	if err != nil {
		t.Fatalf("read spend row: %v", err)
	}
	set := loadSpendSet(raw)
	for _, want := range []string{"newtx:1", "oldtx:5"} {
		if _, ok := set[want]; !ok {
			t.Fatalf("expected %s in spend set, got %q", want, string(raw))
		}
	}
}

func TestApplySkipsCandidatesCoveredSinceScan(t *testing.T) {
	env := newRepairTestEnv(t)
	report := scanReport{
		GeneratedAt: 1700000000,
		Candidates: []candidate{
			{Address: addrA, Outpoint: "coveredtx:1", TxID: "coveredtx", Vout: 1, Amount: 100, BlockTime: 1700000000},
			{Address: addrA, Outpoint: "opentx:2", TxID: "opentx", Vout: 2, Amount: 200, BlockTime: 1700000001},
		},
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	inFile := filepath.Join(t.TempDir(), "candidates.json")
	if err := os.WriteFile(inFile, data, 0644); err != nil {
		t.Fatalf("write scan file: %v", err)
	}
	// indexer recorded "coveredtx:1" since the scan
	if err := env.spendStore.Set([]byte(addrA), []byte(",coveredtx:1@1700000100@1Indexer")); err != nil {
		t.Fatalf("seed covered spend: %v", err)
	}

	node := &fakeNode{spent: map[string]bool{"coveredtx:1": true, "opentx:2": true}}
	params := config.AutoConfigure(config.SystemResources{CPUCores: 1, MemoryGB: 2, ShardCount: 1, HighPerf: false})
	runApply(env.spendStore, env.metaStore, params, env.dataDir, 1, node, inFile, []string{addrA}, markerDefault, 2, false)

	raw, err := env.spendStore.Get([]byte(addrA))
	if err != nil {
		t.Fatalf("read spend row: %v", err)
	}
	set := loadSpendSet(raw)
	if _, ok := set["opentx:2"]; !ok {
		t.Fatalf("expected opentx:2 written, got %q", string(raw))
	}
	// only ONE coveredtx:1 record (the indexer's); no duplicate marker record
	count := 0
	for _, seg := range splitSegments(raw) {
		if seg != "" && (len(seg) > 10 && seg[:10] == "coveredtx:") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 coveredtx record, got %d in %q", count, string(raw))
	}
}

func splitSegments(raw []byte) []string {
	var out []string
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i == len(raw) || raw[i] == ',' {
			if i > start {
				out = append(out, string(raw[start:i]))
			}
			start = i + 1
		}
	}
	return out
}
