package indexer

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/metaid/utxo_indexer/storage"
)

// MVC swap whitelist index (docs/swap-pool-data-requirements.md R4a).
//
// Confirmed store layout (one sharded PebbleStore, StoreTypeSwap):
//
//	p:<txid>:<vout>  ->  <scripthash>@<amount>@<height>
//	    outpoint metadata; routes spends to their scripthash and answers
//	    txid-mode queries. Set semantics (reindex replays overwrite).
//	i:<scripthash>   ->  ,<point>@<amount>@<height>@<scriptHex>,...
//	    income ledger rows, merge-appended (dedupMerger makes replays
//	    idempotent).
//	s:<scripthash>   ->  ,<point>@<spendTxid>@<height>,...
//	    spend ledger rows, merge-appended.
//
// Row heights are block heights; the mempool mirrors carry unix timestamps
// instead. scriptHex contains only hex characters, so '@' and ',' never
// appear inside a field.

const (
	swapPointKeyPrefix  = "p:"
	swapIncomeKeyPrefix = "i:"
	swapSpendKeyPrefix  = "s:"
)

var ErrSwapIndexDisabled = errors.New("swap index disabled: set swap_index_enabled and a whitelist in config.yaml")

// SetSwapStore enables the swap whitelist index. When unset, no swap rows
// are written or served.
func (i *UTXOIndexer) SetSwapStore(store *storage.PebbleStore) {
	i.swapStore = store
}

// swapIncomeUpdate carries one whitelist-matched output into the confirmed
// index. indexIncome accumulates these per batch.
type swapIncomeUpdate struct {
	Point     string // txid:vout
	ScriptHash string
	Amount    string
	Height    string
	ScriptHex string
}

// swapSpendUpdate carries one confirmed spend of a whitelisted output.
type swapSpendUpdate struct {
	Point      string
	ScriptHash string
	Spender    string
	Height     string
}

// accumulateSwapIncome appends one matched output to the batch maps and
// returns the mempool ledger keys that confirmation retires.
func accumulateSwapIncome(upd swapIncomeUpdate, pointRows, incomeRows map[string][]string) (incomeDelKey string) {
	pointRows[swapPointKeyPrefix+upd.Point] = append(pointRows[swapPointKeyPrefix+upd.Point],
		upd.ScriptHash+"@"+upd.Amount+"@"+upd.Height)
	incomeRows[swapIncomeKeyPrefix+upd.ScriptHash] = append(incomeRows[swapIncomeKeyPrefix+upd.ScriptHash],
		upd.Point+"@"+upd.Amount+"@"+upd.Height+"@"+upd.ScriptHex)
	return upd.ScriptHash + "_" + upd.Point
}

// accumulateSwapSpend appends one matched spend to the batch map and returns
// the mempool ledger key that confirmation retires.
func accumulateSwapSpend(upd swapSpendUpdate, spendRows map[string][]string) (spendDelKey string) {
	spendRows[swapSpendKeyPrefix+upd.ScriptHash] = append(spendRows[swapSpendKeyPrefix+upd.ScriptHash],
		upd.Point+"@"+upd.Spender+"@"+upd.Height)
	return upd.ScriptHash + "_" + upd.Point
}

// resolveSwapPoint returns the scripthash for a confirmed outpoint, or ""
// when the outpoint is not swap-whitelisted.
func (i *UTXOIndexer) resolveSwapPoint(point string) (scriptHash string) {
	if i.swapStore == nil {
		return ""
	}
	raw, err := i.swapStore.Get([]byte(swapPointKeyPrefix + point))
	if err != nil || len(raw) == 0 {
		return ""
	}
	// The dedup merger prefixes stored rows with a comma.
	parts := strings.SplitN(strings.TrimPrefix(string(raw), ","), "@", 2)
	if len(parts) < 2 || parts[0] == "" {
		return ""
	}
	return parts[0]
}

