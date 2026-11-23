package indexer

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"golang.org/x/crypto/ripemd160"
)

// hash160Hex is the standard hash160 (ripemd160(sha256(b))) used by the
// codehash whitelist and the canonical getScriptCodeHash formula.
func hash160Hex(b []byte) string {
	sum := sha256.Sum256(b)
	h := ripemd160.New()
	h.Write(sum[:])
	return hex.EncodeToString(h.Sum(nil))
}

// buildDataTail mirrors the trailing proto data section every MetaContract
// locking script carries: [state fields][proto header]["metacontract"
// flag][data len 4B][version 5B], serialized as one trailing data push
// (OP_PUSHDATA2 + 2-byte LE length). The returned tailLen mirrors the
// contract's DATA_LEN = RAW_DATA_LEN + OP_PUSH_LEN convention.
func buildDataTail(t *testing.T, state []byte) (tail []byte, tailLen int) {
	t.Helper()
	const protoHeaderLen = 20
	const protoFlagLen = 12
	const dataLenFieldLen = 4
	const dataVersionLen = 5
	raw := len(state) + protoHeaderLen + protoFlagLen + dataLenFieldLen + dataVersionLen
	buf := make([]byte, 0, raw+2)
	buf = append(buf, state...)
	buf = append(buf, make([]byte, protoHeaderLen)...)
	buf = append(buf, []byte("metacontract")...)
	var lenField [4]byte
	binary.LittleEndian.PutUint32(lenField[:], uint32(protoHeaderLen+protoFlagLen+dataLenFieldLen+dataVersionLen))
	buf = append(buf, lenField[:]...)
	buf = append(buf, make([]byte, dataVersionLen)...)
	if len(buf) != raw {
		t.Fatalf("data tail assembly: %d bytes, want %d", len(buf), raw)
	}
	push := []byte{0x4d, byte(raw), byte(raw >> 8)}
	return append(push, buf...), raw + 2
}

// buildContractScript assembles a real MetaContract-style locking script:
// the contract code as the leading data push followed by the fixed-length
// state/proto data tail (sCrypt layout: code prefix + data tail).
func buildContractScript(t *testing.T, code []byte, state []byte) (script []byte, tailLen int) {
	t.Helper()
	tail, tailLen := buildDataTail(t, state)
	head, err := txscript.NewScriptBuilder().AddData(code).Script()
	if err != nil {
		t.Fatalf("build script head: %v", err)
	}
	return append(head, tail...), tailLen
}

func TestSwapMatcherScriptHashWhitelist(t *testing.T) {
	script, _ := buildContractScript(t, []byte("swap-contract-code"), bytesRepeat(0xaa, 16))
	wantHash := swapScriptHashHex(script)

	m := NewSwapScriptMatcher(true, []string{wantHash}, nil, 0)
	if m == nil {
		t.Fatalf("matcher should be enabled with a valid script hash")
	}
	scriptHex, gotHash := m.Match(script)
	if scriptHex != hex.EncodeToString(script) || gotHash != wantHash {
		t.Fatalf("match = (%s, %s), want script hex + %s", scriptHex, gotHash, wantHash)
	}

	other, _ := buildContractScript(t, []byte("another-contract"), bytesRepeat(0xaa, 16))
	if scriptHex, _ := m.Match(other); scriptHex != "" {
		t.Fatalf("unlisted script matched: %s", scriptHex)
	}
}

func TestSwapMatcherCodehashWhitelistRealLayout(t *testing.T) {
	// Same contract code, different per-UTXO state tails: a new pool instance
	// must match by codehash even though its full-script sha256 differs —
	// exactly the getScriptCodeHash semantics (hash160 of the code prefix
	// after stripping the fixed DATA_LEN tail).
	code := []byte("tokenSwapV2-contract-code-v1")
	scriptA, tailLen := buildContractScript(t, code, bytesRepeat(0xaa, 64))
	// Same fixed-size state slot, different reserves: a chained pool renewal
	// UTXO (this is exactly what tx B of a 0-conf swap spends).
	scriptB, tailLenB := buildContractScript(t, code, bytesRepeat(0xbb, 64))
	if tailLen != tailLenB {
		t.Fatalf("same-contract tails must have identical DATA_LEN: %d != %d", tailLen, tailLenB)
	}
	if swapScriptHashHex(scriptA) == swapScriptHashHex(scriptB) {
		t.Fatalf("test scripts should have distinct scripthashes")
	}
	wantCodeHash := hash160Hex(scriptA[:len(scriptA)-tailLen])
	if hash160Hex(scriptB[:len(scriptB)-tailLen]) != wantCodeHash {
		t.Fatalf("same code with different tails must share the codehash")
	}

	m := NewSwapScriptMatcher(true, nil, []string{wantCodeHash}, tailLen)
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

	// A different contract (code prefix differs) must not match even with an
	// identically-shaped state tail.
	other, _ := buildContractScript(t, []byte("tokenSwapV3-range-contract"), bytesRepeat(0xaa, 64))
	if scriptHex, _ := m.Match(other); scriptHex != "" {
		t.Fatalf("different contract matched by codehash: %s", scriptHex)
	}
}

