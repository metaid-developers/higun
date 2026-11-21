package blockchain

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// buildTestTree computes a full merkle tree over n leaf txids (display hex)
// and returns the leaves plus level-by-level internal nodes.
// levels[0] = leaves, levels[k] = parents, levels[last] = single root.
func buildTestTree(t *testing.T, n int) (leaves []chainhash.Hash, levels []([]chainhash.Hash)) {
	t.Helper()
	leaves = make([]chainhash.Hash, n)
	for i := 0; i < n; i++ {
		h, err := chainhash.NewHashFromStr(strings.Repeat(abcdefDigit(i), 4)+pad64(i))
		if err != nil {
			t.Fatalf("leaf hash %d: %v", i, err)
		}
		leaves[i] = *h
	}
	levels = append(levels, leaves)
	for len(levels[len(levels)-1]) > 1 {
		prev := levels[len(levels)-1]
		next := make([]chainhash.Hash, 0, (len(prev)+1)/2)
		for i := 0; i < len(prev); i += 2 {
			right := prev[i]
			if i+1 < len(prev) {
				right = prev[i+1]
			}
			var combined chainhash.Hash
			doubleHashInto(prev[i][:], right[:], combined[:])
			next = append(next, combined)
		}
		levels = append(levels, next)
	}
	return leaves, levels
}

func abcdefDigit(i int) string {
	alphabet := "0123456789abcdef"
	return string(alphabet[(i*7)%16])
}

func pad64(i int) string {
	s := ""
	for len(s) < 60 {
		s += string(rune('0' + (i+1)%10))
	}
	return s
}

// trueBranch computes the expected sibling branch (display hex, bottom-up)
// for leaf index idx by folding level by level — the reference implementation
// the decoder must agree with.
func trueBranch(t *testing.T, levels []([]chainhash.Hash), idx uint32) ([]string, chainhash.Hash) {
	t.Helper()
	var branch []string
	cur := idx
	for level := 0; level < len(levels)-1; level++ {
		nodes := levels[level]
		sibling := cur
		if cur%2 == 0 {
			sibling = cur + 1
			if int(sibling) >= len(nodes) {
				sibling = cur // odd node: sibling is itself
			}
		} else {
			sibling = cur - 1
		}
		branch = append(branch, nodes[sibling].String())
		cur = cur / 2
	}
	return branch, levels[len(levels)-1][0]
}

// buildMerkleBlock assembles a gettxoutproof-shaped payload for leaf idx,
// emitting flags/hashes exactly like BTC Core's CMerkleBlock: DFS pre-order,
// a node is flagged when it or a descendant matches, non-matching subtrees
// collapse to their root hash.
func buildMerkleBlock(t *testing.T, mbHeader [80]byte, levels []([]chainhash.Hash), matchedIdx uint32) []byte {
	t.Helper()
	totalTx := uint32(len(levels[0]))
	var hashes []chainhash.Hash
	var flags []bool

	var walk func(level int, pos uint32)
	walk = func(level int, pos uint32) {
		h := uint32(len(levels) - 1 - level)
		nodes := levels[len(levels)-1-level] // h=0 (leaves) is levels[0]
		if h == 0 || !subtreeMatches(pos, h, matchedIdx) {
			flags = append(flags, h == 0 && pos == matchedIdx)
			hashes = append(hashes, nodes[pos])
			return
		}
		flags = append(flags, true)
		walk(level+1, pos*2)
		if pos*2+1 < treeWidth(h-1, totalTx) {
			walk(level+1, pos*2+1)
		}
	}
	walk(0, 0)

	out := make([]byte, 0, 128)
	out = append(out, mbHeader[:]...)
	var count [4]byte
	binary.LittleEndian.PutUint32(count[:], totalTx)
	out = append(out, count[:]...)
	out = appendCompactSize(out, len(hashes))
	for _, h := range hashes {
		out = append(out, h[:]...)
	}
	flagBytes := packFlagBits(flags)
	out = appendCompactSize(out, len(flagBytes))
	out = append(out, flagBytes...)
	return out
}

