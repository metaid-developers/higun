package indexer

import (
	"strconv"
	"sync"
	"time"
)

// ValidatorDrop is one outpoint the /utxos spentness validator dropped:
// the history still counts it live but the node's gettxout disagrees.
// These are the candidate phantoms the balance patrol verifies first —
// the expensive per-row node validation already happened as part of
// serving the wallet's own query, so the patrol only re-adjudicates.
type ValidatorDrop struct {
	Address string
	TxID    string
	Vout    uint32
	Amount  int64
	SeenAt  time.Time
}

// patrolVerdict is the patrol's adjudication of a queued drop; it decides
// the re-entry cooldown applied by adjudicate.
type patrolVerdict int

const (
	verdictLive patrolVerdict = iota // transient race: the row is live after all
	verdictPhantom                   // node spent it, tx known, spend not recorded
	verdictTxUnknown                 // node cannot serve the tx: undeterminable
)

// patrolDropQueue accumulates validator drops for the balance patrol's
// priority sampling. Deduped by address+outpoint (refreshing SeenAt),
// bounded in total and per-address, with post-adjudication cooldowns so
// adjudicated outpoints do not re-enter on every subsequent query:
// live verdicts cool down briefly (transient races), tx_unknown and
// phantom verdicts cool down for a day (both persist until the node's
// txindex / a repair changes the underlying facts).
//
// All operations are O(1) amortized: adds come from the /utxos hot path
// (one high-traffic address can drop thousands of rows per query), so the
// queue keeps per-address counters and evicts through a head index instead
// of scanning or shifting the insertion order.
type patrolDropQueue struct {
	mu            sync.Mutex
	order         []string // insertion order; order[head:] is live
	head          int
	entries       map[string]ValidatorDrop
	perAddress    map[string]int
	cooldownUntil map[string]time.Time
	maxTotal      int
	maxPerAddress int
}

func newPatrolDropQueue() *patrolDropQueue {
	return &patrolDropQueue{
		entries:       make(map[string]ValidatorDrop),
		perAddress:    make(map[string]int),
		cooldownUntil: make(map[string]time.Time),
		maxTotal:      20000,
		maxPerAddress: 1000,
	}
}

func dropKey(address, outpoint string) string {
	return address + "|" + outpoint
}

func dropOutpoint(d ValidatorDrop) string {
	return d.TxID + ":" + strconv.FormatUint(uint64(d.Vout), 10)
}

// add records a validator drop. Returns true when the entry is new.
func (q *patrolDropQueue) add(drop ValidatorDrop) bool {
	if q == nil || drop.Address == "" || drop.Address == "errAddress" {
		return false
	}
	key := dropKey(drop.Address, dropOutpoint(drop))
	q.mu.Lock()
	defer q.mu.Unlock()
	if until, cooling := q.cooldownUntil[key]; cooling && drop.SeenAt.Before(until) {
		return false
	}
	if _, dup := q.entries[key]; dup {
		cur := q.entries[key]
		cur.SeenAt = drop.SeenAt
		q.entries[key] = cur
		return false
	}
	if q.perAddress[drop.Address] >= q.maxPerAddress {
		return false
	}
	if len(q.entries) >= q.maxTotal {
		// queue full: evict the oldest entry so fresh drops keep flowing
		for q.head < len(q.order) {
			oldestKey := q.order[q.head]
			q.head++
			if evicted, ok := q.entries[oldestKey]; ok {
				delete(q.entries, oldestKey)
				q.perAddress[evicted.Address]--
				break
			}
		}
	}
	q.entries[key] = drop
	q.order = append(q.order, key)
	q.perAddress[drop.Address]++
	return true
}

// takeAddress pops the oldest queued address's drops (up to maxEntries).
// The address keeps its remaining entries queued for later cycles.
// Returns ok=false when the queue is empty.
func (q *patrolDropQueue) takeAddress(maxEntries int) (address string, drops []ValidatorDrop, ok bool) {
	if q == nil {
		return "", nil, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	// find the oldest live entry's address
	for q.head < len(q.order) {
		key := q.order[q.head]
		if _, still := q.entries[key]; still {
			address = q.entries[key].Address
			break
		}
		q.head++
	}
	if address == "" {
		q.compactLocked()
		return "", nil, false
	}
	for _, key := range q.order[q.head:] {
		entry, still := q.entries[key]
		if !still || entry.Address != address || len(drops) >= maxEntries {
			continue
		}
		drops = append(drops, entry)
	}
	if len(drops) == 0 {
		q.compactLocked()
		return "", nil, false
	}
	for _, d := range drops {
		delete(q.entries, dropKey(address, dropOutpoint(d)))
		q.perAddress[address]--
	}
	q.compactLocked()
	return address, drops, true
}

// compactLocked rebuilds the order slice from the live region, dropping
// consumed and evicted keys.
func (q *patrolDropQueue) compactLocked() {
	if q.head == 0 {
		return
	}
	kept := make([]string, 0, len(q.entries))
	for _, key := range q.order[q.head:] {
		if _, still := q.entries[key]; still {
			kept = append(kept, key)
		}
	}
	q.order = kept
	q.head = 0
}

// adjudicate records the patrol's verdict for an outpoint and applies its
// cooldown before the same outpoint may re-enter the queue.
func (q *patrolDropQueue) adjudicate(address, outpoint string, verdict patrolVerdict, now time.Time) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	var ttl time.Duration
	switch verdict {
	case verdictLive:
		ttl = time.Hour
	case verdictTxUnknown, verdictPhantom:
		ttl = 24 * time.Hour
	default:
		return
	}
	q.cooldownUntil[dropKey(address, outpoint)] = now.Add(ttl)
	// prune stale cooldowns to keep the map bounded
	if len(q.cooldownUntil) > q.maxTotal {
		for k, until := range q.cooldownUntil {
			if now.After(until) {
				delete(q.cooldownUntil, k)
			}
		}
	}
}

// depth returns the number of currently queued outpoints.
func (q *patrolDropQueue) depth() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.entries)
}
