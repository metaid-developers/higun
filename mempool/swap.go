package mempool

import (
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/indexer"
	"github.com/metaid/utxo_indexer/storage"
)

// MVC swap whitelist mempool ledgers (docs/swap-pool-data-requirements.md
// R4a). Mirrors the address income/spend ledgers, keyed by scripthash so
// 0-conf chained pool renewals surface within the same ZMQ latency:
//
//	mempool_swap_income: <scripthash>_<txid>:<vout>_<unixtime> -> <amount>@<scriptHex>
//	mempool_swap_spend:  <scripthash>_<prevTxid>:<vout>_<unixtime> -> <spendingTxid>
//	mempool_swap_point:  <txid>:<vout> -> <scripthash>, alias:<legacyTxid> -> <nodeTxid>
//
// The point map routes a spender's input to the scripthash it drains
// (confirmed UTXOs resolve against the indexer's swap store, mempool-produced
// UTXOs against the point map), and the alias rows let a spender reference a
// version-10 parent by its legacy txid while the parent's rows are keyed by
// the node form.

// initSwapDBs opens the swap mempool ledgers; failures log and disable the
// swap mempool view without taking down the rest of the mempool.
func (m *MempoolManager) initSwapDBs() {
	if !indexer.SwapIndexEnabled() {
		return
	}
	incomeDB, err := storage.NewSimpleDB(m.basePath + "/mempool_swap_income")
	if err != nil {
		log.Printf("[SwapMempool] failed to open mempool_swap_income: %v — swap mempool view disabled", err)
		m.swapDBsEnabled = false
		return
	}
	spendDB, err := storage.NewSimpleDB(m.basePath + "/mempool_swap_spend")
	if err != nil {
		incomeDB.Close()
		log.Printf("[SwapMempool] failed to open mempool_swap_spend: %v — swap mempool view disabled", err)
		m.swapDBsEnabled = false
		return
	}
	pointDB, err := storage.NewSimpleDB(m.basePath + "/mempool_swap_point")
	if err != nil {
		incomeDB.Close()
		spendDB.Close()
		log.Printf("[SwapMempool] failed to open mempool_swap_point: %v — swap mempool view disabled", err)
		m.swapDBsEnabled = false
		return
	}
	m.MempoolSwapIncomeDB = incomeDB
	m.MempoolSwapSpendDB = spendDB
	m.MempoolSwapPointDB = pointDB
	m.swapDBsEnabled = true
}

// swapDBsReady reports whether swap mempool ledgers are open and the
// whitelist matcher is active.
func (m *MempoolManager) swapDBsReady() bool {
	return indexer.SwapIndexEnabled() && m.swapDBsEnabled && m.MempoolSwapIncomeDB != nil
}

// SetSwapStore wires the confirmed swap store used to attribute spends of
// confirmed pool UTXOs.
func (m *MempoolManager) SetSwapStore(store *storage.PebbleStore) {
	m.swapStore = store
}

// mempoolTxHash returns the txid form the mempool ledgers key this tx under:
// the node form on MVC (GetNewHash) and the wire hash elsewhere, matching
// processOutputs/processInputs.
func mempoolTxHash(tx *wire.MsgTx) (string, string) {
	wireHash := tx.TxHash().String()
	if config.GlobalConfig != nil && config.GlobalConfig.RPC.Chain == "mvc" {
		if nodeHash, err := blockchain.GetNewHash(tx); err == nil && nodeHash != "" {
			return nodeHash, wireHash
		}
	}
	return wireHash, wireHash
}

// processSwapOutputs records whitelisted outputs produced by a mempool tx.
func (m *MempoolManager) processSwapOutputs(tx *wire.MsgTx, timeStr string) error {
	if !m.swapDBsReady() {
		return nil
	}
	txHash, wireHash := mempoolTxHash(tx)
	for i, out := range tx.TxOut {
		scriptHex, scriptHash := indexer.MatchSwapOutput(out.PkScript)
		if scriptHex == "" {
			continue
		}
		point := txHash + ":" + strconv.Itoa(i)
		value := strconv.FormatInt(out.Value, 10)
		incomeKey := scriptHash + "_" + point + "_" + timeStr
		if err := m.MempoolSwapIncomeDB.AddMempolRecord(incomeKey, []byte(value+"@"+scriptHex)); err != nil {
			return err
		}
		if err := m.MempoolSwapPointDB.AddMempolRecord(point, []byte(scriptHash)); err != nil {
			return err
		}
		if wireHash != txHash {
			// version-10: wallets may reference this parent by its legacy
			// (wire) txid; record both forms so later spends resolve.
			if err := m.MempoolSwapPointDB.AddMempolRecord(swapAliasKeyPrefix+wireHash, []byte(txHash)); err != nil {
				return err
			}
		}
	}
	return nil
}

