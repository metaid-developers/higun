package indexer

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/metaid/utxo_indexer/storage"
)

// MVC Orderbook V2 contract-family index.
//
// Confirmed store layout (sharded PebbleStore, StoreTypeOrderbook):
//
//	p:<txid>:<vout> -> <codehash>@<amount>@<height>
//	    outpoint metadata; routes spends to their contract family codehash.
//	i:<codehash>    -> ,<point>@<amount>@<height>@<scriptHex>,...
//	    confirmed income ledger rows keyed by contract codehash.
//	s:<codehash>    -> ,<point>@<spendTxid>@<height>,...
//	    confirmed spend ledger rows keyed by contract codehash.

const (
	obPointKeyPrefix  = "p:"
	obIncomeKeyPrefix = "i:"
	obSpendKeyPrefix  = "s:"

	defaultOrderbookEventBufSize = 50000
	defaultOrderbookPageLimit    = 500
	maxOrderbookPageLimit        = 2000
)

var ErrOrderbookIndexDisabled = errors.New("orderbook index disabled: set orderbook_index_enabled and orderbook_contracts in config.yaml")

// OrderbookMempoolManager is an optional interface implemented by
// mempool.MempoolManager so existing MempoolManager test mocks need no changes.
type OrderbookMempoolManager interface {
	GetOrderbookMempoolLedgers(codehash string) (income map[string]string, spend map[string]string)
	BatchDeleteOrderbookIncome(list []string) error
	BatchDeleteOrderbookSpend(list []string) error
	DeleteOrderbookPoint(point string) error
}

// OrderbookUTXO is one item returned by GET /orderbook/utxos.
type OrderbookUTXO struct {
	TxID      string  `json:"txid"`
	Vout      int     `json:"vout"`
	Codehash  string  `json:"codehash"`
	Satoshis  uint64  `json:"satoshis"`
	ScriptHex string  `json:"scriptHex"`
	Height    int64   `json:"height,omitempty"`
	Mempool   bool    `json:"mempool,omitempty"`
	SpentBy   *string `json:"spentBy"`
}

// OrderbookUTXOsPage is the paginated snapshot envelope for GET /orderbook/utxos.
type OrderbookUTXOsPage struct {
	Seq        uint64          `json:"seq"`
	NextCursor string          `json:"nextCursor"`
	Items      []OrderbookUTXO `json:"items"`
}

// OrderbookEvent represents one incremental state change in the orderbook index.
type OrderbookEvent struct {
	Seq       uint64 `json:"seq"`
	Type      string `json:"type"` // "created" | "spent" | "evicted"
	Codehash  string `json:"codehash"`
	TxID      string `json:"txid"`
	Vout      int    `json:"vout"`
	Satoshis  uint64 `json:"satoshis,omitempty"`
	ScriptHex string `json:"scriptHex,omitempty"`
	SpentBy   string `json:"spentBy,omitempty"`
	Height    int64  `json:"height"`
	Mempool   bool   `json:"mempool"`
	Timestamp int64  `json:"timestamp"`
}

// OrderbookEventsPage is the incremental delta response for GET /orderbook/events.
type OrderbookEventsPage struct {
	LatestSeq     uint64           `json:"latestSeq"`
	ResetRequired bool             `json:"resetRequired"`
	Events        []OrderbookEvent `json:"events"`
}

// OrderbookEventLog maintains a thread-safe monotonic event ring buffer.
// Reorg, store clear, or consumer lag beyond the ring capacity triggers
// ResetRequired=true so downstream aggregators reload a clean snapshot.
type OrderbookEventLog struct {
	mu       sync.RWMutex
	maxSize  int
	latest   uint64
	minSeq   uint64 // oldest seq available in events (or latest+1 right after reset)
	resetSeq uint64 // consumers with afterSeq < resetSeq must reload snapshot
	events   []OrderbookEvent
}

func NewOrderbookEventLog(maxSize int) *OrderbookEventLog {
	if maxSize <= 0 {
		maxSize = defaultOrderbookEventBufSize
	}
	return &OrderbookEventLog{
		maxSize: maxSize,
		minSeq:  1,
	}
}

