package blockchain

import (
	"encoding/hex"
	"fmt"
	"log"
	"strings"

	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/config"
)

// MVCBroadcastVersionError is returned in enforce mode when an MVC broadcast
// transaction has nVersion below the configured minimum version.
type MVCBroadcastVersionError struct {
	Version    int32
	MinVersion int32
}

func (e *MVCBroadcastVersionError) Error() string {
	return fmt.Sprintf("unsupported MVC transaction version %d: minimum required version is %d", e.Version, e.MinVersion)
}

// CheckMVCBroadcastVersion inspects a raw hex-encoded MVC transaction against
// the configured minimum-version policy. In "off" mode or when rawTx cannot be
// decoded or deserialized, it returns nil so callers preserve existing handling.
func CheckMVCBroadcastVersion(endpoint string, rawTx string, guardCfg config.MVCBroadcastVersionGuardConfig) error {
	if guardCfg.EffectiveMode() == config.MVCBroadcastVersionGuardModeOff {
		return nil
	}
	txBytes, err := hex.DecodeString(strings.TrimSpace(rawTx))
	if err != nil || len(txBytes) < 4 {
		return nil
	}
	msgTx, err := DeserializeTransaction(txBytes)
	if err != nil {
		return nil
	}
	return CheckMVCBroadcastVersionTx(endpoint, msgTx, guardCfg)
}

// CheckMVCBroadcastVersionTx checks an already-deserialized MVC transaction
// against the configured minimum-version policy.
func CheckMVCBroadcastVersionTx(endpoint string, msgTx *wire.MsgTx, guardCfg config.MVCBroadcastVersionGuardConfig) error {
	mode := guardCfg.EffectiveMode()
	if mode == config.MVCBroadcastVersionGuardModeOff || msgTx == nil {
		return nil
	}
	minVersion := guardCfg.EffectiveMinVersion()
	if msgTx.Version >= minVersion {
		return nil
	}

	txid := mvcTxIDForVersionGuard(msgTx)
	allP2PKH := isAllP2PKHOutputs(msgTx)
	log.Printf("[MVC-VERSION-GUARD] endpoint=%s mode=%s version=%d txid=%s vin=%d vout=%d all_p2pkh=%v",
		endpoint, mode, msgTx.Version, txid, len(msgTx.TxIn), len(msgTx.TxOut), allP2PKH)

	if mode == config.MVCBroadcastVersionGuardModeEnforce {
		return &MVCBroadcastVersionError{
			Version:    msgTx.Version,
			MinVersion: minVersion,
		}
	}
	return nil
}

func mvcTxIDForVersionGuard(msgTx *wire.MsgTx) string {
	if msgTx == nil {
		return ""
	}
	if msgTx.Version >= 10 {
		if hash, err := GetNewHash(msgTx); err == nil && hash != "" {
			return hash
		}
	}
	return msgTx.TxHash().String()
}

func isAllP2PKHOutputs(tx *wire.MsgTx) bool {
	if tx == nil || len(tx.TxOut) == 0 {
		return false
	}
	for _, out := range tx.TxOut {
		if !isP2PKHScript(out.PkScript) {
			return false
		}
	}
	return true
}

func isP2PKHScript(pkScript []byte) bool {
	return len(pkScript) == 25 &&
		pkScript[0] == 0x76 && // OP_DUP
		pkScript[1] == 0xa9 && // OP_HASH160
		pkScript[2] == 0x14 && // OP_DATA_20
		pkScript[23] == 0x88 && // OP_EQUALVERIFY
		pkScript[24] == 0xac // OP_CHECKSIG
}
