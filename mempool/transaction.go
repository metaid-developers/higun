package mempool

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/common"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/inscription"
	"github.com/metaid/utxo_indexer/storage"
)

// MempoolManager manages mempool transactions
type MempoolManager struct {
	mu              sync.RWMutex         // protects MempoolIncomeDB and MempoolSpendDB during rebuild
	utxoStore       *storage.PebbleStore // Main UTXO storage, using sharding
	carrierStore    *storage.PebbleStore // Inscription carrier store (outpoint -> entries)
	carrierGate     *storage.BloomGate   // In-memory bloom over carrier keys; nil = always fall through
	MempoolIncomeDB *storage.SimpleDB    // Mempool income database
	MempoolSpendDB  *storage.SimpleDB    // Mempool spend database
	// MVC swap whitelist ledgers (mempool/swap.go); nil/!swapDBsEnabled when
	// the swap whitelist is not configured or the DBs failed to open.
	MempoolSwapIncomeDB *storage.SimpleDB
	MempoolSwapSpendDB  *storage.SimpleDB
	MempoolSwapPointDB  *storage.SimpleDB
	swapDBsEnabled      bool
	swapStore           *storage.PebbleStore // confirmed swap point map for prevout attribution
	// MVC Orderbook V2 contract-family mempool ledgers (mempool/orderbook.go).
	MempoolOrderbookIncomeDB *storage.SimpleDB
	MempoolOrderbookSpendDB  *storage.SimpleDB
	MempoolOrderbookPointDB  *storage.SimpleDB
	obDBsEnabled             bool
	orderbookStore           *storage.PebbleStore
	chainCfg        *chaincfg.Params
	chainClient     *blockchain.Client // Node client for read-only address fallbacks
	zmqClient       []*ZMQClient
	basePath        string // Data directory base path

	mutationHookMu  sync.RWMutex
	onAddressChange func(address string)
	onSpendOutPoint func(txid string, vout uint32)
	onMempoolReset  func()
}

// SetMutationHooks installs callbacks invoked whenever mempool income/spend
// state changes so the indexer can immediately invalidate address query caches
// and confirmed UTXO validation caches (keeping 0-conf spends immediately visible).
func (m *MempoolManager) SetMutationHooks(onAddress func(string), onSpendOutPoint func(string, uint32), onReset func()) {
	if m == nil {
		return
	}
	m.mutationHookMu.Lock()
	m.onAddressChange = onAddress
	m.onSpendOutPoint = onSpendOutPoint
	m.onMempoolReset = onReset
	m.mutationHookMu.Unlock()
}

func (m *MempoolManager) notifyAddressChange(address string) {
	if m == nil || address == "" {
		return
	}
	m.mutationHookMu.RLock()
	fn := m.onAddressChange
	m.mutationHookMu.RUnlock()
	if fn != nil {
		fn(address)
	}
}

func (m *MempoolManager) notifySpendOutPoint(txid string, vout uint32) {
	if m == nil || txid == "" {
		return
	}
	m.mutationHookMu.RLock()
	fn := m.onSpendOutPoint
	m.mutationHookMu.RUnlock()
	if fn != nil {
		fn(txid, vout)
	}
}

