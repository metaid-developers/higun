package indexer

import (
	"strings"
	"testing"
	"time"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

type fakeLiveness struct {
	live map[string]bool // "txid:vout" -> live on node
	errs map[string]error
}

func (f *fakeLiveness) OutpointLive(txID string, vout uint32) (bool, error) {
	key := txID + ":" + strconvUint32(vout)
	if err, ok := f.errs[key]; ok {
		return false, err
	}
	return f.live[key], nil
}

func strconvUint32(v uint32) string {
	if v == 0 {
		return "0"
	}
	digits := ""
	for v > 0 {
		digits = string(rune('0'+v%10)) + digits
		v /= 10
	}
	return digits
}

func TestCheckAddressDetectsPhantomDrift(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 0, 0)

	// income: three entries — two spent but unrecorded (phantom), one live
	income := "spenttx1@0@500@1700000000,spenttx2@1@700@1700000001,livetx@0@900@1700000002"
	spend := ""
	node := &fakeLiveness{
		live: map[string]bool{"livetx:0": true},
	}

	res := p.checkAddress(node, "addr1", []byte(income), []byte(spend), 0)

	if res.entriesChecked != 3 {
		t.Fatalf("expected 3 entries checked, got %d", res.entriesChecked)
	}
	if res.driftFound != 2 {
		t.Fatalf("expected 2 phantom candidates, got %d: %+v", res.driftFound, res)
	}
	if len(res.samples) == 0 || res.samples[0][:5] != "addr1" {
		t.Fatalf("expected drift samples with address prefix, got %v", res.samples)
	}
}

func TestCheckAddressRotatesVerifiedWindow(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 0, 3) // budget 3 of 5 candidates

	income := "txA@0@100@1,txB@0@100@1,txC@0@100@1,txD@0@100@1,txE@0@100@1"
	node := &fakeLiveness{
		live: map[string]bool{},
	}
	// everything spent (drift) — the verified window must rotate by cycle
	r0 := p.checkAddress(node, "addr1", []byte(income), nil, 0)
	r2 := p.checkAddress(node, "addr1", []byte(income), nil, 2)

	if r0.entriesChecked != 3 || r2.entriesChecked != 3 {
		t.Fatalf("expected budget-limited checks, got %d / %d", r0.entriesChecked, r2.entriesChecked)
	}
	// drift counts equal but the checked windows differ; verify rotation by
	// comparing which samples appear (sample txids differ between cycles)
	same := len(r0.samples) > 0 && len(r2.samples) > 0 && r0.samples[0] == r2.samples[0]
	if same {
		t.Fatalf("expected rotating window across cycles, samples identical: %v vs %v", r0.samples, r2.samples)
	}
}

func TestCheckAddressRPCErrorsAreCountedNotDrift(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 0, 0)
	income := "errtx@0@500@1700000000"
	node := &fakeLiveness{errs: map[string]error{"errtx:0": assertErr{}}}

	res := p.checkAddress(node, "addr1", []byte(income), nil, 0)
	if res.rpcErrors != 1 || res.driftFound != 0 {
		t.Fatalf("expected rpc_errors=1 drift=0, got %+v", res)
	}
}

type assertErr struct{}

func (assertErr) Error() string { return "boom" }

func TestSampleKeysReturnsSeededKeys(t *testing.T) {
	store, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeIncome, 2)
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	defer store.Close()

	want := map[string]bool{}
	for i := 0; i < 50; i++ {
		key := "addr" + string(rune('A'+i%26)) + string(rune('a'+i))
		want[key] = true
		if err := store.Set([]byte(key), []byte("payload")); err != nil {
			t.Fatalf("Set: %v", err)
		}
	}

	got := store.SampleKeys([]byte("addrM"), 20)
	if len(got) == 0 || len(got) > 20 {
		t.Fatalf("expected 1..20 keys, got %d", len(got))
	}
	for _, k := range got {
		if !want[k] {
			t.Fatalf("unknown key %q returned", k)
		}
	}
}

type fakeKnown struct {
	known map[string]bool
	errs  map[string]error
}

func (f *fakeKnown) TxKnown(txID string) (bool, error) {
	if err, ok := f.errs[txID]; ok {
		return false, err
	}
	return f.known[txID], nil
}

func TestCheckDroppedAddressClassifiesPhantom(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 0, 0)
	if err := env.addressStore.Set([]byte("addr1"), []byte("spenttx@0@500@1700000000,livetx@0@900@1700000001")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	live := &fakeLiveness{live: map[string]bool{"livetx:0": true}}
	known := &fakeKnown{known: map[string]bool{"spenttx": true, "livetx": true}}
	drops := []ValidatorDrop{
		{Address: "addr1", TxID: "spenttx", Vout: 0, Amount: 500, SeenAt: time.Now()},
		{Address: "addr1", TxID: "livetx", Vout: 0, Amount: 900, SeenAt: time.Now()},
	}

	res := p.checkDroppedAddress(live, known, "addr1", drops)

	if res.entriesChecked != 2 {
		t.Fatalf("expected 2 entries checked, got %d", res.entriesChecked)
	}
	if res.driftFound != 1 || res.txUnknown != 0 {
		t.Fatalf("expected 1 phantom 0 tx_unknown, got drift=%d unknown=%d", res.driftFound, res.txUnknown)
	}
	if len(res.samples) == 0 || !strings.Contains(res.samples[0], "[phantom]") {
		t.Fatalf("expected [phantom] sample, got %v", res.samples)
	}
	if env.patrolDrops.depth() != 0 {
		t.Fatalf("expected both drops adjudicated, queue depth %d", env.patrolDrops.depth())
	}
}

