package indexer

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"sort"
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

// TxKnownOracle reports whether the node can serve a transaction at all.
// Optional patrol extension: pairs with OutpointLiveness to split
// gettxout-null candidates into confirmed missed spends (tx known — null
// proves spentness) and the undeterminable tx_unknown class
// (txindex-incomplete history — null proves nothing, no phantom verdict).
type TxKnownOracle interface {
	TxKnown(txID string) (bool, error)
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

	// Priority-queue fields: the /utxos validator feeds the outpoints it
	// drops (node disagrees with history) into the patrol queue; those are
	// verified before random sampling. TxUnknownClassified counts
	// gettxout-null candidates whose tx the node cannot serve — recorded,
	// never phantom verdicts.
	QueueDepth          int   `json:"queue_depth"`
	PriorityAddresses   int   `json:"priority_addresses_checked"`
	TxUnknownClassified int   `json:"tx_unknown_classified"`
	CumulativeTxUnknown int64 `json:"cumulative_tx_unknown_found"`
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
	known, _ := i.spendNodeResolver.(TxKnownOracle)
	p := NewBalancePatrol(i, interval, addressesPerRun, rpcBudgetPerAddr)
	i.balancePatrol = p
	go p.loop(live, known)
	return p, nil
}

// recordValidatorDrops feeds the patrol's priority queue with the outpoints
// the /utxos spentness validator dropped. Cheap by construction: the drops
// were already computed while serving the query.
func (i *UTXOIndexer) recordValidatorDrops(address string, drops []ValidatorDrop) {
	if i == nil || i.patrolDrops == nil || len(drops) == 0 {
		return
	}
	now := time.Now()
	for _, d := range drops {
		d.Address = address
		d.SeenAt = now
		i.patrolDrops.add(d)
	}
}

func (p *BalancePatrol) PatrolStatus() BalancePatrolStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

func (p *BalancePatrol) Stop() {
	close(p.stopCh)
}

func (p *BalancePatrol) loop(live OutpointLiveness, known TxKnownOracle) {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-t.C:
			p.runOnce(live, known)
		}
	}
}

func (p *BalancePatrol) runOnce(live OutpointLiveness, known TxKnownOracle) {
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
	st := p.patrolCycle(live, known, startedAt.Unix())

	p.mu.Lock()
	p.status.LastRunAt = startedAt.Unix()
	p.status.DurationMs = time.Since(startedAt).Milliseconds()
	p.status.AddressesSeen = st.addressesSeen
	p.status.EntriesChecked = st.entriesChecked
	p.status.DriftFound = st.driftFound
	p.status.RPCErrors = st.rpcErrors
	p.status.DriftSamples = st.samples
	p.status.CumulativeDrift += int64(st.driftFound)
	p.status.QueueDepth = p.idx.patrolDrops.depth()
	p.status.PriorityAddresses = st.priorityAddresses
	p.status.TxUnknownClassified = st.txUnknown
	p.status.CumulativeTxUnknown += int64(st.txUnknown)
	p.mu.Unlock()

	if st.driftFound > 0 {
		log.Printf("[BalancePatrol] DRIFT DETECTED: %d phantom candidates across %d sampled addresses (%d priority, %d entries checked, %d tx_unknown, %d rpc errors). Samples: %v — run tools/repair_unresolved_dust for the affected addresses.",
			st.driftFound, st.addressesSeen, st.priorityAddresses, st.entriesChecked, st.txUnknown, st.rpcErrors, st.samples)
	} else {
		log.Printf("[BalancePatrol] clean: %d addresses, %d entries verified, %d rpc errors", st.addressesSeen, st.entriesChecked, st.rpcErrors)
	}
}

type patrolResult struct {
	addressesSeen     int
	priorityAddresses int
	txUnknown         int
	entriesChecked    int
	driftFound        int
	rpcErrors         int
	samples           []string
}

