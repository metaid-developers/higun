package blockchain

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// ErrTxUnconfirmed reports a transaction that exists but has no confirmation
// yet: SPV proofs only exist for confirmed transactions (0-conf swap flows
// consume raw txs directly and fetch proofs after confirmation).
var ErrTxUnconfirmed = errors.New("transaction not confirmed")

// TxMerkleProof is the R1 SPV proof payload for the swap contract's
// TxUtil.verifyTxOutput TxOutputProof construction:
//
//	txHeader = blockHeader (80-byte wire form), txHashProof = merkleBranch.
//
// The txid fields follow the repo-wide MVC convention: TxID is the node-form
// txid the proof is bound to; LegacyTxID carries the pre-version-10 form when
// it differs. The branch folds bottom-up: at level i the tx index bit picks
// the sibling side.
type TxMerkleProof struct {
	TxID         string   `json:"txid"`
	LegacyTxID   string   `json:"legacyTxid,omitempty"`
	Height       int64    `json:"height"`
	BlockHash    string   `json:"blockHash"`
	BlockHeader  string   `json:"blockHeader"`
	MerkleBranch []string `json:"merkleBranch"`
	TxIndex      uint32   `json:"txIndex"`
	TxHex        string   `json:"txHex"`
}

type blockHeaderHeight struct {
	Height int32 `json:"height"`
}

// GetTxMerkleProof builds the SPV merkle proof for one confirmed transaction.
// The requested txid may be the MVC legacy form: the lookup degrades to the
// alias form on not-found, mirroring GetTransactionDetail, and the proof is
// bound to the node-form txid the node actually accepted.
func (c *Client) GetTxMerkleProof(txid string) (*TxMerkleProof, error) {
	if c == nil || c.rpcClient == nil {
		return nil, fmt.Errorf("rpc client not initialized")
	}
	requested := strings.ToLower(strings.TrimSpace(txid))
	if _, err := chainhash.NewHashFromStr(requested); err != nil {
		return nil, fmt.Errorf("invalid txid %s: %w", requested, err)
	}

	canonical := requested
	detail, err := c.getTransactionDetailByTxID(requested)
	if errors.Is(err, ErrTransactionNotFound) {
		aliasTxID, ok, resolveErr := c.resolveMVCTxIDAlias(requested)
		if resolveErr != nil {
			return nil, fmt.Errorf("resolve mvc txid alias: %w", resolveErr)
		}
		if ok {
			detail, err = c.getTransactionDetailByTxID(aliasTxID)
			if err == nil {
				canonical = aliasTxID
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if detail.Confirmations == 0 || detail.BlockHash == "" {
		return nil, ErrTxUnconfirmed
	}
	blockHash := strings.ToLower(detail.BlockHash)

	proofHex, err := c.rpcClient.RawRequest("gettxoutproof", []json.RawMessage{
		json.RawMessage(fmt.Sprintf("[%q]", canonical)),
		json.RawMessage(fmt.Sprintf("%q", blockHash)),
	})
	if err != nil {
		return nil, fmt.Errorf("gettxoutproof %s: %w", canonical, err)
	}
	var merkleBlockHex string
	if err := json.Unmarshal(proofHex, &merkleBlockHex); err != nil {
		return nil, fmt.Errorf("decode gettxoutproof result: %w", err)
	}
	merkleBlockBytes, err := hex.DecodeString(strings.TrimSpace(merkleBlockHex))
	if err != nil {
		return nil, fmt.Errorf("hex decode merkle block: %w", err)
	}
	mb, err := decodeMerkleBlock(merkleBlockBytes)
	if err != nil {
		return nil, err
	}

	// Height comes from getblockheader (not carried in the merkle block).
	headerResp, err := c.rpcClient.RawRequest("getblockheader", []json.RawMessage{
		json.RawMessage(fmt.Sprintf("%q", blockHash)),
		json.RawMessage(`true`),
	})
	if err != nil {
		return nil, fmt.Errorf("getblockheader %s: %w", blockHash, err)
	}
	var headerInfo blockHeaderHeight
	if err := json.Unmarshal(headerResp, &headerInfo); err != nil || headerInfo.Height <= 0 {
		return nil, fmt.Errorf("decode block header height for %s: %w", blockHash, err)
	}

	canonicalHash, err := chainhash.NewHashFromStr(canonical)
	if err != nil {
		return nil, fmt.Errorf("invalid canonical txid %s: %w", canonical, err)
	}
	branchHex, txIndex, root, err := extractMerkleBranch(mb, *canonicalHash)
	if err != nil {
		return nil, err
	}

	// Self-verify before serving: a proof that fails here would fail the
	// consumer's contract unlock, so fail loudly at the data layer.
	headerBuf := bytes.NewBuffer(make([]byte, 0, 80))
	if err := mb.header.Serialize(headerBuf); err != nil {
		return nil, fmt.Errorf("serialize block header: %w", err)
	}
	rawHeader := headerBuf.Bytes()
	headerHex := hex.EncodeToString(rawHeader)
	var headerHash chainhash.Hash
	copy(headerHash[:], DoubleHashB(rawHeader))
	if headerHash.String() != blockHash {
		return nil, fmt.Errorf("block header hash mismatch: %s != %s", headerHash.String(), blockHash)
	}
	if root != mb.header.MerkleRoot {
		return nil, fmt.Errorf("merkle root mismatch: tree %s != header %s", root.String(), mb.header.MerkleRoot.String())
	}
	branchInternal := make([]chainhash.Hash, len(branchHex))
	for i, b := range branchHex {
		h, err := chainhash.NewHashFromStr(b)
		if err != nil {
			return nil, fmt.Errorf("invalid branch hash %s: %w", b, err)
		}
		branchInternal[i] = *h
	}
	if folded := foldMerkleBranch(*canonicalHash, branchInternal, txIndex); folded != root {
		return nil, fmt.Errorf("merkle branch fold mismatch: %s != %s", folded.String(), root.String())
	}

	txHex, err := c.rawTransactionHex(canonical)
	if err != nil {
		return nil, err
	}

	proof := &TxMerkleProof{
		TxID:         canonical,
		Height:       int64(headerInfo.Height),
		BlockHash:    blockHash,
		BlockHeader:  headerHex,
		MerkleBranch: branchHex,
		TxIndex:      txIndex,
		TxHex:        txHex,
	}
	if legacy := LegacyTxIDFromHex(txHex); legacy != "" && legacy != canonical {
		proof.LegacyTxID = legacy
	}
	return proof, nil
}
