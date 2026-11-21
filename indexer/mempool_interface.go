package indexer

import "github.com/metaid/utxo_indexer/common"

// UTXOInfo defines basic information of UTXO
type UTXOInfo struct {
	TxID    string `json:"tx_id"`
	Index   string `json:"index"`
	Amount  uint64 `json:"amount"`
	IsSpent bool   `json:"is_spent"` // Mark whether it has been spent
}

// MempoolManager defines the interface that mempool manager needs to implement
type MempoolManager interface {
	// GetUTXOsByAddress gets mempool UTXOs for the specified address
	GetDataByAddress(address string) (income map[string]string, spend map[string]string)
	GetUTXOsByAddress(address string) (incomeUtxoList []common.Utxo, err error)
	GetSpendUTXOs(txPoints []string) (spendMap map[string]struct{}, err error) // Get mempool spend UTXOs for specified transaction points
	BatchDeleteIncom(list []string) (err error)                                // Batch delete mempool income records
	BatchDeleteSpend(list []string) (err error)                                // Batch delete mempool spend records
	RestartMempool(bcClient interface{}) (err error) // Rebuild mempool data and re-ingest the node's current mempool
	// MVC swap whitelist mempool ledgers (docs/swap-pool-data-requirements.md
	// R4a). Income keys are <scripthash>_<point>_<unixtime> with value
	// <amount>@<scriptHex>; spend keys are <scripthash>_<prevPoint>_<unixtime>
	// with the spending txid as value.
	GetSwapMempoolLedgers(scripthash string) (income map[string]string, spend map[string]string)
	GetSwapMempoolPointsForTx(txid string) map[string]string // point -> scripthash
	BatchDeleteSwapIncome(list []string) (err error)         // prefix keys "<scripthash>_<point>"
	BatchDeleteSwapSpend(list []string) (err error)          // prefix keys "<scripthash>_<prevPoint>"
	DeleteSwapPoint(point string) (err error)                // exact key "<txid>:<vout>"
}