func (l *OrderbookEventLog) Record(ev OrderbookEvent) uint64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.latest++
	ev.Seq = l.latest
	if ev.Timestamp == 0 {
		ev.Timestamp = time.Now().Unix()
	}
	l.events = append(l.events, ev)
	if len(l.events) > l.maxSize {
		drop := len(l.events) - l.maxSize
		l.events = append([]OrderbookEvent(nil), l.events[drop:]...)
		l.minSeq = l.events[0].Seq
	} else if len(l.events) == 1 {
		l.minSeq = ev.Seq
	}
	return ev.Seq
}

// TriggerReset invalidates all prior event cursors (e.g. after block reorg or
// mempool rebuild). Downstream consumers with afterSeq < resetSeq receive
// resetRequired=true and must re-fetch /orderbook/utxos.
func (l *OrderbookEventLog) TriggerReset() uint64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.latest++
	l.resetSeq = l.latest
	l.minSeq = l.latest + 1
	l.events = nil
	return l.latest
}

func (l *OrderbookEventLog) LatestSeq() uint64 {
	if l == nil {
		return 0
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.latest
}

func (l *OrderbookEventLog) QueryAfter(afterSeq uint64, limit int) *OrderbookEventsPage {
	if limit <= 0 {
		limit = defaultOrderbookPageLimit
	}
	if limit > maxOrderbookPageLimit {
		limit = maxOrderbookPageLimit
	}
	if l == nil {
		return &OrderbookEventsPage{Events: []OrderbookEvent{}}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()

	if afterSeq < l.resetSeq {
		return &OrderbookEventsPage{
			LatestSeq:     l.latest,
			ResetRequired: true,
			Events:        []OrderbookEvent{},
		}
	}
	if afterSeq >= l.latest {
		return &OrderbookEventsPage{
			LatestSeq:     l.latest,
			ResetRequired: false,
			Events:        []OrderbookEvent{},
		}
	}
	if len(l.events) == 0 || afterSeq+1 < l.minSeq {
		return &OrderbookEventsPage{
			LatestSeq:     l.latest,
			ResetRequired: true,
			Events:        []OrderbookEvent{},
		}
	}

	startIdx := int(afterSeq + 1 - l.events[0].Seq)
	if startIdx < 0 {
		startIdx = 0
	}
	if startIdx >= len(l.events) {
		return &OrderbookEventsPage{
			LatestSeq:     l.latest,
			ResetRequired: false,
			Events:        []OrderbookEvent{},
		}
	}
	endIdx := startIdx + limit
	if endIdx > len(l.events) {
		endIdx = len(l.events)
	}
	out := make([]OrderbookEvent, endIdx-startIdx)
	copy(out, l.events[startIdx:endIdx])
	return &OrderbookEventsPage{
		LatestSeq:     l.latest,
		ResetRequired: false,
		Events:        out,
	}
}

// Process-wide event log shared by block indexer and mempool manager.
var globalOrderbookEventLog = NewOrderbookEventLog(defaultOrderbookEventBufSize)

func RecordOrderbookEvent(ev OrderbookEvent) uint64 {
	return globalOrderbookEventLog.Record(ev)
}

func TriggerOrderbookEventReset() uint64 {
	return globalOrderbookEventLog.TriggerReset()
}

func OrderbookLatestEventSeq() uint64 {
	return globalOrderbookEventLog.LatestSeq()
}

func ResetGlobalOrderbookEventLogForTest(maxSize int) *OrderbookEventLog {
	globalOrderbookEventLog = NewOrderbookEventLog(maxSize)
	return globalOrderbookEventLog
}

// SetOrderbookStore enables the orderbook contract-family index on UTXOIndexer.
func (i *UTXOIndexer) SetOrderbookStore(store *storage.PebbleStore) {
	i.orderbookStore = store
}

type obIncomeUpdate struct {
	Point     string
	Codehash  string
	Amount    string
	Height    string
	ScriptHex string
}

type obSpendUpdate struct {
	Point    string
	Codehash string
	Spender  string
	Height   string
}

func accumulateOrderbookIncome(upd obIncomeUpdate, pointRows, incomeRows map[string][]string) (incomeDelKey string) {
	pointRows[obPointKeyPrefix+upd.Point] = append(pointRows[obPointKeyPrefix+upd.Point],
		upd.Codehash+"@"+upd.Amount+"@"+upd.Height)
	incomeRows[obIncomeKeyPrefix+upd.Codehash] = append(incomeRows[obIncomeKeyPrefix+upd.Codehash],
		upd.Point+"@"+upd.Amount+"@"+upd.Height+"@"+upd.ScriptHex)
	return upd.Codehash + "_" + upd.Point
}

func accumulateOrderbookSpend(upd obSpendUpdate, spendRows map[string][]string) (spendDelKey string) {
	spendRows[obSpendKeyPrefix+upd.Codehash] = append(spendRows[obSpendKeyPrefix+upd.Codehash],
		upd.Point+"@"+upd.Spender+"@"+upd.Height)
	return upd.Codehash + "_" + upd.Point
}

func (i *UTXOIndexer) resolveOrderbookPointsBatch(points []string, concurrency int) (map[string]string, error) {
	if i.orderbookStore == nil || len(points) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(points))
	for _, point := range points {
		keys = append(keys, obPointKeyPrefix+point)
	}
	raw, err := i.orderbookStore.BulkQueryMapConcurrent(keys, concurrency)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		parts := strings.SplitN(strings.TrimPrefix(string(value), ","), "@", 2)
		if len(parts) < 2 || parts[0] == "" {
			continue
		}
		out[strings.TrimPrefix(key, obPointKeyPrefix)] = parts[0]
	}
	return out, nil
}

