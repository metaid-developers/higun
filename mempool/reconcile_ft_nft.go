package mempool

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/storage"
)

// FT/NFT mempool eviction reconciliation — the port of the BTC manager's
// ReconcileStaleEntries. Silent evictions (RBF replacement, mempoolexpiry,
// node restart) leave the FT/NFT mempool rows populated forever, and unlike
// the BTC manager nothing removed them: unconfirmed FT balances overstated
// permanently. This sweep drops rows whose transaction is no longer in the
// node's mempool and older than maxAge, mirroring the BTC sweep's
// abort-on-fetch-failure and age-floor protections.
//
// Covered stores (the balance-critical, timestamp-bearing rows):
//   FT:  address income DB, address spend DB, valid-income store, uncheck
//        outpoint store.
//   NFT: address income/spend, codeHash@genesis income/spend, sell
//        income/spend (address + codeHash@genesis variants).
//
// NOT covered (plumbing stores without a parseable age — documented
// follow-up): VerifyTx, used-income, unique income/spend, mempool contract
// genesis/info/genesisUtxo rows.
//
// Alias safety: FT/NFT mempool rows carry the GetNewHash (public) txid when
// the hash succeeded and the node txid when it fell back, while the node's
// mempool lists node txids. Every liveness check therefore consults both
// forms via the resolve callback (public -> node); a nil resolve callback
// degrades to exact-form checks.

type mempoolSweepSpec struct {
	db *storage.SimpleDB
	// spenderInValue: spend rows decide liveness by the SPENDING txid (last
	// @-field of the value) with the timestamp second-to-last; income-style
	// rows decide by the outpoint's own txid with the timestamp last.
	spenderInValue bool
}

// dualKeyOutpoint extracts the outpoint ("txid:index") from an AddRecord
// dual key ("outpoint_address" or "address_outpoint") — the token containing
// ":". Addresses and codeHash@genesis tokens never contain ":".
func dualKeyOutpoint(key string) (string, bool) {
	var op string
	if i := strings.LastIndex(key, "_"); i >= 0 {
		left, right := key[:i], key[i+1:]
		if strings.Contains(left, ":") {
			op = left
		} else {
			op = right
		}
	} else {
		op = key
	}
	c := strings.LastIndex(op, ":")
	if c <= 0 || c == len(op)-1 {
		return "", false
	}
	return op, true
}

func lastAtField(value string) string {
	if i := strings.LastIndex(value, "@"); i >= 0 {
		return value[i+1:]
	}
	return ""
}

// sweepSimpleDBRows collects the exact keys of stale rows: rows older than
// cutoff whose deciding txid is absent from live (both forms consulted).
func sweepSimpleDBRows(db *storage.SimpleDB, live map[string]struct{}, cutoff int64, spec mempoolSweepSpec, resolve func(string) string) (keys []string, checked int, err error) {
	isLive := func(txid string) bool {
		if _, ok := live[txid]; ok {
			return true
		}
		if resolve != nil {
			if node := resolve(txid); node != "" {
				if _, ok := live[node]; ok {
					return true
				}
			}
		}
		return false
	}

	err = db.IterateKeyValues(func(key, value []byte) error {
		checked++
		op, ok := dualKeyOutpoint(string(key))
		if !ok {
			return nil
		}
		txid := op[:strings.LastIndex(op, ":")]

		deciding := txid
		fields := strings.Split(string(value), "@")
		if len(fields) < 2 {
			return nil
		}
		tsStr := fields[len(fields)-1]
		if spec.spenderInValue {
			deciding = fields[len(fields)-1]
			tsStr = fields[len(fields)-2]
		}
		ts, perr := strconv.ParseInt(tsStr, 10, 64)
		if perr != nil {
			return nil
		}
		if isLive(deciding) {
			return nil
		}
		if ts > cutoff {
			return nil
		}
		keys = append(keys, string(key))
		return nil
	})
	return keys, checked, err
}

func deleteKeys(db *storage.SimpleDB, keys []string) error {
	for _, k := range keys {
		if err := db.DeleteMempolRecord(k); err != nil {
			return fmt.Errorf("delete %s: %w", k, err)
		}
	}
	return nil
}