// resolveSwapPointsBatch bulk-resolves outpoints to scripthashes. Points
// without a p: row are absent from the result.
func (i *UTXOIndexer) resolveSwapPointsBatch(points []string, concurrency int) (map[string]string, error) {
	if i.swapStore == nil || len(points) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(points))
	for _, point := range points {
		keys = append(keys, swapPointKeyPrefix+point)
	}
	raw, err := i.swapStore.BulkQueryMapConcurrent(keys, concurrency)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		parts := strings.SplitN(strings.TrimPrefix(string(value), ","), "@", 2)
		if len(parts) < 2 || parts[0] == "" {
			continue
		}
		out[strings.TrimPrefix(key, swapPointKeyPrefix)] = parts[0]
	}
	return out, nil
}

// SwapUTXO is one whitelisted-script output in the /swap/utxos response.
// Confirmed rows carry Height; mempool rows carry Mempool=true. SpentBy is
// null while no spend record exists at any level.
type SwapUTXO struct {
	TxID      string  `json:"txid"`
	Vout      uint32  `json:"vout"`
	Satoshis  uint64  `json:"satoshis"`
	ScriptHex string  `json:"scriptHex"`
	Height    int64   `json:"height,omitempty"`
	Mempool   bool    `json:"mempool,omitempty"`
	SpentBy   *string `json:"spentBy"`
}

type swapLedgerRow struct {
	Point     string
	Satoshis  uint64
	Height    int64
	ScriptHex string
}

func parseSwapLedgerRow(row string) (swapLedgerRow, bool) {
	parts := strings.Split(row, "@")
	if len(parts) != 4 {
		return swapLedgerRow{}, false
	}
	amount, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return swapLedgerRow{}, false
	}
	height, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return swapLedgerRow{}, false
	}
	return swapLedgerRow{Point: parts[0], Satoshis: amount, Height: height, ScriptHex: parts[3]}, true
}

// GetSwapUTXOs serves /swap/utxos. scripthash selects the ledger (required
// except for txid-mode queries, where the point map resolves it); txid
// narrows to one transaction's outputs; includeSpent adds rows that already
// have a spend record (spentBy set); includeMempool merges the mempool
// ledgers, marking a confirmed row spentBy a pending spender.
func (i *UTXOIndexer) GetSwapUTXOs(scripthash, txid string, includeSpent, includeMempool bool) ([]SwapUTXO, error) {
	if i.swapStore == nil {
		return nil, ErrSwapIndexDisabled
	}
	scripthash = strings.ToLower(strings.TrimSpace(scripthash))
	txid = strings.ToLower(strings.TrimSpace(txid))
	if scripthash == "" && txid == "" {
		return nil, fmt.Errorf("scripthash or txid parameter is required")
	}
	if scripthash != "" && (len(scripthash) != 64 || strings.ContainsFunc(scripthash, func(r rune) bool { return !isHexChar(r) })) {
		return nil, fmt.Errorf("invalid scripthash")
	}

	// txid-mode without a scripthash: resolve scripthashes from the point map.
	scripthashes := []string{scripthash}
	if scripthash == "" {
		resolved, err := i.swapScripthashesForTx(txid, includeMempool)
		if err != nil {
			return nil, err
		}
		if len(resolved) == 0 {
			return []SwapUTXO{}, nil
		}
		scripthashes = resolved
	}

	// point -> spend record across both levels.
	spentBy := make(map[string]string)
	for _, hash := range scripthashes {
		if err := i.collectSwapSpends(hash, includeMempool, spentBy); err != nil {
			return nil, err
		}
	}

	results := make([]SwapUTXO, 0, 8)
	seen := make(map[string]struct{})
	for _, hash := range scripthashes {
		rows, err := i.swapConfirmedIncome(hash, txid)
		if err != nil {
			return nil, err
		}
		for point, row := range rows {
			if _, ok := seen[point]; ok {
				continue
			}
			seen[point] = struct{}{}
			spender, spent := spentBy[point]
			if spent && !includeSpent {
				continue
			}
			entry := SwapUTXO{
				TxID:      rowPointTxID(point),
				Vout:      rowPointVout(point),
				Satoshis:  row.Satoshis,
				ScriptHex: row.ScriptHex,
				Height:    row.Height,
			}
			if spent {
				entry.SpentBy = &spender
			}
			results = append(results, entry)
		}

		if includeMempool {
			for point, row := range i.swapMempoolIncome(hash, txid) {
				if _, ok := seen[point]; ok {
					continue
				}
				seen[point] = struct{}{}
				spender, spent := spentBy[point]
				if spent && !includeSpent {
					continue
				}
				txidPart, voutPart := splitPoint(point)
				entry := SwapUTXO{
					TxID:      txidPart,
					Vout:      voutPart,
					Satoshis:  row.Satoshis,
					ScriptHex: row.ScriptHex,
					Mempool:   true,
				}
				if spent {
					entry.SpentBy = &spender
				}
				results = append(results, entry)
			}
		}
	}

	sort.Slice(results, func(a, b int) bool {
		if results[a].Height != results[b].Height {
			return results[a].Height > results[b].Height
		}
		if results[a].TxID != results[b].TxID {
			return results[a].TxID < results[b].TxID
		}
		return results[a].Vout < results[b].Vout
	})
	return results, nil
}

