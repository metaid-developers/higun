package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"golang.org/x/crypto/ripemd160"
)

// hash160Hex is the standard hash160 (ripemd160(sha256(b))) used by the
// codehash whitelist.
func hash160Hex(b []byte) string {
	sum := sha256.Sum256(b)
	h := ripemd160.New()
	h.Write(sum[:])
	return hex.EncodeToString(h.Sum(nil))
}

// buildContractScript assembles an sCrypt-style locking script:
// leading state pushes + trailing code segment push.
func buildContractScript(t *testing.T, codeSegment []byte, args ...[]byte) []byte {
	t.Helper()
	script := txscript.NewScriptBuilder()
	for _, arg := range args {
		script.AddData(arg)
	}
	script.AddData(codeSegment)
	out, err := script.Script()
	if err != nil {
		t.Fatalf("build script: %v", err)
	}
	return out
}

func TestSwapMatcherScriptHashWhitelist(t *testing.T) {
	script := buildContractScript(t, []byte(strings.Repeat("cc", 32)), []byte("state-a"), []byte("state-b"))
	wantHash := swapScriptHashHex(script)

	m := NewSwapScriptMatcher(true, []string{wantHash}, nil)
	if m == nil {
		t.Fatalf("matcher should be enabled with a valid script hash")
	}
	scriptHex, gotHash := m.Match(script)
	if scriptHex != hex.EncodeToString(script) || gotHash != wantHash {
		t.Fatalf("match = (%s, %s), want script hex + %s", scriptHex, gotHash, wantHash)
	}

	other := buildContractScript(t, []byte(strings.Repeat("dd", 32)), []byte("state-a"))
	if scriptHex, _ := m.Match(other); scriptHex != "" {
		t.Fatalf("unlisted script matched: %s", scriptHex)
	}
}

func TestSwapMatcherCodehashWhitelist(t *testing.T) {
	code := []byte(strings.Repeat("ab", 40))
	// Same code segment, different state args: a new pool instance of the
	// same contract must match by codehash even though its full-script
	// sha256 is different.
	scriptA := buildContractScript(t, code, []byte("state-1"))
	scriptB := buildContractScript(t, code, []byte("state-2"), []byte("more-state"))
	if swapScriptHashHex(scriptA) == swapScriptHashHex(scriptB) {
		t.Fatalf("test scripts should have distinct scripthashes")
	}

	m := NewSwapScriptMatcher(true, nil, []string{hash160Hex(code)})
	if m == nil {
		t.Fatalf("matcher should be enabled with a valid codehash")
	}
	for name, script := range map[string][]byte{"A": scriptA, "B": scriptB} {
		scriptHex, hash := m.Match(script)
		if scriptHex != hex.EncodeToString(script) {
			t.Fatalf("%s: expected codehash match, got %q", name, scriptHex)
		}
		if hash != swapScriptHashHex(script) {
			t.Fatalf("%s: scripthash mismatch: %s", name, hash)
		}
	}

	unrelated := buildContractScript(t, []byte(strings.Repeat("ff", 40)), []byte("state-1"))
	if scriptHex, _ := m.Match(unrelated); scriptHex != "" {
		t.Fatalf("unrelated contract matched by codehash: %s", scriptHex)
	}
}

func TestSwapMatcherDisabledOrEmpty(t *testing.T) {
	if m := NewSwapScriptMatcher(false, []string{"aa"}, []string{"bb"}); m != nil {
		t.Fatalf("disabled matcher should be nil")
	}
	if m := NewSwapScriptMatcher(true, nil, nil); m != nil {
		t.Fatalf("empty whitelists should disable the matcher")
	}
	// Invalid hex/length entries are dropped; only valid ones count.
	m := NewSwapScriptMatcher(true, []string{"zzz-not-hex", strings.Repeat("a", 63)}, []string{strings.Repeat("b", 39)})
	if m != nil {
		t.Fatalf("all-invalid whitelists should disable the matcher")
	}
	valid := NewSwapScriptMatcher(true, []string{strings.Repeat("a", 64), "bad"}, []string{strings.Repeat("b", 40), "worse"})
	if valid == nil {
		t.Fatalf("matcher with one valid entry should be enabled")
	}
}

func TestMatchSwapOutputPackageHook(t *testing.T) {
	script := buildContractScript(t, []byte(strings.Repeat("9a", 24)), []byte("st"))
	SetSwapScriptMatcher(NewSwapScriptMatcher(true, []string{swapScriptHashHex(script)}, nil))
	t.Cleanup(func() { SetSwapScriptMatcher(nil) })

	if scriptHex, hash := MatchSwapOutput(script); scriptHex == "" || hash == "" {
		t.Fatalf("package hook should match whitelisted script")
	}
	if scriptHex, _ := MatchSwapOutput([]byte{0x51}); scriptHex != "" {
		t.Fatalf("package hook should not match unlisted script")
	}
	if SwapIndexEnabled() != true {
		t.Fatalf("SwapIndexEnabled should be true while a matcher is installed")
	}
	SetSwapScriptMatcher(nil)
	if SwapIndexEnabled() {
		t.Fatalf("SwapIndexEnabled should be false after clearing the matcher")
	}
	if scriptHex, _ := MatchSwapOutput(script); scriptHex != "" {
		t.Fatalf("match without matcher must be a no-op")
	}
}
