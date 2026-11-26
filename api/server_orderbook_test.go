package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/indexer"
)

func TestGetOrderbookUTXOsEnvelope(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	codehash := strings.Repeat("a", 40)
	server.getOrderbookUTXOsFn = func(ch, cursor string, limit int, includeSpent, includeMempool bool) (*indexer.OrderbookUTXOsPage, error) {
		if ch != codehash || cursor != "prev:0" || limit != 50 || !includeSpent || !includeMempool {
			t.Fatalf("unexpected args: ch=%s cursor=%s limit=%d spent=%v mempool=%v", ch, cursor, limit, includeSpent, includeMempool)
		}
		return &indexer.OrderbookUTXOsPage{
			Seq:        42,
			NextCursor: "tx1:0",
			Items: []indexer.OrderbookUTXO{
				{
					TxID:      "tx1",
					Vout:      0,
					Codehash:  ch,
					Satoshis:  546,
					ScriptHex: "5152",
					Mempool:   true,
				},
			},
		}, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/orderbook/utxos?codehash="+strings.ToUpper(codehash)+"&cursor=prev:0&limit=50&spent=true&includeMempool=1", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got indexer.OrderbookUTXOsPage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Seq != 42 || got.NextCursor != "tx1:0" || len(got.Items) != 1 || got.Items[0].TxID != "tx1" {
		t.Fatalf("unexpected payload: %+v", got)
	}
}

func TestGetOrderbookUTXOsValidation(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getOrderbookUTXOsFn = func(ch, cursor string, limit int, includeSpent, includeMempool bool) (*indexer.OrderbookUTXOsPage, error) {
		return nil, indexer.ErrOrderbookIndexDisabled
	}

	// Missing / invalid codehash -> 400.
	for _, url := range []string{"/orderbook/utxos", "/orderbook/utxos?codehash=short", "/orderbook/utxos?codehash=" + strings.Repeat("a", 40) + "&limit=0"} {
		rec := httptest.NewRecorder()
		server.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", url, rec.Code)
		}
	}

	// Disabled index -> 400 with helpful error.
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orderbook/utxos?codehash="+strings.Repeat("a", 40), nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "orderbook index disabled") {
		t.Fatalf("disabled response = %d %s", rec.Code, rec.Body.String())
	}
}

func TestGetOrderbookEventsEndpoint(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getOrderbookEventsFn = func(afterSeq uint64, limit int) (*indexer.OrderbookEventsPage, error) {
		if afterSeq != 10 || limit != 200 {
			t.Fatalf("unexpected args: afterSeq=%d limit=%d", afterSeq, limit)
		}
		return &indexer.OrderbookEventsPage{
			LatestSeq:     12,
			ResetRequired: false,
			Events: []indexer.OrderbookEvent{
				{Seq: 11, Type: "created", Codehash: strings.Repeat("a", 40), TxID: "tx11", Vout: 0, Mempool: true},
				{Seq: 12, Type: "spent", Codehash: strings.Repeat("a", 40), TxID: "tx11", Vout: 0, SpentBy: "tx12", Mempool: true},
			},
		}, nil
	}

	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orderbook/events?afterSeq=10&limit=200", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got indexer.OrderbookEventsPage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.LatestSeq != 12 || got.ResetRequired || len(got.Events) != 2 || got.Events[1].SpentBy != "tx12" {
		t.Fatalf("unexpected events payload: %+v", got)
	}

	// Bad afterSeq -> 400.
	recBad := httptest.NewRecorder()
	server.Router.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/orderbook/events?afterSeq=abc", nil))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("bad afterSeq status = %d, want 400", recBad.Code)
	}
}