const swapAliasKeyPrefix = "alias:"

// processSwapInputs records spends of whitelisted outputs by a mempool tx.
func (m *MempoolManager) processSwapInputs(tx *wire.MsgTx, timeStr string) error {
	if !m.swapDBsReady() || IsCoinbaseTx(tx) {
		return nil
	}
	txHash, _ := mempoolTxHash(tx)
	for _, in := range tx.TxIn {
		prevPoint := in.PreviousOutPoint.Hash.String() + ":" + strconv.Itoa(int(in.PreviousOutPoint.Index))
		scriptHash := m.resolveSwapPrevoutScriptHash(prevPoint)
		if scriptHash == "" {
			continue
		}
		spendKey := scriptHash + "_" + prevPoint + "_" + timeStr
		if err := m.MempoolSwapSpendDB.AddMempolRecord(spendKey, []byte(txHash)); err != nil {
			return err
		}
	}
	return nil
}

// resolveSwapPrevoutScriptHash finds the scripthash owning a prevout:
// confirmed point map first, then the mempool point map, then the mempool
// alias map for version-10 parents referenced by legacy txid.
func (m *MempoolManager) resolveSwapPrevoutScriptHash(prevPoint string) string {
	if m.swapStore != nil {
		if raw, err := m.swapStore.Get([]byte(swapConfirmedPointKeyPrefix + prevPoint)); err == nil && len(raw) > 0 {
			// The dedup merger prefixes stored rows with a comma.
			parts := strings.SplitN(strings.TrimPrefix(string(raw), ","), "@", 2)
			if len(parts) == 2 && parts[0] != "" {
				return parts[0]
			}
		}
	}
	if m.MempoolSwapPointDB == nil {
		return ""
	}
	if raw, err := m.MempoolSwapPointDB.Get(prevPoint); err == nil && raw != "" {
		return raw
	}
	colon := strings.LastIndexByte(prevPoint, ':')
	if colon <= 0 {
		return ""
	}
	if raw, err := m.MempoolSwapPointDB.Get(swapAliasKeyPrefix + prevPoint[:colon]); err == nil && raw != "" {
		if aliased, err := m.MempoolSwapPointDB.Get(raw + prevPoint[colon:]); err == nil && aliased != "" {
			return aliased
		}
	}
	return ""
}

