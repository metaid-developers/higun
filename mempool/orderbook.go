package mempool

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/indexer"
	"github.com/metaid/utxo_indexer/storage"
)

// MVC Orderbook V2 mempool ledgers keyed by contract family codehash:
//
//	mempool_ob_income: <codehash>_<txid>:<vout>_<unixtime> -> <amount>@<scriptHex>
//	mempool_ob_spend:  <codehash>_<prevTxid>:<vout>_<unixtime> -> <spendingTxid>
//	mempool_ob_point:  <txid>:<vout> -> <codehash>, alias:<legacyTxid> -> <nodeTxid>
//
// Every mempool create/spend/eviction also emits a monotonic OrderbookEvent to
// indexer.RecordOrderbookEvent so downstream orderbook aggregators can sync
// incrementally with sub-second 0-conf latency.

const obAliasKeyPrefix = "alias:"
const obConfirmedPointKeyPrefix = "p:"

func (m *MempoolManager) initOrderbookDBs() {
	if !indexer.OrderbookIndexEnabled() {
		return
	}
	incomeDB, err := storage.NewSimpleDB(m.basePath + "/mempool_ob_income")
	if err != nil {
		log.Printf("[OrderbookMempool] failed to open mempool_ob_income: %v — orderbook mempool view disabled", err)
		m.obDBsEnabled = false
		return
	}
	spendDB, err := storage.NewSimpleDB(m.basePath + "/mempool_ob_spend")
	if err != nil {
		incomeDB.Close()
		log.Printf("[OrderbookMempool] failed to open mempool_ob_spend: %v — orderbook mempool view disabled", err)
		m.obDBsEnabled = false
		return
	}
	pointDB, err := storage.NewSimpleDB(m.basePath + "/mempool_ob_point")
	if err != nil {
		incomeDB.Close()
		spendDB.Close()
		log.Printf("[OrderbookMempool] failed to open mempool_ob_point: %v — orderbook mempool view disabled", err)
		m.obDBsEnabled = false
		return
	}
	m.MempoolOrderbookIncomeDB = incomeDB
	m.MempoolOrderbookSpendDB = spendDB
	m.MempoolOrderbookPointDB = pointDB
	m.obDBsEnabled = true
}

func (m *MempoolManager) obDBsReady() bool {
	return indexer.OrderbookIndexEnabled() && m.obDBsEnabled && m.MempoolOrderbookIncomeDB != nil
}

// SetOrderbookStore wires the confirmed orderbook store used to attribute
// mempool spends of confirmed order UTXOs.
func (m *MempoolManager) SetOrderbookStore(store *storage.PebbleStore) {
	m.orderbookStore = store
}

func (m *MempoolManager) processOrderbookOutputs(tx *wire.MsgTx, timeStr string) error {
	if !m.obDBsReady() {
		return nil
	}
	txHash, wireHash := mempoolTxHash(tx)
	nowTs := parseUnixOrNow(timeStr)
	for i, out := range tx.TxOut {
		scriptHex, codeHash := indexer.MatchOrderbookOutput(out.PkScript)
		if scriptHex == "" || codeHash == "" {
			continue
		}
		point := txHash + ":" + strconv.Itoa(i)
		value := strconv.FormatInt(out.Value, 10)
		incomeKey := codeHash + "_" + point + "_" + timeStr
		if err := m.MempoolOrderbookIncomeDB.AddMempolRecord(incomeKey, []byte(value+"@"+scriptHex)); err != nil {
			return err
		}
		if err := m.MempoolOrderbookPointDB.AddMempolRecord(point, []byte(codeHash)); err != nil {
			return err
		}
		if wireHash != txHash {
			if err := m.MempoolOrderbookPointDB.AddMempolRecord(obAliasKeyPrefix+wireHash, []byte(txHash)); err != nil {
				return err
			}
		}
		var sats uint64
		if out.Value > 0 {
			sats = uint64(out.Value)
		}
		indexer.RecordOrderbookEvent(indexer.OrderbookEvent{
			Type:      "created",
			Codehash:  codeHash,
			TxID:      txHash,
			Vout:      i,
			Satoshis:  sats,
			ScriptHex: scriptHex,
			Height:    0,
			Mempool:   true,
			Timestamp: nowTs,
		})
	}
	return nil
}

