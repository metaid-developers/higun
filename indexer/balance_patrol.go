package indexer

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/metaid/utxo_indexer/storage"
)

// The balance patrol is the systematic counterpart to the per-incident
// repairs: it samples addresses, recomputes their confirmed candidates
// (income entries not covered by the spend row) and verifies a bounded
// sample of them against the node's UTXO set. A candidate that is NOT live
// on the node but still counted by the income/spend history is exactly the
// phantom-balance signature — drift is reported (logs + /balance/patrol/
// status) instead of silently accumulating between incidents. Read-only:
// repair stays with the offline tool.

// OutpointLiveness is the patrol's spentness oracle (gettxout, MVC
// alias-resolved), an optional extension of the node resolver.
type OutpointLiveness interface {
	OutpointLive(txID string, vout uint32) (bool, error)
}

// BalancePatrolStatus is the JSON surface for /balance/patrol/status.
type BalancePatrolStatus struct {
	LastRunAt       int64    `json:"last_run_at"`
	DurationMs      int64    `json:"duration_ms"`
	AddressesSeen   int      `json:"addresses_checked"`
	EntriesChecked  int      `json:"entries_checked"`
	DriftFound      int      `json:"drift_found"`
	RPCErrors       int      `json:"rpc_errors"`
	DriftSamples    []string `json:"drift_samples"`
	Running         bool     `json:"running"`
	CumulativeDrift int64    `json:"cumulative_drift_found"`
}

// balancePatrol on the indexer lets the API server surface its status.
func (i *UTXOIndexer) GetBalancePatrol() *BalancePatrol { return i.balancePatrol }

type BalancePatrol struct {
	idx              *UTXOIndexer
	interval         time.Duration
	addressesPerRun  int
	rpcBudgetPerAddr int
	mu               sync.Mutex
	status           BalancePatrolStatus
	stopCh           chan struct{}
}

func NewBalancePatrol(idx *UTXOIndexer, interval time.Duration, addressesPerRun, rpcBudgetPerAddr int) *BalancePatrol {
	if interval <= 0 {
		interval = 30 * time.Minute
	}
	if addressesPerRun <= 0 {
		addressesPerRun = 20
	}
	if rpcBudgetPerAddr <= 0 {
		rpcBudgetPerAddr = 30
	}
	return &BalancePatrol{
		idx:              idx,
		interval:         interval,
		addressesPerRun:  addressesPerRun,
		rpcBudgetPerAddr: rpcBudgetPerAddr,
		stopCh:           make(chan struct{}),
	}
}

// StartBalancePatrol launches the patrol loop. It is a no-op without a node
// resolver that can answer spentness (OutpointLiveness).
func (i *UTXOIndexer) StartBalancePatrol(interval time.Duration, addressesPerRun, rpcBudgetPerAddr int) (*BalancePatrol, error) {
	live, ok := i.spendNodeResolver.(OutpointLiveness)
	if !ok || live == nil {
		return nil, errors.New("balance patrol disabled: node resolver does not expose outpoint liveness")
	}
	if i.balanceStore == nil || i.addressStore == nil || i.spendStore == nil {
		return nil, errors.New("balance patrol disabled: stores not configured")
	}
	p := NewBalancePatrol(i, interval, addressesPerRun, rpcBudgetPerAddr)
	i.balancePatrol = p
	go p.loop(live)
	return p, nil
}

func (p *BalancePatrol) PatrolStatus() BalancePatrolStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

func (p *BalancePatrol) Stop() {
	close(p.stopCh)
}

func (p *BalancePatrol) loop(live OutpointLiveness) {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-t.C:
			p.runOnce(live)
		}
	}
}

func (p *BalancePatrol) runOnce(live OutpointLiveness) {
	p.mu.Lock()
	if p.status.Running {
		p.mu.Unlock()
		return // a slow cycle must not stack up
	}
	p.status.Running = true
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.status.Running = false
		p.mu.Unlock()
	}()

	startedAt := time.Now()
	st := p.patrolCycle(live, startedAt.Unix())

	p.mu.Lock()
	p.status.LastRunAt = startedAt.Unix()
	p.status.DurationMs = time.Since(startedAt).Milliseconds()
	p.status.AddressesSeen = st.addressesSeen
	p.status.EntriesChecked = st.entriesChecked
	p.status.DriftFound = st.driftFound
	p.status.RPCErrors = st.rpcErrors
	p.status.DriftSamples = st.samples
	p.status.CumulativeDrift += int64(st.driftFound)
	p.mu.Unlock()

	if st.driftFound > 0 {
		log.Printf("[BalancePatrol] DRIFT DETECTED: %d phantom candidates across %d sampled addresses (%d entries checked, %d rpc errors). Samples: %v — run tools/repair_unresolved_dust for the affected addresses.",
			st.driftFound, st.addressesSeen, st.entriesChecked, st.rpcErrors, st.samples)
	} else {
		log.Printf("[BalancePatrol] clean: %d addresses, %d entries verified, %d rpc errors", st.addressesSeen, st.entriesChecked, st.rpcErrors)
	}
}

type patrolResult struct {
	addressesSeen  int
	entriesChecked int
	driftFound     int
	rpcErrors      int
	samples        []string
}