// swapConfirmedIncome parses the confirmed income ledger, filtered to txid.
func (i *UTXOIndexer) swapConfirmedIncome(scripthash, txid string) (map[string]swapLedgerRow, error) {
	raw, err := i.swapStore.Get([]byte(swapIncomeKeyPrefix + scripthash))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return map[string]swapLedgerRow{}, nil
		}
		return nil, err
	}
	out := make(map[string]swapLedgerRow)
	for _, row := range strings.Split(strings.TrimPrefix(string(raw), ","), ",") {
		if row == "" {
			continue
		}
		parsed, ok := parseSwapLedgerRow(row)
		if !ok {
			continue
		}
		if txid != "" && rowPointTxID(parsed.Point) != txid {
			continue
		}
		out[parsed.Point] = parsed
	}
	return out, nil
}

// swapMempoolIncome parses the mempool income ledger (keys
// <scripthash>_<point>_<unixtime>) filtered to txid.
func (i *UTXOIndexer) swapMempoolIncome(scripthash, txid string) map[string]swapLedgerRow {
	out := make(map[string]swapLedgerRow)
	if i.mempoolManager == nil {
		return out
	}
	income, _ := i.mempoolManager.GetSwapMempoolLedgers(scripthash)
	for key, value := range income {
		point, _, ok := parseSwapMempoolIncomeKey(key)
		if !ok {
			continue
		}
		if txid != "" && rowPointTxID(point) != txid {
			continue
		}
		parts := strings.SplitN(value, "@", 2)
		if len(parts) != 2 {
			continue
		}
		amount, err := strconv.ParseUint(parts[0], 10, 64)
		if err != nil {
			continue
		}
		out[point] = swapLedgerRow{Point: point, Satoshis: amount, ScriptHex: parts[1]}
	}
	return out
}

