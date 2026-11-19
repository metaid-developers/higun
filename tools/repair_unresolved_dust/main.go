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
// Modes:
//
//	scan (online, read-only)  — enumerate candidates per address, verifying
//	                            each against the node, write -out JSON. Safe
//	                            while the indexer is up; requests rate-limited.
//	apply (offline)           — consume the scan file, spot-verify, write the
//	                            spend records and clear balance rows. Run with
//	                            the indexer STOPPED (whole-row read-modify-write
//	                            races live indexing otherwise).
//
// Node methods: gettxout (spentness; null result = spent) and
// getrawtransaction (distinguishes "spent" from "tx unknown" — unknown txs
// are reported as anomalies and skipped, never written). MVC public txids are
// resolved to node txids via the tx_alias meta map before every call.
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

// candidate is one income entry the node reports as spent but the local spend
// row does not cover. Amount/BlockTime come from the income segment; the
// spend record written on apply is "outpoint@blockTime@marker".
type candidate struct {
	Address   string `json:"address"`
	Outpoint  string `json:"outpoint"` // public txid form, matches income rows
	TxID      string `json:"tx_id"`
	Vout      int    `json:"vout"`
	Amount    int64  `json:"amount_satoshi"`
	BlockTime int64  `json:"block_time"`
}

type scanReport struct {
	GeneratedAt int64             `json:"generated_at"`
	Addresses   []addressScanStat `json:"addresses"`
	Candidates  []candidate       `json:"candidates"`
}

