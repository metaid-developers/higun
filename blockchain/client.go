package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"log"
	"math"
	"math/big"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	bsvwire "github.com/bitcoinsv/bsvd/wire"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"

	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/common"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/diagnostics"
	"github.com/metaid/utxo_indexer/indexer"

	"github.com/metaid/utxo_indexer/syslogs"
)

type Client struct {
	rpcClient            *rpcclient.Client
	Rpc                  *rpcclient.Client
	cfg                  *config.Config
	params               *chaincfg.Params
	adapter              ChainAdapter // New: Chain adapter
	txIDAliasResolver    TxIDAliasResolver
	validationHTTPMu     sync.Mutex
	validationHTTPClient *http.Client
}

type TxIDAliasResolver interface {
	ResolveTxIDAlias(txid string) (string, bool, error)
}

func (c *Client) SetTxIDAliasResolver(resolver TxIDAliasResolver) {
	if c == nil {
		return
	}
	c.txIDAliasResolver = resolver
}

func memoryCheckpointCgroupRoot() string {
	if config.GlobalConfig == nil {
		return ""
	}
	return config.GlobalConfig.MemoryBudget.CgroupRoot
}

// GetBlockByHeight wraps adapter's GetBlock for indexer warmup
func (c *Client) GetBlockByHeight(height int64) (*indexer.Block, error) {
	if c.adapter != nil {
		return c.adapter.GetBlock(height)
	}
	return nil, fmt.Errorf("chain adapter not initialized")
}

var RpcClient *rpcclient.Client

var ErrTransactionNotFound = errors.New("transaction not found")

type TxDetail struct {
	TxID          string     `json:"txid"`
	Confirmed     bool       `json:"confirmed"`
	Mempool       bool       `json:"mempool"`
	Confirmations uint64     `json:"confirmations"`
	Height        *int64     `json:"height,omitempty"`
	BlockHash     string     `json:"blockHash,omitempty"`
	BlockTime     *int64     `json:"blockTime,omitempty"`
	Inputs        []TxInput  `json:"inputs"`
	Outputs       []TxOutput `json:"outputs"`
	Size          int32      `json:"size,omitempty"`
	Vsize         int32      `json:"vsize,omitempty"`
}

type TxInput struct {
	TxID     string `json:"txid,omitempty"`
	Vout     uint32 `json:"vout"`
	Coinbase string `json:"coinbase,omitempty"`
}

type TxOutput struct {
	Vout    uint32 `json:"vout"`
	Address string `json:"address,omitempty"`
	Satoshi uint64 `json:"satoshi"`
}

func txDetailFromVerbose(raw *btcjson.TxRawResult) (*TxDetail, error) {
	if raw == nil || strings.TrimSpace(raw.Txid) == "" {
		return nil, ErrTransactionNotFound
	}
	detail := &TxDetail{
		TxID:          strings.ToLower(strings.TrimSpace(raw.Txid)),
		Confirmed:     raw.Confirmations > 0,
		Mempool:       raw.Confirmations == 0,
		Confirmations: raw.Confirmations,
		BlockHash:     raw.BlockHash,
		Inputs:        make([]TxInput, 0, len(raw.Vin)),
		Outputs:       make([]TxOutput, 0, len(raw.Vout)),
		Size:          raw.Size,
		Vsize:         raw.Vsize,
	}
	if raw.Blocktime > 0 {
		detail.BlockTime = int64Ptr(raw.Blocktime)
	}
	for _, in := range raw.Vin {
		detail.Inputs = append(detail.Inputs, TxInput{TxID: in.Txid, Vout: in.Vout, Coinbase: in.Coinbase})
	}
	for _, out := range raw.Vout {
		satoshi, err := rpcAmountToSatoshis(json.Number(strconv.FormatFloat(out.Value, 'f', 8, 64)))
		if err != nil {
			return nil, fmt.Errorf("parse tx output value: %w", err)
		}
		address := out.ScriptPubKey.Address
		if address == "" && len(out.ScriptPubKey.Addresses) > 0 {
			address = out.ScriptPubKey.Addresses[0]
		}
		detail.Outputs = append(detail.Outputs, TxOutput{Vout: out.N, Address: address, Satoshi: satoshi})
	}
	return detail, nil
}

type txRawDetailJSON struct {
	Txid          string            `json:"txid"`
	Size          int32             `json:"size"`
	Vsize         int32             `json:"vsize"`
	BlockHash     string            `json:"blockhash"`
	Confirmations uint64            `json:"confirmations"`
	Blocktime     int64             `json:"blocktime"`
	Vin           []txRawInputJSON  `json:"vin"`
	Vout          []txRawOutputJSON `json:"vout"`
}

type txRawInputJSON struct {
	Txid     string `json:"txid"`
	Vout     uint32 `json:"vout"`
	Coinbase string `json:"coinbase"`
}

type txRawOutputJSON struct {
	N            uint32                  `json:"n"`
	Value        json.Number             `json:"value"`
	ScriptPubKey txRawScriptPubKeyResult `json:"scriptPubKey"`
}

type txRawScriptPubKeyResult struct {
	Address   string   `json:"address"`
	Addresses []string `json:"addresses"`
}

func txDetailFromRawJSON(body []byte) (*TxDetail, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()

	var raw txRawDetailJSON
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode raw transaction detail: %w", err)
	}
	if strings.TrimSpace(raw.Txid) == "" {
		return nil, ErrTransactionNotFound
	}

	detail := &TxDetail{
		TxID:          strings.ToLower(strings.TrimSpace(raw.Txid)),
		Confirmed:     raw.Confirmations > 0,
		Mempool:       raw.Confirmations == 0,
		Confirmations: raw.Confirmations,
		BlockHash:     raw.BlockHash,
		Inputs:        make([]TxInput, 0, len(raw.Vin)),
		Outputs:       make([]TxOutput, 0, len(raw.Vout)),
		Size:          raw.Size,
		Vsize:         raw.Vsize,
	}
	if raw.Blocktime > 0 {
		detail.BlockTime = int64Ptr(raw.Blocktime)
	}
	for _, in := range raw.Vin {
		detail.Inputs = append(detail.Inputs, TxInput{TxID: in.Txid, Vout: in.Vout, Coinbase: in.Coinbase})
	}
	for _, out := range raw.Vout {
		satoshi, err := rpcAmountToSatoshis(out.Value)
		if err != nil {
			return nil, fmt.Errorf("parse tx output value: %w", err)
		}
		address := out.ScriptPubKey.Address
		if address == "" && len(out.ScriptPubKey.Addresses) > 0 {
			address = out.ScriptPubKey.Addresses[0]
		}
		detail.Outputs = append(detail.Outputs, TxOutput{Vout: out.N, Address: address, Satoshi: satoshi})
	}
	return detail, nil
}

func int64Ptr(value int64) *int64 {
	return &value
}

// NewClientWithAdapter creates client using adapter architecture
func NewClientWithAdapter(cfg *config.Config) (*Client, error) {
	// Use factory method to create adapter
	adapter, err := NewChainAdapter(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create chain adapter: %w", err)
	}

	// Connect to node
	if err := adapter.Connect(); err != nil {
		return nil, err
	}

	// Get chain parameters
	params := adapter.GetChainParams()

	return &Client{
		rpcClient: RpcClient, // Adapter has already set global RpcClient
		cfg:       cfg,
		params:    params,
		Rpc:       RpcClient,
		adapter:   adapter,
	}, nil
}

func NewClient(cfg *config.Config) (*Client, error) {
	connCfg := &rpcclient.ConnConfig{
		Host:         fmt.Sprintf("%s:%s", cfg.RPC.Host, cfg.RPC.Port),
		User:         cfg.RPC.User,
		Pass:         cfg.RPC.Password,
		HTTPPostMode: true,
		DisableTLS:   true,
	}

	client, err := rpcclient.New(connCfg, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create RPC client: %w", err)
	}

	params, err := cfg.GetChainParams()
	if err != nil {
		return nil, fmt.Errorf("failed to get chain params: %w", err)
	}
	// Set global RPC client
	RpcClient = client
	return &Client{
		rpcClient: client,
		cfg:       cfg,
		params:    params,
		Rpc:       client,
	}, nil
}

func (c *Client) GetBlock2(hash *chainhash.Hash) (*btcutil.Block, error) {
	msgBlock, err := c.rpcClient.GetBlock(hash)
	if err != nil {
		return nil, fmt.Errorf("failed to get block %s: %w", hash, err)
	}
	return btcutil.NewBlock(msgBlock), nil
}
func (c *Client) GetBlock(hash *chainhash.Hash) (*btcjson.GetBlockVerboseTxResult, error) {
	//msgBlock, err := c.rpcClient.GetBlock(hash)
	return c.rpcClient.GetBlockVerboseTx(hash)
}
func (c *Client) GetBlockOnlyTxId(hash *chainhash.Hash) (*btcjson.GetBlockVerboseResult, error) {
	return c.rpcClient.GetBlockVerbose(hash)
}
func (c *Client) GetBlockHeader(hash *chainhash.Hash) (*wire.BlockHeader, error) {
	return c.rpcClient.GetBlockHeader(hash)
}

func (c *Client) GetBlockHash(height int64) (*chainhash.Hash, error) {
	hash, err := c.rpcClient.GetBlockHash(height)
	if err != nil {
		return nil, fmt.Errorf("failed to get block hash at height %d: %w", height, err)
	}
	return hash, nil
}

func (c *Client) GetBestBlockHash() (*chainhash.Hash, error) {
	hash, err := c.rpcClient.GetBestBlockHash()
	if err != nil {
		return nil, fmt.Errorf("failed to get best block hash: %w", err)
	}
	return hash, nil
}