// patrolCycle samples addresses from the income store and verifies a bounded
// window of each address's unspent candidates against the node.
func (p *BalancePatrol) patrolCycle(live OutpointLiveness, cycle int64) patrolResult {
	res := patrolResult{}
	for _, addr := range p.idx.addressStore.SampleKeys(randomStartKey(cycle), p.addressesPerRun) {
		select {
		case <-p.stopCh:
			return res
		default:
		}
		if addr == "" || addr == "errAddress" {
			continue
		}
		res.addressesSeen++
		incomeRaw, err := p.idx.addressStore.Get([]byte(addr))
		if errors.Is(err, storage.ErrNotFound) {
			continue
		} else if err != nil {
			log.Printf("[BalancePatrol] read income row for %s: %v", addr, err)
			continue
		}
		spendRaw, err := p.idx.spendStore.Get([]byte(addr))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			log.Printf("[BalancePatrol] read spend row for %s: %v", addr, err)
			continue
		}
		drift := p.checkAddress(live, addr, incomeRaw, spendRaw, cycle)
		res.entriesChecked += drift.entriesChecked
		res.driftFound += drift.driftFound
		res.rpcErrors += drift.rpcErrors
		res.samples = append(res.samples, drift.samples...)
		if len(res.samples) > 10 {
			res.samples = res.samples[:10]
		}
	}
	return res
}

type addressDrift struct {
	entriesChecked int
	driftFound     int
	rpcErrors      int
	samples        []string
}

// checkAddress verifies a rotating window of the address's unspent candidates
// against the node. A candidate that is not live on the node but not covered
// by the spend row is phantom drift.
func (p *BalancePatrol) checkAddress(live OutpointLiveness, addr string, incomeRaw, spendRaw []byte, cycle int64) addressDrift {
	res := addressDrift{}
	entries := parsePatrolIncome(incomeRaw)
	spendSet := parsePatrolSpend(spendRaw)

	outpoints := make([]string, 0, len(entries))
	for op, entry := range entries {
		if _, covered := spendSet[op]; !covered {
			outpoints = append(outpoints, op+":"+strconv.FormatInt(entry.blockTime, 10)+":"+strconv.FormatInt(entry.amount, 10))
		}
	}
	if len(outpoints) == 0 {
		return res
	}
	// Rotate the verified window per cycle so repeated runs eventually cover
	// the whole candidate list of a long-tail address.
	start := int(cycle % int64(len(outpoints)))
	for n := 0; n < p.rpcBudgetPerAddr && n < len(outpoints); n++ {
		parts := strings.Split(outpoints[(start+n)%len(outpoints)], ":")
		if len(parts) != 4 {
			continue
		}
		vout, err := strconv.Atoi(parts[1])
		if err != nil || vout < 0 {
			continue
		}
		amount, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil {
			continue
		}
		res.entriesChecked++
		l, err := live.OutpointLive(parts[0], uint32(vout))
		if err != nil {
			res.rpcErrors++
			continue
		}
		if l {
			continue // live on the node: consistent with the history
		}
		res.driftFound++
		if len(res.samples) < 5 {
			res.samples = append(res.samples, addr+" "+parts[0]+":"+parts[1]+" ("+strconv.FormatInt(amount, 10)+" sat)")
		}
	}
	return res
}

// randomStartKey derives a per-cycle random seek position from the cycle
// counter (deterministic rotation, no RNG dependency in tests).
func randomStartKey(cycle int64) []byte {
	key := make([]byte, 32)
	binary.BigEndian.PutUint64(key, uint64(cycle)*0x9E3779B97F4A7C15)
	for i := 8; i < 32; i++ {
		key[i] = byte(cycle >> (uint(i) % 8))
	}
	return key
}

// MarshalStatus renders the current patrol status for the status endpoint.
func (p *BalancePatrol) MarshalStatus() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	data, err := json.Marshal(p.status)
	if err != nil {
		return []byte(`{"error":"marshal failed"}`)
	}
	return data
}

// patrolIncomeEntry is one deduped confirmed income entry.
type patrolIncomeEntry struct {
	outpoint  string
	txID      string
	vout      int
	amount    int64
	blockTime int64
}

// parsePatrolIncome parses the income row ("txid@vout@amount@blockTime,...")
// into outpoint-keyed entries, deduped by outpoint.
func parsePatrolIncome(raw []byte) map[string]patrolIncomeEntry {
	entries := make(map[string]patrolIncomeEntry)
	for _, seg := range strings.Split(string(raw), ",") {
		if seg == "" {
			continue
		}
		fields := strings.Split(seg, "@")
		if len(fields) < 3 {
			continue
		}
		vout, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		amount, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			continue
		}
		var bt int64
		if len(fields) >= 4 {
			bt, _ = strconv.ParseInt(fields[3], 10, 64)
		}
		op := fields[0] + ":" + fields[1]
		if _, dup := entries[op]; dup {
			continue
		}
		entries[op] = patrolIncomeEntry{outpoint: op, txID: fields[0], vout: vout, amount: amount, blockTime: bt}
	}
	return entries
}

// parsePatrolSpend returns the outpoints covered by the spend row
// ("outpoint@blockTime@spender,...").
func parsePatrolSpend(raw []byte) map[string]struct{} {
	set := make(map[string]struct{})
	for _, seg := range strings.Split(string(raw), ",") {
		if seg == "" {
			continue
		}
		fields := strings.Split(seg, "@")
		if len(fields) >= 1 && fields[0] != "" {
			set[fields[0]] = struct{}{}
		}
	}
	return set
}