// GetOrderbookEvents returns incremental orderbook events with seq > afterSeq.
func (i *UTXOIndexer) GetOrderbookEvents(afterSeq uint64, limit int) (*OrderbookEventsPage, error) {
	if i.orderbookStore == nil {
		return nil, ErrOrderbookIndexDisabled
	}
	return globalOrderbookEventLog.QueryAfter(afterSeq, limit), nil
}

// GetOrderbookUTXOs serves GET /orderbook/utxos?codehash=...&spent=...&includeMempool=...&cursor=...&limit=...
func (i *UTXOIndexer) GetOrderbookUTXOs(codehash, cursor string, limit int, includeSpent, includeMempool bool) (*OrderbookUTXOsPage, error) {
	if i.orderbookStore == nil {
		return nil, ErrOrderbookIndexDisabled
	}
	codehash = strings.ToLower(strings.TrimSpace(codehash))
	if len(codehash) != 40 || !isHex(codehash) {
		return nil, errors.New("valid 40-hex codehash parameter is required")
	}
	if limit <= 0 {
		limit = defaultOrderbookPageLimit
	}
	if limit > maxOrderbookPageLimit {
		limit = maxOrderbookPageLimit
	}

	// Capture event seq BEFORE scanning snapshot so any concurrent mutation
	// occurring during the read is guaranteed to have seq > snapshotSeq and
	// will be replayed idempotently on subsequent /orderbook/events polling.
	snapshotSeq := OrderbookLatestEventSeq()

	confirmedIncome, confirmedSpend, err := i.readConfirmedOrderbookLedgers(codehash)
	if err != nil {
		return nil, err
	}

	var memIncome, memSpend map[string]string
	if includeMempool && i.mempoolManager != nil {
		if om, ok := i.mempoolManager.(OrderbookMempoolManager); ok {
			memIncome, memSpend = om.GetOrderbookMempoolLedgers(codehash)
		}
	}

	all := mergeOrderbookUTXOs(codehash, confirmedIncome, confirmedSpend, memIncome, memSpend, includeSpent)
	sort.Slice(all, func(a, b int) bool {
		if all[a].TxID != all[b].TxID {
			return all[a].TxID < all[b].TxID
		}
		return all[a].Vout < all[b].Vout
	})

	start := 0
	if cursor != "" {
		cTxid, cVout, ok := parseOutpoint(cursor)
		if ok {
			start = sort.Search(len(all), func(idx int) bool {
				if all[idx].TxID != cTxid {
					return all[idx].TxID > cTxid
				}
				return all[idx].Vout > cVout
			})
		}
	}

	if start >= len(all) {
		return &OrderbookUTXOsPage{
			Seq:        snapshotSeq,
			NextCursor: "",
			Items:      []OrderbookUTXO{},
		}, nil
	}

	end := start + limit
	nextCursor := ""
	if end < len(all) {
		last := all[end-1]
		nextCursor = last.TxID + ":" + strconv.Itoa(last.Vout)
	} else {
		end = len(all)
	}

	items := make([]OrderbookUTXO, end-start)
	copy(items, all[start:end])
	return &OrderbookUTXOsPage{
		Seq:        snapshotSeq,
		NextCursor: nextCursor,
		Items:      items,
	}, nil
}