// collectSwapSpends merges confirmed and mempool spend records into the
// point -> spender map. A confirmed spender wins (a spend record leaves the
// mempool ledger on confirmation); among concurrent mempool spends of one
// point the latest timestamp wins.
func (i *UTXOIndexer) collectSwapSpends(scripthash string, includeMempool bool, spentBy map[string]string) error {
	raw, err := i.swapStore.Get([]byte(swapSpendKeyPrefix + scripthash))
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	for _, row := range strings.Split(strings.TrimPrefix(string(raw), ","), ",") {
		parts := strings.Split(row, "@")
		if len(parts) != 3 || parts[0] == "" {
			continue
		}
		spentBy[parts[0]] = parts[1]
	}
	if includeMempool && i.mempoolManager != nil {
		_, spend := i.mempoolManager.GetSwapMempoolLedgers(scripthash)
		latest := make(map[string]int64, len(spend))
		mempoolSpender := make(map[string]string, len(spend))
		for key, spender := range spend {
			point, ts, ok := parseSwapMempoolSpendKey(key)
			if !ok || spender == "" {
				continue
			}
			if ts >= latest[point] {
				latest[point] = ts
				mempoolSpender[point] = spender
			}
		}
		for point, spender := range mempoolSpender {
			if _, confirmed := spentBy[point]; !confirmed {
				spentBy[point] = spender
			}
		}
	}
	return nil
}

// swapScripthashesForTx resolves which whitelisted scripthashes a txid's
// outputs belong to, confirmed point map first, then the mempool point map.
func (i *UTXOIndexer) swapScripthashesForTx(txid string, includeMempool bool) ([]string, error) {
	if txid == "" {
		return nil, fmt.Errorf("txid parameter is required when scripthash is empty")
	}
	found := make(map[string]struct{})
	if i.swapStore != nil {
		if err := i.swapStore.IterateKeys(func(key string, _ []byte) bool {
			if strings.HasPrefix(key, swapPointKeyPrefix+txid+":") {
				raw, err := i.swapStore.Get([]byte(key))
				if err == nil && len(raw) > 0 {
					// The dedup merger prefixes stored rows with a comma.
					parts := strings.SplitN(strings.TrimPrefix(string(raw), ","), "@", 2)
					if len(parts) == 2 && parts[0] != "" {
						found[parts[0]] = struct{}{}
					}
				}
			}
			return true
		}); err != nil {
			return nil, err
		}
	}
	if includeMempool && i.mempoolManager != nil {
		points := i.mempoolManager.GetSwapMempoolPointsForTx(txid)
		for _, hash := range points {
			found[hash] = struct{}{}
		}
	}
	out := make([]string, 0, len(found))
	for hash := range found {
		out = append(out, hash)
	}
	sort.Strings(out)
	return out, nil
}

func rowPointTxID(point string) string {
	txid, _ := splitPoint(point)
	return txid
}

func rowPointVout(point string) uint32 {
	_, vout := splitPoint(point)
	return vout
}

func splitPoint(point string) (string, uint32) {
	colon := strings.LastIndexByte(point, ':')
	if colon <= 0 {
		return point, 0
	}
	vout, err := strconv.ParseUint(point[colon+1:], 10, 32)
	if err != nil {
		return point[:colon], 0
	}
	return point[:colon], uint32(vout)
}

func isHexChar(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')
}

// swapScriptHashOf recomputes the scripthash key from an output's recorded
// script hex (the matcher produced it, so decode failures are impossible in
// practice; "" lets the caller skip the row).
func swapScriptHashOf(scriptHex string) string {
	script, err := hex.DecodeString(scriptHex)
	if err != nil {
		return ""
	}
	return swapScriptHashHex(script)
}

// parseSwapMempoolIncomeKey splits "<scripthash>_<txid>:<vout>_<unixtime>".
func parseSwapMempoolIncomeKey(key string) (point string, ts int64, ok bool) {
	last := strings.LastIndexByte(key, '_')
	if last <= 0 {
		return "", 0, false
	}
	first := strings.IndexByte(key, '_')
	if first < 0 || first == last {
		return "", 0, false
	}
	point = key[first+1 : last]
	ts, err := strconv.ParseInt(key[last+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return point, ts, true
}

// parseSwapMempoolSpendKey splits "<scripthash>_<prevPoint>_<unixtime>";
// the spending txid rides in the value.
func parseSwapMempoolSpendKey(key string) (point string, ts int64, ok bool) {
	return parseSwapMempoolIncomeKey(key)
}
