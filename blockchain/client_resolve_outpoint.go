package blockchain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/metaid/utxo_indexer/config"
)

// ResolveOutpoint resolves an outpoint's owner address and satoshi amount from
// the node via getrawtransaction. Read-only: it never writes indexer rows
// (confirmed rows are owned by the indexer; ZMQ-side writes once misattributed
// later spends - the 2026-10 incident). Empty script addresses map to
// "errAddress" to match the confirmed indexer's row convention.
func (c *Client) ResolveOutpoint(txID string, index uint32) (string, int64, error) {
	address, amount, _, err := c.ResolveOutpointCanonical(txID, index)
	return address, amount, err
}

// ResolveOutpointCanonical resolves an outpoint's owner address and satoshi
// amount and reports the parent transaction's canonical (public) txid — the
// form confirmed income rows are keyed by. On MVC, wire inputs reference the
// node txid while version>=10 transactions carry a distinct public txid, so
// spend records must be written under the public outpoint for the history
// paths (income/spend netting, bootstrap, tracked-row rebuild) to match the
// pair. Canonicalization failure is non-fatal: the wire txid is kept and the
// spend still lands (pre-canonical behavior).
func (c *Client) ResolveOutpointCanonical(txID string, index uint32) (address string, amount int64, canonicalTxID string, err error) {
	if c == nil || c.rpcClient == nil {
		return "", 0, "", fmt.Errorf("rpc client not initialized")
	}
	tx, err := c.GetRawTransaction(txID)
	if err != nil {
		return "", 0, "", err
	}
	msgTx := tx.MsgTx()
	if int(index) >= len(msgTx.TxOut) {
		return "", 0, "", fmt.Errorf("output index %d out of range for %s (%d outputs)", index, txID, len(msgTx.TxOut))
	}
	out := msgTx.TxOut[index]
	params := c.params
	if params == nil {
		params = config.GlobalNetwork
	}
	address = GetAddressFromScript("", out.PkScript, params, config.GlobalConfig.RPC.Chain)
	if address == "" {
		address = "errAddress"
	}
	canonicalTxID = txID
	if c.cfg != nil && c.cfg.RPC.Chain == config.ChainMVC {
		var buf bytes.Buffer
		if serr := msgTx.Serialize(&buf); serr == nil {
			if parsed, derr := DecodeRawTransaction(buf.Bytes()); derr == nil && parsed.TxID != "" {
				canonicalTxID = strings.ToLower(parsed.TxID)
			}
		}
	}
	return address, out.Value, canonicalTxID, nil
}

// OutpointLive reports whether the outpoint is still in the node's spendable
// UTXO set (gettxout non-null, MVC alias-resolved). The balance patrol uses
// it as its spentness oracle.
func (c *Client) OutpointLive(txID string, index uint32) (bool, error) {
	out, err := c.getTxOut(txID, index)
	if err != nil {
		return false, err
	}
	return out != nil, nil
}

// TxKnown reports whether the node can serve the transaction at all
// (getrawtransaction succeeds vs transaction-not-found). The balance patrol
// pairs it with OutpointLive to split gettxout-null candidates into
// confirmed missed spends (tx known: null proves spentness) and the
// undeterminable tx_unknown class (txindex-incomplete history: null proves
// nothing). RPC failures surface as errors so a node hiccup is never
// mistaken for "unknown". Uses the raw getrawtransaction form — patrol
// outpoints come from confirmed income rows, already keyed by the
// node-known public txid, so no alias resolution is involved here.
func (c *Client) TxKnown(txID string) (bool, error) {
	if c == nil || c.rpcClient == nil {
		return false, fmt.Errorf("rpc client not initialized")
	}
	txHash, err := chainhash.NewHashFromStr(txID)
	if err != nil {
		return false, fmt.Errorf("invalid txid: %w", err)
	}
	idParam, mErr := json.Marshal(txHash.String())
	if mErr != nil {
		return false, fmt.Errorf("marshal transaction hash parameter: %w", mErr)
	}
	_, rpcErr := c.rpcClient.RawRequest("getrawtransaction", []json.RawMessage{idParam})
	if rpcErr == nil {
		return true, nil
	}
	if isTransactionNotFoundRPCError(rpcErr) {
		return false, nil
	}
	return false, rpcErr
}