func (m *MempoolManager) processOrderbookInputs(tx *wire.MsgTx, timeStr string) error {
	if !m.obDBsReady() || IsCoinbaseTx(tx) {
		return nil
	}
	txHash, _ := mempoolTxHash(tx)
	nowTs := parseUnixOrNow(timeStr)
	for _, in := range tx.TxIn {
		prevPoint := in.PreviousOutPoint.Hash.String() + ":" + strconv.Itoa(int(in.PreviousOutPoint.Index))
		canonicalPoint, codeHash := m.resolveOrderbookPrevout(prevPoint)
		if codeHash == "" {
			continue
		}
		spendKey := codeHash + "_" + canonicalPoint + "_" + timeStr
		if err := m.MempoolOrderbookSpendDB.AddMempolRecord(spendKey, []byte(txHash)); err != nil {
			return err
		}
		prevTxid, prevVout := splitPoint(canonicalPoint)
		indexer.RecordOrderbookEvent(indexer.OrderbookEvent{
			Type:      "spent",
			Codehash:  codeHash,
			TxID:      prevTxid,
			Vout:      prevVout,
			SpentBy:   txHash,
			Height:    0,
			Mempool:   true,
			Timestamp: nowTs,
		})
	}
	return nil
}

// resolveOrderbookPrevout returns (canonicalNodePoint, codeHash) for a prevout,
// checking confirmed store first, then mempool point map, then v10 legacy alias.
func (m *MempoolManager) resolveOrderbookPrevout(prevPoint string) (string, string) {
	if m.orderbookStore != nil {
		if raw, err := m.orderbookStore.Get([]byte(obConfirmedPointKeyPrefix + prevPoint)); err == nil && len(raw) > 0 {
			parts := strings.SplitN(strings.TrimPrefix(string(raw), ","), "@", 2)
			if len(parts) == 2 && parts[0] != "" {
				return prevPoint, parts[0]
			}
		}
	}
	if m.MempoolOrderbookPointDB == nil {
		return "", ""
	}
	if raw, err := m.MempoolOrderbookPointDB.Get(prevPoint); err == nil && raw != "" {
		return prevPoint, raw
	}
	colon := strings.LastIndexByte(prevPoint, ':')
	if colon <= 0 {
		return "", ""
	}
	if nodeTxid, err := m.MempoolOrderbookPointDB.Get(obAliasKeyPrefix + prevPoint[:colon]); err == nil && nodeTxid != "" {
		canonical := nodeTxid + prevPoint[colon:]
		if aliased, err := m.MempoolOrderbookPointDB.Get(canonical); err == nil && aliased != "" {
			return canonical, aliased
		}
		if m.orderbookStore != nil {
			if raw, err := m.orderbookStore.Get([]byte(obConfirmedPointKeyPrefix + canonical)); err == nil && len(raw) > 0 {
				parts := strings.SplitN(strings.TrimPrefix(string(raw), ","), "@", 2)
				if len(parts) == 2 && parts[0] != "" {
					return canonical, parts[0]
				}
			}
		}
	}
	return "", ""
}