func TestSwapMatcherCodehashFormulaMatchesTokenCoreConvention(t *testing.T) {
	// Lock the formula to the canonical token-core numbers: the FT proto's
	// DATA_LEN is RAW_DATA_LEN(145) + OP_PUSH_LEN(2) = 147, and
	// getScriptCodeHash = hash160(script[:len-147]).
	const ftDataLen = 145 + 2 // tokenProto.ts: DATA_LEN = TOKEN_NAME_OFFSET(145) + OP_PUSH_LEN(2)
	script := make([]byte, 300+ftDataLen)
	for i := range script {
		script[i] = byte(i * 7)
	}
	m := NewSwapScriptMatcher(true, nil, []string{hash160Hex(script[:300])}, ftDataLen)
	scriptHex, _ := m.Match(script)
	if scriptHex != hex.EncodeToString(script) {
		t.Fatalf("canonical DATA_LEN=147 formula mismatch")
	}
}

func TestSwapMatcherCodehashRequiresTailLen(t *testing.T) {
	script, tailLen := buildContractScript(t, []byte("some-contract-code"), bytesRepeat(0x01, 32))
	codeHash := hash160Hex(script[:len(script)-tailLen])

	// Codehashes configured without a tail length: the codehash branch is
	// disabled loudly instead of guessing (a wrong tail length would match
	// the wrong contract instances).
	if m := NewSwapScriptMatcher(true, nil, []string{codeHash}, 0); m != nil {
		t.Fatalf("codehashes without tail length must disable the matcher entirely")
	}
	if m := NewSwapScriptMatcher(true, nil, []string{codeHash}, -5); m != nil {
		t.Fatalf("negative tail length must disable the matcher")
	}
	// Tail longer than the script never matches.
	m := NewSwapScriptMatcher(true, nil, []string{codeHash}, len(script)+10)
	if m == nil {
		t.Fatalf("valid tail len should keep the matcher enabled")
	}
	if scriptHex, _ := m.Match(script); scriptHex != "" {
		t.Fatalf("oversized tail must not match")
	}
}

func TestSwapMatcherDisabledOrEmpty(t *testing.T) {
	if m := NewSwapScriptMatcher(false, []string{"aa"}, []string{"bb"}, 0); m != nil {
		t.Fatalf("disabled matcher should be nil")
	}
	if m := NewSwapScriptMatcher(true, nil, nil, 0); m != nil {
		t.Fatalf("empty whitelists should disable the matcher")
	}
	// Invalid hex/length entries are dropped; only valid ones count.
	m := NewSwapScriptMatcher(true, []string{"zzz-not-hex", strings.Repeat("a", 63)}, []string{strings.Repeat("b", 39)}, 0)
	if m != nil {
		t.Fatalf("all-invalid whitelists should disable the matcher")
	}
	valid := NewSwapScriptMatcher(true, []string{strings.Repeat("a", 64), "bad"}, []string{strings.Repeat("b", 40), "worse"}, 20)
	if valid == nil {
		t.Fatalf("matcher with one valid entry should be enabled")
	}
}

