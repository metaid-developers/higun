package blockchain

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// merkleBlock is the decoded wire form of the gettxoutproof result: a block
// header plus a partial merkle tree (BTC Core CMerkleBlock layout).
type merkleBlock struct {
	header    wire.BlockHeader
	totalTx   uint32
	hashes    []chainhash.Hash
	flagBytes []byte
}

// decodeMerkleBlock parses the serialized filtered-block payload:
//
//	80B header | u32 totalTx | varint nHashes | nHashes*32B hashes |
//	varint nFlagBytes | flagBytes
//
// All 32-byte values are internal (little-endian) byte order, matching
// chainhash.Hash's in-memory representation.
func decodeMerkleBlock(data []byte) (*merkleBlock, error) {
	if len(data) < 84 { // header + totalTx
		return nil, fmt.Errorf("merkle block too short: %d bytes", len(data))
	}
	mb := &merkleBlock{}
	if err := mb.header.Deserialize(bytes.NewReader(data[:80])); err != nil {
		return nil, fmt.Errorf("decode merkle block header: %w", err)
	}
	mb.totalTx = binary.LittleEndian.Uint32(data[80:84])
	if mb.totalTx == 0 || mb.totalTx > 1<<24 {
		return nil, fmt.Errorf("invalid merkle block tx count %d", mb.totalTx)
	}
	pos := 84
	numHashes, read, err := readCompactSize(data[pos:])
	if err != nil {
		return nil, err
	}
	pos += read
	if len(data)-pos < numHashes*32 {
		return nil, fmt.Errorf("merkle block truncated in hash list: need %d hashes, %d bytes left", numHashes, len(data)-pos)
	}
	mb.hashes = make([]chainhash.Hash, numHashes)
	for i := 0; i < numHashes; i++ {
		copy(mb.hashes[i][:], data[pos:])
		pos += 32
	}
	numFlagBytes, read, err := readCompactSize(data[pos:])
	if err != nil {
		return nil, err
	}
	pos += read
	if len(data)-pos < numFlagBytes {
		return nil, fmt.Errorf("merkle block truncated in flag bytes")
	}
	mb.flagBytes = data[pos : pos+numFlagBytes]
	return mb, nil
}

func readCompactSize(data []byte) (int, int, error) {
	if len(data) == 0 {
		return 0, 0, errors.New("compact size: no data")
	}
	switch prefix := data[0]; {
	case prefix < 0xfd:
		return int(prefix), 1, nil
	case prefix == 0xfd:
		if len(data) < 3 {
			return 0, 0, errors.New("compact size: truncated u16")
		}
		return int(binary.LittleEndian.Uint16(data[1:3])), 3, nil
	case prefix == 0xfe:
		if len(data) < 5 {
			return 0, 0, errors.New("compact size: truncated u32")
		}
		v := binary.LittleEndian.Uint32(data[1:5])
		if v > uint64LenLimit {
			return 0, 0, fmt.Errorf("compact size %d too large", v)
		}
		return int(v), 5, nil
	default:
		if len(data) < 9 {
			return 0, 0, errors.New("compact size: truncated u64")
		}
		v := binary.LittleEndian.Uint64(data[1:9])
		if v > uint64LenLimit {
			return 0, 0, fmt.Errorf("compact size %d too large", v)
		}
		return int(v), 9, nil
	}
}

const uint64LenLimit = 1 << 30

// flagBit reads the merkle flag bit at position i (LSB-first within each byte).
func flagBit(flags []byte, i int) bool {
	return flags[i/8]&(1<<(i%8)) != 0
}

// treeHeight returns the depth of a merkle tree over n leaves.
func treeHeight(n uint32) uint32 {
	h := uint32(0)
	for (uint64(1) << h) < uint64(n) {
		h++
	}
	return h
}

// treeWidth returns the number of nodes at depth-height h of a tree over n leaves.
func treeWidth(h uint32, n uint32) uint32 {
	return uint32((uint64(n) + (uint64(1) << h) - 1) >> h)
}

