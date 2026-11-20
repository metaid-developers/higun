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
	params       config.IndexerParams
	closed       bool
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
	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, 1)
	if err != nil {
		t.Fatalf("open spend store: %v", err)
	}
	metaStore, err := storage.NewMetaStore(dataDir)
	if err != nil {
		t.Fatalf("open meta store: %v", err)
	}
	env := &repairTestEnv{addressStore: addressStore, spendStore: spendStore, metaStore: metaStore, dataDir: dataDir, params: params}
	t.Cleanup(func() { env.close() })
	return env
}

// close releases the test-owned store handles so the offline modes (dump /
// apply), which open their own handles on the same directory, do not hit the
// Pebble exclusive lock held by the current process. Idempotent.
func (env *repairTestEnv) close() {
	if env.closed {
		return
	}
	env.closed = true
	env.addressStore.Close()
	env.spendStore.Close()
	env.metaStore.Close()
}

// reopenSpendStore opens a fresh spend-store handle for verification after an
// offline mode ran.
func (env *repairTestEnv) reopenSpendStore() *storage.PebbleStore {
	spendStore, err := storage.NewPebbleStore(env.params, env.dataDir, storage.StoreTypeSpend, 1)
	if err != nil {
		return nil
	}
	return spendStore
}

const addrA = "1TestAddressAAAAAAAAAAAAAAAAAAAAAAAAAA"
const publicAliased = "publictxid111111111111111111111111111111111111111111111111111111111"
const nodeAliased = "nodetxid11111111111111111111111111111111111111111111111111111111111"

func seedStandardCase(t *testing.T, env *repairTestEnv) {
	t.Helper()
	// income: spent (needs 补录), live (skip), aliased spent (needs 补录 via
	// alias resolution), unknown tx (anomaly skip), plus one covered entry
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
}

func TestDumpComputesPreCandidatesWithAliasResolution(t *testing.T) {
	env := newRepairTestEnv(t)
	seedStandardCase(t, env)
	env.close()

	outFile := filepath.Join(t.TempDir(), "dump.json")
	runDump(env.params, env.dataDir, 1, []string{addrA}, outFile)

	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	var dump dumpFile
	if err := json.Unmarshal(data, &dump); err != nil {
		t.Fatalf("parse dump: %v", err)
	}
	if len(dump.Addresses) != 1 {
		t.Fatalf("expected 1 address in dump, got %d", len(dump.Addresses))
	}
	ad := dump.Addresses[0]
	if ad.IncomeCount != 5 || ad.SpendKnown != 1 {
		t.Fatalf("expected income=5 spend=1, got %d/%d", ad.IncomeCount, ad.SpendKnown)
	}
	if len(ad.PreCands) != 4 {
		t.Fatalf("expected 4 pre-candidates (income minus covered), got %d", len(ad.PreCands))
	}
	byOut := map[string]candidate{}
	for _, c := range ad.PreCands {
		byOut[c.Outpoint] = c
	}
	c, ok := byOut[publicAliased+":0"]
	if !ok || c.NodeTxID != nodeAliased {
		t.Fatalf("expected aliased pre-candidate with node txid resolved, got %+v", c)
	}
	if _, ok := byOut["coveredtx:1"]; ok {
		t.Fatalf("expected covered outpoint excluded from pre-candidates")
	}
}

func TestScanValidatesDumpAgainstNode(t *testing.T) {
	env := newRepairTestEnv(t)
	seedStandardCase(t, env)
	env.close()

	dumpOut := filepath.Join(t.TempDir(), "dump.json")
	runDump(env.params, env.dataDir, 1, []string{addrA}, dumpOut)

	node := &fakeNode{
		spent:   map[string]bool{"spenttx:1": true, nodeAliased + ":0": true, "coveredtx:1": true, "opentx:2": true},
		live:    map[string]int64{"livetx:1": 300},
		unknown: map[string]bool{"unknowntx": true},
	}
	candOut := filepath.Join(t.TempDir(), "candidates.json")
	runScan(node, dumpOut, []string{addrA}, candOut, false)

	data, err := os.ReadFile(candOut)
	if err != nil {
		t.Fatalf("read scan report: %v", err)
	}
	var report scanReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("parse scan report: %v", err)
	}
	if len(report.Addresses) != 1 {
		t.Fatalf("expected 1 address stat, got %d", len(report.Addresses))
	}
	st := report.Addresses[0]
	if st.PreCands != 4 || st.Candidates != 2 || st.UnspentReal != 1 || st.Anomalies != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	got := map[string]candidate{}
	for _, c := range report.Candidates {
		got[c.Outpoint] = c
	}
	c1, ok := got["spenttx:1"]
	if !ok || c1.Amount != 700 || c1.BlockTime != 1700000000 {
		t.Fatalf("expected candidate spenttx:1 amount=700, got %+v", c1)
	}
	if c2, ok := got[publicAliased+":0"]; !ok || c2.Amount != 500 || c2.NodeTxID != nodeAliased {
		t.Fatalf("expected aliased candidate under public outpoint with node txid, got %+v", c2)
	}
}

func TestScanCountsRPCErrorsWithoutCandidates(t *testing.T) {
	env := newRepairTestEnv(t)
	if err := env.addressStore.Set([]byte(addrA), []byte("ethtx@1@111@1700000000")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	env.close()

	dumpOut := filepath.Join(t.TempDir(), "dump.json")
	runDump(env.params, env.dataDir, 1, []string{addrA}, dumpOut)

	node := &fakeNode{errs: map[string]error{"ethtx:1": errors.New("rpc timeout")}}
	candOut := filepath.Join(t.TempDir(), "candidates.json")
	runScan(node, dumpOut, []string{addrA}, candOut, false)

	data, err := os.ReadFile(candOut)
	if err != nil {
		t.Fatalf("read scan report: %v", err)
	}
	var report scanReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("parse scan report: %v", err)
	}
	if report.Addresses[0].RPCErrors != 1 || len(report.Candidates) != 0 {
		t.Fatalf("expected rpc_errors=1 candidates=0, got %+v / %d", report.Addresses[0], len(report.Candidates))
	}
}

