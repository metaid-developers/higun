// repair_unresolved_dust repairs confirmed phantom balances caused by spends
// whose records were never written (the unresolved-spend backlog): the income
// row still counts UTXOs the node considers spent, so /balance (history
// netting) overstates the balance while /utxos (node-validated) is correct.
//
// Per-address repair = 补录 a spend record for every income entry the node
// reports as spent but the spend row does not cover, then clear the tracked
// balance row so /balance recomputes from history. Spender txids are unknown
// for these entries (that is why the spend was unresolved), so records carry
// the marker spender -marker (default "unresolved-repair") instead of a
// per-outpoint full-chain scan; income history stays intact and a later
// verified record can supersede the marker.
//
// The Pebble stores are exclusively locked by the running indexer, so the
// tool works in three phases with only two short offline windows:
//
//	dump  (offline, indexer stopped, ~1min) — reads the income/spend rows of
//	       the target addresses, computes pre-candidates (income entries not
//	       covered by the spend row) and resolves MVC public->node txids via
//	       the tx_alias meta map. Writes dump.json. No node RPC.
//	scan  (online, read-only, hours)        — validates every pre-candidate
//	       against the node (gettxout null + getrawtransaction existence
//	       check separates "spent" from "tx unknown"; unknown txs are
//	       anomalies, never written). Writes candidates.json. Rate-limited.
//	undo  (offline, indexer stopped, ~1min) — exact inverse of an apply:
//	        removes the marker segments recorded for the candidates.
//	apply (offline, indexer stopped, ~1min) — consumes candidates.json,
//	       spot-verifies against the node, writes marker spender records
//	       (outpoint@blockTime@marker), skips candidates the indexer covered
//	       since the scan, and clears the tracked balance rows.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

const markerDefault = "unresolved-repair"
const aliasPrefix = "tx_alias:"

// candidate is one income entry the node reports as spent but the local spend
// row does not cover. Outpoint keeps the public txid form (matching income
// rows); NodeTxID is the alias-resolved form for node RPCs.
type candidate struct {
	Address   string `json:"address"`
	Outpoint  string `json:"outpoint"` // public txid form, matches income rows
	TxID      string `json:"tx_id"`
	NodeTxID  string `json:"node_tx_id"`
	Vout      int    `json:"vout"`
	Amount    int64  `json:"amount_satoshi"`
	BlockTime int64  `json:"block_time"`
	// Kind "spent" = the node's UTXO set reports the outpoint spent (spender
	// unknown). Kind "tx_unknown" = the node also cannot serve the
	// transaction via getrawtransaction — either a garbage income row or a
	// real historical tx outside the node's txindex coverage (verified on
	// prod: the txid exists in its original block, gettxout still reports it
	// spent). Either way gettxout null proves the outpoint is not in the
	// spendable UTXO set, so netting it out with a marker record is
	// numerically safe.
	Kind string `json:"kind"`
}

const (
	kindSpent     = "spent"
	kindTxUnknown = "tx_unknown"
)

type addressDump struct {
	Address      string      `json:"address"`
	IncomeCount  int         `json:"income_count"`
	SpendKnown   int         `json:"spend_known"`
	PreCands     []candidate `json:"pre_candidates"`
	AnomaliesLoc []string    `json:"anomalies_local"`
}

type dumpFile struct {
	GeneratedAt int64         `json:"generated_at"`
	Addresses   []addressDump `json:"addresses"`
}

type scanReport struct {
	GeneratedAt int64             `json:"generated_at"`
	SourceDump  string            `json:"source_dump"`
	Addresses   []addressScanStat `json:"addresses"`
	Candidates  []candidate       `json:"candidates"`
}

type addressScanStat struct {
	Address     string `json:"address"`
	PreCands    int    `json:"pre_candidates"`
	UnspentReal int    `json:"unspent_real"`
	Candidates  int    `json:"candidates"`
	Anomalies   int    `json:"anomalies"`
	RPCErrors   int    `json:"rpc_errors"`
}

