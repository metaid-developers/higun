package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/indexer"
)

// getOrderbookUTXOs serves paginated contract-family UTXOs (confirmed + mempool)
// along with the snapshot event cursor seq:
//
//	GET /orderbook/utxos?codehash=<40hex>&spent=false&includeMempool=1&cursor=<txid:vout>&limit=500
func (s *Server) getOrderbookUTXOs(c *gin.Context) {
	if !s.requireMVC(c) {
		return
	}
	codehash := strings.ToLower(strings.TrimSpace(c.Query("codehash")))
	if len(codehash) != 40 || !isHexString(codehash) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid 40-hex codehash parameter is required"})
		return
	}
	includeSpent := parseBoolQuery(c.Query("spent"))
	includeMempool := true
	if raw := strings.TrimSpace(c.Query("includeMempool")); raw != "" {
		includeMempool = parseBoolQuery(raw)
	}
	cursor := strings.TrimSpace(c.Query("cursor"))
	limit := 500
	if rawLimit := strings.TrimSpace(c.Query("limit")); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit parameter"})
			return
		}
		limit = v
	}

	fetch := s.getOrderbookUTXOsFn
	if fetch == nil {
		if s.indexer == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "indexer not configured"})
			return
		}
		fetch = s.indexer.GetOrderbookUTXOs
	}
	page, err := fetch(codehash, cursor, limit, includeSpent, includeMempool)
	if err != nil {
		if errors.Is(err, indexer.ErrOrderbookIndexDisabled) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if page == nil {
		page = &indexer.OrderbookUTXOsPage{Items: []indexer.OrderbookUTXO{}}
	}
	if page.Items == nil {
		page.Items = []indexer.OrderbookUTXO{}
	}
	c.JSON(http.StatusOK, page)
}

// getOrderbookEvents serves the monotonic incremental orderbook event stream:
//
//	GET /orderbook/events?afterSeq=<uint64>&limit=500
func (s *Server) getOrderbookEvents(c *gin.Context) {
	if !s.requireMVC(c) {
		return
	}
	var afterSeq uint64
	if rawSeq := strings.TrimSpace(c.Query("afterSeq")); rawSeq != "" {
		v, err := strconv.ParseUint(rawSeq, 10, 64)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid afterSeq parameter"})
			return
		}
		afterSeq = v
	}
	limit := 500
	if rawLimit := strings.TrimSpace(c.Query("limit")); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit parameter"})
			return
		}
		limit = v
	}

	fetch := s.getOrderbookEventsFn
	if fetch == nil {
		if s.indexer == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "indexer not configured"})
			return
		}
		fetch = s.indexer.GetOrderbookEvents
	}
	page, err := fetch(afterSeq, limit)
	if err != nil {
		if errors.Is(err, indexer.ErrOrderbookIndexDisabled) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if page == nil {
		page = &indexer.OrderbookEventsPage{Events: []indexer.OrderbookEvent{}}
	}
	if page.Events == nil {
		page.Events = []indexer.OrderbookEvent{}
	}
	c.JSON(http.StatusOK, page)
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}