// patrolCycle verifies first the addresses the /utxos validator flagged
// (queue), then an unbiased random slice that keeps dormant addresses —
// which never trigger validator drops — in rotation.
func (p *BalancePatrol) patrolCycle(live OutpointLiveness, known TxKnownOracle, cycle int64) patrolResult {
	res := patrolResult{}
	priorityBudget := p.addressesPerRun - p.randomReserve()
	if p.idx.patrolDrops != nil && priorityBudget > 0 {
		for n := 0; n < priorityBudget; n++ {
			select {
			case <-p.stopCh:
				return res
			default:
			}
			addr, drops, ok := p.idx.patrolDrops.takeAddress(p.rpcBudgetPerAddr)
			if !ok {
				break
			}
			d := p.checkDroppedAddress(live, known, addr, drops)
			res.addressesSeen++
			res.priorityAddresses++
			res.entriesChecked += d.entriesChecked
			res.driftFound += d.driftFound
			res.rpcErrors += d.rpcErrors
			res.txUnknown += d.txUnknown
			res.samples = append(res.samples, d.samples...)
			if len(res.samples) > 10 {
				res.samples = res.samples[:10]
			}
		}
	}
	for _, addr := range p.idx.addressStore.SampleKeys(randomStartKey(cycle), p.randomReserve()) {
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
	txUnknown      int
	rpcErrors      int
	samples        []string
}

// checkDroppedAddress re-adjudicates the outpoints the /utxos validator
// dropped for one address. Per candidate: one gettxout, plus one
// getrawtransaction when null and a tx-known oracle is available.
//   - live on the node → transient race, short cooldown
//   - not live, tx known, still uncovered by the spend row → confirmed
//     phantom drift (day cooldown)
//   - not live, tx unknown → undeterminable, counted separately (day
//     cooldown), never a phantom verdict
func (p *BalancePatrol) checkDroppedAddress(live OutpointLiveness, known TxKnownOracle, addr string, drops []ValidatorDrop) addressDrift {
	res := addressDrift{}
	now := time.Now()
	// Re-read the history pair so a spend recorded since the drop — or a
	// rewritten row — is respected: the validator snapshot can be stale.
	incomeRaw, err := p.idx.addressStore.Get([]byte(addr))
	if errors.Is(err, storage.ErrNotFound) {
		return res
	} else if err != nil {
		log.Printf("[BalancePatrol] read income row for %s: %v", addr, err)
		return res
	}
	spendRaw, err := p.idx.spendStore.Get([]byte(addr))
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		log.Printf("[BalancePatrol] read spend row for %s: %v", addr, err)
		return res
	}
	entries := parsePatrolIncome(incomeRaw)
	spendSet := parsePatrolSpend(spendRaw)

	for _, drop := range drops {
		select {
		case <-p.stopCh:
			return res
		default:
		}
		outpoint := drop.TxID + ":" + strconv.FormatUint(uint64(drop.Vout), 10)
		entry, inHistory := entries[outpoint]
		if !inHistory {
			continue // row rewritten since the drop; nothing to adjudicate
		}
		if _, covered := spendSet[outpoint]; covered {
			continue // spend recorded since the drop; the drop was transient
		}
		res.entriesChecked++
		l, err := live.OutpointLive(drop.TxID, drop.Vout)
		if err != nil {
			res.rpcErrors++
			continue
		}
		if l {
			p.idx.patrolDrops.adjudicate(addr, outpoint, verdictLive, now)
			continue
		}
		if known != nil {
			k, kerr := known.TxKnown(drop.TxID)
			if kerr != nil {
				res.rpcErrors++
				continue // stays queued for the next cycle
			}
			if !k {
				res.txUnknown++
				p.idx.patrolDrops.adjudicate(addr, outpoint, verdictTxUnknown, now)
				if len(res.samples) < 5 {
					res.samples = append(res.samples, addr+" "+outpoint+" ("+strconv.FormatInt(entry.amount, 10)+" sat) [tx-unknown]")
				}
				continue
			}
		}
		res.driftFound++
		p.idx.patrolDrops.adjudicate(addr, outpoint, verdictPhantom, now)
		if len(res.samples) < 5 {
			res.samples = append(res.samples, addr+" "+outpoint+" ("+strconv.FormatInt(entry.amount, 10)+" sat) [phantom]")
		}
	}
	return res
}

// randomReserve keeps at least a quarter of each cycle (never fewer than 5
// addresses) on unbiased random sampling so dormant addresses stay covered.
func (p *BalancePatrol) randomReserve() int {
	reserve := p.addressesPerRun / 4
	if reserve < 5 {
		reserve = 5
	}
	if reserve > p.addressesPerRun {
		reserve = p.addressesPerRun
	}
	return reserve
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
	// Sort before windowing: parsePatrolIncome returns a map, so without an
	// explicit order the rotating window below would be a random subset each
	// cycle — the same hot candidate could be re-verified forever while
	// others never come up. A fixed order makes the rotation actually cover
	// the whole candidate list deterministically.
	sort.Strings(outpoints)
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