func (c *Client) GetRawTransaction(txHashStr string) (*btcutil.Tx, error) {
	txHash, err := chainhash.NewHashFromStr(txHashStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse transaction hash %s: %w", txHashStr, err)
	}
	tx, err := c.rpcClient.GetRawTransaction(txHash)
	if err != nil {
		return nil, fmt.Errorf("failed to get transaction %s: %w", txHash, err)
	}
	return tx, nil
}

func (c *Client) GetTransactionDetail(txid string) (*TxDetail, error) {
	requestedTxID := strings.ToLower(strings.TrimSpace(txid))
	detail, err := c.getTransactionDetailByTxID(requestedTxID)
	if err == nil {
		return detail, nil
	}
	if !errors.Is(err, ErrTransactionNotFound) {
		return nil, err
	}
	aliasTxID, ok, resolveErr := c.resolveMVCTxIDAlias(requestedTxID)
	if resolveErr != nil {
		return nil, fmt.Errorf("resolve mvc txid alias: %w", resolveErr)
	}
	if !ok {
		return nil, err
	}
	detail, aliasErr := c.getTransactionDetailByTxID(aliasTxID)
	if aliasErr != nil {
		return nil, aliasErr
	}
	detail.TxID = requestedTxID
	return detail, nil
}

func (c *Client) getTransactionDetailByTxID(txid string) (*TxDetail, error) {
	txHash, err := chainhash.NewHashFromStr(txid)
	if err != nil {
		return nil, fmt.Errorf("invalid txid: %w", err)
	}
	if c == nil || c.rpcClient == nil {
		return nil, fmt.Errorf("rpc client not initialized")
	}
	txHashParam, err := json.Marshal(txHash.String())
	if err != nil {
		return nil, fmt.Errorf("marshal transaction hash parameter: %w", err)
	}
	verboseParam, err := json.Marshal(true)
	if err != nil {
		return nil, fmt.Errorf("marshal verbose parameter: %w", err)
	}
	raw, err := c.rpcClient.RawRequest("getrawtransaction", []json.RawMessage{txHashParam, verboseParam})
	if err != nil {
		if isTransactionNotFoundRPCError(err) {
			return nil, fmt.Errorf("%w: %v", ErrTransactionNotFound, err)
		}
		return nil, err
	}
	return txDetailFromRawJSON(raw)
}

func (c *Client) resolveMVCTxIDAlias(txid string) (string, bool, error) {
	if c == nil || c.cfg == nil || c.cfg.Chain != config.ChainMVC || c.txIDAliasResolver == nil {
		return "", false, nil
	}
	aliasTxID, ok, err := c.txIDAliasResolver.ResolveTxIDAlias(txid)
	if err != nil || !ok {
		return "", false, err
	}
	aliasTxID = strings.ToLower(strings.TrimSpace(aliasTxID))
	if aliasTxID == "" || aliasTxID == txid {
		return "", false, nil
	}
	if _, err := chainhash.NewHashFromStr(aliasTxID); err != nil {
		return "", false, fmt.Errorf("invalid resolved txid: %w", err)
	}
	return aliasTxID, true, nil
}

func isTransactionNotFoundRPCError(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "no information available") ||
		strings.Contains(message, "no such mempool or blockchain transaction")
}