func TestMatchSwapOutputPackageHook(t *testing.T) {
	script, _ := buildContractScript(t, []byte("hook-test-contract"), bytesRepeat(0x02, 16))
	SetSwapScriptMatcher(NewSwapScriptMatcher(true, []string{swapScriptHashHex(script)}, nil, 0))
	t.Cleanup(func() { SetSwapScriptMatcher(nil) })

	if scriptHex, hash := MatchSwapOutput(script); scriptHex == "" || hash == "" {
		t.Fatalf("package hook should match whitelisted script")
	}
	if scriptHex, _ := MatchSwapOutput([]byte{0x51}); scriptHex != "" {
		t.Fatalf("package hook should not match unlisted script")
	}
	if !SwapIndexEnabled() {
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

// TestSwapCodehashMainnetVector 是主网真实池子脚本的对拍向量槽：scriptHex 与
// expectedCodeHash 由 metaid.market 用其 mvcswap-core tslib
// (tokenSwapProto.ts getScriptCodeHash) 对同一脚本计算提供，tailLen 为其
// proto 的 DATA_LEN。三者填入后本测试即成为口径防回归锚点。
func TestSwapCodehashMainnetVector(t *testing.T) {
	const vectorScriptHex = "515301402097dfd76851bf465e8f715593b217714858bbe9570ff3bd5e33840a34e20ff0262102ba79df5f8ae7604a9830f03c7933028186aede0675a16f025dc4f8be8eec0382201008ce7480da41702918d1ec8e6849ba32b4d65b1e40dc669c31a1e6306b266c0c6d657461636f6e7472616374567955798501145593760124937654937658937658937658937601149376011493760114937601149376011493765893765493765493765293012a7976547f75777601007e81775a9d012979aa012b797601247f75547f777788012a797601687f7700005279517f75007f7d7701fd87635379537f75517f777601007e8177537a757b7b5379535479937f75537f777b757c677601fe87635379557f75517f777601007e8177537a757b7b5379555479937f75557f777b757c677601ff87635379597f75517f777601007e8177537a757b7b5379595479937f75597f777b757c675379517f75007f777601007e8177537a757b7b5379515479937f75517f777b757c68686875777777768277012c797601687f7501447f77776f756e5e79947f75785d79947f777777012d79012d79012d79012d79012d79012d795679012e79012e795379a8557988587901247f75587958795879587954795479aa7801207f75887601207f777601007e81775579607f755c7f777601007e8177567901707f7501507f775679827752790128959d5679a878885479827701209d557955797e76587955798b0128957f7555790128957f77886d6d6d6d755479557982776e8c7f757855947f777601007e817755936f947f75777777a976547954798b0114957f7554790114957f778854795479a9886d6d6d6d6d7501287982770129797855947f75780119947f7d77567956796e6e5d79947f757777a9777788012a7952790119947f7552790141947f7d77577957796e011479940114937f7578011379947f77777788567956796e011879940124937f7578011879947f77777776012479aa0127797e8764577957790121796f755e79947f75787e70011a79947f777e77777776a80122798875685579012979012b790126790126790126790126795779012f79012f79012f79012f795b7901207f755b79aa885a795a79557955795579557955795c7f75587f777601007e8177567901307f75607f77567952799f695579827752790128959d5579a878885479827701209d53798277549d547954797e53797e76577959798b0128957f7559790128957f77886d6d6d6d756f757e7656798764597959795979597954795479aa7801207f75887601207f777601007e81775579607f755c7f777601007e8177567901707f7501507f775679827752790128959d5679a878885479827701209d557955797e76587955798b0128957f7555790128957f77886d6d6d6d75686d6d6d6d6d6d7501327901187978011e79011e79210ac407f0e4bd44bfc207355a778b046225a7068fc59ee7eda43ad905aadbffc800206c266b30e6a1319c66dc401e5bd6b432ba49688eecd118297041da8074ce081001207956795679aa7676517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e01007e817757795679567956795679537956795479577995939521414136d08c5ed2bf3ba048afe6dcaebafeffffffffffffffffffffffffffffff006e6e9776009f636e936776687777777b757c6e5296a0636e7c947b757c6853798277527982775379012080517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f517f7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e7c7e01205279947f77545379935279930130787e527e54797e58797e527e53797e52797e57797e777777777777777777777777765779ac77777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777777776a4ccd1900000005000000e8030000000000004fff4fea92afaee161bfe91a087eb8ac490e15e44fff4fea92afaee161bfe91a087eb8ac490e15e44446a52d23f5a1766c8c532a8a9e348bf7efd009464c42b44cec98c5035f99ebb97807eae655a6916ce8671b3a82a53f057002104b69069e2e50257134fc010000000000a3bd116e0000000024d50100000000008c000000272e2e03a4803df495b7a3cd1b3c9db85201169a0962eb16fcd37610ecedd6b20000000001000000020000006d657461636f6e7472616374ca000000ff" // real mainnet pool (tx 111e063a...f128 out0, 2026-11-24)
	const vectorCodeHash = "84c4452c13885d1538977e500e47f767910c668c"  // invariant across genesis/addLiq/swap
	const vectorTailLen = 207   // tokenSwapProto DATA_LEN
	if vectorScriptHex == "" {
		t.Skip("mainnet vector pending: waiting for metaid.market's real pool scriptHex + expected codehash + DATA_LEN")
	}
	script, err := hex.DecodeString(vectorScriptHex)
	if err != nil {
		t.Fatalf("vector scriptHex: %v", err)
	}
	m := NewSwapScriptMatcher(true, nil, []string{strings.ToLower(vectorCodeHash)}, vectorTailLen)
	scriptHex, _ := m.Match(script)
	if scriptHex != hex.EncodeToString(script) {
		t.Fatalf("mainnet vector mismatch: matcher codehash != tslib getScriptCodeHash output")
	}
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

// TestSwapCodehashMatchesMvcswapTokenSwapProtoLayout 按 mvcswap-core
// tslib/tokenSwapProto.ts 的真实字段链构造脚本尾部（DATA_LEN=207），锁定
// codehash 口径：
//
//	[swapFeeRate 4][projFeeRate 4][minProjFee 8][projFeeAddress 20]
//	[ownerAddress 20][contractHashRoot 20][lpTokenId 20]
//	[fetchTokenScriptHash 20][token1Amount 8][token2Amount 8][lpAmount 8]
//	= swap custom data 140B
//	+ proto header 20B + dataVersion 5B（CUSTOM_DATA_SIZE_OFFSET=65 →
//	  GENESISTX_ID_OFFSET=61 处起 genesisTxid 36B）
//	+ customDataSize 4B + OP_PUSHDATA1 头 2B（opcode+长度，OP_PUSH_DATA_LEN=2）
//	= 207B（getDataLen()）
func TestSwapCodehashMatchesMvcswapTokenSwapProtoLayout(t *testing.T) {
	const swapDataLen = 207 // mvcswap-core tslib/tokenSwapProto.ts getDataLen()

	buildSwapTail := func(t *testing.T, swapFields []byte) []byte {
		t.Helper()
		if len(swapFields) != 140 {
			t.Fatalf("swap custom data must be 140B (offsets 65..205), got %d", len(swapFields))
		}
		tail := make([]byte, 0, swapDataLen)
		tail = append(tail, swapFields...)                      // [140B custom data]
		tail = append(tail, make([]byte, 20)...)                // proto header
		tail = append(tail, make([]byte, 36)...)                // genesisTxid
		var dataSize [4]byte                                    // customDataSize (LE)
		binary.LittleEndian.PutUint32(dataSize[:], 140+20+5+36) // 201: offsets 65..205 的总长
		tail = append(tail, dataSize[:]...)
		tail = append(tail, make([]byte, 5)...) // dataVersion
		// OP_PUSHDATA1 头：opcode 0x4c + 1 字节长度（205 ≤ 255），开销正好
		// 等于 proto 的 OP_PUSH_DATA_LEN=2 —— DATA_LEN = 205+2 = 207。
		tail = append(tail, 0x4c, byte(swapDataLen-2))
		if len(tail) != swapDataLen {
			t.Fatalf("swap tail assembly = %dB, want 207", len(tail))
		}
		return tail
	}

	// 同一合约代码 + 两个不同的池子状态实例（0-conf 链式续约前后）。
	code := []byte("tokenSwapMain-contract-code")
	swapInstanceA := buildSwapTail(t, bytesRepeat(0xa1, 140))
	swapInstanceB := buildSwapTail(t, bytesRepeat(0xb2, 140))

	buildScript := func(tail []byte) []byte {
		head, err := txscript.NewScriptBuilder().AddData(code).Script()
		if err != nil {
			t.Fatalf("script head: %v", err)
		}
		return append(head, tail...)
	}
	scriptA := buildScript(swapInstanceA)
	scriptB := buildScript(swapInstanceB)

	wantCodeHash := hash160Hex(scriptA[:len(scriptA)-swapDataLen])
	if hash160Hex(scriptB[:len(scriptB)-swapDataLen]) != wantCodeHash {
		t.Fatalf("two instances of the same tokenSwapProto contract must share the codehash")
	}

	m := NewSwapScriptMatcher(true, nil, []string{wantCodeHash}, swapDataLen)
	for name, script := range map[string][]byte{"A": scriptA, "B": scriptB} {
		if scriptHex, _ := m.Match(script); scriptHex != hex.EncodeToString(script) {
			t.Fatalf("%s: tokenSwapProto(207) instance not matched", name)
		}
	}
	// DATA_LEN 配错（比如用了 range 池的 384 或 FT 的 147）必须不命中——
	// 这正是 swap_code_tail_len 必须按合约 proto 配置的原因。
	for _, wrongLen := range []int{384, 147} {
		m := NewSwapScriptMatcher(true, nil, []string{wantCodeHash}, wrongLen)
		if scriptHex, _ := m.Match(scriptA); scriptHex != "" {
			t.Fatalf("wrong DATA_LEN %d must not match", wrongLen)
		}
	}
}
