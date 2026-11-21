package blockchain

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// GetRawTransactionHex returns the raw transaction hex for txid, retrying
// once with the MVC legacy->node alias when the node rejects the requested
// form (same degraded-fallback contract as GetTransactionDetail). mempool
// transactions are covered: getrawtransaction resolves unconfirmed txs too.
//
// canonicalTxID is the txid form the node accepted (the node txid). Callers
// expose it as the canonical field and derive the legacy form from the raw
// hex via LegacyTxIDFromHex when it differs.
func (c *Client) GetRawTransactionHex(txid string) (txHex string, canonicalTxID string, err error) {
	requested := strings.ToLower(strings.TrimSpace(txid))
	txHex, err = c.rawTransactionHex(requested)
	if err == nil {
		return txHex, requested, nil
	}
	if !errors.Is(err, ErrTransactionNotFound) {
		return "", "", err
	}
	aliasTxID, ok, resolveErr := c.resolveMVCTxIDAlias(requested)
	if resolveErr != nil {
		return "", "", fmt.Errorf("resolve mvc txid alias: %w", resolveErr)
	}
	if !ok {
		return "", "", err
	}
	txHex, aliasErr := c.rawTransactionHex(aliasTxID)
	if aliasErr != nil {
		return "", "", aliasErr
	}
	return txHex, aliasTxID, nil
}

// rawTransactionHex fetches the non-verbose getrawtransaction hex for one
// exact txid form.
func (c *Client) rawTransactionHex(txid string) (string, error) {
	if c == nil || c.rpcClient == nil {
		return "", fmt.Errorf("rpc client not initialized")
	}
	txHash, err := chainhash.NewHashFromStr(txid)
	if err != nil {
		return "", fmt.Errorf("invalid txid %s: %w", txid, err)
	}
	raw, err := c.rpcClient.RawRequest("getrawtransaction", []json.RawMessage{
		json.RawMessage(fmt.Sprintf("%q", txHash.String())),
	})
	if err != nil {
		if isTransactionNotFoundRPCError(err) {
			return "", fmt.Errorf("%w: %v", ErrTransactionNotFound, err)
		}
		return "", err
	}
	var txHex string
	if err := json.Unmarshal(raw, &txHex); err != nil {
		return "", fmt.Errorf("decode raw transaction hex: %w", err)
	}
	if strings.TrimSpace(txHex) == "" {
		return "", fmt.Errorf("%w: empty raw hex", ErrTransactionNotFound)
	}
	return txHex, nil
}

// LegacyTxIDFromHex computes the pre-version-10 (legacy, double-sha256) txid
// of a raw transaction. For version < 10 transactions it equals the node
// txid; only version >= 10 txs have two distinct ids. Returns "" when the
// hex cannot be decoded.
func LegacyTxIDFromHex(rawHex string) string {
	txBytes, err := hex.DecodeString(strings.TrimSpace(rawHex))
	if err != nil || len(txBytes) == 0 {
		return ""
	}
	return GetTxID(strings.TrimSpace(rawHex))
}