// ReconcileStaleEntries drops stale FT mempool rows absent from the node's
// mempool. Returns the number of rows removed.
func (m *FtMempoolManager) ReconcileStaleEntries(client *blockchain.FtClient, maxAge time.Duration, resolve func(string) string) (int, error) {
	if client == nil {
		return 0, fmt.Errorf("blockchain client not configured")
	}
	liveTxIDs, err := client.GetRawMempool()
	if err != nil {
		return 0, fmt.Errorf("failed to get mempool transaction list: %w", err)
	}
	live := make(map[string]struct{}, len(liveTxIDs))
	for _, txid := range liveTxIDs {
		live[txid] = struct{}{}
	}
	cutoff := time.Now().Add(-maxAge).Unix()

	specs := []mempoolSweepSpec{
		{db: m.mempoolAddressFtIncomeDB},
		{db: m.mempoolAddressFtSpendDB, spenderInValue: true},
		{db: m.mempoolAddressFtIncomeValidStore},
		{db: m.mempoolUncheckFtOutpointStore},
	}

	// The FT/NFT managers run lock-free (pebble snapshot iterators keep the
	// sweep consistent with concurrent ZMQ writers; row-level deletes are
	// independent), matching their existing concurrency model.

	removed := 0
	for _, spec := range specs {
		keys, _, err := sweepSimpleDBRows(spec.db, live, cutoff, spec, resolve)
		if err != nil {
			return removed, err
		}
		if len(keys) == 0 {
			continue
		}
		if err := deleteKeys(spec.db, keys); err != nil {
			return removed, fmt.Errorf("failed to delete stale FT mempool rows: %w", err)
		}
		removed += len(keys)
	}
	if removed > 0 {
		log.Printf("FT ReconcileStaleEntries removed %d stale rows absent from the node mempool", removed)
	}
	return removed, nil
}

// ReconcileStaleEntries drops stale NFT mempool rows absent from the node's
// mempool. Returns the number of rows removed.
func (m *NftMempoolManager) ReconcileStaleEntries(client *blockchain.NftClient, maxAge time.Duration, resolve func(string) string) (int, error) {
	if client == nil {
		return 0, fmt.Errorf("blockchain client not configured")
	}
	liveTxIDs, err := client.GetRawMempool()
	if err != nil {
		return 0, fmt.Errorf("failed to get mempool transaction list: %w", err)
	}
	live := make(map[string]struct{}, len(liveTxIDs))
	for _, txid := range liveTxIDs {
		live[txid] = struct{}{}
	}
	cutoff := time.Now().Add(-maxAge).Unix()

	specs := []mempoolSweepSpec{
		{db: m.mempoolAddressNftIncomeDB},
		{db: m.mempoolAddressNftSpendDB, spenderInValue: true},
		{db: m.mempoolCodeHashGenesisNftIncomeStore},
		{db: m.mempoolCodeHashGenesisNftSpendStore, spenderInValue: true},
		{db: m.mempoolAddressSellNftIncomeStore},
		{db: m.mempoolAddressSellNftSpendStore, spenderInValue: true},
		{db: m.mempoolCodeHashGenesisSellNftIncomeStore},
		{db: m.mempoolCodeHashGenesisSellNftSpendStore, spenderInValue: true},
	}

	// The FT/NFT managers run lock-free (pebble snapshot iterators keep the
	// sweep consistent with concurrent ZMQ writers; row-level deletes are
	// independent), matching their existing concurrency model.

	removed := 0
	for _, spec := range specs {
		keys, _, err := sweepSimpleDBRows(spec.db, live, cutoff, spec, resolve)
		if err != nil {
			return removed, err
		}
		if len(keys) == 0 {
			continue
		}
		if err := deleteKeys(spec.db, keys); err != nil {
			return removed, fmt.Errorf("failed to delete stale NFT mempool rows: %w", err)
		}
		removed += len(keys)
	}
	if removed > 0 {
		log.Printf("NFT ReconcileStaleEntries removed %d stale rows absent from the node mempool", removed)
	}
	return removed, nil
}
