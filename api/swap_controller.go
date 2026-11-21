package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/indexer"
)

// getSwapUTXOs implements R4a: GET /swap/utxos for whitelisted (contract)
// locking scripts, confirmed + mempool views with two-level spend tracking.
//
//	GET /swap/utxos?scripthash=<sha256hex>&spent=false&includeMempool=1
//	GET /swap/utxos?scripthash=<sha256hex>&txid=<txid>
//	GET /swap/utxos?txid=<txid>&includeMempool=1   // resolve scripthashes from the point map
//
// spent=false (default) returns only rows with no spend record at either
// level; spent=true includes spent rows with spentBy set. Confirmed rows
// carry height; mempool rows carry "mempool":true. Response is the bare
// array the requirement contract specifies.
func (s *Server) getSwapUTXOs(c *gin.Context) {
	if !s.requireMVC(c) {
		return
	}
	scripthash := strings.ToLower(strings.TrimSpace(c.Query("scripthash")))
	txid := strings.ToLower(strings.TrimSpace(c.Query("txid")))
	includeSpent := parseBoolQuery(c.Query("spent"))
	includeMempool := parseBoolQuery(c.Query("includeMempool"))
	if scripthash == "" && txid == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "scripthash or txid parameter is required"})
		return
	}
	if txid != "" && !validTxID(txid) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid txid"})
		return
	}

	fetch := s.getSwapUTXOsFn
	if fetch == nil {
		if s.indexer == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "indexer not configured"})
			return
		}
		fetch = s.indexer.GetSwapUTXOs
	}
	utxos, err := fetch(scripthash, txid, includeSpent, includeMempool)
	if err != nil {
		if errors.Is(err, indexer.ErrSwapIndexDisabled) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if utxos == nil {
		utxos = []indexer.SwapUTXO{}
	}
	c.JSON(http.StatusOK, utxos)
}
