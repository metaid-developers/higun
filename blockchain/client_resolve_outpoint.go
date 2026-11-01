package blockchain

import (
	"fmt"

	"github.com/metaid/utxo_indexer/config"
)

// ResolveOutpoint resolves an outpoint's owner address and satoshi amount from
// the node via getrawtransaction. Read-only: it never writes indexer rows
// (confirmed rows are owned by the indexer; ZMQ-side writes once misattributed
// later spends - the 2026-10 incident). Empty script addresses map to
// "errAddress" to match the confirmed indexer's row convention.
func (c *Client) ResolveOutpoint(txID string, index uint32) (string, int64, error) {
	if c == nil || c.rpcClient == nil {
		return "", 0, fmt.Errorf("rpc client not initialized")
	}
	tx, err := c.GetRawTransaction(txID)
	if err != nil {
		return "", 0, err
	}
	msgTx := tx.MsgTx()
	if int(index) >= len(msgTx.TxOut) {
		return "", 0, fmt.Errorf("output index %d out of range for %s (%d outputs)", index, txID, len(msgTx.TxOut))
	}
	out := msgTx.TxOut[index]
	params := c.params
	if params == nil {
		params = config.GlobalNetwork
	}
	address := GetAddressFromScript("", out.PkScript, params, config.GlobalConfig.RPC.Chain)
	if address == "" {
		address = "errAddress"
	}
	return address, out.Value, nil
}