func TestScanIncludeUnknownNetsPollutionRows(t *testing.T) {
	env := newRepairTestEnv(t)
	seedStandardCase(t, env)
	// The unknown tx must be alias-resolvable: with a missing alias the
	// public-form query proves nothing (version-10 txs are invisible to the
	// node under their public form) and the entry must be SKIPPED.
	if err := env.metaStore.Set([]byte("tx_alias:unknowntx"), []byte("unknownnodetx")); err != nil {
		t.Fatalf("seed unknown alias: %v", err)
	}
	env.close()

	dumpOut := filepath.Join(t.TempDir(), "dump.json")
	runDump(env.params, env.dataDir, 1, []string{addrA}, dumpOut)

	node := &fakeNode{
		spent:   map[string]bool{"spenttx:1": true, nodeAliased + ":0": true},
		live:    map[string]int64{"livetx:1": 300},
		unknown: map[string]bool{"unknownnodetx": true},
	}
	candOut := filepath.Join(t.TempDir(), "candidates.json")
	runScan(node, dumpOut, []string{addrA}, candOut, true)

	data, err := os.ReadFile(candOut)
	if err != nil {
		t.Fatalf("read scan report: %v", err)
	}
	var report scanReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("parse scan report: %v", err)
	}
	if report.Addresses[0].Anomalies != 1 {
		t.Fatalf("expected 1 tx-unknown counted, got %+v", report.Addresses[0])
	}
	got := map[string]candidate{}
	for _, c := range report.Candidates {
		got[c.Outpoint] = c
	}
	u, ok := got["unknowntx:1"]
	if !ok || u.Kind != kindTxUnknown || u.NodeTxID != "unknownnodetx" {
		t.Fatalf("expected tx_unknown candidate resolved via alias, got %+v", u)
	}
	if s, ok := got["spenttx:1"]; !ok || s.Kind != kindSpent {
		t.Fatalf("expected spent candidate, got %+v", s)
	}
}

// Without an alias entry the public-form query cannot prove spentness —
// version-10 txs are invisible to the node under their public form — so
// include-unknown must NOT net alias-missing entries.
func TestScanIncludeUnknownSkipsAliasMissingEntries(t *testing.T) {
	env := newRepairTestEnv(t)
	seedStandardCase(t, env)
	env.close()

	dumpOut := filepath.Join(t.TempDir(), "dump.json")
	runDump(env.params, env.dataDir, 1, []string{addrA}, dumpOut)

	node := &fakeNode{
		spent:   map[string]bool{"spenttx:1": true, nodeAliased + ":0": true},
		live:    map[string]int64{"livetx:1": 300},
		unknown: map[string]bool{"unknowntx": true},
	}
	candOut := filepath.Join(t.TempDir(), "candidates.json")
	runScan(node, dumpOut, []string{addrA}, candOut, true)

	data, err := os.ReadFile(candOut)
	if err != nil {
		t.Fatalf("read scan report: %v", err)
	}
	var report scanReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("parse scan report: %v", err)
	}
	for _, c := range report.Candidates {
		if c.Outpoint == "unknowntx:1" {
			t.Fatalf("alias-missing tx_unknown must not be netted, got %+v", c)
		}
	}
	if report.Addresses[0].Candidates != 2 { // spenttx:1 + aliased spent; unknowntx skipped
		t.Fatalf("expected 2 candidates (unknown skipped), got %+v", report.Addresses[0])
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
		existing,                           // identical segment already present
		"newtx:1@1700000001@1OtherSpender", // same outpoint, different spender
	}
	added, err := writeSpendRecords(env.spendStore, map[string][]string{addrA: records}, false)
	if err != nil {
		t.Fatalf("writeSpendRecords: %v", err)
	}
	if added != 2 {
		t.Fatalf("expected 2 added (new marker + differing spender segment), got %d", added)
	}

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
			{Address: addrA, Outpoint: "coveredtx:1", TxID: "coveredtx", NodeTxID: "coveredtx", Vout: 1, Amount: 100, BlockTime: 1700000000},
			{Address: addrA, Outpoint: "opentx:2", TxID: "opentx", NodeTxID: "opentx", Vout: 2, Amount: 200, BlockTime: 1700000001},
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
	env.close()

	node := &fakeNode{spent: map[string]bool{"coveredtx:1": true, "opentx:2": true}}
	runApply(env.params, env.dataDir, 1, node, inFile, []string{addrA}, markerDefault, 2, false)

	verifier := env.reopenSpendStore()
	if verifier == nil {
		t.Fatalf("reopen spend store")
	}
	raw, err := verifier.Get([]byte(addrA))
	if err != nil {
		t.Fatalf("read spend row: %v", err)
	}
	set := loadSpendSet(raw)
	if _, ok := set["opentx:2"]; !ok {
		t.Fatalf("expected opentx:2 written, got %q", string(raw))
	}
	// only ONE coveredtx:1 record (the indexer's); no duplicate marker record
	count := 0
	for _, seg := range stringsSplitSegments(string(raw)) {
		if len(seg) > 10 && seg[:10] == "coveredtx:" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 coveredtx record, got %d in %q", count, string(raw))
	}
}

func stringsSplitSegments(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}