func (m *MempoolManager) GetOrderbookMempoolLedgers(codehash string) (map[string]string, map[string]string) {
	if !m.obDBsReady() {
		return map[string]string{}, map[string]string{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	income, _ := m.MempoolOrderbookIncomeDB.GetByPrefix(codehash + "_")
	spend, _ := m.MempoolOrderbookSpendDB.GetByPrefix(codehash + "_")
	return income, spend
}

func (m *MempoolManager) BatchDeleteOrderbookIncome(list []string) error {
	if !m.obDBsReady() || len(list) == 0 {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.MempoolOrderbookIncomeDB.BatchDeleteMempolRecord(list)
}

func (m *MempoolManager) BatchDeleteOrderbookSpend(list []string) error {
	if !m.obDBsReady() || len(list) == 0 {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.MempoolOrderbookSpendDB.BatchDeleteMempolRecord(list)
}

func (m *MempoolManager) DeleteOrderbookPoint(point string) error {
	if !m.obDBsReady() || point == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.MempoolOrderbookPointDB.DeleteMempolRecord(point)
}

func (m *MempoolManager) rebuildOrderbookDBs() {
	if !indexer.OrderbookIndexEnabled() {
		return
	}
	paths := []string{"/mempool_ob_income", "/mempool_ob_spend", "/mempool_ob_point"}
	closers := []*storage.SimpleDB{m.MempoolOrderbookIncomeDB, m.MempoolOrderbookSpendDB, m.MempoolOrderbookPointDB}
	for i, path := range paths {
		if closers[i] != nil {
			func() {
				defer func() { _ = recover() }()
				closers[i].Close()
			}()
		}
		if err := os.RemoveAll(m.basePath + path); err != nil {
			m.obDBsEnabled = false
			m.MempoolOrderbookIncomeDB, m.MempoolOrderbookSpendDB, m.MempoolOrderbookPointDB = nil, nil, nil
			return
		}
	}
	incomeDB, err := storage.NewSimpleDB(m.basePath + paths[0])
	if err != nil {
		m.obDBsEnabled = false
		return
	}
	spendDB, err := storage.NewSimpleDB(m.basePath + paths[1])
	if err != nil {
		incomeDB.Close()
		m.obDBsEnabled = false
		return
	}
	pointDB, err := storage.NewSimpleDB(m.basePath + paths[2])
	if err != nil {
		incomeDB.Close()
		spendDB.Close()
		m.obDBsEnabled = false
		return
	}
	m.MempoolOrderbookIncomeDB = incomeDB
	m.MempoolOrderbookSpendDB = spendDB
	m.MempoolOrderbookPointDB = pointDB
	m.obDBsEnabled = true
	indexer.TriggerOrderbookEventReset()
}

func (m *MempoolManager) reconcileOrderbookStaleEntries(live map[string]struct{}, cutoff int64) (removed int, err error) {
	if !m.obDBsReady() {
		return 0, nil
	}
	var incomeKeys, spendKeys, pointKeys []string
	err = m.MempoolOrderbookIncomeDB.IterateKeyValues(func(key, value []byte) error {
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
	err = m.MempoolOrderbookSpendDB.IterateKeyValues(func(key, value []byte) error {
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
	err = m.MempoolOrderbookPointDB.IterateKeyValues(func(key, value []byte) error {
		keyStr := string(key)
		producer := ""
		if strings.HasPrefix(keyStr, obAliasKeyPrefix) {
			producer = strings.TrimPrefix(keyStr, obAliasKeyPrefix)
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
		if err = m.MempoolOrderbookIncomeDB.BatchDeleteMempolRecord(incomeKeys); err != nil {
			return 0, err
		}
	}
	if len(spendKeys) > 0 {
		if err = m.MempoolOrderbookSpendDB.BatchDeleteMempolRecord(spendKeys); err != nil {
			return 0, err
		}
	}
	if len(pointKeys) > 0 {
		if err = m.MempoolOrderbookPointDB.BatchDeleteMempolRecord(pointKeys); err != nil {
			return 0, err
		}
	}
	if len(incomeKeys) > 0 || len(spendKeys) > 0 {
		// Eviction changes effective unspentness/existence of mempool orders;
		// signal consumers to refresh a clean snapshot.
		indexer.TriggerOrderbookEventReset()
	}
	return len(incomeKeys) + len(spendKeys) + len(pointKeys), nil
}

func parseUnixOrNow(s string) int64 {
	if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 {
		return v
	}
	return time.Now().Unix()
}

func splitPoint(point string) (string, int) {
	colon := strings.LastIndexByte(point, ':')
	if colon <= 0 || colon >= len(point)-1 {
		return point, 0
	}
	v, _ := strconv.Atoi(point[colon+1:])
	return point[:colon], v
}