type addressScanStat struct {
	Address     string `json:"address"`
	IncomeCount int    `json:"income_count"`
	SpentKnown  int    `json:"spent_known"`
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

type scanResult struct {
	stats     addressScanStat
	cands     []candidate
	anomalies []scanAnomaly
}

// nodeClient is the spentness oracle (gettxout + getrawtransaction), with MVC
// public->node txid alias resolution handled by the caller.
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
		rps = 50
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
		addresses  = flag.String("addresses", "", "comma-separated addresses to repair")
		dataDir    = flag.String("data-dir", "data", "Pebble data directory")
		shardCount = flag.Int("shards", 4, "Pebble shard count (must match the indexer config)")
		cpuCores   = flag.Int("cpu", 1, "CPU cores for storage tuning")
		memoryGB   = flag.Int("memory", 2, "memory GB for storage tuning")
		mode       = flag.String("mode", "scan", "scan (online, read-only) | apply (offline, indexer stopped)")
		outFile    = flag.String("out", "candidates.json", "scan output file")
		inFile     = flag.String("in", "candidates.json", "apply input file")
		rpcHost    = flag.String("rpc-host", "172.31.168.214", "node RPC host")
		rpcPort    = flag.String("rpc-port", "9882", "node RPC port")
		rpcUser    = flag.String("rpc-user", "", "node RPC user")
		rpcPass    = flag.String("rpc-pass", "", "node RPC password")
		rps        = flag.Int("rps", 50, "max node RPC requests per second")
		marker     = flag.String("marker", markerDefault, "spender marker written into spend records")
		verifyLim  = flag.Int("verify-limit", 3, "spot-verify first N candidates per address on apply")
		dryRun     = flag.Bool("dry-run", false, "apply: report what would be written without writing")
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

	addressStore, err := storage.NewPebbleStore(params, *dataDir, storage.StoreTypeIncome, *shardCount)
	if err != nil {
		log.Fatalf("open income store: %v", err)
	}
	defer addressStore.Close()
	spendStore, err := storage.NewPebbleStore(params, *dataDir, storage.StoreTypeSpend, *shardCount)
	if err != nil {
		log.Fatalf("open spend store: %v", err)
	}
	defer spendStore.Close()
	metaStore, err := storage.NewMetaStore(*dataDir)
	if err != nil {
		log.Fatalf("open meta store: %v", err)
	}
	defer metaStore.Close()

	node := newRPCNodeClient(*rpcHost, *rpcPort, *rpcUser, *rpcPass, *rps)
	targets := splitAddresses(*addresses)

	switch *mode {
	case "scan":
		report := runScan(addressStore, spendStore, metaStore, node, targets)
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			log.Fatalf("marshal scan report: %v", err)
		}
		if err := os.WriteFile(*outFile, data, 0644); err != nil {
			log.Fatalf("write scan report: %v", err)
		}
		for _, st := range report.Addresses {
			log.Printf("scan %s: income=%d known_spent=%d real_unspent=%d candidates=%d anomalies=%d rpc_errors=%d",
				st.Address, st.IncomeCount, st.SpentKnown, st.UnspentReal, st.Candidates, st.Anomalies, st.RPCErrors)
		}
		log.Printf("scan complete: %d candidates -> %s", len(report.Candidates), *outFile)
	case "apply":
		runApply(spendStore, metaStore, params, *dataDir, *shardCount, node, *inFile, targets, *marker, *verifyLim, *dryRun)
	default:
		log.Fatalf("unknown -mode %q (scan|apply)", *mode)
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
	raw, err := metaStore.Get([]byte("tx_alias:" + strings.ToLower(strings.TrimSpace(publicTxID))))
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

// scanAddress enumerates candidates for one address against the node.
func scanAddress(node nodeClient, metaStore *storage.MetaStore, incomeRaw, spendRaw []byte, address string) scanResult {
	res := scanResult{stats: addressScanStat{Address: address}}
	entries, incomeCount := loadIncomeRow(incomeRaw)
	res.stats.IncomeCount = incomeCount
	spendSet := loadSpendSet(spendRaw)
	res.stats.SpentKnown = len(spendSet)

	for _, outpoint := range sortedKeys(entries) {
		entry := entries[outpoint]
		if _, covered := spendSet[outpoint]; covered {
			continue
		}
		found, txKnown, nodeValue, err := node.utxoSpent(resolveAlias(metaStore, entry.txID), entry.vout)
		if err != nil {
			res.stats.RPCErrors++
			if res.stats.RPCErrors <= 5 || res.stats.RPCErrors%100 == 0 {
				log.Printf("%s: rpc error for %s: %v", address, outpoint, err)
			}
			continue
		}
		if found {
			res.stats.UnspentReal++
			if nodeValue != entry.amount {
				res.anomalies = append(res.anomalies, scanAnomaly{Address: address, Outpoint: outpoint,
					Reason: fmt.Sprintf("live utxo amount mismatch: history=%d node=%d", entry.amount, nodeValue)})
			}
			continue
		}
		if !txKnown {
			res.stats.Anomalies++
			res.anomalies = append(res.anomalies, scanAnomaly{Address: address, Outpoint: outpoint,
				Reason: "tx unknown to node; not provably spent, skipped"})
			continue
		}
		res.stats.Candidates++
		res.cands = append(res.cands, candidate{
			Address: address, Outpoint: outpoint, TxID: entry.txID, Vout: entry.vout,
			Amount: entry.amount, BlockTime: entry.blockTime,
		})
	}
	return res
}

func runScan(addressStore, spendStore *storage.PebbleStore, metaStore *storage.MetaStore, node nodeClient, targets []string) *scanReport {
	report := &scanReport{GeneratedAt: time.Now().Unix()}
	for _, addr := range targets {
		incomeRaw, err := addressStore.Get([]byte(addr))
		if errors.Is(err, storage.ErrNotFound) {
			log.Printf("scan %s: no income row, skipping", addr)
			continue
		} else if err != nil {
			log.Fatalf("read income row for %s: %v", addr, err)
		}
		spendRaw, err := spendStore.Get([]byte(addr))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			log.Fatalf("read spend row for %s: %v", addr, err)
		}
		res := scanAddress(node, metaStore, incomeRaw, spendRaw, addr)
		report.Addresses = append(report.Addresses, res.stats)
		report.Candidates = append(report.Candidates, res.cands...)
		for _, a := range res.anomalies {
			log.Printf("anomaly %s %s: %s", a.Address, a.Outpoint, a.Reason)
		}
	}
	return report
}

// runApply writes the marker spend records from the scan file and clears the
// tracked balance rows. The indexer MUST be stopped: the whole-row read-
// modify-write races live indexing otherwise.
func runApply(spendStore *storage.PebbleStore, metaStore *storage.MetaStore, params config.IndexerParams, dataDir string, shardCount int, node nodeClient, inFile string, targets []string, marker string, verifyLimit int, dryRun bool) {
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
			found, _, _, err := node.utxoSpent(resolveAlias(metaStore, c.TxID), c.Vout)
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
