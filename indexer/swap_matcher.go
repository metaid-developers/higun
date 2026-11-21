package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync/atomic"

	"github.com/btcsuite/btcd/txscript"
	"golang.org/x/crypto/ripemd160"
)

// SwapScriptMatcher matches locking scripts against the configured MVC swap
// whitelist (config.yaml swap_index_enabled / swap_script_hashes /
// swap_codehashes). Two whitelist forms are supported:
//
//   - swap_script_hashes: sha256(full locking script) — exact match, the
//     scripthash the /swap/utxos API keys on;
//   - swap_codehashes: hash160(the script's trailing code segment) — matches
//     any instance of a contract whose code is embedded as the script's last
//     data push (sCrypt covenant instances carry state as leading pushes).
//
// A match under either form indexes the output under the script's sha256,
// so one store layout serves both whitelists.
type SwapScriptMatcher struct {
	scriptHashes map[string]struct{}
	codehashes   map[string]struct{}
}

// NewSwapScriptMatcher builds the whitelist; invalid hex entries are skipped
// with a log line so a typo cannot disable startup. nil when disabled or
// both lists are empty (callers treat nil as "no swap indexing").
func NewSwapScriptMatcher(enabled bool, scriptHashes, codehashes []string) *SwapScriptMatcher {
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
		if codeHash, ok := swapCodeHashHex(script); ok {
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

// swapCodeHashHex extracts the script's trailing data push (the sCrypt
// contract code segment) and returns hash160 of it. ok=false when the script
// has no data push or cannot be parsed.
func swapCodeHashHex(script []byte) (string, bool) {
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	lastData := []byte(nil)
	for tokenizer.Next() {
		if data := tokenizer.Data(); len(data) > 0 {
			lastData = data
		}
	}
	if tokenizer.Err() != nil || len(lastData) == 0 {
		return "", false
	}
	sum := sha256.Sum256(lastData)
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