func (c *Client) getValidationHTTPClient() *http.Client {
	c.validationHTTPMu.Lock()
	defer c.validationHTTPMu.Unlock()
	if c.validationHTTPClient != nil {
		return c.validationHTTPClient
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 32
	c.validationHTTPClient = &http.Client{Transport: transport}
	return c.validationHTTPClient
}

func (c *Client) validationRPCTimeout() time.Duration {
	if c != nil && c.cfg != nil && c.cfg.UTXOValidationRPCTimeoutSeconds > 0 {
		return time.Duration(c.cfg.UTXOValidationRPCTimeoutSeconds) * time.Second
	}
	return 3 * time.Second
}

func (c *Client) IsUnspent(txID string, index uint32) (bool, error) {
	return c.IsUnspentContext(context.Background(), txID, index)
}

func (c *Client) IsUnspentContext(ctx context.Context, txID string, index uint32) (bool, error) {
	txOut, err := c.getTxOutContext(ctx, txID, index)
	if err != nil {
		return false, err
	}
	return txOut != nil, nil
}

func (c *Client) ValidateUTXO(txID string, index uint32, address string, amount uint64) (bool, error) {
	return c.ValidateUTXOContext(context.Background(), txID, index, address, amount)
}

func (c *Client) ValidateUTXOContext(ctx context.Context, txID string, index uint32, address string, amount uint64) (bool, error) {
	txOut, err := c.getTxOutContext(ctx, txID, index)
	if err != nil {
		return false, err
	}
	return evaluateGetTxOutResult(txOut, txID, index, address, amount)
}

func evaluateGetTxOutResult(txOut *getTxOutResult, txID string, index uint32, address string, amount uint64) (bool, error) {
	if txOut == nil {
		return false, nil
	}

	actualAmount, err := rpcAmountToSatoshis(txOut.Value)
	if err != nil {
		return false, fmt.Errorf("parse gettxout value for %s:%d: %w", txID, index, err)
	}
	if actualAmount != amount {
		return false, nil
	}

	actualAddress := txOut.ScriptPubKey.Address
	if actualAddress == "" && len(txOut.ScriptPubKey.Addresses) > 0 {
		actualAddress = txOut.ScriptPubKey.Addresses[0]
	}
	if address != "" && address != "errAddress" {
		if actualAddress == "" || actualAddress != address {
			return false, nil
		}
	}
	return true, nil
}

type getTxOutResult struct {
	Value        json.Number `json:"value"`
	ScriptPubKey struct {
		Address   string   `json:"address"`
		Addresses []string `json:"addresses"`
	} `json:"scriptPubKey"`
}

func (c *Client) getTxOut(txID string, index uint32) (*getTxOutResult, error) {
	return c.getTxOutContext(context.Background(), txID, index)
}

func (c *Client) getTxOutContext(ctx context.Context, txID string, index uint32) (*getTxOutResult, error) {
	if c == nil || c.cfg == nil {
		return nil, fmt.Errorf("rpc client not initialized")
	}
	if c.cfg.RPC.Host == "" || c.cfg.RPC.Port == "" {
		return nil, fmt.Errorf("rpc host or port not configured")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// MVC aliased txs: confirmed income rows and caller-supplied txids may
	// use the public txid while the node only knows the node txid — querying
	// the public form returns null, indistinguishable from "spent", which
	// made the /utxos validator drop live aliased-parent UTXOs.
	//
	// The fallback must be a DEGRADED SECOND QUERY, never a redirect: the
	// alias map can point at a txid the node does not know at all (bsvwire
	// computes a different TxHash for version-10 txs than the node, and that
	// wrong value was stored as the "node txid"), and redirecting a live
	// query to a dead txid cleared /utxos for entire wallets. Query the
	// original form first and only fall back to the alias form when it
	// returns null.
	aliasTxID := ""
	if resolved, ok, err := c.resolveMVCTxIDAlias(strings.ToLower(strings.TrimSpace(txID))); err == nil && ok {
		aliasTxID = resolved
	}
	if _, err := chainhash.NewHashFromStr(txID); err != nil {
		return nil, fmt.Errorf("invalid txid %s: %w", txID, err)
	}

	result, err := c.queryGetTxOutContext(ctx, txID, index, txID)
	if err != nil {
		return nil, err
	}
	if result == nil && aliasTxID != "" && aliasTxID != txID {
		// Original form returned null: retry once with the alias form before
		// concluding "spent".
		return c.queryGetTxOutContext(ctx, aliasTxID, index, txID)
	}
	return result, nil
}

// queryGetTxOutContext runs the gettxout RPC against txID and decodes the
// result, respecting ctx cancellation and per-RPC timeout, with error messages
// attributed to originalTxID (the caller's form).
func (c *Client) queryGetTxOutContext(ctx context.Context, txID string, index uint32, originalTxID string) (*getTxOutResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	params := []interface{}{txID, index, true}
	body, err := json.Marshal(map[string]interface{}{
		"jsonrpc": "1.0",
		"id":      "higun-utxo-validation",
		"method":  "gettxout",
		"params":  params,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal gettxout request: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.validationRPCTimeout())
	defer cancel()

	url := fmt.Sprintf("http://%s:%s", c.cfg.RPC.Host, c.cfg.RPC.Port)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create gettxout request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.RPC.User != "" || c.cfg.RPC.Password != "" {
		req.SetBasicAuth(c.cfg.RPC.User, c.cfg.RPC.Password)
	}
	resp, err := c.getValidationHTTPClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("call gettxout %s:%d: %w", originalTxID, index, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gettxout %s:%d returned HTTP %d", originalTxID, index, resp.StatusCode)
	}
	var rpcResp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	decoder := json.NewDecoder(resp.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&rpcResp); err != nil {
		return nil, fmt.Errorf("decode gettxout response for %s:%d: %w", originalTxID, index, err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("gettxout %s:%d rpc error %d: %s", originalTxID, index, rpcResp.Error.Code, rpcResp.Error.Message)
	}
	if len(rpcResp.Result) == 0 || strings.TrimSpace(string(rpcResp.Result)) == "null" {
		return nil, nil
	}
	return decodeGetTxOutResult(rpcResp.Result, originalTxID, index)
}

func decodeGetTxOutResult(raw json.RawMessage, txID string, index uint32) (*getTxOutResult, error) {
	var result getTxOutResult
	resultDecoder := json.NewDecoder(bytes.NewReader(raw))
	resultDecoder.UseNumber()
	if err := resultDecoder.Decode(&result); err != nil {
		return nil, fmt.Errorf("decode gettxout result for %s:%d: %w", txID, index, err)
	}
	return &result, nil
}

type getTxOutBatchReq struct {
	txID         string
	index        uint32
	originalTxID string
}

// ValidateUTXOsBatch validates a slice of confirmed UTXOs using a JSON-RPC
// batch request against gettxout. Preserves the degraded alias fallback
// semantics: original forms are queried first in one batch, and only items
// that returned null AND have a distinct MVC alias are retried in a second
// batch.
func (c *Client) ValidateUTXOsBatch(ctx context.Context, items []indexer.UTXOValidationItem) ([]bool, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if c == nil || c.cfg == nil {
		return nil, fmt.Errorf("rpc client not initialized")
	}
	if c.cfg.RPC.Host == "" || c.cfg.RPC.Port == "" {
		return nil, fmt.Errorf("rpc host or port not configured")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	primaryReqs := make([]getTxOutBatchReq, len(items))
	aliasTxIDs := make([]string, len(items))
	for k, item := range items {
		if _, err := chainhash.NewHashFromStr(item.TxID); err != nil {
			return nil, fmt.Errorf("invalid txid %s: %w", item.TxID, err)
		}
		primaryReqs[k] = getTxOutBatchReq{
			txID:         item.TxID,
			index:        item.Index,
			originalTxID: item.TxID,
		}
		if resolved, ok, err := c.resolveMVCTxIDAlias(strings.ToLower(strings.TrimSpace(item.TxID))); err == nil && ok && resolved != "" && resolved != item.TxID {
			aliasTxIDs[k] = resolved
		}
	}

	txOuts, err := c.queryGetTxOutBatchContext(ctx, primaryReqs)
	if err != nil {
		return nil, err
	}

	// Degraded second pass only for null results with a distinct MVC alias.
	fallbackIndices := make([]int, 0)
	fallbackReqs := make([]getTxOutBatchReq, 0)
	for k, txOut := range txOuts {
		if txOut == nil && aliasTxIDs[k] != "" {
			fallbackIndices = append(fallbackIndices, k)
			fallbackReqs = append(fallbackReqs, getTxOutBatchReq{
				txID:         aliasTxIDs[k],
				index:        items[k].Index,
				originalTxID: items[k].TxID,
			})
		}
	}
	if len(fallbackReqs) > 0 {
		fallbackOuts, fbErr := c.queryGetTxOutBatchContext(ctx, fallbackReqs)
		if fbErr != nil {
			return nil, fbErr
		}
		for fi, origIdx := range fallbackIndices {
			txOuts[origIdx] = fallbackOuts[fi]
		}
	}

	results := make([]bool, len(items))
	for k, item := range items {
		ok, evalErr := evaluateGetTxOutResult(txOuts[k], item.TxID, item.Index, item.Address, item.Amount)
		if evalErr != nil {
			return nil, evalErr
		}
		results[k] = ok
	}
	return results, nil
}

func (c *Client) queryGetTxOutBatchContext(ctx context.Context, reqs []getTxOutBatchReq) ([]*getTxOutResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload := make([]map[string]interface{}, len(reqs))
	for k, r := range reqs {
		payload[k] = map[string]interface{}{
			"jsonrpc": "1.0",
			"id":      k,
			"method":  "gettxout",
			"params":  []interface{}{r.txID, r.index, true},
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal gettxout batch request: %w", err)
	}

	timeout := c.validationRPCTimeout()
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	url := fmt.Sprintf("http://%s:%s", c.cfg.RPC.Host, c.cfg.RPC.Port)
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create gettxout batch request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.cfg.RPC.User != "" || c.cfg.RPC.Password != "" {
		httpReq.SetBasicAuth(c.cfg.RPC.User, c.cfg.RPC.Password)
	}
	resp, err := c.getValidationHTTPClient().Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("call gettxout batch (%d items): %w", len(reqs), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gettxout batch (%d items) returned HTTP %d", len(reqs), resp.StatusCode)
	}

	var rpcResps []struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	decoder := json.NewDecoder(resp.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&rpcResps); err != nil {
		return nil, fmt.Errorf("decode gettxout batch response (%d items): %w", len(reqs), err)
	}
	if len(rpcResps) != len(reqs) {
		return nil, fmt.Errorf("gettxout batch response count mismatch: got %d want %d", len(rpcResps), len(reqs))
	}

	out := make([]*getTxOutResult, len(reqs))
	seen := make([]bool, len(reqs))
	for _, entry := range rpcResps {
		var id int
		if err := json.Unmarshal(entry.ID, &id); err != nil || id < 0 || id >= len(reqs) {
			return nil, fmt.Errorf("invalid gettxout batch response id %s", string(entry.ID))
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate gettxout batch response id %d", id)
		}
		seen[id] = true
		r := reqs[id]
		if entry.Error != nil {
			return nil, fmt.Errorf("gettxout %s:%d rpc error %d: %s", r.originalTxID, r.index, entry.Error.Code, entry.Error.Message)
		}
		if len(entry.Result) == 0 || strings.TrimSpace(string(entry.Result)) == "null" {
			out[id] = nil
			continue
		}
		decoded, decErr := decodeGetTxOutResult(entry.Result, r.originalTxID, r.index)
		if decErr != nil {
			return nil, decErr
		}
		out[id] = decoded
	}
	return out, nil
}

func rpcAmountToSatoshis(value json.Number) (uint64, error) {
	rat, ok := new(big.Rat).SetString(value.String())
	if !ok {
		return 0, fmt.Errorf("invalid decimal %q", value.String())
	}
	if rat.Sign() < 0 {
		return 0, fmt.Errorf("negative decimal %q", value.String())
	}
	scaled := new(big.Rat).Mul(rat, big.NewRat(100000000, 1))
	if scaled.Denom().Cmp(big.NewInt(1)) != 0 {
		return 0, fmt.Errorf("decimal %q has more than 8 satoshi places", value.String())
	}
	if !scaled.Num().IsUint64() {
		return 0, fmt.Errorf("decimal %q overflows uint64 satoshis", value.String())
	}
	return scaled.Num().Uint64(), nil
}

func blockTimeStringForIndexing(block *indexer.Block) string {
	if block != nil && block.BlockTime > 0 {
		return strconv.FormatInt(block.BlockTime, 10)
	}
	fallback := time.Now().Unix()
	log.Printf("[WARN] adapter block missing BlockTime; falling back to current time %d", fallback)
	return strconv.FormatInt(fallback, 10)
}

func (c *Client) SendRawTransaction(rawTx string) (string, error) {
	return c.sendRawTransaction(rawTx, true)
}

// SendRawTransactionSkipVersionGuard broadcasts a raw transaction without
// repeating the MVC broadcast version check when the caller has already run it.
func (c *Client) SendRawTransactionSkipVersionGuard(rawTx string) (string, error) {
	return c.sendRawTransaction(rawTx, false)
}

func (c *Client) mvcBroadcastVersionGuard() (config.MVCBroadcastVersionGuardConfig, bool) {
	if c != nil && c.cfg != nil && c.cfg.Chain != "" {
		if c.cfg.Chain != config.ChainMVC {
			return config.MVCBroadcastVersionGuardConfig{}, false
		}
		if strings.TrimSpace(c.cfg.MVCBroadcastVersionGuard.Mode) != "" {
			return c.cfg.MVCBroadcastVersionGuard, true
		}
		if config.GlobalConfig != nil && config.GlobalConfig.Chain == config.ChainMVC {
			return config.GlobalConfig.MVCBroadcastVersionGuard, true
		}
		return c.cfg.MVCBroadcastVersionGuard, true
	}
	if config.GlobalConfig != nil && config.GlobalConfig.Chain == config.ChainMVC {
		return config.GlobalConfig.MVCBroadcastVersionGuard, true
	}
	return config.MVCBroadcastVersionGuardConfig{}, false
}

func (c *Client) sendRawTransaction(rawTx string, checkVersionGuard bool) (string, error) {
	rawTx = strings.TrimSpace(rawTx)
	if rawTx == "" {
		return "", fmt.Errorf("raw transaction is required")
	}
	if c == nil || c.rpcClient == nil {
		return "", fmt.Errorf("rpc client not initialized")
	}

	txBytes, err := hex.DecodeString(rawTx)
	if err != nil {
		return "", fmt.Errorf("failed to decode raw transaction hex: %w", err)
	}

	msgTx, err := DeserializeTransaction(txBytes)
	if err != nil {
		return "", fmt.Errorf("failed to deserialize raw transaction: %w", err)
	}

	if checkVersionGuard {
		if guardCfg, isMVC := c.mvcBroadcastVersionGuard(); isMVC {
			if err := CheckMVCBroadcastVersionTx("SendRawTransaction", msgTx, guardCfg); err != nil {
				return "", err
			}
		}
	}

	txHash, err := c.rpcClient.SendRawTransaction(msgTx, true)
	if err != nil {
		return "", err
	}

	return txHash.String(), nil
}

func (c *Client) Shutdown() {
	c.rpcClient.Shutdown()
}

func (c *Client) GetBlockCount() (int, error) {
	count, err := c.rpcClient.GetBlockCount()
	if err != nil {
		return 0, fmt.Errorf("failed to get block count: %w", err)
	}
	return int(count), nil
}

// GetRawMempool gets all transaction IDs in the mempool
func (c *Client) GetRawMempool() ([]string, error) {
	hashes, err := c.rpcClient.GetRawMempool()
	if err != nil {
		return nil, fmt.Errorf("Failed to get mempool transaction list: %w", err)
	}

	// Convert hashes to strings
	txids := make([]string, len(hashes))
	for i, hash := range hashes {
		txids[i] = hash.String()
	}

	return txids, nil
}

// func (c *Client) SyncBlocks(idx *indexer.UTXOIndexer) error {
// 	// Get last indexed height from storage
// 	lastHeight, err := idx.GetLastIndexedHeight()
// 	if err != nil {
// 		return fmt.Errorf("failed to get last indexed height: %w", err)
// 	}

// 	// Get current block count
// 	currentHeight, err := c.GetBlockCount()
// 	if err != nil {
// 		return err
// 	}
// 	// lastHeight = 120820
// 	// currentHeight = 120821
// 	// Sync from lastHeight+1 to currentHeight
// 	for height := lastHeight + 1; height <= currentHeight; height++ {
// 		hash, err := c.GetBlockHash(int64(height))
// 		if err != nil {
// 			return fmt.Errorf("failed to get block hash at height %d: %w", height, err)
// 		}
// 		block, err := c.GetBlock(hash)
// 		if err != nil {
// 			return fmt.Errorf("failed to get block at height %d: %w", height, err)
// 		}
// 		convertedBlock := c.convertBlock(block, height)
// 		if convertedBlock == nil {
// 			continue
// 		}

// 		if err := idx.IndexBlock(convertedBlock); err != nil {
// 			return fmt.Errorf("failed to index block at height %d: %w", height, err)
// 		}
// 	}

//		return nil
//	}
func (c *Client) CheckReorg(idx *indexer.UTXOIndexer) {
	for {
		// Check if block reorganization occurred
		reorgHeight, endHeight := c.FindReorgHeight()
		// fmt.Println(">>>>>", reorgHeight, endHeight)
		if reorgHeight > 0 {
			log.Println("find reorg !!")
			// Handle reorganization. A failed rollback must stay visible:
			// silently ignoring it (the old behavior) left the reorged-out
			// block's income rows behind and minted phantom balances. The
			// next cycle retries.
			if err := idx.HandleReorg(int64(reorgHeight)+1, int64(endHeight), c); err != nil {
				log.Printf("Reorg rollback failed for [%d, %d]: %v (will retry next cycle)", reorgHeight+1, endHeight, err)
			} else {
				log.Printf("Reorg rollback completed for [%d, %d]", reorgHeight+1, endHeight)
			}
		}
		time.Sleep(10 * time.Minute)
		//time.Sleep(10 * time.Second)
	}
}

// SyncBlocks modified version for continuous block synchronization
func (c *Client) SyncBlocks(idx *indexer.UTXOIndexer, checkInterval time.Duration, stopCh <-chan struct{}, onFirstSyncDone func()) error {
	// Parameter description:
	// idx - Indexer instance
	// checkInterval - Interval for checking new blocks
	// stopCh - Optional stop signal channel
	// onFirstSyncDone - Callback function after first sync completion

	firstSyncComplete := false

	for {
		select {
		case <-stopCh:
			return nil // Received stop signal, clean exit
		default:
			// Continue execution
		}

		// Get last indexed height
		lastHeight, err := idx.GetLastIndexedHeight()
		if err != nil {
			errMsg := syslogs.ErrLog{
				ErrType:      "GetLastIndexedHeight",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			log.Printf("Failed to get last indexed height, retrying in 10 seconds: %v", err)
			select {
			case <-stopCh:
				return nil
			case <-time.After(10 * time.Second):
			}
			continue
		}
		//test := []int{10000, 10002}
		// test := []int{126230, 126235}
		// if lastHeight < test[0] {
		// 	lastHeight = test[0] // For testing, should get from indexer in actual use
		// }
		// Get current blockchain height
		currentHeight, err := c.GetBlockCount()
		if err != nil {
			log.Printf("Failed to get current block height, retrying in 15 seconds: %v", err)
			select {
			case <-stopCh:
				return nil
			case <-time.After(15 * time.Second):
			}
			continue
		}
		//currentHeight = test[1] // For testing, should get from blockchain in actual use
		// Check if there are new blocks
		if currentHeight <= lastHeight {
			// If first sync is complete and there's a callback function, call it
			if !firstSyncComplete && onFirstSyncDone != nil {
				fmt.Printf("Currently indexed to latest block, height: %d, first sync completed\n", lastHeight)
				firstSyncComplete = true
				onFirstSyncDone()
			}
			//fmt.Printf("Currently indexed to latest block, height: %d, waiting for new blocks...\n", lastHeight)
			time.Sleep(checkInterval)
			continue
		}
		if idx.IsReindexing() {
			log.Printf("Reindex is running, pausing normal block synchronization from height %d to %d", lastHeight+1, currentHeight)
			select {
			case <-stopCh:
				return nil
			case <-time.After(checkInterval):
			}
			continue
		}

		// There are new blocks to index - set progress bar
		fmt.Printf(">>Found new blocks, indexing from height %d to %d\n", lastHeight+1, currentHeight)
		idx.InitProgressBar(currentHeight, lastHeight+1)
		// Check if block reorganization occurred
		reorgHeight, _ := c.FindReorgHeight()
		if reorgHeight > 0 {
			log.Println("find reorg !!")
			// Handle reorganization. On rollback failure, skip this sync
			// round: indexing new blocks on top of a failed rollback would
			// compound the divergence (the next round retries the rollback).
			if err := idx.HandleReorg(int64(reorgHeight)+1, int64(lastHeight), c); err != nil {
				log.Printf("Reorg rollback failed for [%d, %d], skipping this sync round: %v", reorgHeight+1, lastHeight, err)
				select {
				case <-stopCh:
					return nil
				case <-time.After(checkInterval):
				}
				continue
			}
		}
		// Sync new blocks
		for height := lastHeight + 1; height <= currentHeight; height++ {
			if indexer.IsHandleReorg {
				time.Sleep(3 * time.Minute)
				continue
			}
			idx.SetSyncCount(height, currentHeight)
			for {
				if err := c.ProcessBlock(idx, height, true, currentHeight, false); err != nil {
					errMsg := syslogs.ErrLog{
						Height:       height,
						ErrType:      "ProcessBlock",
						Timestamp:    time.Now().Unix(),
						ErrorMessage: err.Error(),
					}
					syslogs.InsertErrLog(errMsg)
					log.Printf("Failed to process block at height %d: %v, retrying in 15 seconds...", height, err)
					select {
					case <-stopCh:
						return nil
					case <-time.After(15 * time.Second):
					}
					continue
				}
				break
			}
			//fmt.Printf(">>>Indexing height %d took: %.2fs\n", height, time.Since(t0).Seconds())
		}

		fmt.Printf("Successfully indexed to current height %d\n", currentHeight)

		// If first sync is complete and there's a callback function, call it
		if !firstSyncComplete && onFirstSyncDone != nil {
			fmt.Printf("First block sync completed, now calling callback function\n")
			firstSyncComplete = true
			onFirstSyncDone()
		}

		time.Sleep(checkInterval)
	}
}

// ProcessBlock processes blocks at specified height
// This function encapsulates the common block processing flow, can be shared by sync and reindex functions
// func (c *Client) ProcessBlockBak(idx *indexer.UTXOIndexer, height int, updateHeight bool) error {
// 	// Get block hash
// 	var hash *chainhash.Hash
// 	var err error
// 	for {
// 		hash, err = c.GetBlockHash(int64(height))
// 		if err != nil {
// 			log.Printf("Failed to get block hash at height %d: %v, retrying in 3 seconds...", height, err)
// 			time.Sleep(3 * time.Second)
// 			continue
// 		}
// 		break
// 	}

// 	// Get block (deprecated): fetching all transactions at once can cause memory explosion and even OOM in super large blocks.
// 	// var block *btcjson.GetBlockVerboseTxResult
// 	// for {
// 	// 	block, err = c.GetBlock(hash)
// 	// 	if err != nil {
// 	// 		log.Printf("Failed to get block, height %d: %v, retrying in 3 seconds...", height, err)
// 	// 		time.Sleep(3 * time.Second)
// 	// 		continue
// 	// 	}
// 	// 	break
// 	// }
// 	//Changed to only get block header and transaction IDs
// 	var block *btcjson.GetBlockVerboseResult
// 	for {
// 		block, err = c.GetBlockOnlyTxId(hash)
// 		if err != nil {
// 			log.Printf("Failed to get block, height %d: %v, retrying in 3 seconds...", height, err)
// 			time.Sleep(3 * time.Second)
// 			continue
// 		}
// 		break
// 	}
// 	// Get total transaction count
// 	txCount := len(block.Tx)

// 	// Get batch size
// 	maxTxPerBatch := config.GlobalConfig.MaxTxPerBatch

// 	// If it's a large block, use Channel for batch processing
// 	if txCount >= maxTxPerBatch {
// 		fmt.Printf("\nLarge block processing: height=%d, transaction count=%d, exceeds max batch size=%d, will use Channel for batch processing\n",
// 			height, txCount, maxTxPerBatch)
// 	}
// 	// Create channel for transaction batches
// 	batchCh := make(chan *indexer.Block, 2) // Buffer size of 2, balancing memory usage and producer-consumer rate
// 	errCh := make(chan error, 1)
// 	doneCh := make(chan struct{})

// 	// Start consumer goroutine to process batches
// 	go func() {
// 		defer close(doneCh)

// 		for convertedBlock := range batchCh {
// 			// Index current batch
// 			if _, _, _, err := idx.IndexBlock(convertedBlock, updateHeight); err != nil {
// 				errCh <- fmt.Errorf("Failed to index batch at height %d: %w", height, err)
// 				return
// 			}

// 			// Release memory of processed block
// 			convertedBlock.Transactions = nil
// 			convertedBlock.AddressIncome = nil
// 			convertedBlock = nil

// 			// Force garbage collection
// 			runtime.GC()
// 		}
// 	}()

// 	// Producer: read transactions in batches and send to channel
// 	// Initialize start index
// 	startIdx := 0
// 	var lastBatch bool

// 	for startIdx < txCount {
// 		// Determine end index of current batch
// 		endIdx := startIdx + maxTxPerBatch
// 		if endIdx >= txCount {
// 			endIdx = txCount
// 			lastBatch = true
// 		} else {
// 			lastBatch = false
// 		}

// 		// Process current batch
// 		convertedBlock := c.convertBlockBatch(block, height, startIdx, endIdx, lastBatch)
// 		fmt.Printf("\rCurrent %d/%d ", startIdx, txCount)
// 		if convertedBlock == nil {
// 			close(batchCh)
// 			return fmt.Errorf("Failed to convert batch %d-%d at height %d", startIdx+1, endIdx, height)
// 		}

// 		// Send to channel
// 		select {
// 		case batchCh <- convertedBlock:
// 			// Successfully sent
// 		case err := <-errCh:
// 			// Consumer error
// 			close(batchCh)
// 			return err
// 		}

// 		// Update start index
// 		startIdx = endIdx
// 	}

// 	// Close batch channel, indicating no more batches
// 	close(batchCh)

// 	// Wait for all batches to complete
// 	select {
// 	case err := <-errCh:
// 		return err
// 	case <-doneCh:
// 		// All batches completed
// 	}
// 	// } else {
// 	// 	// Normal processing for small blocks
// 	// 	convertedBlock := c.convertBlock(block, height)
// 	// 	if convertedBlock == nil {
// 	// 		return fmt.Errorf("Block conversion failed, height %d", height)
// 	// 	}

// 	// 	if err := idx.IndexBlock(convertedBlock, updateHeight); err != nil {
// 	// 		return fmt.Errorf("Failed to index block, height %d: %w", height, err)
// 	// 	}
// 	// }

//		return nil
//	}
func (c *Client) ProcessBlock(idx *indexer.UTXOIndexer, height int, updateHeight bool, currentHeight int, reindex bool) error {
	// currentHeight: current chain height, passed by SyncBlocks to avoid querying for each block
	// Check if this is the latest block (or last batch of blocks)
	isLatestBlock := (height >= currentHeight)
	// Get block hash
	// var hash *chainhash.Hash
	// var err error
	// for {
	// 	hash, err = c.GetBlockHash(int64(height))
	// 	if err != nil {
	// 		log.Printf("Failed to get block hash, height %d: %v, retrying in 3 seconds...", height, err)
	// 		time.Sleep(3 * time.Second)
	// 		continue
	// 	}
	// 	break
	// }
	// // Get original block data (hex string)
	// var blockHex string
	// t1 := time.Now()
	// for {
	// 	// getblock <blockhash> 0
	// 	resp, err := c.rpcClient.RawRequest("getblock", []json.RawMessage{
	// 		json.RawMessage(fmt.Sprintf("\"%s\"", hash.String())),
	// 		json.RawMessage("0"),
	// 	})
	// 	if err != nil {
	// 		log.Printf("Failed to get original block data, height %d: %v, retrying in 3 seconds...", height, err)
	// 		time.Sleep(3 * time.Second)
	// 		continue
	// 	}
	// 	if err := json.Unmarshal(resp, &blockHex); err != nil {
	// 		log.Printf("Failed to parse original block data, height %d: %v, retrying in 3 seconds...", height, err)
	// 		time.Sleep(3 * time.Second)
	// 		continue
	// 	}
	// 	break
	// }
	// log.Printf("Time to get block(%d) original data: %.2fs", height, time.Since(t1).Seconds())
	// t2 := time.Now()
	// // Local block parsing
	// blockBytes, err := hex.DecodeString(blockHex)
	// if err != nil {
	// 	return fmt.Errorf("Block hex decode failed, height %d: %w", height, err)
	// }

	// msgBlock := &bsvwire.MsgBlock{}
	// msgBlock2 := &wire.MsgBlock{}

	// if err := msgBlock.Deserialize(bytes.NewReader(blockBytes)); err != nil {
	// 	return fmt.Errorf("Block deserialization failed, height %d: %w", height, err)
	// }
	// log.Printf("Block deserialization time: %.2fs", time.Since(t2).Seconds())

	// txCount := len(msgBlock.Transactions)
	// fmt.Println(">>>>>", height, "transaction count:", txCount)
	// if err := msgBlock2.Deserialize(bytes.NewReader(blockBytes)); err != nil {
	// 	return fmt.Errorf("Block deserialization failed, height %d: %w", height, err)
	// }
	// for _, tx := range msgBlock2.Transactions {
	// 	fmt.Println("A==>tx", tx.TxHash())
	// 	for _, in := range tx.TxIn {
	// 		fmt.Println("   B==in", in.PreviousOutPoint)
	// 	}
	// 	for _, out := range tx.TxOut {
	// 		fmt.Println("   C==out", out.PkScript, out.Value)
	// 	}
	// }
	// 使用适配器获取区块数据 (统一格式)
	// Use adapter to get block data (unified format)
	if c.adapter != nil {
		// 新的适配器模式
		fetchStart := time.Now()
		allBlock, err := c.adapter.GetBlock(int64(height))
		if err != nil {
			errMsg := syslogs.ErrLog{
				Height:       height,
				ErrType:      "AdapterGetBlock",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			log.Printf("Failed to get block via adapter, height %d: %v", height, err)
			return err
		}
		log.Print(diagnostics.FormatCheckpoint(diagnostics.Checkpoint{
			Height:    height,
			Phase:     "after_block_fetch",
			TxCount:   len(allBlock.Transactions),
			ElapsedMS: time.Since(fetchStart).Milliseconds(),
			Snapshot:  diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot()),
		}))

		// 批处理交易
		txCount := len(allBlock.Transactions)
		maxTxPerBatch := config.GlobalConfig.MaxTxPerBatch
		startIdx := 0
		blockTimeStr := blockTimeStringForIndexing(allBlock)

		for startIdx < txCount {
			endIdx := startIdx + maxTxPerBatch
			if endIdx > txCount {
				endIdx = txCount
			}

			// 创建批次区块
			blockPart := &indexer.Block{
				Height:         height,
				BlockHash:      allBlock.BlockHash,
				BlockTime:      allBlock.BlockTime,
				Transactions:   allBlock.Transactions[startIdx:endIdx],
				AddressIncome:  make(map[string][]*indexer.Income),
				IsPartialBlock: endIdx != txCount,
			}
			batchTxCount := len(blockPart.Transactions)

			// 索引当前批次
			indexStart := time.Now()
			inCnt, outCnt, _, err := idx.IndexBlock(blockPart, allBlock, updateHeight, blockTimeStr, reindex)
			if err != nil {
				errMsg := syslogs.ErrLog{
					Height:       height,
					BlockHash:    allBlock.BlockHash,
					ErrType:      "IndexBlock",
					Timestamp:    time.Now().Unix(),
					ErrorMessage: err.Error(),
				}
				syslogs.InsertErrLog(errMsg)
				return fmt.Errorf("index block failed, height %d: %w", height, err)
			}
			log.Print(diagnostics.FormatCheckpoint(diagnostics.Checkpoint{
				Height:      height,
				Phase:       "after_index_batch",
				TxCount:     batchTxCount,
				InputCount:  inCnt,
				OutputCount: outCnt,
				ElapsedMS:   time.Since(indexStart).Milliseconds(),
				Snapshot:    diagnostics.CaptureSnapshot(memoryCheckpointCgroupRoot()),
			}))

			// 释放内存
			blockPart.Transactions = nil
			blockPart.AddressIncome = nil
			startIdx = endIdx

			if txCount > 400000 {
				runtime.GC()
			}
		}

		if updateHeight {
			indexer.BaseCount.LocalLastHeight = int64(height)
			// 只有当处理的是链上最新区块时才更新内存池清理高度
			if isLatestBlock {
				idx.SetMempoolCleanedHeight(int64(height))
			}
		}

		// 记录日志
		blockHash := allBlock.BlockHash
		if allBlock.Transactions != nil {
			allBlock.Transactions = nil
		}
		if config.GlobalConfig == nil || !config.GlobalConfig.BlockFilesEnabled {
			if allBlock.UtxoData != nil {
				allBlock.UtxoData = nil
			}
			if allBlock.IncomeData != nil {
				allBlock.IncomeData = nil
			}
			if allBlock.SpendData != nil {
				allBlock.SpendData = nil
			}
		}
		logEntry := syslogs.IndexerLog{
			Height:         height,
			BlockHash:      blockHash,
			TxNum:          int64(txCount),
			CompletionTime: time.Now().Unix(),
		}
		syslogs.InsertIndexerLog(logEntry)

		return nil
	}

	// ========== 以下是旧的兼容代码 (当 adapter 为 nil 时使用) ==========
	chainName := c.cfg.RPC.Chain
	var mvcBlockMsg *bsvwire.MsgBlock
	var btcBlockMsg *wire.MsgBlock
	msgBlockInterface, txCount, expectedInTxCount, expectedOutTxCount, err := c.GetBlockMsg(chainName, int64(height))
	if txCount > 100000 {
		log.Println("find big block,txCount:", txCount, "height:", height)
	}
	if err != nil {
		errMsg := syslogs.ErrLog{
			Height:       height,
			ErrType:      "GetBlockMsg",
			Timestamp:    time.Now().Unix(),
			ErrorMessage: err.Error(),
		}
		syslogs.InsertErrLog(errMsg)

		log.Printf("Failed to get block message, height %d: %v", height, err)
		return err
	}
	if msgBlockInterface == nil {
		errMsg := syslogs.ErrLog{
			Height:       height,
			ErrType:      "GetBlockMsg",
			Timestamp:    time.Now().Unix(),
			ErrorMessage: "block message is nil",
		}
		syslogs.InsertErrLog(errMsg)
		return fmt.Errorf("block message is nil, height %d", height)
	}
	blockHash := ""
	blockTime := int64(0)
	if chainName == "mvc" {
		mvcBlockMsg = msgBlockInterface.(*bsvwire.MsgBlock)
		blockHash = mvcBlockMsg.BlockHash().String()
		blockTime = mvcBlockMsg.Header.Timestamp.Unix()
	} else {
		btcBlockMsg = msgBlockInterface.(*wire.MsgBlock)
		blockHash = btcBlockMsg.BlockHash().String()
		blockTime = btcBlockMsg.Header.Timestamp.Unix()
	}

	maxTxPerBatch := config.GlobalConfig.MaxTxPerBatch

	// Local batch processing
	startIdx := 0
	var totalInCnt, totalOutCnt, totalAddressNum int
	allBlock := &indexer.Block{
		Height:     height,
		BlockHash:  blockHash,
		UtxoData:   make(map[string][]string),
		IncomeData: make(map[string][]string),
		SpendData:  make(map[string][]string),
	}
	for startIdx < txCount {
		endIdx := startIdx + maxTxPerBatch
		if endIdx > txCount {
			endIdx = txCount
		}
		// Assemble indexer.Block
		blockPart := &indexer.Block{
			Height:         height,
			BlockHash:      blockHash,
			Transactions:   make([]*indexer.Transaction, 0, endIdx-startIdx),
			AddressIncome:  make(map[string][]*indexer.Income),
			IsPartialBlock: endIdx != txCount,
		}
		//t0 := time.Now()
		for i := startIdx; i < endIdx; i++ {
			var indexerTx *indexer.Transaction
			if chainName == "mvc" {
				tx := mvcBlockMsg.Transactions[i]
				indexerTx = c.convertMvcTxToIndexerTx(tx)
			} else {
				tx := btcBlockMsg.Transactions[i]
				indexerTx = c.convertBtcTxToIndexerTx(tx)
			}
			//fmt.Println("@@txID:", indexerTx.ID)
			// for _, ot := range indexerTx.Outputs {
			// 	fmt.Println("@@address:", ot.Address, "amount:", ot.Amount)
			// }
			blockPart.Transactions = append(blockPart.Transactions, indexerTx)
			// Merge incomes
			// for addr, incs := range incomes {
			// 	if addr == "errAddress" {
			// 		continue
			// 	}
			// 	blockPart.AddressIncome[addr] = append(blockPart.AddressIncome[addr], incs...)
			// }
		}
		//log.Println("---------------------Current batch:", startIdx, "to", endIdx, "transactions:", len(blockPart.Transactions), "time:", time.Since(t0).Seconds())
		// totalInputs, totalOutputs := 0, 0
		// for _, tx := range blockPart.Transactions {
		// 	totalInputs += len(tx.Inputs)
		// 	totalOutputs += len(tx.Outputs)
		// }
		//fmt.Printf("Batch %d-%d, total inputs: %d, total outputs: %d\n", startIdx, endIdx, totalInputs, totalOutputs)
		//var m runtime.MemStats
		//runtime.ReadMemStats(&m)
		//fmt.Printf("Batch %d-%d, memory usage: %.2f MB\n", startIdx, endIdx, float64(m.Alloc)/1024/1024)
		// Index
		blockTimeStr := strconv.FormatInt(blockTime, 10)
		if inCnt, outCnt, addressNum, err := idx.IndexBlock(blockPart, allBlock, updateHeight, blockTimeStr, reindex); err != nil {
			errMsg := syslogs.ErrLog{
				Height:       height,
				BlockHash:    blockHash,
				ErrType:      "IndexBlock",
				Timestamp:    time.Now().Unix(),
				ErrorMessage: err.Error(),
			}
			syslogs.InsertErrLog(errMsg)
			return fmt.Errorf("index block failed, height %d: %w", height, err)
		} else {
			totalInCnt += inCnt
			totalOutCnt += outCnt
			totalAddressNum += addressNum
		}
		// Release
		blockPart.Transactions = nil
		blockPart.AddressIncome = nil
		startIdx = endIdx
		if txCount > 400000 {
			runtime.GC() // Force garbage collection to avoid high memory usage
		}
	}
	if updateHeight {
		// 只有当处理的是链上最新区块时才更新内存池清理高度
		if isLatestBlock {
			idx.SetMempoolCleanedHeight(int64(height))
		}
	}

	//增加日志
	log := syslogs.IndexerLog{
		Height:             height,
		BlockHash:          blockHash,
		ExpectedInTxCount:  expectedInTxCount,
		ExpectedOutTxCount: expectedOutTxCount,
		ActualInTxCount:    totalInCnt,
		ActualOutTxCount:   totalOutCnt,
		CompletionTime:     time.Now().Unix(),
		BlockTime:          blockTime,
		TxNum:              int64(txCount),
		AddressNum:         int64(totalAddressNum),
		//NewAddressNum:      blockPart.NewAddressNum,
	}
	syslogs.InsertIndexerLog(log)
	return nil
}

// func (c *Client) ProcessBlockBak2(idx *indexer.UTXOIndexer, height int, updateHeight bool) error {
// 	// Get block hash
// 	var hash *chainhash.Hash
// 	var err error
// 	for {
// 		hash, err = c.GetBlockHash(int64(height))
// 		if err != nil {
// 			log.Printf("Failed to get block hash, height %d: %v, retrying in 3 seconds...", height, err)
// 			time.Sleep(3 * time.Second)
// 			continue
// 		}
// 		break
// 	}

// 	// Only get block header and transaction IDs
// 	var block *btcjson.GetBlockVerboseResult
// 	for {
// 		block, err = c.GetBlockOnlyTxId(hash)
// 		if err != nil {
// 			log.Printf("Failed to get block, height %d: %v, retrying in 3 seconds...", height, err)
// 			time.Sleep(3 * time.Second)
// 			continue
// 		}
// 		break
// 	}
// 	txCount := len(block.Tx)

// 	// Threshold check
// 	if txCount <= config.GlobalConfig.MaxTxPerBatch {
// 		// Get all transactions at once
// 		var fullBlock *btcjson.GetBlockVerboseTxResult
// 		for {
// 			fullBlock, err = c.GetBlock(hash)
// 			if err != nil {
// 				log.Printf("Failed to get block (with all transactions), height %d: %v, retrying in 3 seconds...", height, err)
// 				time.Sleep(3 * time.Second)
// 				continue
// 			}
// 			break
// 		}
// 		convertedBlock := c.convertBlock(fullBlock, height)
// 		if convertedBlock == nil {
// 			return fmt.Errorf("Block conversion failed, height %d", height)
// 		}
// 		if _, _, _, err := idx.IndexBlock(convertedBlock, updateHeight); err != nil {
// 			return fmt.Errorf("Failed to index block, height %d: %w", height, err)
// 		}
// 		return nil
// 	}

// 	// Large block, use batch + channel method
// 	maxTxPerBatch := config.GlobalConfig.MaxTxPerBatch
// 	st := time.Now()
// 	fmt.Printf("\nLarge block processing: height=%d, transaction count=%d, exceeds threshold=%d, will use Channel for batch processing\n",
// 		height, txCount, maxTxPerBatch)

// 	batchCh := make(chan *indexer.Block, 2)
// 	errCh := make(chan error, 1)
// 	doneCh := make(chan struct{})

// 	go func() {
// 		defer close(doneCh)
// 		for convertedBlock := range batchCh {
// 			t1 := time.Now()
// 			if _, _, _, err := idx.IndexBlock(convertedBlock, updateHeight); err != nil {
// 				errCh <- fmt.Errorf("Failed to index batch at height %d: %w", height, err)
// 				return
// 			}
// 			fmt.Printf("\nIndex batch time: %.2fs", time.Since(t1).Seconds())
// 			convertedBlock.Transactions = nil
// 			convertedBlock.AddressIncome = nil
// 			convertedBlock = nil
// 			//runtime.GC()
// 		}
// 	}()

//		startIdx := 0
//		var lastBatch bool
//		for startIdx < txCount {
//			endIdx := startIdx + maxTxPerBatch
//			if endIdx >= txCount {
//				endIdx = txCount
//				lastBatch = true
//			} else {
//				lastBatch = false
//			}
//			t0 := time.Now()
//			convertedBlock := c.convertBlockBatch(block, height, startIdx, endIdx, lastBatch)
//			fmt.Printf("Current %d/%d/%d, conversion time %.2fs\n", startIdx, endIdx, txCount, time.Since(t0).Seconds())
//			if convertedBlock == nil {
//				close(batchCh)
//				return fmt.Errorf("Failed to convert batch %d-%d at height %d", startIdx+1, endIdx, height)
//			}
//			select {
//			case batchCh <- convertedBlock:
//			case err := <-errCh:
//				close(batchCh)
//				return err
//			}
//			startIdx = endIdx
//		}
//		close(batchCh)
//		select {
//		case err := <-errCh:
//			return err
//		case <-doneCh:
//		}
//		fmt.Printf("\nLarge block processing complete: height=%d, transaction count=%d, time=%.2f seconds\n", height, txCount, time.Since(st).Seconds())
//		return nil
//	}
func (c *Client) convertBlock(block *btcjson.GetBlockVerboseTxResult, height int) *indexer.Block {
	if height < 0 {
		return nil
	}

	// Get MaxTxPerBatch parameter
	maxTxPerBatch := config.GlobalConfig.MaxTxPerBatch
	// Use client configuration
	// if c.cfg != nil && c.cfg.MaxTxPerBatch > 0 {
	// 	maxTxPerBatch = c.cfg.MaxTxPerBatch
	// }

	// Check if block transaction count exceeds threshold
	txCount := len(block.Tx)
	if txCount > maxTxPerBatch {
		// Block is too large, needs batch processing
		fmt.Printf("\n==>Large block preprocessing: height=%d, transaction count=%d, exceeds max batch size=%d, will perform batch conversion\n",
			height, txCount, maxTxPerBatch)

		// Process all outputs (income part)
		addressIncome := make(map[string][]*indexer.Income)
		txs := make([]*indexer.Transaction, 0, txCount)

		for _, tx := range block.Tx {
			inputs := make([]*indexer.Input, len(tx.Vin))
			for j, in := range tx.Vin {
				id := in.Txid
				if id == "" {
					id = "0000000000000000000000000000000000000000000000000000000000000000"
				}
				inputs[j] = &indexer.Input{
					TxPoint: common.ConcatBytesOptimized([]string{id, strconv.Itoa(int(in.Vout))}, ":"),
				}
			}

			outputs := make([]*indexer.Output, len(tx.Vout))
			for k, out := range tx.Vout {
				// var address string
				// // Extract address from script
				// scriptBytes, err := hex.DecodeString(out.ScriptPubKey.Hex)
				// if err != nil {
				// 	address = "errAddress"
				// } else {
				// 	_, addrs, _, err := txscript.ExtractPkScriptAddrs(scriptBytes, c.params)
				// 	if err == nil && len(addrs) > 0 {
				// 		if c.cfg.RPC.Chain == "mvc" {
				// 			address = addrs[0].EncodeAddress()
				// 		} else {
				// 			address = addrs[0].String()
				// 		}
				// 	} else {
				// 		address = "errAddress"
				// 	}
				// }
				address := GetAddressFromScript(out.ScriptPubKey.Hex, nil, c.params, c.cfg.RPC.Chain)

				amount := strconv.FormatInt(int64(math.Round(out.Value*1e8)), 10)
				outputs[k] = &indexer.Output{
					Address: address,
					Amount:  amount,
				}
				if indexer.SwapIndexEnabled() || indexer.OrderbookIndexEnabled() {
					if scriptBytes, decodeErr := hex.DecodeString(out.ScriptPubKey.Hex); decodeErr == nil {
						if indexer.SwapIndexEnabled() {
							if scriptHex, _ := indexer.MatchSwapOutput(scriptBytes); scriptHex != "" {
								outputs[k].ScriptHex = scriptHex
							}
						}
						if outputs[k].ScriptHex == "" && indexer.OrderbookIndexEnabled() {
							if scriptHex, _ := indexer.MatchOrderbookOutput(scriptBytes); scriptHex != "" {
								outputs[k].ScriptHex = scriptHex
							}
						}
					}
				}
				if find := addressIncome[address]; find != nil {
					addressIncome[address] = append(find, &indexer.Income{TxID: tx.Txid, Index: strconv.Itoa(k), Value: amount})
				} else {
					addressIncome[address] = []*indexer.Income{{TxID: tx.Txid, Index: strconv.Itoa(k), Value: amount}}
				}
			}

			txs = append(txs, &indexer.Transaction{
				ID:      tx.Txid,
				Inputs:  inputs,
				Outputs: outputs,
			})

			// Process maxTxPerBatch transactions per batch
			if len(txs) >= maxTxPerBatch {
				// Create sub-block and return
				subBlock := &indexer.Block{
					Height:        height,
					Transactions:  txs,
					AddressIncome: addressIncome,
				}

				// Since large blocks are already batch processed in convertBlock stage, set special flag
				subBlock.IsPartialBlock = true

				return subBlock
			}
		}

		// If there are remaining transactions, create the last sub-block
		if len(txs) > 0 {
			subBlock := &indexer.Block{
				Height:        height,
				Transactions:  txs,
				AddressIncome: addressIncome,
			}

			// Mark the last batch as non-partial block
			subBlock.IsPartialBlock = false

			return subBlock
		}

		// Should not execute here
		return nil
	}

	// Normal processing for small blocks
	addressIncome := make(map[string][]*indexer.Income)
	txs := make([]*indexer.Transaction, len(block.Tx))
	for i, tx := range block.Tx {
		inputs := make([]*indexer.Input, len(tx.Vin))
		for j, in := range tx.Vin {
			id := in.Txid
			if id == "" {
				//fmt.Println("==>find null id", in.Txid, in.Vout)
				id = "0000000000000000000000000000000000000000000000000000000000000000"
			}
			inputs[j] = &indexer.Input{
				TxPoint: common.ConcatBytesOptimized([]string{id, strconv.Itoa(int(in.Vout))}, ":"),
			}
		}

		outputs := make([]*indexer.Output, len(tx.Vout))
		for k, out := range tx.Vout {
			// var address string
			// // Extract address from script
			// scriptBytes, err := hex.DecodeString(out.ScriptPubKey.Hex)
			// if err != nil {
			// 	address = "errAddress"
			// } else {
			// 	_, addrs, _, err := txscript.ExtractPkScriptAddrs(scriptBytes, c.params)
			// 	if err == nil && len(addrs) > 0 {
			// 		if c.cfg.RPC.Chain == "mvc" {
			// 			address = addrs[0].EncodeAddress()
			// 		} else {
			// 			address = addrs[0].String()
			// 		}
			// 	} else {
			// 		// isCoinbase := i == 0 || (len(tx.Vin) == 1 && tx.Vin[0].Txid == "0000000000000000000000000000000000000000000000000000000000000000")
			// 		// if isCoinbase {
			// 		// 	fmt.Printf("  [Coinbase Transaction]\n")
			// 		// 	fmt.Printf("    Script Type: %s,%v\n", out.ScriptPubKey.Type, out.Value)
			// 		// 	if len(out.ScriptPubKey.Addresses) > 0 {
			// 		// 		fmt.Printf("    Address: %s\n", out.ScriptPubKey.Addresses[0])
			// 		// 	}
			// 		// }
			// 		// Fallback for non-standard scripts
			// 		address = "errAddress"
			// 	}
			// }
			address := GetAddressFromScript(out.ScriptPubKey.Hex, nil, c.params, c.cfg.RPC.Chain)
			//fmt.Println("address", address, out.Value)
			amount := strconv.FormatInt(int64(math.Round(out.Value*1e8)), 10)
			outputs[k] = &indexer.Output{
				Address: address,
				Amount:  amount,
			}
			if indexer.SwapIndexEnabled() || indexer.OrderbookIndexEnabled() {
				if scriptBytes, decodeErr := hex.DecodeString(out.ScriptPubKey.Hex); decodeErr == nil {
					if indexer.SwapIndexEnabled() {
						if scriptHex, _ := indexer.MatchSwapOutput(scriptBytes); scriptHex != "" {
							outputs[k].ScriptHex = scriptHex
						}
					}
					if outputs[k].ScriptHex == "" && indexer.OrderbookIndexEnabled() {
						if scriptHex, _ := indexer.MatchOrderbookOutput(scriptBytes); scriptHex != "" {
							outputs[k].ScriptHex = scriptHex
						}
					}
				}
			}
			if find := addressIncome[address]; find != nil {
				addressIncome[address] = append(find, &indexer.Income{TxID: tx.Txid, Index: strconv.Itoa(k), Value: amount})
			} else {
				addressIncome[address] = []*indexer.Income{{TxID: tx.Txid, Index: strconv.Itoa(k), Value: amount}}
			}
		}

		txs[i] = &indexer.Transaction{
			ID:      tx.Txid,
			Inputs:  inputs,
			Outputs: outputs,
		}
		//fmt.Printf("%+v", outputs)
	}
	return &indexer.Block{
		Height:        height,
		Transactions:  txs,
		AddressIncome: addressIncome,
	}
}

// Concurrently get transaction details
func (c *Client) fetchTxsConcurrently(ctx context.Context, txHashes []string, maxConcurrency int) ([]*btcjson.TxRawResult, error) {
	type result struct {
		idx int
		tx  *btcjson.TxRawResult
		err error
	}
	results := make([]*btcjson.TxRawResult, len(txHashes))
	jobs := make(chan int, len(txHashes))
	resCh := make(chan result, len(txHashes))

	var wg sync.WaitGroup
	for i := 0; i < maxConcurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case idx, ok := <-jobs:
					if !ok {
						return
					}
					txid := txHashes[idx]
					txHash, err := chainhash.NewHashFromStr(txid)
					if err != nil {
						resCh <- result{idx: idx, tx: nil, err: err}
						continue
					}
					tx, err := c.rpcClient.GetRawTransactionVerbose(txHash)
					resCh <- result{idx: idx, tx: tx, err: err}
				}
			}
		}()
	}

	// Distribute tasks
	for i := range txHashes {
		jobs <- i
	}
	close(jobs)

	// Wait for all workers to complete
	go func() {
		wg.Wait()
		close(resCh)
	}()

	// Collect results
	var firstErr error
	for r := range resCh {
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		results[r.idx] = r.tx
	}
	return results, firstErr
}
func (c *Client) getRawTransactionsConcurrent(txids []string, concurrency int) ([]*btcjson.TxRawResult, error) {
	type result struct {
		idx int
		tx  *btcjson.TxRawResult
		err error
	}
	results := make([]*btcjson.TxRawResult, len(txids))
	ch := make(chan result, len(txids))
	sem := make(chan struct{}, concurrency)

	for i, txid := range txids {
		sem <- struct{}{}
		go func(i int, txid string) {
			defer func() { <-sem }()
			txHash, err := chainhash.NewHashFromStr(txid)
			if err != nil {
				ch <- result{i, nil, err}
				return
			}
			tx, err := c.rpcClient.GetRawTransactionVerbose(txHash)
			ch <- result{i, tx, err}
		}(i, txid)
	}

	for range txids {
		r := <-ch
		if r.err != nil {
			return nil, r.err
		}
		results[r.idx] = r.tx
	}
	return results, nil
}
func (c *Client) convertMvcTxToIndexerTx(tx *bsvwire.MsgTx) *indexer.Transaction {
	newHash, _ := GetNewHash2(tx)
	//fmt.Printf("convertWireTxToIndexerTx txid: %s\n", newHash)
	// Process inputs
	inputs := make([]*indexer.Input, len(tx.TxIn))
	for j, in := range tx.TxIn {
		prevTxid := in.PreviousOutPoint.Hash.String()
		vout := in.PreviousOutPoint.Index
		id := prevTxid
		if id == "" {
			id = "0000000000000000000000000000000000000000000000000000000000000000"
		}
		inputs[j] = &indexer.Input{
			TxPoint: common.ConcatBytesOptimized([]string{id, strconv.Itoa(int(vout))}, ":"),
		}
	}

	// Process outputs
	outputs := make([]*indexer.Output, len(tx.TxOut))

	for k, out := range tx.TxOut {
		// Get address (you need to implement or reuse GetAddressFromScript, parameter is out.PkScript)
		address := GetAddressFromScript(hex.EncodeToString(out.PkScript), nil, c.params, c.cfg.RPC.Chain)
		// Amount
		amount := strconv.FormatInt(int64(math.Round(float64(out.Value))), 10) // out.Value unit is satoshi
		outputs[k] = &indexer.Output{
			Address: address,
			Amount:  amount,
		}
		if indexer.SwapIndexEnabled() {
			if scriptHex, _ := indexer.MatchSwapOutput(out.PkScript); scriptHex != "" {
				outputs[k].ScriptHex = scriptHex
			}
		}
		if outputs[k].ScriptHex == "" && indexer.OrderbookIndexEnabled() {
			if scriptHex, _ := indexer.MatchOrderbookOutput(out.PkScript); scriptHex != "" {
				outputs[k].ScriptHex = scriptHex
			}
		}
	}

	indexerTx := &indexer.Transaction{
		ID:      newHash,
		Inputs:  inputs,
		Outputs: outputs,
	}
	return indexerTx
}
func (c *Client) convertBtcTxToIndexerTx(tx *wire.MsgTx) *indexer.Transaction {
	inputs := make([]*indexer.Input, len(tx.TxIn))
	for j, in := range tx.TxIn {
		prevTxid := in.PreviousOutPoint.Hash.String()
		vout := in.PreviousOutPoint.Index
		id := prevTxid
		if id == "" {
			id = "0000000000000000000000000000000000000000000000000000000000000000"
		}
		inputs[j] = &indexer.Input{
			TxPoint: common.ConcatBytesOptimized([]string{id, strconv.Itoa(int(vout))}, ":"),
		}
	}
	// Process outputs
	outputs := make([]*indexer.Output, len(tx.TxOut))
	for k, out := range tx.TxOut {
		// Get address (you need to implement or reuse GetAddressFromScript, parameter is out.PkScript)
		address := GetAddressFromScript(hex.EncodeToString(out.PkScript), nil, c.params, c.cfg.RPC.Chain)
		// Amount
		amount := strconv.FormatInt(int64(math.Round(float64(out.Value))), 10) // out.Value unit is satoshi
		outputs[k] = &indexer.Output{
			Address: address,
			Amount:  amount,
		}
		if indexer.SwapIndexEnabled() {
			if scriptHex, _ := indexer.MatchSwapOutput(out.PkScript); scriptHex != "" {
				outputs[k].ScriptHex = scriptHex
			}
		}
		if outputs[k].ScriptHex == "" && indexer.OrderbookIndexEnabled() {
			if scriptHex, _ := indexer.MatchOrderbookOutput(out.PkScript); scriptHex != "" {
				outputs[k].ScriptHex = scriptHex
			}
		}
	}

	indexerTx := &indexer.Transaction{
		ID:      tx.TxHash().String(),
		Inputs:  inputs,
		Outputs: outputs,
	}
	return indexerTx
}

// convertBlockBatch converts transactions in specified range of a block
func (c *Client) convertBlockBatch(block *btcjson.GetBlockVerboseResult, height int, startIdx int, endIdx int, isLastBatch bool) *indexer.Block {
	if height < 0 || startIdx < 0 || endIdx <= startIdx || endIdx > len(block.Tx) {
		return nil
	}

	t0 := time.Now()
	addressIncome := make(map[string][]*indexer.Income)
	txsCount := endIdx - startIdx
	txs := make([]*indexer.Transaction, 0, txsCount)

	// 1. Batch get transaction details
	tFetch := time.Now()
	results, err := c.fetchTxsConcurrently(context.TODO(), block.Tx[startIdx:endIdx], config.GlobalConfig.TxConcurrency)
	if err != nil {
		fmt.Printf("fetchTxsConcurrently batch get transactions time %.2fs, error: %v\n", time.Since(tFetch).Seconds(), err)
		return nil
	}
	fmt.Printf("fetchTxsConcurrently batch get transactions time %.2fs\n", time.Since(tFetch).Seconds())

	// 2. Process each transaction
	tParse := time.Now()
	for _, tx := range results {
		// Process inputs
		inputs := make([]*indexer.Input, len(tx.Vin))
		for j, in := range tx.Vin {
			id := in.Txid
			if id == "" {
				id = "0000000000000000000000000000000000000000000000000000000000000000"
			}
			inputs[j] = &indexer.Input{
				TxPoint: common.ConcatBytesOptimized([]string{id, strconv.Itoa(int(in.Vout))}, ":"),
			}
		}

		// Process outputs
		outputs := make([]*indexer.Output, len(tx.Vout))
		for k, out := range tx.Vout {
			address := GetAddressFromScript(out.ScriptPubKey.Hex, nil, c.params, c.cfg.RPC.Chain)
			amount := strconv.FormatInt(int64(math.Round(out.Value*1e8)), 10)
			outputs[k] = &indexer.Output{
				Address: address,
				Amount:  amount,
			}
			if indexer.SwapIndexEnabled() || indexer.OrderbookIndexEnabled() {
				if scriptBytes, decodeErr := hex.DecodeString(out.ScriptPubKey.Hex); decodeErr == nil {
					if indexer.SwapIndexEnabled() {
						if scriptHex, _ := indexer.MatchSwapOutput(scriptBytes); scriptHex != "" {
							outputs[k].ScriptHex = scriptHex
						}
					}
					if outputs[k].ScriptHex == "" && indexer.OrderbookIndexEnabled() {
						if scriptHex, _ := indexer.MatchOrderbookOutput(scriptBytes); scriptHex != "" {
							outputs[k].ScriptHex = scriptHex
						}
					}
				}
			}
			if find := addressIncome[address]; find != nil {
				addressIncome[address] = append(find, &indexer.Income{TxID: tx.Txid, Index: strconv.Itoa(k), Value: amount})
			} else {
				addressIncome[address] = []*indexer.Income{{TxID: tx.Txid, Index: strconv.Itoa(k), Value: amount}}
			}
		}

		txs = append(txs, &indexer.Transaction{
			ID:      tx.Txid,
			Inputs:  inputs,
			Outputs: outputs,
		})
	}
	fmt.Printf("Transaction parsing and assembly time %.2fs\n", time.Since(tParse).Seconds())

	results = nil

	fmt.Printf("convertBlockBatch total time %.2fs\n", time.Since(t0).Seconds())

	resultBlock := &indexer.Block{
		Height:         height,
		Transactions:   txs,
		AddressIncome:  addressIncome,
		IsPartialBlock: !isLastBatch,
	}
	return resultBlock
}

// GetMaxTxPerBatch gets the maximum number of transactions per batch
// func (c *Client) GetMaxTxPerBatch() int {
// 	if c.cfg != nil && c.cfg.MaxTxPerBatch > 0 {
// 		return c.cfg.MaxTxPerBatch
// 	}
// 	return 3000 // Default value
// }

// ConvertBlock provides exported method for block conversion
func (c *Client) ConvertBlock(block *btcjson.GetBlockVerboseTxResult, height int) *indexer.Block {
	return c.convertBlock(block, height)
}

// ConvertBlockBatch provides exported method for batch block conversion
func (c *Client) ConvertBlockBatch(block *btcjson.GetBlockVerboseResult, height int, startIdx int, endIdx int, isLastBatch bool) *indexer.Block {
	return c.convertBlockBatch(block, height, startIdx, endIdx, isLastBatch)
}

// GetBlockHeaderWithTimeout requests node getblockheader via HTTP JSON-RPC with timeout
func (c *Client) GetBlockHeaderWithTimeout(blockHash string, timeout time.Duration) (map[string]interface{}, error) {
	reqBody := map[string]interface{}{
		"jsonrpc": "1.0",
		"id":      "getblockheader",
		"method":  "getblockheader",
		"params":  []interface{}{blockHash},
	}
	bodyBytes, _ := json.Marshal(reqBody)

	req, err := http.NewRequest("POST", "http://"+c.cfg.RPC.Host+":"+c.cfg.RPC.Port, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(c.cfg.RPC.User, c.cfg.RPC.Password)

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var respObj struct {
		Result map[string]interface{} `json:"result"`
		Error  interface{}            `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &respObj); err != nil {
		return nil, err
	}
	if respObj.Error != nil {
		return nil, fmt.Errorf("rpc error: %v", respObj.Error)
	}
	return respObj.Result, nil
}