func (m *MempoolManager) notifyMempoolReset() {
	if m == nil {
		return
	}
	m.mutationHookMu.RLock()
	fn := m.onMempoolReset
	m.mutationHookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (m *MempoolManager) notifyAddressKeys(keys []string) {
	if m == nil || len(keys) == 0 {
		return
	}
	m.mutationHookMu.RLock()
	fn := m.onAddressChange
	m.mutationHookMu.RUnlock()
	if fn == nil {
		return
	}
	for _, k := range keys {
		if idx := strings.IndexByte(k, '_'); idx > 0 {
			fn(k[:idx])
		}
	}
}

// NewMempoolManager creates a new mempool manager
func NewMempoolManager(basePath string, utxoStore *storage.PebbleStore, carrierStore *storage.PebbleStore, chainCfg *chaincfg.Params, zmqAddress []string) *MempoolManager {
	log.Printf("DEBUG: NewMempoolManager called with basePath=%s", basePath)

	incomeDBPath := basePath + "/mempool_income"
	spendDBPath := basePath + "/mempool_spend"

	log.Printf("Creating mempool databases at: income=%s, spend=%s", incomeDBPath, spendDBPath)

	// Check if base directory exists and is writable
	if err := os.MkdirAll(basePath, 0755); err != nil {
		log.Printf("ERROR: Failed to create base directory %s: %v", basePath, err)
		return nil
	}

	// Test write permission
	testFile := basePath + "/test_write_permission"
	if err := os.WriteFile(testFile, []byte("test"), 0644); err != nil {
		log.Printf("ERROR: No write permission in directory %s: %v", basePath, err)
		return nil
	}
	os.Remove(testFile) // Clean up test file

	log.Printf("Base directory %s exists and is accessible", basePath)

	// Create subdirectories for each database
	if err := os.MkdirAll(incomeDBPath, 0755); err != nil {
		log.Printf("ERROR: Failed to create income database directory %s: %v", incomeDBPath, err)
		return nil
	}
	if err := os.MkdirAll(spendDBPath, 0755); err != nil {
		log.Printf("ERROR: Failed to create spend database directory %s: %v", spendDBPath, err)
		return nil
	}

	mempoolIncomeDB, err := storage.NewSimpleDB(incomeDBPath)
	if err != nil {
		log.Printf("ERROR: Failed to create mempool income database at %s: %v", incomeDBPath, err)
		return nil
	}

	mempoolSpendDB, err := storage.NewSimpleDB(spendDBPath)
	if err != nil {
		log.Printf("ERROR: Failed to create mempool spend database at %s: %v", spendDBPath, err)
		mempoolIncomeDB.Close()
		return nil
	}

	m := &MempoolManager{
		utxoStore:       utxoStore,
		carrierStore:    carrierStore,
		MempoolIncomeDB: mempoolIncomeDB,
		MempoolSpendDB:  mempoolSpendDB,
		chainCfg:        chainCfg,
		basePath:        basePath,
	}

	// Open the MVC swap whitelist ledgers when configured (mempool/swap.go).
	m.initSwapDBs()
	// Open the MVC orderbook V2 ledgers when configured (mempool/orderbook.go).
	m.initOrderbookDBs()

	// Create ZMQ client, no longer passing db
	m.zmqClient = NewZMQClient(zmqAddress, nil)

	// Add "rawtx" topic monitoring
	for _, client := range m.zmqClient {
		client.AddTopic("rawtx", m.HandleRawTransaction)
	}
	return m
}

// Start starts the mempool manager
func (m *MempoolManager) Start() error {
	for _, client := range m.zmqClient {
		if err := client.Start(); err != nil {
			return fmt.Errorf("Failed to start ZMQ client %s: %w", client.address, err)
		}
	}
	return nil
}

// Stop stops the mempool manager
func (m *MempoolManager) Stop() {
	//m.zmqClient.Stop()
	for _, client := range m.zmqClient {
		client.Stop()
	}
	if m.MempoolIncomeDB != nil {
		m.MempoolIncomeDB.Close()
	}
	if m.MempoolSpendDB != nil {
		m.MempoolSpendDB.Close()
	}
	if m.MempoolSwapIncomeDB != nil {
		m.MempoolSwapIncomeDB.Close()
	}
	if m.MempoolSwapSpendDB != nil {
		m.MempoolSwapSpendDB.Close()
	}
	if m.MempoolSwapPointDB != nil {
		m.MempoolSwapPointDB.Close()
	}
	if m.MempoolOrderbookIncomeDB != nil {
		m.MempoolOrderbookIncomeDB.Close()
	}
	if m.MempoolOrderbookSpendDB != nil {
		m.MempoolOrderbookSpendDB.Close()
	}
	if m.MempoolOrderbookPointDB != nil {
		m.MempoolOrderbookPointDB.Close()
	}
}

// HandleRawTransaction processes raw transaction data
func (m *MempoolManager) HandleRawTransaction(topic string, data []byte) error {
	timeStr := strconv.FormatInt(time.Now().Unix(), 10)
	// 1. Parse raw transaction
	tx, err := DeserializeTransaction(data)
	if err != nil {
		return fmt.Errorf("Failed to parse transaction: %w", err)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	// 2. Process transaction outputs, create new UTXOs
	err = m.processOutputs(tx, timeStr)
	if err != nil {
		return fmt.Errorf("Failed to process transaction outputs: %w", err)
	}

	// 3. Process transaction inputs, mark spent UTXOs
	err = m.processInputs(tx, timeStr)
	if err != nil {
		return fmt.Errorf("Failed to process transaction inputs: %w", err)
	}

	// 3.5 MVC swap whitelist ledgers: record whitelisted outputs and the
	// spends draining prior pool UTXOs (0-conf chain tracking).
	if err = m.processSwapOutputs(tx, timeStr); err != nil {
		return fmt.Errorf("Failed to process swap outputs: %w", err)
	}
	if err = m.processSwapInputs(tx, timeStr); err != nil {
		return fmt.Errorf("Failed to process swap inputs: %w", err)
	}
	if err = m.processOrderbookOutputs(tx, timeStr); err != nil {
		return fmt.Errorf("Failed to process orderbook outputs: %w", err)
	}
	if err = m.processOrderbookInputs(tx, timeStr); err != nil {
		return fmt.Errorf("Failed to process orderbook inputs: %w", err)
	}

	// 4. Mark inscription carriers while the tx is still unconfirmed — the
	// exact window the 2026-10-28 incident exploited (reveal carriers spent
	// as change before confirmation).
	m.processCarriers(tx)

	return nil
}

// processOutputs processes transaction outputs, creates new UTXOs
func (m *MempoolManager) processOutputs(tx *wire.MsgTx, timeStr string) error {
	txHash := tx.TxHash().String()
	if config.GlobalConfig.RPC.Chain == "mvc" {
		txHash, _ = blockchain.GetNewHash(tx)
	}

	// Process each output
	var utxoData []string
	for i, out := range tx.TxOut {
		address := blockchain.GetAddressFromScript("", out.PkScript, m.chainCfg, config.GlobalConfig.RPC.Chain)
		// Create UTXO index for each address
		outputIndex := strconv.Itoa(i)
		utxoID := txHash + ":" + outputIndex
		//fmt.Println("Start processing deposit--------->", utxoID, address, out.Value)
		value := strconv.FormatInt(out.Value, 10)
		// Build storage key: addr1_tx1:0 format, value: UTXO amount
		// Store UTXO -> address mapping to mempool income database
		//err := m.mempoolIncomeDB.AddRecord(utxoID, address, []byte(value))
		key := common.ConcatBytesOptimized([]string{address, utxoID, timeStr}, "_")
		err := m.MempoolIncomeDB.AddMempolRecord(key, []byte(value))
		if err != nil {
			log.Printf("Failed to store mempool UTXO index %s -> %s: %v", utxoID, address, err)
			continue
		}
		m.notifyAddressChange(address)
		//address@amount@timestamp
		utxoData = append(utxoData, common.ConcatBytesOptimized([]string{address, value, timeStr}, "@"))
	}
	// Store to utxoStore under a mempool-private key. Confirmed rows are
	// owned by the indexer; writing them from the ZMQ side used to shadow or
	// shift entries and misattribute later spends (2026-10 incident).
	m.utxoStore.Set([]byte(mempoolTxRowPrefix+txHash), []byte(strings.Join(utxoData, ",")))
	return nil
}

// mempoolTxRowPrefix namespaces mempool-written utxo rows so they can never
// collide with the indexer's confirmed rows for the same txid.
const mempoolTxRowPrefix = "mem:"

// processInputs processes transaction inputs, marks spent UTXOs
func (m *MempoolManager) processInputs(tx *wire.MsgTx, timeStr string) error {
	// Skip mining transactions
	if IsCoinbaseTx(tx) {
		return nil
	}

	txHash := tx.TxHash().String()
	if config.GlobalConfig.RPC.Chain == "mvc" {
		txHash, _ = blockchain.GetNewHash(tx)
	}

	// Process each input
	for _, in := range tx.TxIn {
		// Build spent UTXO ID
		prevTxHash := in.PreviousOutPoint.Hash.String()
		prevOutputIndex := strconv.Itoa(int(in.PreviousOutPoint.Index))
		//find address
		address, err := m.GetUtxoAddress(prevTxHash, in.PreviousOutPoint.Index)
		if err != nil {
			// Local rows can miss the parent (row loss, drifted vout
			// entries, ZMQ reordering). Resolve read-only from the node so
			// the spend still lands in the ledger instead of silently
			// dropping and inflating balance_satoshi later.
			address, err = m.resolveAddressFromNode(prevTxHash, in.PreviousOutPoint.Index)
			if err != nil {
				log.Printf("Failed to resolve mempool spend address for %s:%d: %v", prevTxHash, in.PreviousOutPoint.Index, err)
				continue
			}
		}
		spentUtxoID := address + "_" + prevTxHash + ":" + prevOutputIndex + "_" + timeStr
		// Store spent UTXO ID to mempool spend database
		m.MempoolSpendDB.AddMempolRecord(spentUtxoID, []byte(txHash))
		m.notifyAddressChange(address)
		m.notifySpendOutPoint(prevTxHash, in.PreviousOutPoint.Index)
	}

	return nil
}
func (m *MempoolManager) GetUtxoAddress(txHash string, index uint32) (string, error) {
	utxostr, err := m.utxoStore.Get([]byte(txHash))
	if err != nil {
		utxostr, err = m.utxoStore.Get([]byte(mempoolTxRowPrefix + txHash))
		if err != nil {
			return "", err
		}
	}
	address, ok := storage.ExtractAddressFromUtxoRow(utxostr, int(index))
	if !ok {
		return "", fmt.Errorf("No UTXOs found for transaction %s", txHash)
	}
	return address, nil
}

// SetChainClient wires the node client used by resolveAddressFromNode when
// the local confirmed/mempool rows cannot resolve an input's address.
func (m *MempoolManager) SetChainClient(client *blockchain.Client) {
	m.chainClient = client
}

// resolveAddressFromNode resolves an outpoint's address via a read-only node
// RPC. It never writes rows: confirmed rows are owned by the indexer, and
// ZMQ-side writes to them misattribute later spends (2026-10 incident).
func (m *MempoolManager) resolveAddressFromNode(txHash string, index uint32) (string, error) {
	if m.chainClient == nil {
		return "", fmt.Errorf("no chain client configured")
	}
	tx, err := m.chainClient.GetRawTransaction(txHash)
	if err != nil {
		return "", err
	}
	msgTx := tx.MsgTx()
	if uint32(len(msgTx.TxOut)) <= index {
		return "", fmt.Errorf("output index %d out of range for %s (%d outputs)", index, txHash, len(msgTx.TxOut))
	}
	return blockchain.GetAddressFromScript("", msgTx.TxOut[index].PkScript, m.chainCfg, config.GlobalConfig.RPC.Chain), nil
}

// SetCarrierGate attaches the in-memory bloom gate over the carrier store.
func (m *MempoolManager) SetCarrierGate(gate *storage.BloomGate) {
	m.carrierGate = gate
}

// GetUtxoAmount resolves an input's satoshi amount from the confirmed
// utxoStore row or the mempool-owned row; -1 when unknown.
func (m *MempoolManager) GetUtxoAmount(txHash string, index uint32) int64 {
	row, err := m.utxoStore.Get([]byte(txHash))
	if err != nil || len(row) == 0 {
		row, err = m.utxoStore.Get([]byte(mempoolTxRowPrefix + txHash))
		if err != nil || len(row) == 0 {
			return -1
		}
	}
	_, amount, ok := storage.ExtractUtxoRowEntry(row, int(index))
	if !ok {
		return -1
	}
	return amount
}

// processCarriers marks outputs that carry inscriptions. Records share the
// confirmed carrier store keyed by outpoint; when the tx confirms, the
// indexer recomputes and overwrites them. Records of evicted mempool txs
// linger harmlessly: lookups only happen for listed UTXOs.
func (m *MempoolManager) processCarriers(tx *wire.MsgTx) {
	if m.carrierStore == nil || config.GlobalConfig.RPC.Chain != "btc" {
		return
	}
	if IsCoinbaseTx(tx) {
		return
	}
	reveals := inscription.ParseReveals(tx)
	inputPoints := make([]string, len(tx.TxIn))
	inputAmounts := make([]int64, len(tx.TxIn))
	inputEntries := make([][]inscription.Entry, len(tx.TxIn))
	foundCarriers := false
	for idx, in := range tx.TxIn {
		inputPoints[idx] = in.PreviousOutPoint.String()
		if m.carrierGate.MightContain(inputPoints[idx]) {
			if raw, err := m.carrierStore.Get([]byte(inputPoints[idx])); err == nil && len(raw) > 0 {
				inputEntries[idx] = inscription.DecodeEntriesBounded(string(raw))
				if len(inputEntries[idx]) > 0 {
					foundCarriers = true
				}
			}
		}
		inputAmounts[idx] = m.GetUtxoAmount(in.PreviousOutPoint.Hash.String(), in.PreviousOutPoint.Index)
	}
	if len(reveals) == 0 && !foundCarriers {
		return
	}
	txHash := tx.TxHash().String()
	outputAmounts := make([]int64, len(tx.TxOut))
	for idx, out := range tx.TxOut {
		outputAmounts[idx] = out.Value
	}
	perOutput := inscription.ComputeOutputCarriers(txHash, reveals, inputEntries, inputAmounts, outputAmounts)
	for idx, entries := range perOutput {
		if len(entries) == 0 {
			continue
		}
		key := txHash + ":" + strconv.Itoa(idx)
		if err := m.carrierStore.Set([]byte(key), []byte(inscription.EncodeEntries(entries))); err != nil {
			log.Printf("[Carrier] failed to store %s: %v", key, err)
		} else {
			m.carrierGate.Add(key)
		}
	}
}

// DeserializeTransaction deserializes byte array to transaction
func DeserializeTransaction(data []byte) (*wire.MsgTx, error) {
	tx := wire.NewMsgTx(wire.TxVersion)
	err := tx.Deserialize(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return tx, nil
}

// ExtractAddressesFromOutput extracts addresses from transaction output
func ExtractAddressesFromOutput(out *wire.TxOut, chainCfg *chaincfg.Params) ([]string, error) {
	// Parse output script
	_, addresses, _, err := txscript.ExtractPkScriptAddrs(out.PkScript, chainCfg)
	if err != nil {
		return nil, err
	}

	// Convert to string array
	result := make([]string, len(addresses))
	for i, addr := range addresses {
		result[i] = addr.String()
	}

	return result, nil
}

// IsCoinbaseTx checks if transaction is a mining transaction
func IsCoinbaseTx(tx *wire.MsgTx) bool {
	// Mining transaction has only one input
	if len(tx.TxIn) != 1 {
		return false
	}

	// Mining transaction's previous output hash is 0
	zeroHash := &wire.OutPoint{
		Hash:  chainhash.Hash{},
		Index: 0xffffffff,
	}

	return tx.TxIn[0].PreviousOutPoint.Hash == zeroHash.Hash &&
		tx.TxIn[0].PreviousOutPoint.Index == zeroHash.Index
}

// ProcessNewBlockTxs processes transactions in new blocks, cleans mempool records
func (m *MempoolManager) ProcessNewBlockTxs(incomeUtxoList []common.Utxo, spendTxList []string) error {
	if len(incomeUtxoList) == 0 {
		return nil
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	//log.Printf("Processing %d transactions in new block, cleaning mempool records", len(incomeUtxoList))

	// Delete income
	for _, utxo := range incomeUtxoList {
		// 1. Delete related records from mempool income database
		//fmt.Println("delete", utxo.TxID, utxo.Address)

		//err := m.mempoolIncomeDB.DeleteRecord(utxo.TxID, utxo.Address)
		delKey := common.ConcatBytesOptimized([]string{utxo.Address, utxo.TxID}, "_")
		err := m.MempoolIncomeDB.DeleteMempolRecordByPreKey(delKey)
		if err != nil {
			log.Printf("Failed to delete mempool income record %s: %v", utxo.TxID, err)
		} else {
			m.notifyAddressChange(utxo.Address)
		}
		//log.Printf("Cleaned mempool record for transaction %s", txid)
	}
	// Delete spend
	for _, txid := range spendTxList {
		parts := strings.Split(txid, ":")
		if len(parts) != 2 {
			continue
		}
		// convert output index string to int
		idx, err := strconv.Atoi(parts[1])
		if err != nil {
			log.Printf("Invalid output index in spend tx %s: %v", txid, err)
			continue
		}
		address, err := m.GetUtxoAddress(parts[0], uint32(idx))
		if err != nil {
			continue
		}
		// Trailing separator keeps the prefix scan on this exact outpoint's
		// records: a bare "addr_P:1" prefix also matched P:10/P:11 spend
		// records of sibling outputs that are still live in the mempool, so
		// confirming one tx silently erased a sibling tx's spend record and
		// inflated its unconfirmed balance (reconciler cannot restore it).
		delKey := common.ConcatBytesOptimized([]string{address, txid, ""}, "_")
		err = m.MempoolSpendDB.DeleteMempolRecordByPreKey(delKey)
		if err != nil {
			log.Printf("Failed to delete mempool spend record %s: %v", txid, err)
		} else {
			m.notifyAddressChange(address)
		}
	}
	return nil
}

// CleanByHeight cleans mempool records by block height
func (m *MempoolManager) CleanByHeight(height int, bcClient interface{}) error {
	log.Printf("Starting to clean mempool, processing to block height: %d", height)

	// Try to assert bcClient as blockchain.Client type
	client, ok := bcClient.(*blockchain.Client)
	if !ok {
		return fmt.Errorf("Unsupported blockchain client type")
	}

	// Get block hash at this height
	blockHash, err := client.GetBlockHash(int64(height))
	if err != nil {
		return fmt.Errorf("Failed to get block hash: %w", err)
	}

	// Get block details
	block, err := client.GetBlock(blockHash)
	if err != nil {
		return fmt.Errorf("Failed to get block information: %w", err)
	}

	// Extract incomeUtxo list
	var incomeUtxoList []common.Utxo
	var spendTxList []string
	for _, tx := range block.Tx {
		for _, in := range tx.Vin {
			id := in.Txid
			if id == "" {
				id = "0000000000000000000000000000000000000000000000000000000000000000"
			}
			spendTxList = append(spendTxList, common.ConcatBytesOptimized([]string{id, strconv.Itoa(int(in.Vout))}, ":"))
		}

		for k, out := range tx.Vout {
			address := blockchain.GetAddressFromScript(out.ScriptPubKey.Hex, nil, config.GlobalNetwork, config.GlobalConfig.RPC.Chain)
			txId := common.ConcatBytesOptimized([]string{tx.Txid, strconv.Itoa(k)}, ":")
			incomeUtxoList = append(incomeUtxoList, common.Utxo{TxID: txId, Address: address})
		}
	}
	// Clean mempool records
	return m.ProcessNewBlockTxs(incomeUtxoList, spendTxList)
}

// mempoolRecordTime extracts the trailing "_<unixTime>" field shared by all
// mempool ledger keys ("income: <address>_<txid>:<vout>_<unixTime>", spend:
// "<address>_<prevTxid>:<vout>_<unixTime>").
func mempoolRecordTime(key string) (ts int64, ok bool) {
	idx := strings.LastIndex(key, "_")
	if idx < 0 {
		return 0, false
	}
	ts, err := strconv.ParseInt(key[idx+1:], 10, 64)
	if err != nil {
		return 0, false
	}
	return ts, true
}

// parseMempoolIncomeKey splits an income ledger key into the creating txid and
// the record time.
func parseMempoolIncomeKey(key string) (txid string, ts int64, ok bool) {
	last := strings.LastIndex(key, "_")
	if last < 0 {
		return "", 0, false
	}
	first := strings.Index(key, "_")
	if first < 0 || first == last {
		return "", 0, false
	}
	point := key[first+1 : last]
	colon := strings.Index(point, ":")
	if colon <= 0 {
		return "", 0, false
	}
	txid = point[:colon]
	ts, ok = mempoolRecordTime(key)
	if !ok {
		return "", 0, false
	}
	return txid, ts, true
}

// parseMempoolSpendEntry splits a spend ledger entry. The key only embeds the
// spent prevout txid; the txid that matters for liveness (the spending
// transaction) is carried in the value.
func parseMempoolSpendEntry(key, value string) (spendingTxid string, ts int64, ok bool) {
	if value == "" {
		return "", 0, false
	}
	ts, ok = mempoolRecordTime(key)
	if !ok {
		return "", 0, false
	}
	return value, ts, true
}

// ReconcileStaleEntries drops mempool ledger entries whose transactions no
// longer exist in the node's mempool. The rawtx ZMQ feed only announces
// entries; confirmations clean records through block processing, but
// evictions are silent, so without this sweep an evicted transaction keeps
// weighing on address balances forever (stuck negative
// balance_satoshi - confirmed_balance in /balance).
//
// Entries younger than maxAge are never touched, and a failed mempool fetch
// aborts the sweep without deleting anything. Confirmed transactions missing
// from the node mempool are safe to drop here too: the confirmed side of the
// ledger already accounts for them.
func (m *MempoolManager) ReconcileStaleEntries(bcClient interface{}, maxAge time.Duration) (removed int, err error) {
	client, ok := bcClient.(*blockchain.Client)
	if !ok {
		return 0, fmt.Errorf("Unsupported blockchain client type")
	}

	liveTxIDs, err := client.GetRawMempool()
	if err != nil {
		return 0, fmt.Errorf("Failed to get mempool transaction list: %w", err)
	}
	live := make(map[string]struct{}, len(liveTxIDs))
	for _, txid := range liveTxIDs {
		live[txid] = struct{}{}
	}

	cutoff := time.Now().Add(-maxAge).Unix()

	m.mu.RLock()
	defer m.mu.RUnlock()

	var incomeKeys, spendKeys []string
	err = m.MempoolIncomeDB.IterateKeyValues(func(key, value []byte) error {
		txid, ts, ok := parseMempoolIncomeKey(string(key))
		if ok && ts <= cutoff {
			if _, isLive := live[txid]; !isLive {
				incomeKeys = append(incomeKeys, string(key))
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	err = m.MempoolSpendDB.IterateKeyValues(func(key, value []byte) error {
		spendingTxid, ts, ok := parseMempoolSpendEntry(string(key), string(value))
		if ok && ts <= cutoff {
			if _, isLive := live[spendingTxid]; !isLive {
				spendKeys = append(spendKeys, string(key))
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	if len(incomeKeys) > 0 {
		if err = m.MempoolIncomeDB.BatchDeleteMempolRecord(incomeKeys); err != nil {
			return 0, fmt.Errorf("Failed to delete stale mempool income records: %w", err)
		}
		m.notifyAddressKeys(incomeKeys)
	}
	if len(spendKeys) > 0 {
		if err = m.MempoolSpendDB.BatchDeleteMempolRecord(spendKeys); err != nil {
			return 0, fmt.Errorf("Failed to delete stale mempool spend records: %w", err)
		}
		m.notifyAddressKeys(spendKeys)
	}
	swapRemoved, swapErr := m.reconcileSwapStaleEntries(live, cutoff)
	if swapErr != nil {
		return 0, fmt.Errorf("Failed to reconcile stale swap mempool records: %w", swapErr)
	}
	obRemoved, obErr := m.reconcileOrderbookStaleEntries(live, cutoff)
	if obErr != nil {
		return 0, fmt.Errorf("Failed to reconcile stale orderbook mempool records: %w", obErr)
	}
	removed = len(incomeKeys) + len(spendKeys) + swapRemoved + obRemoved
	if removed > 0 {
		log.Printf("ReconcileStaleEntries removed %d stale income and %d stale spend records absent from the node mempool", len(incomeKeys), len(spendKeys))
	}
	return removed, nil
}

// InitializeMempool fetches and processes all current mempool transactions from the node at startup
// This method runs asynchronously to avoid blocking the main program
func (m *MempoolManager) InitializeMempool(bcClient interface{}) {
	// Wire the ZMQ reconnect callback: on every reconnection the node's
	// current mempool is re-ingested (non-wiping, bounded) to close the gap
	// left by transactions announced while disconnected. The callback
	// captures bcClient by value; wiring is idempotent across restarts.
	m.mu.Lock()
	for _, client := range m.zmqClient {
		bc := bcClient
		client.SetReconnectCallback(func() {
			if err := m.InitializeMempoolSync(bc); err != nil {
				log.Printf("Mempool reconnect re-ingest failed: %v", err)
			}
		})
	}
	m.mu.Unlock()

	// Use a separate goroutine to avoid blocking the main program
	go func() {
		if err := m.InitializeMempoolSync(bcClient); err != nil {
			log.Printf("Failed to initialize mempool: %v", err)
		}
	}()
}

// InitializeMempoolSync fetches and processes all current mempool transactions
// from the node synchronously, so callers can verify the refresh succeeded
func (m *MempoolManager) InitializeMempoolSync(bcClient interface{}) error {
	log.Printf("Starting mempool data initialization...")

	// Assert as blockchain.Client
	client, ok := bcClient.(*blockchain.Client)
	if !ok {
		return fmt.Errorf("failed to initialize mempool: unsupported blockchain client type")
	}

	// Get all transaction IDs in the mempool
	txids, err := client.GetRawMempool()
	if err != nil {
		return fmt.Errorf("failed to get mempool transaction list: %w", err)
	}

	log.Printf("Fetched %d mempool transactions from node, start processing...", len(txids))

	// Process transactions in batches, 500 per batch to avoid excessive memory usage
	batchSize := 500
	totalBatches := (len(txids) + batchSize - 1) / batchSize

	for batchIdx := 0; batchIdx < totalBatches; batchIdx++ {
		start := batchIdx * batchSize
		end := start + batchSize
		if end > len(txids) {
			end = len(txids)
		}

		// Process current batch
		currentBatch := txids[start:end]
		log.Printf("Processing mempool transaction batch %d/%d (%d transactions)", batchIdx+1, totalBatches, len(currentBatch))
		timeStr := strconv.FormatInt(time.Now().Unix(), 10)
		for _, txid := range currentBatch {
			// Get transaction details
			tx, err := client.GetRawTransaction(txid)
			if err != nil {
				log.Printf("Failed to get transaction details %s: %v", txid, err)
				continue
			}

			// Use existing transaction processing methods
			msgTx := tx.MsgTx()

			m.mu.RLock()
			// Process outputs first (create new UTXOs)
			if err := m.processOutputs(msgTx, timeStr); err != nil {
				log.Printf("Failed to process transaction outputs %s: %v", txid, err)
				m.mu.RUnlock()
				continue
			}

			// Then process inputs (mark spent UTXOs)
			if err := m.processInputs(msgTx, timeStr); err != nil {
				log.Printf("Failed to process transaction inputs %s: %v", txid, err)
				m.mu.RUnlock()
				continue
			}
			m.processCarriers(msgTx)
			m.mu.RUnlock()
		}

		// After batch is processed, pause briefly to allow other programs to execute
		// Avoid sustained high load
		time.Sleep(10 * time.Millisecond)
	}

	log.Printf("Mempool data initialization complete, processed %d transactions in total", len(txids))
	return nil
}

// CleanAllMempool cleans all mempool data for complete rebuild
func (m *MempoolManager) CleanAllMempool() error {
	log.Println("Resetting mempool data by deleting physical files...")

	// Save ZMQ address for later reconstruction
	// zmqAddress := ""
	// if m.zmqClient != nil {
	// 	zmqAddress = m.zmqClient.address
	// }

	// Use basePath and fixed table names to get database file paths
	incomeDbPath := m.basePath + "/mempool_income"
	spendDbPath := m.basePath + "/mempool_spend"

	// Acquire write lock to prevent concurrent reads during DB close/recreate
	m.mu.Lock()
	defer m.mu.Unlock()

	// No longer try to detect database status, directly use defer and recover to handle possible panics
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Exception caught during cleanup: %v, continuing with file deletion", r)
		}
	}()

	// Safely close database connections
	log.Println("Closing existing mempool database connections...")
	// Use recover to avoid panic from repeated closing
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("Error occurred while closing income database: %v", r)
			}
		}()
		if m.MempoolIncomeDB != nil {
			m.MempoolIncomeDB.Close()
		}
	}()

	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("Error occurred while closing spend database: %v", r)
			}
		}()
		if m.MempoolSpendDB != nil {
			m.MempoolSpendDB.Close()
		}
	}()

	// Delete physical files
	log.Printf("Deleting mempool income database: %s", incomeDbPath)
	if err := os.RemoveAll(incomeDbPath); err != nil {
		log.Printf("Failed to delete mempool income database: %v", err)
		// Recreate connection after failure
		newIncomeDB, err := storage.NewSimpleDB(incomeDbPath)
		if err != nil {
			log.Printf("Failed to recreate mempool income database: %v", err)
		} else {
			m.MempoolIncomeDB = newIncomeDB
		}
		return err
	}

	log.Printf("Deleting mempool spend database: %s", spendDbPath)
	if err := os.RemoveAll(spendDbPath); err != nil {
		log.Printf("Failed to delete mempool spend database: %v", err)
		// Recreate connection after failure
		newIncomeDB, err := storage.NewSimpleDB(incomeDbPath)
		if err != nil {
			log.Printf("Failed to recreate mempool income database: %v", err)
		} else {
			m.MempoolIncomeDB = newIncomeDB
		}
		newSpendDB, err := storage.NewSimpleDB(spendDbPath)
		if err != nil {
			log.Printf("Failed to recreate mempool spend database: %v", err)
		} else {
			m.MempoolSpendDB = newSpendDB
		}
		return err
	}

	// Recreate databases
	log.Println("Recreating mempool databases...")
	newIncomeDB, err := storage.NewSimpleDB(incomeDbPath)
	if err != nil {
		log.Printf("Failed to recreate mempool income database: %v", err)
		return err
	}

	newSpendDB, err := storage.NewSimpleDB(spendDbPath)
	if err != nil {
		newIncomeDB.Close()
		log.Printf("Failed to recreate mempool spend database: %v", err)
		return err
	}

	// Update database references
	m.MempoolIncomeDB = newIncomeDB
	m.MempoolSpendDB = newSpendDB
	m.rebuildSwapDBs()
	m.rebuildOrderbookDBs()
	zmqAddress := config.GlobalConfig.ZMQAddress
	m.zmqClient = NewZMQClient(zmqAddress, nil)
	// Add "rawtx" topic monitoring
	for _, client := range m.zmqClient {
		client.AddTopic("rawtx", m.HandleRawTransaction)
	}

	m.notifyMempoolReset()
	log.Println("Mempool data completely reset")
	return nil
}

// GetBasePath returns the base path for mempool data
func (m *MempoolManager) GetBasePath() string {
	return m.basePath
}

// RebuildMempool rebuilds the mempool data (deletes and reinitializes the database and ZMQ listening)
func (m *MempoolManager) RebuildMempool() error {
	log.Println("Resetting mempool data by deleting physical files...")

	// zmqAddress := ""
	// if m.zmqClient != nil {
	// 	zmqAddress = m.zmqClient.address
	// }

	incomeDbPath := m.basePath + "/mempool_income"
	spendDbPath := m.basePath + "/mempool_spend"

	// Stop the old ZMQ clients before acquiring the write lock: an in-flight
	// HandleRawTransaction holds mu.RLock and runs on the ZMQ listener
	// goroutine, so calling Stop while holding mu.Lock would deadlock inside
	// ZMQClient.Stop's wg.Wait. Stopping first also prevents the replaced
	// clients from listening twice after the rebuild.
	log.Println("Stopping old ZMQ clients before rebuild...")
	for _, client := range m.zmqClient {
		client.Stop()
	}

	// Acquire write lock to prevent concurrent reads during DB close/recreate
	m.mu.Lock()
	defer m.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			log.Printf("Exception caught during rebuild: %v, continuing with file deletion", r)
		}
	}()

	log.Println("Closing existing mempool database connections...")
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("Error occurred while closing income database: %v", r)
			}
		}()
		if m.MempoolIncomeDB != nil {
			m.MempoolIncomeDB.Close()
		}
	}()
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("Error occurred while closing spend database: %v", r)
			}
		}()
		if m.MempoolSpendDB != nil {
			m.MempoolSpendDB.Close()
		}
	}()

	log.Printf("Deleting mempool income database: %s", incomeDbPath)
	if err := os.RemoveAll(incomeDbPath); err != nil {
		log.Printf("Failed to delete mempool income database: %v", err)
		return err
	}

	log.Printf("Deleting mempool spend database: %s", spendDbPath)
	if err := os.RemoveAll(spendDbPath); err != nil {
		log.Printf("Failed to delete mempool spend database: %v", err)
		return err
	}

	log.Println("Recreating mempool databases...")
	newIncomeDB, err := storage.NewSimpleDB(incomeDbPath)
	if err != nil {
		log.Printf("Failed to recreate mempool income database: %v", err)
		return err
	}
	newSpendDB, err := storage.NewSimpleDB(spendDbPath)
	if err != nil {
		newIncomeDB.Close()
		log.Printf("Failed to recreate mempool spend database: %v", err)
		return err
	}
	m.MempoolIncomeDB = newIncomeDB
	m.MempoolSpendDB = newSpendDB
	m.rebuildSwapDBs()
	m.rebuildOrderbookDBs()

	// if zmqAddress != "" {
	// 	log.Println("Recreating ZMQ client...")
	// 	m.zmqClient = NewZMQClient(zmqAddress, nil)
	// 	log.Println("Re-adding ZMQ listening topics...")
	// 	m.zmqClient.AddTopic("rawtx", m.HandleRawTransaction)
	// }
	zmqAddress := config.GlobalConfig.ZMQAddress
	m.zmqClient = NewZMQClient(zmqAddress, nil)
	// Add "rawtx" topic monitoring
	for _, client := range m.zmqClient {
		client.AddTopic("rawtx", m.HandleRawTransaction)
	}

	m.notifyMempoolReset()
	log.Println("Mempool data completely rebuilt")
	return nil
}