func TestCheckDroppedAddressClassifiesTxUnknown(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 0, 0)
	if err := env.addressStore.Set([]byte("addr1"), []byte("olitx@0@500@1700000000")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	live := &fakeLiveness{live: map[string]bool{}}
	known := &fakeKnown{known: map[string]bool{}} // node cannot serve the tx
	drops := []ValidatorDrop{{Address: "addr1", TxID: "olitx", Vout: 0, Amount: 500, SeenAt: time.Now()}}

	res := p.checkDroppedAddress(live, known, "addr1", drops)

	if res.driftFound != 0 {
		t.Fatalf("tx_unknown must never be a phantom verdict, got drift=%d", res.driftFound)
	}
	if res.txUnknown != 1 {
		t.Fatalf("expected 1 tx_unknown, got %d", res.txUnknown)
	}
	if len(res.samples) == 0 || !strings.Contains(res.samples[0], "[tx-unknown]") {
		t.Fatalf("expected [tx-unknown] sample, got %v", res.samples)
	}
}

func TestCheckDroppedAddressSkipsCoveredAndGone(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 0, 0)
	if err := env.addressStore.Set([]byte("addr1"), []byte("spenttx@0@500@1700000000")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	if err := env.spendStore.Set([]byte("addr1"), []byte(",spenttx:0@1700000000@somebody")); err != nil {
		t.Fatalf("seed spend: %v", err)
	}
	live := &fakeLiveness{live: map[string]bool{}}
	known := &fakeKnown{known: map[string]bool{"spenttx": true}}
	drops := []ValidatorDrop{
		{Address: "addr1", TxID: "spenttx", Vout: 0, Amount: 500, SeenAt: time.Now()},
		{Address: "addr1", TxID: "ghosttx", Vout: 3, Amount: 1, SeenAt: time.Now()},
	}

	res := p.checkDroppedAddress(live, known, "addr1", drops)

	if res.entriesChecked != 0 || res.driftFound != 0 {
		t.Fatalf("covered/stale drops must be skipped, got %+v", res)
	}
}

func TestCheckDroppedAddressLiveVerdictCooldown(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 0, 0)
	if err := env.addressStore.Set([]byte("addr1"), []byte("livetx@0@900@1700000001")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	live := &fakeLiveness{live: map[string]bool{"livetx:0": true}}
	drops := []ValidatorDrop{{Address: "addr1", TxID: "livetx", Vout: 0, Amount: 900, SeenAt: time.Now()}}
	known := &fakeKnown{known: map[string]bool{"livetx": true}}

	res := p.checkDroppedAddress(live, known, "addr1", drops)
	if res.driftFound != 0 || res.entriesChecked != 1 {
		t.Fatalf("expected live verdict, got %+v", res)
	}
	// the adjudicated outpoint cools down: a fresh drop within the hour is suppressed
	if env.patrolDrops.add(ValidatorDrop{Address: "addr1", TxID: "livetx", Vout: 0, Amount: 900, SeenAt: time.Now().Add(30 * time.Minute)}) {
		t.Fatalf("re-drop within live cooldown must be suppressed")
	}
}

func TestPatrolCyclePrioritizesQueueAndKeepsRandomSlice(t *testing.T) {
	env := newBalanceIndexTestIndexer(t)
	p := NewBalancePatrol(env, 0, 20, 30)
	// random-slice addresses: one live candidate each
	for i := 0; i < 8; i++ {
		key := []byte("addr" + string(rune('A'+i)))
		if err := env.addressStore.Set(key, []byte("tx@0@100@1700000000")); err != nil {
			t.Fatalf("seed income: %v", err)
		}
	}
	// queued phantom address (wallet-active: validator dropped its big row)
	env.recordValidatorDrops("queuedAddr", []ValidatorDrop{{TxID: "phantomtx", Vout: 0, Amount: 500}})
	if err := env.addressStore.Set([]byte("queuedAddr"), []byte("phantomtx@0@500@1700000000")); err != nil {
		t.Fatalf("seed income: %v", err)
	}

	live := &fakeLiveness{live: map[string]bool{"tx:0": true}}
	known := &fakeKnown{known: map[string]bool{"phantomtx": true}}
	res := p.patrolCycle(live, known, 0)

	if res.priorityAddresses != 1 {
		t.Fatalf("expected the queued address checked first, got %d", res.priorityAddresses)
	}
	if res.driftFound != 1 {
		t.Fatalf("expected the queued phantom confirmed, got drift=%d", res.driftFound)
	}
	if res.addressesSeen <= res.priorityAddresses {
		t.Fatalf("random slice must still run, addresses=%d priority=%d", res.addressesSeen, res.priorityAddresses)
	}
	if env.patrolDrops.depth() != 0 {
		t.Fatalf("expected queue drained, depth %d", env.patrolDrops.depth())
	}
}