// extractMerkleBranch walks the partial merkle tree and returns, for the
// single leaf whose hash equals txid: the sibling branch bottom-up (display
// hex, as consumed by standard SPV fold implementations), the leaf's index
// within the block, and the computed tree root. Every hash the payload
// carries must be consumed and the root must reassemble exactly, otherwise
// the payload is rejected — a proof that fails server-side would also fail
// the consumer's contract unlock.
func extractMerkleBranch(mb *merkleBlock, txid chainhash.Hash) (branch []string, txIndex uint32, root chainhash.Hash, err error) {
	if len(mb.hashes) == 0 || len(mb.flagBytes) == 0 {
		return nil, 0, chainhash.Hash{}, fmt.Errorf("empty partial merkle tree")
	}
	height := treeHeight(mb.totalTx)

	hashPos := 0
	flagPos := 0
	found := false
	txIndex = 0

	// traverse returns the node hash and whether the matched leaf (hash ==
	// txid) lies inside this subtree. The leaf index accumulates from the
	// path taken from the root: collapsed sibling subtrees never visit their
	// leaves, so the index must come from the path bits, not from counting
	// visited leaves. Branch elements are appended during unwinding, deepest
	// level first, so they land in bottom-up order.
	var traverse func(h uint32, pos uint32, pathIdx uint32) (chainhash.Hash, bool, error)
	traverse = func(h uint32, pos uint32, pathIdx uint32) (chainhash.Hash, bool, error) {
		if flagPos >= len(mb.flagBytes)*8 {
			return chainhash.Hash{}, false, fmt.Errorf("partial merkle tree ran out of flag bits")
		}
		parentOfMatch := flagBit(mb.flagBytes, flagPos)
		flagPos++

		if h == 0 || !parentOfMatch {
			if hashPos >= len(mb.hashes) {
				return chainhash.Hash{}, false, fmt.Errorf("partial merkle tree ran out of hashes")
			}
			nodeHash := mb.hashes[hashPos]
			hashPos++
			match := h == 0 && parentOfMatch && nodeHash == txid
			if match {
				if found {
					return chainhash.Hash{}, false, fmt.Errorf("duplicate matched leaves in partial merkle tree")
				}
				found = true
				txIndex = pathIdx
			}
			return nodeHash, match, nil
		}

		left, leftMatch, err := traverse(h-1, pos*2, pathIdx*2)
		if err != nil {
			return chainhash.Hash{}, false, err
		}
		right := left
		rightMatch := false
		if pos*2+1 < treeWidth(h-1, mb.totalTx) {
			right, rightMatch, err = traverse(h-1, pos*2+1, pathIdx*2+1)
			if err != nil {
				return chainhash.Hash{}, false, err
			}
		}
		if leftMatch && !rightMatch {
			branch = append(branch, right.String())
		} else if rightMatch && !leftMatch {
			branch = append(branch, left.String())
		}
		var combined chainhash.Hash
		doubleHashInto(left[:], right[:], combined[:])
		return combined, leftMatch || rightMatch, nil
	}

	root, _, err = traverse(height, 0, 0)
	if err != nil {
		return nil, 0, chainhash.Hash{}, err
	}
	if !found {
		return nil, 0, chainhash.Hash{}, fmt.Errorf("txid not matched in partial merkle tree")
	}
	if hashPos != len(mb.hashes) || flagPos > len(mb.flagBytes)*8 {
		return nil, 0, chainhash.Hash{}, fmt.Errorf("partial merkle tree has %d/%d hashes and %d/%d flag bits consumed", hashPos, len(mb.hashes), flagPos, len(mb.flagBytes)*8)
	}
	return branch, txIndex, root, nil
}

// foldMerkleBranch recomputes the tree root from a leaf and its sibling
// branch (both internal byte order), applying the tx index bits to decide
// the sibling side at each level — the same fold a proof consumer performs.
func foldMerkleBranch(leaf chainhash.Hash, branch []chainhash.Hash, txIndex uint32) chainhash.Hash {
	current := leaf
	for i, sibling := range branch {
		var combined chainhash.Hash
		if (txIndex>>uint(i))&1 == 1 {
			doubleHashInto(sibling[:], current[:], combined[:])
		} else {
			doubleHashInto(current[:], sibling[:], combined[:])
		}
		current = combined
	}
	return current
}

func doubleHashInto(a, b, out []byte) {
	buf := make([]byte, 0, len(a)+len(b))
	buf = append(buf, a...)
	buf = append(buf, b...)
	copy(out, DoubleHashB(buf))
}