type scanAnomaly struct {
	Address  string `json:"address"`
	Outpoint string `json:"outpoint"`
	Reason   string `json:"reason"`
}

// nodeClient is the spentness oracle (gettxout + getrawtransaction).
type nodeClient interface {
	// utxoSpent reports whether the outpoint is spent on the current node
	// UTXO set. found=false with txKnown=true means spent; found=false with
	// txKnown=false means the tx is unknown (anomaly, not proof of spend).
	utxoSpent(txID string, vout int) (found bool, txKnown bool, nodeValue int64, err error)
}

type rpcNodeClient struct {
	httpURL  string
	user     string
	password string
	tokens   chan struct{}
}

func newRPCNodeClient(host, port, user, password string, rps int) *rpcNodeClient {
	c := &rpcNodeClient{
		httpURL:  fmt.Sprintf("http://%s:%s", host, port),
		user:     user,
		password: password,
		tokens:   make(chan struct{}, 1),
	}
	if rps <= 0 {
		rps = 100
	}
	go func() {
		t := time.NewTicker(time.Second / time.Duration(rps))
		defer t.Stop()
		for range t.C {
			select {
			case c.tokens <- struct{}{}:
			default:
			}
		}
	}()
	return c
}

func (c *rpcNodeClient) call(method string, params []interface{}) (json.RawMessage, error) {
	<-c.tokens
	body, err := json.Marshal(map[string]interface{}{"jsonrpc": "1.0", "id": "repair", "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, c.httpURL, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(c.user, c.password)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("decode rpc response: %w", err)
	}
	if envelope.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", envelope.Error.Code, envelope.Error.Message)
	}
	return envelope.Result, nil
}

