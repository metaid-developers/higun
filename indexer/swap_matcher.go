package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"strings"
	"sync/atomic"

	"golang.org/x/crypto/ripemd160"
)

// SwapScriptMatcher matches locking scripts against the configured MVC swap
// whitelist (config.yaml swap_index_enabled / swap_script_hashes /
// swap_codehashes / swap_code_tail_len). Two whitelist forms are supported:
//
//   - swap_script_hashes: sha256(full locking script) — exact match, the
//     scripthash the /swap/utxos API keys on;
//   - swap_codehashes: hash160(the script's code prefix) — matches every
//     instance of a contract family regardless of its per-UTXO state.
//
// The code prefix follows the MetaContract proto convention (identical to
// mvc-labs/token-core deployments/tokenProto.ts getScriptCodeHash): the
// mutable state lives at fixed offsets counted from the script END inside a
// fixed-length data tail, so
//
//	code      = script[:len(script)-DATA_LEN]
//	codeHash  = hash160(code)               (ripemd160(sha256(code)))
//
// where DATA_LEN (swap_code_tail_len) is the swap contract's own constant —
// in the contract's tslib proto file it is DATA_LEN = RAW_DATA_LEN +
// OP_PUSH_LEN. mvcswap-core is not public, and metaid.market compiles their
// own contract instance, so the length is configured, not hardcoded.
//
// A match under either form indexes the output under the script's sha256,
// so one store layout serves both whitelists.
type SwapScriptMatcher struct {
	scriptHashes map[string]struct{}
	codehashes   map[string]struct{}
	codeTailLen  int
}

// NewSwapScriptMatcher builds the whitelist; invalid hex entries are skipped
// so a typo cannot disable startup. nil when disabled or nothing usable
// remains (callers treat nil as "no swap indexing"). Configuring codehashes
// with an invalid swap_code_tail_len keeps the script-hash branch working
// and disables the codehash branch with a loud log: guessing a tail length
// would silently match the wrong contract instances.
func NewSwapScriptMatcher(enabled bool, scriptHashes, codehashes []string, codeTailLen int) *SwapScriptMatcher {
	if !enabled {
		return nil
	}
	m := &SwapScriptMatcher{
		scriptHashes: make(map[string]struct{}, len(scriptHashes)),
		codehashes:   make(map[string]struct{}, len(codehashes)),
	}
	for _, raw := range scriptHashes {
		h := strings.ToLower(strings.TrimSpace(raw))
		if len(h) != 64 || !isHex(h) {
			continue
		}
		m.scriptHashes[h] = struct{}{}
	}
	for _, raw := range codehashes {
		h := strings.ToLower(strings.TrimSpace(raw))
		if len(h) != 40 || !isHex(h) {
			continue
		}
		m.codehashes[h] = struct{}{}
	}
	if len(m.codehashes) > 0 {
		if codeTailLen <= 0 {
			log.Printf("[Swap] swap_codehashes configured but swap_code_tail_len is not (must be the contract's DATA_LEN in bytes); codehash matching disabled")
			m.codehashes = nil
		} else {
			m.codeTailLen = codeTailLen
		}
	}
	if len(m.scriptHashes) == 0 && len(m.codehashes) == 0 {
		return nil
	}
	return m
}

func (m *SwapScriptMatcher) Enabled() bool {
	return m != nil
}

// Match returns the script hex and its sha256 scripthash when the script
// hits the whitelist, or empty strings when it does not.
func (m *SwapScriptMatcher) Match(script []byte) (scriptHex, scriptHash string) {
	if m == nil || len(script) == 0 {
		return "", ""
	}
	scriptHash = swapScriptHashHex(script)
	if _, ok := m.scriptHashes[scriptHash]; ok {
		return hex.EncodeToString(script), scriptHash
	}
	if len(m.codehashes) > 0 {
		if codeHash, ok := swapCodeHashHex(script, m.codeTailLen); ok {
			if _, ok := m.codehashes[codeHash]; ok {
				return hex.EncodeToString(script), scriptHash
			}
		}
	}
	return "", ""
}

// swapScriptHashHex is sha256(locking script) hex — the scripthash key.
func swapScriptHashHex(script []byte) string {
	sum := sha256.Sum256(script)
	return hex.EncodeToString(sum[:])
}

// swapCodeHashHex strips the fixed-length data tail (the contract's
// per-UTXO state + proto header) and returns hash160 of the remaining code
// prefix — the same value mvcswap-core's tslib getScriptCodeHash produces
// for the same script and DATA_LEN. ok=false when the script is not longer
// than the tail.
func swapCodeHashHex(script []byte, tailLen int) (string, bool) {
	if tailLen <= 0 || len(script) <= tailLen {
		return "", false
	}
	code := script[:len(script)-tailLen]
	sum := sha256.Sum256(code)
	ripemd := ripemd160.New()
	ripemd.Write(sum[:])
	return hex.EncodeToString(ripemd.Sum(nil)), true
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// The process-wide matcher, installed once at startup (config is global).
var swapMatcher atomic.Pointer[SwapScriptMatcher]

// SetSwapScriptMatcher installs the whitelist matcher used by block
// conversion and the mempool ZMQ path.
func SetSwapScriptMatcher(m *SwapScriptMatcher) {
	swapMatcher.Store(m)
}

// MatchSwapOutput is the cheap hot-path hook: returns the matched script hex
// (and its scripthash key) or empty strings when the output does not hit the
// swap whitelist.
func MatchSwapOutput(script []byte) (scriptHex, scriptHash string) {
	return swapMatcher.Load().Match(script)
}

// SwapIndexEnabled reports whether a swap whitelist is configured.
func SwapIndexEnabled() bool {
	return swapMatcher.Load() != nil
}