// subtreeMatches reports whether the node at height h covering leaf range
// [pos*2^h, (pos+1)*2^h) contains the matched leaf.
func subtreeMatches(pos uint32, h uint32, idx uint32) bool {
	lo := pos * (uint32(1) << h)
	return idx >= lo && idx < lo+(uint32(1)<<h)
}

func appendCompactSize(out []byte, n int) []byte {
	switch {
	case n < 0xfd:
		return append(out, byte(n))
	case n <= 0xffff:
		out = append(out, 0xfd)
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], uint16(n))
		return append(out, b[:]...)
	default:
		out = append(out, 0xfe)
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return append(out, b[:]...)
	}
}

func packFlagBits(flags []bool) []byte {
	size := (len(flags) + 7) / 8
	buf := make([]byte, size)
	for i, f := range flags {
		if f {
			buf[i/8] |= 1 << (i % 8)
		}
	}
	return buf
}

func testHeader(t *testing.T) [80]byte {
	t.Helper()
	var header [80]byte
	for i := range header {
		header[i] = byte(i * 3)
	}
	return header
}

func TestExtractMerkleBranchAllShapesAndIndices(t *testing.T) {
	for _, n := range []int{1, 2, 3, 4, 5, 7, 8, 10, 16} {
		leaves, levels := buildTestTree(t, n)
		for idx := 0; idx < n; idx++ {
			name := "n=" + itoa(n) + ",idx=" + itoa(idx)
			t.Run(name, func(t *testing.T) {
				mbBytes := buildMerkleBlock(t, testHeader(t), levels, uint32(idx))
				mb, err := decodeMerkleBlock(mbBytes)
				if err != nil {
					t.Fatalf("decodeMerkleBlock: %v", err)
				}
				_, expectedRoot := trueBranch(t, levels, uint32(idx))

				branch, txIndex, root, err := extractMerkleBranch(mb, leaves[idx])
				if err != nil {
					t.Fatalf("extractMerkleBranch: %v", err)
				}
				expectedBranch, _ := trueBranch(t, levels, uint32(idx))
				if len(branch) != len(expectedBranch) {
					t.Fatalf("branch len = %d, want %d (branch=%v)", len(branch), len(expectedBranch), branch)
				}
				for i := range branch {
					if branch[i] != expectedBranch[i] {
						t.Fatalf("branch[%d] = %s, want %s", i, branch[i], expectedBranch[i])
					}
				}
				if txIndex != uint32(idx) {
					t.Fatalf("txIndex = %d, want %d", txIndex, idx)
				}
				if root != expectedRoot {
					t.Fatalf("root = %s, want %s", root.String(), expectedRoot.String())
				}

				// The consumer-side fold of the branch must reproduce the root.
				var internal []chainhash.Hash
				for _, b := range branch {
					h, err := chainhash.NewHashFromStr(b)
					if err != nil {
						t.Fatalf("branch hash: %v", err)
					}
					internal = append(internal, *h)
				}
				if folded := foldMerkleBranch(leaves[idx], internal, txIndex); folded != expectedRoot {
					t.Fatalf("folded root = %s, want %s", folded.String(), expectedRoot.String())
				}
			})
		}
	}
}

func TestExtractMerkleBranchRejectsUnknownTxid(t *testing.T) {
	_, levels := buildTestTree(t, 4)
	mbBytes := buildMerkleBlock(t, testHeader(t), levels, 1)
	mb, err := decodeMerkleBlock(mbBytes)
	if err != nil {
		t.Fatalf("decodeMerkleBlock: %v", err)
	}
	other, err := chainhash.NewHashFromStr(strings.Repeat("f", 64))
	if err != nil {
		t.Fatalf("NewHashFromStr: %v", err)
	}
	if _, _, _, err := extractMerkleBranch(mb, *other); err == nil {
		t.Fatalf("expected error for txid not in tree")
	}
}

func TestDecodeMerkleBlockRejectsTruncatedPayload(t *testing.T) {
	_, levels := buildTestTree(t, 4)
	full := buildMerkleBlock(t, testHeader(t), levels, 0)
	for _, cut := range []int{0, 40, 84, len(full) - 5} {
		if _, err := decodeMerkleBlock(full[:cut]); err == nil {
			t.Fatalf("decodeMerkleBlock(%d bytes) should fail", cut)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}
