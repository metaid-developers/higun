package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/config"
)

// The /mvc/* and /swap/* endpoints implement the MVC swap data layer
// (docs/swap-pool-data-requirements.md). They are only meaningful on an MVC
// instance; on BTC/DOGE deployments they answer 400 instead of silently
// querying the wrong chain.
func (s *Server) requireMVC(c *gin.Context) bool {
	if config.GlobalConfig == nil || config.GlobalConfig.Chain != config.ChainMVC {
		c.JSON(http.StatusBadRequest, gin.H{"error": "this endpoint requires chain=mvc configuration"})
		return false
	}
	return true
}

// validTxID mirrors the txid validation of getTxDetail: lowercase 64-hex.
func validTxID(txid string) bool {
	if len(txid) != 64 {
		return false
	}
	for _, ch := range txid {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

type mvcBroadcastReq struct {
	Hex string `json:"hex"`
}

// getMvcRawTx implements R2: GET /mvc/tx/:txid/raw -> { txid, txHex, legacyTxid? }.
// Mempool (0-conf) transactions are queryable. Response txid is the node-form
// id the node accepted; when the tx is version >= 10 the pre-version-10
// legacy txid is returned alongside as legacyTxid.
func (s *Server) getMvcRawTx(c *gin.Context) {
	if !s.requireMVC(c) {
		return
	}
	txid := strings.ToLower(strings.TrimSpace(c.Param("txid")))
	if !validTxID(txid) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid txid"})
		return
	}
	// Test seam first: an injected fetcher stands in for the client entirely.
	fetch := s.getRawTxHexFn
	if fetch == nil {
		if s.bcClient == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "blockchain client not configured"})
			return
		}
		fetch = s.bcClient.GetRawTransactionHex
	}
	txHex, canonicalTxID, err := fetch(txid)
	if err != nil {
		if errors.Is(err, blockchain.ErrTransactionNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "transaction not found"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "raw transaction unavailable"})
		return
	}

	resp := gin.H{
		"txid":  canonicalTxID,
		"txHex": txHex,
	}
	if legacy := blockchain.LegacyTxIDFromHex(txHex); legacy != "" && legacy != canonicalTxID {
		resp["legacyTxid"] = legacy
	}
	c.JSON(http.StatusOK, resp)
}

// getMvcTxProof implements R1: GET /mvc/tx/:txid/proof -> TxMerkleProof.
// SPV proofs only exist for confirmed transactions; unconfirmed or unknown
// txids answer 404 (0-conf flows build from raw txs and fetch proofs after
// confirmation). The proof is bound to the node-form txid; legacyTxid is
// attached when the version-10 legacy form differs.
func (s *Server) getMvcTxProof(c *gin.Context) {
	if !s.requireMVC(c) {
		return
	}
	txid := strings.ToLower(strings.TrimSpace(c.Param("txid")))
	if !validTxID(txid) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid txid"})
		return
	}
	fetch := s.getTxProofFn
	if fetch == nil {
		if s.bcClient == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "blockchain client not configured"})
			return
		}
		fetch = s.bcClient.GetTxMerkleProof
	}
	proof, err := fetch(txid)
	if err != nil {
		if errors.Is(err, blockchain.ErrTransactionNotFound) || errors.Is(err, blockchain.ErrTxUnconfirmed) {
			c.JSON(http.StatusNotFound, gin.H{"error": "transaction not found or not confirmed"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "merkle proof unavailable"})
		return
	}
	c.JSON(http.StatusOK, proof)
}

// broadcastMvcTx implements R3: POST /mvc/broadcast {"hex": "<raw tx hex>"}
// -> {"txid": "...", "message": ""}. Success returns the node's txid (the
// node txid form); node-side rejection returns the node's error message. The
// BTC-only /btc/broadcast endpoint is intentionally not reused: request and
// response field names follow the open-api-mvc /tx/broadcast contract.
func (s *Server) broadcastMvcTx(c *gin.Context) {
	if !s.requireMVC(c) {
		return
	}
	var req mvcBroadcastReq
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Hex) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"txid": "", "message": "request parameter error: hex is required"})
		return
	}
	// Test seam first: an injected broadcaster stands in for the client entirely.
	broadcast := s.broadcastTxHexFn
	if broadcast == nil {
		if s.bcClient == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"txid": "", "message": "blockchain client not configured"})
			return
		}
		broadcast = s.bcClient.SendRawTransactionSkipVersionGuard
	}
	if err := blockchain.CheckMVCBroadcastVersion("/mvc/broadcast", req.Hex, config.GlobalConfig.MVCBroadcastVersionGuard); err != nil {
		c.JSON(http.StatusOK, gin.H{"txid": "", "message": err.Error()})
		return
	}
	txid, err := broadcast(req.Hex)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"txid": "", "message": err.Error()})
		return
	}

	resp := gin.H{
		"txid":    txid,
		"message": "",
	}
	if legacy := blockchain.LegacyTxIDFromHex(req.Hex); legacy != "" && legacy != txid {
		resp["legacyTxid"] = legacy
	}
	c.JSON(http.StatusOK, resp)
}