func (i *UTXOIndexer) readConfirmedOrderbookLedgers(codehash string) (incomeRaw, spendRaw string, err error) {
	if raw, getErr := i.orderbookStore.Get([]byte(obIncomeKeyPrefix + codehash)); getErr == nil {
		incomeRaw = string(raw)
	}
	if raw, getErr := i.orderbookStore.Get([]byte(obSpendKeyPrefix + codehash)); getErr == nil {
		spendRaw = string(raw)
	}
	return incomeRaw, spendRaw, nil
}

func mergeOrderbookUTXOs(codehash, confirmedIncome, confirmedSpend string, memIncome, memSpend map[string]string, includeSpent bool) []OrderbookUTXO {
	spends := make(map[string]string)
	for _, entry := range strings.Split(confirmedSpend, ",") {
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "@", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			continue
		}
		spends[parts[0]] = parts[1]
	}

	memSpendTS := make(map[string]int64)
	for k, spender := range memSpend {
		if spender == "" {
			continue
		}
		point, ts, ok := parseSwapMempoolIncomeKey(k)
		if !ok {
			continue
		}
		if _, confirmed := spends[point]; confirmed {
			continue
		}
		if prevTS, exists := memSpendTS[point]; !exists || ts >= prevTS {
			spends[point] = spender
			memSpendTS[point] = ts
		}
	}

	byPoint := make(map[string]OrderbookUTXO)
	for _, entry := range strings.Split(confirmedIncome, ",") {
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "@", 4)
		if len(parts) != 4 {
			continue
		}
		txid, vout, ok := parseOutpoint(parts[0])
		if !ok {
			continue
		}
		sats, _ := strconv.ParseUint(parts[1], 10, 64)
		height, _ := strconv.ParseInt(parts[2], 10, 64)
		byPoint[parts[0]] = OrderbookUTXO{
			TxID:      txid,
			Vout:      vout,
			Codehash:  codehash,
			Satoshis:  sats,
			ScriptHex: parts[3],
			Height:    height,
		}
	}

	for k, val := range memIncome {
		point, _, ok := parseSwapMempoolIncomeKey(k)
		if !ok {
			continue
		}
		if _, confirmed := byPoint[point]; confirmed {
			continue
		}
		txid, vout, ok := parseOutpoint(point)
		if !ok {
			continue
		}
		parts := strings.SplitN(val, "@", 2)
		if len(parts) != 2 {
			continue
		}
		sats, _ := strconv.ParseUint(parts[0], 10, 64)
		byPoint[point] = OrderbookUTXO{
			TxID:      txid,
			Vout:      vout,
			Codehash:  codehash,
			Satoshis:  sats,
			ScriptHex: parts[1],
			Mempool:   true,
		}
	}

	out := make([]OrderbookUTXO, 0, len(byPoint))
	for point, u := range byPoint {
		if spender, isSpent := spends[point]; isSpent {
			if !includeSpent {
				continue
			}
			s := spender
			u.SpentBy = &s
		}
		out = append(out, u)
	}
	return out
}

func parseOutpoint(point string) (txid string, vout int, ok bool) {
	colon := strings.LastIndexByte(point, ':')
	if colon <= 0 || colon >= len(point)-1 {
		return "", 0, false
	}
	v, err := strconv.Atoi(point[colon+1:])
	if err != nil || v < 0 {
		return "", 0, false
	}
	return point[:colon], v, true
}