func (c *rpcNodeClient) utxoSpent(txID string, vout int) (bool, bool, int64, error) {
	res, err := c.call("gettxout", []interface{}{txID, vout})
	if err != nil {
		return false, false, 0, err
	}
	// result null => spent (or unknown; resolved by getrawtransaction below)
	if len(res) == 0 || string(res) == "null" {
		raw, err := c.call("getrawtransaction", []interface{}{txID, 1})
		if err != nil {
			if isTxUnknownRPCError(err) {
				return false, false, 0, nil
			}
			return false, false, 0, err
		}
		var tx struct {
			TxID string `json:"txid"`
			Vout []struct {
				N int `json:"n"`
			} `json:"vout"`
		}
		if err := json.Unmarshal(raw, &tx); err != nil {
			return false, false, 0, fmt.Errorf("decode getrawtransaction: %w", err)
		}
		if tx.TxID == "" {
			return false, false, 0, nil // unknown tx
		}
		for _, vo := range tx.Vout {
			if vo.N == vout {
				return false, true, 0, nil // tx and vout exist, gettxout null => spent
			}
		}
		return false, false, 0, nil // vout missing from the tx itself
	}
	var out struct {
		Value json.Number `json:"value"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return false, false, 0, fmt.Errorf("decode gettxout: %w", err)
	}
	sat, err := rpcAmountToSatoshi(string(out.Value))
	if err != nil {
		return false, false, 0, fmt.Errorf("parse gettxout value: %w", err)
	}
	return true, true, sat, nil
}

func isTxUnknownRPCError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "-5") || strings.Contains(msg, "no information") ||
		strings.Contains(msg, "not found") || strings.Contains(msg, "no such")
}

func rpcAmountToSatoshi(decimal string) (int64, error) {
	f, err := strconv.ParseFloat(decimal, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid decimal %q", decimal)
	}
	scaled := f * 1e8
	if scaled != float64(int64(scaled)) {
		return 0, fmt.Errorf("decimal %q overflows int64 satoshis", decimal)
	}
	return int64(scaled), nil
}

func main() {
	var (
		addresses      = flag.String("addresses", "", "comma-separated addresses to repair")
		dataDir        = flag.String("data-dir", "data", "Pebble data directory")
		shardCount     = flag.Int("shards", 4, "Pebble shard count (must match the indexer config)")
		cpuCores       = flag.Int("cpu", 1, "CPU cores for storage tuning")
		memoryGB       = flag.Int("memory", 2, "memory GB for storage tuning")
		mode           = flag.String("mode", "dump", "dump (offline, indexer stopped) | scan (online, read-only) | apply (offline, indexer stopped)")
		outFile        = flag.String("out", "", "dump/scan output file")
		inFile         = flag.String("in", "", "scan/apply input file")
		rpcHost        = flag.String("rpc-host", "172.31.168.214", "node RPC host")
		rpcPort        = flag.String("rpc-port", "9882", "node RPC port")
		rpcUser        = flag.String("rpc-user", "", "node RPC user")
		rpcPass        = flag.String("rpc-pass", "", "node RPC password")
		rps            = flag.Int("rps", 100, "max node RPC requests per second")
		marker         = flag.String("marker", markerDefault, "spender marker written into spend records")
		verifyLim      = flag.Int("verify-limit", 3, "spot-verify first N candidates per address on apply")
		includeUnknown = flag.Bool("include-unknown", false, "scan: also net out pre-candidates whose tx the node cannot serve (spent per gettxout but getrawtransaction fails — txindex-incomplete historical txs or garbage rows; provably not live UTXOs)")
		dryRun         = flag.Bool("dry-run", false, "apply: report what would be written without writing")
	)
	flag.Parse()

	if *addresses == "" {
		log.Fatalf("-addresses is required")
	}
	cfg := &config.Config{
		Chain: config.ChainMVC, Network: "mainnet", DataDir: *dataDir,
		ShardCount: *shardCount, CPUCores: *cpuCores, MemoryGB: *memoryGB,
	}
	config.GlobalConfig = cfg
	params := config.AutoConfigure(config.SystemResources{
		CPUCores: *cpuCores, MemoryGB: *memoryGB, ShardCount: *shardCount, HighPerf: false,
	})
	targets := splitAddresses(*addresses)

	switch *mode {
	case "dump":
		if *outFile == "" {
			*outFile = "dump.json"
		}
		runDump(params, *dataDir, *shardCount, targets, *outFile)
	case "scan":
		if *inFile == "" {
			*inFile = "dump.json"
		}
		if *outFile == "" {
			*outFile = "candidates.json"
		}
		if *rpcUser == "" || *rpcPass == "" {
			log.Fatalf("-rpc-user/-rpc-pass are required")
		}
		node := newRPCNodeClient(*rpcHost, *rpcPort, *rpcUser, *rpcPass, *rps)
		runScan(node, *inFile, targets, *outFile, *includeUnknown)
	case "undo":
		if *inFile == "" {
			*inFile = "candidates.json"
		}
		runUndo(params, *dataDir, *shardCount, *inFile, targets, *marker, *dryRun)
	case "apply":
		if *inFile == "" {
			*inFile = "candidates.json"
		}
		if *rpcUser == "" || *rpcPass == "" {
			log.Fatalf("-rpc-user/-rpc-pass are required")
		}
		node := newRPCNodeClient(*rpcHost, *rpcPort, *rpcUser, *rpcPass, *rps)
		runApply(params, *dataDir, *shardCount, node, *inFile, targets, *marker, *verifyLim, *dryRun)
	default:
		log.Fatalf("unknown -mode %q (dump|scan|apply)", *mode)
	}
}

func splitAddresses(s string) []string {
	out := []string{}
	for _, a := range strings.Split(s, ",") {
		a = strings.TrimSpace(a)
		if a != "" {
			out = append(out, a)
		}
	}
	return out
}

// resolveAlias maps an MVC public txid to its node txid via the tx_alias meta
// map; unknown (non-aliased) txids pass through unchanged.
func resolveAlias(metaStore *storage.MetaStore, publicTxID string) string {
	raw, err := metaStore.Get([]byte(aliasPrefix + strings.ToLower(strings.TrimSpace(publicTxID))))
	if err != nil || len(raw) == 0 {
		return publicTxID
	}
	return string(raw)
}

type incomeEntry struct {
	outpoint  string
	txID      string
	vout      int
	amount    int64
	blockTime int64
}

// loadIncomeRow parses the income row ("txid@vout@amount@blockTime,...")
// into outpoint-keyed entries, deduped by outpoint.
func loadIncomeRow(raw []byte) (map[string]incomeEntry, int) {
	entries := make(map[string]incomeEntry)
	total := 0
	for _, seg := range strings.Split(string(raw), ",") {
		if seg == "" {
			continue
		}
		fields := strings.Split(seg, "@")
		if len(fields) < 3 {
			continue
		}
		total++
		vout, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		amount, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			continue
		}
		var bt int64
		if len(fields) >= 4 {
			bt, _ = strconv.ParseInt(fields[3], 10, 64)
		}
		outpoint := fields[0] + ":" + fields[1]
		if _, dup := entries[outpoint]; dup {
			continue
		}
		entries[outpoint] = incomeEntry{outpoint: outpoint, txID: fields[0], vout: vout, amount: amount, blockTime: bt}
	}
	return entries, total
}

// loadSpendSet returns the outpoints already covered by the spend row.
func loadSpendSet(raw []byte) map[string]struct{} {
	set := make(map[string]struct{})
	for _, seg := range strings.Split(string(raw), ",") {
		if seg == "" {
			continue
		}
		fields := strings.Split(seg, "@")
		if len(fields) >= 1 && fields[0] != "" {
			set[fields[0]] = struct{}{}
		}
	}
	return set
}

// runDump (offline) reads the target rows, computes pre-candidates (income
// entries not covered by the spend row) and resolves aliases. No node RPC.
func runDump(params config.IndexerParams, dataDir string, shardCount int, targets []string, outFile string) {
	addressStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeIncome, shardCount)
	if err != nil {
		log.Fatalf("open income store: %v", err)
	}
	defer addressStore.Close()
	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, shardCount)
	if err != nil {
		log.Fatalf("open spend store: %v", err)
	}
	defer spendStore.Close()
	metaStore, err := storage.NewMetaStore(dataDir)
	if err != nil {
		log.Fatalf("open meta store: %v", err)
	}
	defer metaStore.Close()

	dump := &dumpFile{GeneratedAt: time.Now().Unix()}
	for _, addr := range targets {
		incomeRaw, err := addressStore.Get([]byte(addr))
		if errors.Is(err, storage.ErrNotFound) {
			log.Printf("dump %s: no income row, skipping", addr)
			continue
		} else if err != nil {
			log.Fatalf("read income row for %s: %v", addr, err)
		}
		spendRaw, err := spendStore.Get([]byte(addr))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			log.Fatalf("read spend row for %s: %v", addr, err)
		}
		entries, incomeCount := loadIncomeRow(incomeRaw)
		spendSet := loadSpendSet(spendRaw)

		ad := addressDump{Address: addr, IncomeCount: incomeCount, SpendKnown: len(spendSet)}
		for _, outpoint := range sortedKeys(entries) {
			entry := entries[outpoint]
			if _, covered := spendSet[outpoint]; covered {
				continue
			}
			ad.PreCands = append(ad.PreCands, candidate{
				Address: addr, Outpoint: outpoint, TxID: entry.txID,
				NodeTxID: resolveAlias(metaStore, entry.txID),
				Vout:     entry.vout, Amount: entry.amount, BlockTime: entry.blockTime,
			})
		}
		log.Printf("dump %s: income=%d spend_known=%d pre_candidates=%d", addr, incomeCount, len(spendSet), len(ad.PreCands))
		dump.Addresses = append(dump.Addresses, ad)
	}

	data, err := json.MarshalIndent(dump, "", "  ")
	if err != nil {
		log.Fatalf("marshal dump: %v", err)
	}
	if err := os.WriteFile(outFile, data, 0644); err != nil {
		log.Fatalf("write dump: %v", err)
	}
	total := 0
	for _, ad := range dump.Addresses {
		total += len(ad.PreCands)
	}
	log.Printf("dump complete: %d addresses, %d pre-candidates -> %s", len(dump.Addresses), total, outFile)
}

// runScan (online) validates pre-candidates from the dump against the node.
// No store access — safe while the indexer runs.
func runScan(node nodeClient, inFile string, targets []string, outFile string, includeUnknown bool) {
	data, err := os.ReadFile(inFile)
	if err != nil {
		log.Fatalf("read dump file: %v", err)
	}
	var dump dumpFile
	if err := json.Unmarshal(data, &dump); err != nil {
		log.Fatalf("parse dump file: %v", err)
	}

	want := make(map[string]struct{}, len(targets))
	for _, a := range targets {
		want[a] = struct{}{}
	}

	report := &scanReport{GeneratedAt: time.Now().Unix(), SourceDump: inFile}
	for _, ad := range dump.Addresses {
		if _, ok := want[ad.Address]; !ok {
			continue
		}
		st := addressScanStat{Address: ad.Address, PreCands: len(ad.PreCands)}
		var cands []candidate
		for i, pc := range ad.PreCands {
			found, txKnown, nodeValue, err := node.utxoSpent(pc.NodeTxID, pc.Vout)
			if err != nil {
				st.RPCErrors++
				if st.RPCErrors <= 5 || st.RPCErrors%200 == 0 {
					log.Printf("%s: rpc error for %s: %v", ad.Address, pc.Outpoint, err)
				}
				continue
			}
			if found {
				st.UnspentReal++
				if nodeValue != pc.Amount {
					log.Printf("anomaly %s %s: live utxo amount mismatch history=%d node=%d", ad.Address, pc.Outpoint, pc.Amount, nodeValue)
				}
				continue
			}
			if !txKnown {
				st.Anomalies++
				// Only net out when the queried form is the node's own txid
				// (alias resolved at dump time). When the alias is missing,
				// the query used the income row's public form — for MVC
				// version-10 txs the node does not know that form, so "null"
				// proves nothing and a LIVE utxo could be mis-netted.
				if includeUnknown && pc.NodeTxID != pc.TxID {
					unknown := pc
					unknown.Kind = kindTxUnknown
					st.Candidates++
					cands = append(cands, unknown)
					if st.Candidates%2000 == 0 {
						log.Printf("%s: progress %d/%d pre-candidates (candidates=%d unspent=%d unknown=%d rpcerr=%d)",
							ad.Address, i+1, len(ad.PreCands), st.Candidates, st.UnspentReal, st.Anomalies, st.RPCErrors)
					}
				} else {
					if st.Anomalies <= 10 || st.Anomalies%200 == 0 {
						log.Printf("anomaly %s %s: tx unknown to node; not provably spent, skipped", ad.Address, pc.Outpoint)
					}
				}
				continue
			}
			st.Candidates++
			spent := pc
			spent.Kind = kindSpent
			cands = append(cands, spent)
			if (i+1)%2000 == 0 {
				log.Printf("%s: progress %d/%d pre-candidates (candidates=%d unspent=%d anomalies=%d rpcerr=%d)",
					ad.Address, i+1, len(ad.PreCands), st.Candidates, st.UnspentReal, st.Anomalies, st.RPCErrors)
			}
		}
		report.Addresses = append(report.Addresses, st)
		report.Candidates = append(report.Candidates, cands...)
		log.Printf("scan %s: pre=%d candidates=%d unspent_real=%d anomalies=%d rpc_errors=%d",
			ad.Address, st.PreCands, st.Candidates, st.UnspentReal, st.Anomalies, st.RPCErrors)
	}

	out, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		log.Fatalf("marshal scan report: %v", err)
	}
	if err := os.WriteFile(outFile, out, 0644); err != nil {
		log.Fatalf("write scan report: %v", err)
	}
	log.Printf("scan complete: %d candidates -> %s", len(report.Candidates), outFile)
}

// runApply (offline) writes the marker spend records from the scan file and
// clears the tracked balance rows. The indexer MUST be stopped: the whole-row
// read-modify-write races live indexing otherwise.
func runApply(params config.IndexerParams, dataDir string, shardCount int, node nodeClient, inFile string, targets []string, marker string, verifyLimit int, dryRun bool) {
	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, shardCount)
	if err != nil {
		log.Fatalf("open spend store: %v", err)
	}
	defer spendStore.Close()

	scanData, err := os.ReadFile(inFile)
	if err != nil {
		log.Fatalf("read scan file: %v", err)
	}
	var report scanReport
	if err := json.Unmarshal(scanData, &report); err != nil {
		log.Fatalf("parse scan file: %v", err)
	}

	want := make(map[string]struct{}, len(targets))
	for _, a := range targets {
		want[a] = struct{}{}
	}
	byAddress := make(map[string][]candidate)
	for _, c := range report.Candidates {
		if _, ok := want[c.Address]; !ok {
			continue
		}
		byAddress[c.Address] = append(byAddress[c.Address], c)
	}

	repaired := make(map[string][]string, len(byAddress))
	for _, addr := range sortedCandidateKeys(byAddress) {
		cands := byAddress[addr]
		spendRaw, err := spendStore.Get([]byte(addr))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			log.Fatalf("read spend row for %s: %v", addr, err)
		}
		current := loadSpendSet(spendRaw)

		// spot-verify the scan is not stale: a candidate the node now
		// reports as live unspent means the scan file predates changes and
		// must not be written.
		stale := false
		limit := verifyLimit
		if limit > len(cands) {
			limit = len(cands)
		}
		for _, c := range cands[:limit] {
			found, _, _, err := node.utxoSpent(c.NodeTxID, c.Vout)
			if err != nil {
				log.Printf("%s: spot-verify rpc error for %s: %v", addr, c.Outpoint, err)
				continue
			}
			if found {
				log.Printf("%s: candidate %s is LIVE on node now — scan file stale, aborting address", addr, c.Outpoint)
				stale = true
				break
			}
		}
		if stale {
			continue
		}

		records := make([]string, 0, len(cands))
		skipped := 0
		for _, c := range cands {
			if _, covered := current[c.Outpoint]; covered {
				skipped++ // indexer recorded the spend since the scan
				continue
			}
			records = append(records, c.Outpoint+"@"+strconv.FormatInt(c.BlockTime, 10)+"@"+marker)
		}
		log.Printf("%s: %d candidates, %d already covered, %d to write", addr, len(cands), skipped, len(records))
		if len(records) > 0 {
			repaired[addr] = records
		}
	}

	added, err := writeSpendRecords(spendStore, repaired, dryRun)
	if err != nil {
		log.Fatalf("write spend records: %v", err)
	}
	if len(repaired) > 0 && !dryRun {
		if err := clearTrackedBalanceRows(params, dataDir, shardCount, repaired); err != nil {
			log.Fatalf("clear balance rows: %v", err)
		}
	}
	log.Printf("apply done: addresses=%d records_added=%d dry_run=%v", len(repaired), added, dryRun)
}

// runUndo removes exactly the marker segments recorded by a previous apply
// (the inverse operation): for every candidate outpoint, drop the
// "outpoint@blockTime@marker" segment from the spend row. Use when a repair
// pass netted entries that turn out to be live (e.g. a mis-classification
// under an unreliable spentness oracle).
func runUndo(params config.IndexerParams, dataDir string, shardCount int, inFile string, targets []string, marker string, dryRun bool) {
	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, shardCount)
	if err != nil {
		log.Fatalf("open spend store: %v", err)
	}
	defer spendStore.Close()

	data, err := os.ReadFile(inFile)
	if err != nil {
		log.Fatalf("read scan file: %v", err)
	}
	var report scanReport
	if err := json.Unmarshal(data, &report); err != nil {
		log.Fatalf("parse scan file: %v", err)
	}
	want := make(map[string]struct{}, len(targets))
	for _, a := range targets {
		want[a] = struct{}{}
	}
	byAddress := make(map[string][]string)
	for _, c := range report.Candidates {
		if _, ok := want[c.Address]; !ok {
			continue
		}
		seg := c.Outpoint + "@" + strconv.FormatInt(c.BlockTime, 10) + "@" + marker
		byAddress[c.Address] = append(byAddress[c.Address], seg)
	}
	removed := 0
	for _, addr := range sortedKeys(byAddress) {
		segs := byAddress[addr]
		existing, err := spendStore.Get([]byte(addr))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			log.Fatalf("read spend row for %s: %v", addr, err)
		}
		current := make([]string, 0, len(existing)/40)
		removedSet := make(map[string]struct{}, len(segs))
		for _, seg := range segs {
			removedSet[seg] = struct{}{}
		}
		for _, seg := range strings.Split(string(existing), ",") {
			if seg == "" {
				continue
			}
			if _, hit := removedSet[seg]; hit {
				removed++
				continue
			}
			current = append(current, seg)
		}
		if dryRun {
			log.Printf("%s: would remove %d marker segments (row %d -> %d)", addr, len(segs)-(len(existing)-len(current)), len(existing), len(current))
			continue
		}
		if len(current) == 0 {
			if err := spendStore.Delete([]byte(addr)); err != nil {
				log.Fatalf("delete empty spend row for %s: %v", addr, err)
			}
			log.Printf("%s: spend row emptied by undo", addr)
			removed += len(segs)
			continue
		}
		slices.Sort(current)
		if err := spendStore.Set([]byte(addr), []byte(","+strings.Join(current, ","))); err != nil {
			log.Fatalf("write spend row for %s: %v", addr, err)
		}
		log.Printf("%s: removed %d marker segments (row -> %d)", addr, len(segs)-(len(existing)-len(current)), len(current))
	}
	log.Printf("undo done: removed=%d dry_run=%v", removed, dryRun)
}

// writeSpendRecords merges marker records into the spend rows, sorted with
// the leading-comma row format (same as fix_spend_batch), idempotent by
// exact-segment dedup.
func writeSpendRecords(spendStore *storage.PebbleStore, byAddress map[string][]string, dryRun bool) (int, error) {
	total := 0
	for _, addr := range sortedKeys(byAddress) {
		records := byAddress[addr]
		existing, err := spendStore.Get([]byte(addr))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return total, fmt.Errorf("read spend store for %s: %w", addr, err)
		}
		current := make([]string, 0, len(records)+len(existing)/40)
		seen := make(map[string]struct{}, len(records)+len(existing)/40)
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
			log.Printf("%s: records already present, nothing to write", addr)
			continue
		}
		if dryRun {
			log.Printf("%s: would add %d records (row %d -> %d)", addr, added, before, len(current))
			total += added
			continue
		}
		slices.Sort(current)
		if err := spendStore.Set([]byte(addr), []byte(","+strings.Join(current, ","))); err != nil {
			return total, fmt.Errorf("write spend store for %s: %w", addr, err)
		}
		log.Printf("%s: added %d spend records (row %d -> %d)", addr, added, before, len(current))
		total += added
	}
	return total, nil
}

// clearTrackedBalanceRows deletes the tracked balance row and rank entry for
// each repaired address so /balance and /rich-list recompute from the
// repaired stores (same as fix_spend_batch -clear-balance).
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

	for _, addr := range sortedKeys(byAddress) {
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
		if err := json.Unmarshal(raw, &row); err != nil {
			return fmt.Errorf("parse balance row for %s: %w", addr, err)
		}
		if err := balanceStore.Delete([]byte(addr)); err != nil {
			return fmt.Errorf("delete balance row for %s: %w", addr, err)
		}
		if row.BalanceSatoshi > 0 {
			rankKey := fmt.Sprintf("%019d:%s", uint64(math.MaxInt64-row.BalanceSatoshi), addr)
			if err := rankStore.Delete([]byte(rankKey)); err != nil {
				return fmt.Errorf("delete rank entry for %s: %w", addr, err)
			}
		}
		log.Printf("%s: cleared tracked balance row (was %d sat / %d utxos)", addr, row.BalanceSatoshi, row.UTXOCount)
	}
	return nil
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedCandidateKeys(m map[string][]candidate) []string {
	return sortedKeys(m)
}