// GetSwapMempoolLedgers returns the raw income and spend ledger rows for one
// scripthash (prefix scan).
func (m *MempoolManager) GetSwapMempoolLedgers(scripthash string) (map[string]string, map[string]string) {
	if !m.swapDBsReady() {
		return map[string]string{}, map[string]string{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	income, _ := m.MempoolSwapIncomeDB.GetByPrefix(scripthash + "_")
	spend, _ := m.MempoolSwapSpendDB.GetByPrefix(scripthash + "_")
	return income, spend
}

// GetSwapMempoolPointsForTx returns the mempool point rows a txid produced
// (point -> scripthash), including alias entries in txid form.
func (m *MempoolManager) GetSwapMempoolPointsForTx(txid string) map[string]string {
	out := make(map[string]string)
	if !m.swapDBsReady() {
		return out
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	points, _ := m.MempoolSwapPointDB.GetByPrefix(txid + ":")
	for point, hash := range points {
		out[point] = hash
	}
	aliases, _ := m.MempoolSwapPointDB.GetByPrefix(swapAliasKeyPrefix + txid)
	for aliasKey, nodeTxid := range aliases {
		if !strings.HasPrefix(aliasKey, swapAliasKeyPrefix) {
			continue
		}
		legacyTxid := strings.TrimPrefix(aliasKey, swapAliasKeyPrefix)
		if nodeRows, err := m.MempoolSwapPointDB.GetByPrefix(nodeTxid + ":"); err == nil {
			for point, hash := range nodeRows {
				out[legacyTxid+strings.TrimPrefix(point, nodeTxid)] = hash
			}
		}
	}
	return out
}

// BatchDeleteSwapIncome retires mempool swap income rows whose key starts
// with "<scripthash>_<point>" (the trailing _<unixtime> varies).
func (m *MempoolManager) BatchDeleteSwapIncome(list []string) error {
	if !m.swapDBsReady() || len(list) == 0 {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.MempoolSwapIncomeDB.BatchDeleteMempolRecord(list)
}

// BatchDeleteSwapSpend retires mempool swap spend rows on confirmation.
func (m *MempoolManager) BatchDeleteSwapSpend(list []string) error {
	if !m.swapDBsReady() || len(list) == 0 {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.MempoolSwapSpendDB.BatchDeleteMempolRecord(list)
}

// DeleteSwapPoint removes one mempool point row (exact key).
func (m *MempoolManager) DeleteSwapPoint(point string) error {
	if !m.swapDBsReady() || point == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.MempoolSwapPointDB.DeleteMempolRecord(point)
}

// rebuildSwapDBs closes, deletes, and reopens the swap mempool ledgers.
// Called from RebuildMempool/CleanAllMempool while the manager write lock is
// held; failures disable the swap mempool view until the next rebuild.
func (m *MempoolManager) rebuildSwapDBs() {
	if !indexer.SwapIndexEnabled() {
		return
	}
	paths := []string{"/mempool_swap_income", "/mempool_swap_spend", "/mempool_swap_point"}
	closers := []*storage.SimpleDB{m.MempoolSwapIncomeDB, m.MempoolSwapSpendDB, m.MempoolSwapPointDB}
	for i, path := range paths {
		if closers[i] != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						// already closed
					}
				}()
				closers[i].Close()
			}()
		}
		if err := os.RemoveAll(m.basePath + path); err != nil {			m.swapDBsEnabled = false
			m.MempoolSwapIncomeDB, m.MempoolSwapSpendDB, m.MempoolSwapPointDB = nil, nil, nil
			return
		}
	}
	incomeDB, err := storage.NewSimpleDB(m.basePath + paths[0])
	if err != nil {
		m.swapDBsEnabled = false
		return
	}
	spendDB, err := storage.NewSimpleDB(m.basePath + paths[1])
	if err != nil {
		incomeDB.Close()
		m.swapDBsEnabled = false
		return
	}
	pointDB, err := storage.NewSimpleDB(m.basePath + paths[2])
	if err != nil {
		incomeDB.Close()
		spendDB.Close()
		m.swapDBsEnabled = false
		return
	}
	m.MempoolSwapIncomeDB = incomeDB
	m.MempoolSwapSpendDB = spendDB
	m.MempoolSwapPointDB = pointDB
	m.swapDBsEnabled = true
}

// reconcileSwapStaleEntries drops swap mempool rows whose transactions the
// node no longer holds — the same silent-eviction sweep the address ledgers
// get. A spend row dies with its spending tx so the drained pool UTXO shows
// spendable again; income and point rows die with their producer.
func (m *MempoolManager) reconcileSwapStaleEntries(live map[string]struct{}, cutoff int64) (removed int, err error) {
	if !m.swapDBsReady() {
		return 0, nil
	}
	var incomeKeys, spendKeys, pointKeys []string
	err = m.MempoolSwapIncomeDB.IterateKeyValues(func(key, value []byte) error {
		producer, ts, ok := parseMempoolIncomeKey(string(key))
		if ok && ts <= cutoff {
			if _, isLive := live[producer]; !isLive {
				incomeKeys = append(incomeKeys, string(key))
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	err = m.MempoolSwapSpendDB.IterateKeyValues(func(key, value []byte) error {
		spender, ts, ok := parseMempoolSpendEntry(string(key), string(value))
		if ok && ts <= cutoff && spender != "" {
			if _, isLive := live[spender]; !isLive {
				spendKeys = append(spendKeys, string(key))
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	err = m.MempoolSwapPointDB.IterateKeyValues(func(key, value []byte) error {
		keyStr := string(key)
		producer := ""
		if strings.HasPrefix(keyStr, swapAliasKeyPrefix) {
			producer = strings.TrimPrefix(keyStr, swapAliasKeyPrefix)
		} else {
			producer = swapPointTxID(keyStr)
		}
		if producer != "" {
			if _, isLive := live[producer]; !isLive {
				pointKeys = append(pointKeys, keyStr)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if len(incomeKeys) > 0 {
		if err = m.MempoolSwapIncomeDB.BatchDeleteMempolRecord(incomeKeys); err != nil {
			return 0, err
		}
	}
	if len(spendKeys) > 0 {
		if err = m.MempoolSwapSpendDB.BatchDeleteMempolRecord(spendKeys); err != nil {
			return 0, err
		}
	}
	if len(pointKeys) > 0 {
		if err = m.MempoolSwapPointDB.BatchDeleteMempolRecord(pointKeys); err != nil {
			return 0, err
		}
	}
	return len(incomeKeys) + len(spendKeys) + len(pointKeys), nil
}

// swapPointTxID strips the trailing ":<vout>" from an outpoint.
func swapPointTxID(point string) string {
	colon := strings.LastIndexByte(point, ':')
	if colon <= 0 {
		return point
	}
	return point[:colon]
}

// swapConfirmedPointKeyPrefix mirrors the confirmed swap point key prefix
// written by the indexer's swap store.
const swapConfirmedPointKeyPrefix = "p:"
