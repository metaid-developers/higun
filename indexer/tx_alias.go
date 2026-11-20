package indexer

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/metaid/utxo_indexer/storage"
)

const (
	txIDAliasMetaPrefix                    = "tx_alias:"
	txIDAliasBackfillProgressMetaKey       = "tx_alias_backfill:mvc:last_height"
	txIDAliasBackfillCompleteHeightMetaKey = "tx_alias_backfill:mvc:complete_height"
	txIDAliasBackfillOffsetMetaPrefix      = "tx_alias_backfill:mvc:offset:"
)

func txIDAliasMetaKey(txid string) string {
	return txIDAliasMetaPrefix + txid
}

// storeTxIDAliases records the MVC version-10 txid mapping. Chain-verified
// (2026-11-21, tx faf0a3a2…/86efbe13…): the NODE indexes version-10
// transactions by the GetNewHash2 ("new hash") value, while bsvwire's
// wire-format TxHash (tx.NodeID) is the wallet-facing legacy form the node
// does not know. The alias must therefore map legacy -> node form:
// ResolveTxIDAlias callers pass ids the node rejected and need the id the
// node accepts. The previous direction (new -> legacy) poisoned every alias
// consumer — getTxOut's degraded fallback redirected live queries to dead
// ids and cleared /utxos for whole wallets.
func (i *UTXOIndexer) storeTxIDAliases(transactions []*Transaction) error {
	if i == nil || i.metaStore == nil || len(transactions) == 0 {
		return nil
	}
	aliases := make(map[string]string)
	for _, tx := range transactions {
		if tx == nil {
			continue
		}
		newHash := strings.ToLower(strings.TrimSpace(tx.ID))
		legacyHash := strings.ToLower(strings.TrimSpace(tx.NodeID))
		if newHash == "" || legacyHash == "" || newHash == legacyHash {
			continue
		}
		aliases[txIDAliasMetaKey(legacyHash)] = newHash
	}
	return i.metaStore.BulkSet(aliases)
}

func (i *UTXOIndexer) StoreTxIDAliases(transactions []*Transaction) error {
	return i.storeTxIDAliases(transactions)
}

func (i *UTXOIndexer) ResolveTxIDAlias(txid string) (string, bool, error) {
	if i == nil || i.metaStore == nil {
		return "", false, nil
	}
	normalized := strings.ToLower(strings.TrimSpace(txid))
	if normalized == "" {
		return "", false, nil
	}
	data, err := i.metaStore.Get([]byte(txIDAliasMetaKey(normalized)))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	resolved := strings.ToLower(strings.TrimSpace(string(data)))
	if resolved == "" || resolved == normalized {
		return "", false, nil
	}
	return resolved, true, nil
}

func (i *UTXOIndexer) GetTxIDAliasBackfillProgress() (int, bool, error) {
	return i.getTxIDAliasBackfillHeight(txIDAliasBackfillProgressMetaKey)
}

func (i *UTXOIndexer) SetTxIDAliasBackfillProgress(height int) error {
	return i.setTxIDAliasBackfillHeight(txIDAliasBackfillProgressMetaKey, height)
}

func (i *UTXOIndexer) GetTxIDAliasBackfillCompleteHeight() (int, bool, error) {
	return i.getTxIDAliasBackfillHeight(txIDAliasBackfillCompleteHeightMetaKey)
}

func (i *UTXOIndexer) MarkTxIDAliasBackfillComplete(height int) error {
	return i.setTxIDAliasBackfillHeight(txIDAliasBackfillCompleteHeightMetaKey, height)
}

func (i *UTXOIndexer) GetTxIDAliasBackfillOffset(height int) (int, bool, error) {
	if height < 0 {
		return 0, false, fmt.Errorf("invalid txid alias backfill height: %d", height)
	}
	return i.getTxIDAliasBackfillHeight(txIDAliasBackfillOffsetMetaKey(height))
}

func (i *UTXOIndexer) SetTxIDAliasBackfillOffset(height int, offset int) error {
	if height < 0 {
		return fmt.Errorf("invalid txid alias backfill height: %d", height)
	}
	if offset < 0 {
		return fmt.Errorf("invalid txid alias backfill offset: %d", offset)
	}
	return i.setTxIDAliasBackfillHeight(txIDAliasBackfillOffsetMetaKey(height), offset)
}

func txIDAliasBackfillOffsetMetaKey(height int) string {
	return txIDAliasBackfillOffsetMetaPrefix + strconv.Itoa(height)
}

func (i *UTXOIndexer) getTxIDAliasBackfillHeight(key string) (int, bool, error) {
	if i == nil || i.metaStore == nil {
		return 0, false, nil
	}
	data, err := i.metaStore.Get([]byte(key))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return 0, false, nil
		}
		return 0, false, err
	}
	height, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, false, fmt.Errorf("invalid txid alias backfill height %q: %w", string(data), err)
	}
	return height, true, nil
}

func (i *UTXOIndexer) setTxIDAliasBackfillHeight(key string, height int) error {
	if height < 0 {
		return fmt.Errorf("invalid txid alias backfill height: %d", height)
	}
	if i == nil || i.metaStore == nil {
		return nil
	}
	return i.metaStore.Set([]byte(key), []byte(strconv.Itoa(height)))
}
