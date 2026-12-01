package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/common"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/indexer"
	"github.com/metaid/utxo_indexer/inscription"
	"github.com/metaid/utxo_indexer/mempool"
	"github.com/metaid/utxo_indexer/storage"
	"github.com/metaid/utxo_indexer/wallet"
)

type Server struct {
	indexer     *indexer.UTXOIndexer
	Router      *gin.Engine
	mempoolMgr  *mempool.MempoolManager
	bcClient    *blockchain.Client
	metaStore   *storage.MetaStore
	stopCh      <-chan struct{}
	mempoolInit bool // Whether the mempool has been initialized

	startMempoolFn        func() error
	initializeMempoolFn   func()
	startMempoolCleanerFn func()
	rebuildMempoolFn      func() error
	getTxDetailFn         func(string) (*blockchain.TxDetail, error)
	// Swap data-layer injectable fetchers (MVC tx raw/broadcast, later proof
	// and the whitelisted-script UTXO index), mirroring getTxDetailFn's test seam.
	getRawTxHexFn    func(string) (string, string, error)
	broadcastTxHexFn func(string) (string, error)
	getTxProofFn     func(string) (*blockchain.TxMerkleProof, error)
	getSwapUTXOsFn       func(scripthash, txid string, includeSpent, includeMempool bool) ([]indexer.SwapUTXO, error)
	getOrderbookUTXOsFn  func(codehash, cursor string, limit int, includeSpent, includeMempool bool) (*indexer.OrderbookUTXOsPage, error)
	getOrderbookEventsFn func(afterSeq uint64, limit int) (*indexer.OrderbookEventsPage, error)
	walletGatewayEnabled bool

	httpSrvMu    sync.Mutex
	httpSrv      *http.Server
	apiServerCfg config.APIServerConfig

	inFlightRequests  atomic.Int64
	accessLogEnabled  atomic.Bool
	accessLogHashAddr atomic.Bool
	accessLogWriterMu sync.Mutex
	accessLogWriter   io.Writer
}

func NewServer(indexer *indexer.UTXOIndexer, metaStore *storage.MetaStore, stopCh <-chan struct{}) *Server {
	gin.SetMode(gin.ReleaseMode)
	gin.DefaultWriter = io.Discard
	server := &Server{
		indexer:     indexer,
		Router:      gin.Default(),
		mempoolInit: false,
		metaStore:   metaStore,
		stopCh:      stopCh,
	}

	server.Router.Use(server.accessLogMiddleware())
	server.setupRoutes()
	return server
}

// Set the mempool manager and blockchain client
func (s *Server) SetMempoolManager(mempoolMgr *mempool.MempoolManager, bcClient *blockchain.Client) {
	s.mempoolMgr = mempoolMgr
	s.bcClient = bcClient
	if mempoolMgr != nil {
		mempoolMgr.SetChainClient(bcClient)
		if s.indexer != nil {
			mempoolMgr.SetMutationHooks(
				s.indexer.InvalidateAddressQueryCache,
				s.indexer.InvalidateValidationOutPoint,
				func() {
					s.indexer.InvalidateAllAddressQueryCache()
					s.indexer.InvalidateAllValidationCache()
				},
			)
		}
	}
	if s.bcClient != nil && s.indexer != nil {
		s.bcClient.SetTxIDAliasResolver(s.indexer)
	}
}

func (s *Server) setupRoutes() {
	s.setupWebRoutes()
	s.Router.GET("/balance", s.getBalance)
	s.Router.GET("/utxos", s.getUTXOs)
	s.Router.GET("/utxos/spend", s.getSpendUTXOs)
	s.Router.GET("/utxo/db", s.getUtxoByTx)
	s.Router.POST("/btc/broadcast", s.broadcastTx)
	s.Router.POST("/tx/btc-utxo/check", s.checkUtxo)
	s.Router.POST("/utxo/check", s.checkUtxo)
	s.Router.GET("/mempool/utxos", s.getMempoolUTXOs)
	s.Router.GET("/cleanedHeight/get", s.getCleanedHeight)
	s.Router.GET("/utxos/history", s.getHistoryUTXOs)
	// Add API to start the mempool
	s.Router.GET("/mempool/start", s.startMempool)
	// Mempool rebuild API
	s.Router.GET("/mempool/rebuild", s.rebuildMempool)
	// Reindex blocks API
	s.Router.GET("/blocks/reindex", s.reindexBlocks)
	// Inscription carrier backfill API
	s.Router.GET("/carriers/backfill", s.startCarrierBackfill)
	s.Router.GET("/carriers/backfill/status", s.carrierBackfillStatus)
	// Rich list: addresses sorted by balance descending
	s.Router.GET("/rich-list", s.getRichList)
	s.Router.GET("/balance/patrol/status", s.getBalancePatrolStatus)
	s.Router.GET("/tx/:txid", s.getTxDetail)
	// MVC swap data layer (docs/swap-pool-data-requirements.md): R2 raw tx,
	// R3 broadcast, R1 SPV proof; the R4 whitelisted-script UTXO index
	// registers alongside these.
	s.Router.GET("/mvc/tx/:txid/raw", s.getMvcRawTx)
	s.Router.POST("/mvc/broadcast", s.broadcastMvcTx)
	s.Router.GET("/mvc/tx/:txid/proof", s.getMvcTxProof)
	s.Router.GET("/swap/utxos", s.getSwapUTXOs)
	// MVC Orderbook V2 contract-family UTXO index and monotonic event stream.
	s.Router.GET("/orderbook/utxos", s.getOrderbookUTXOs)
	s.Router.GET("/orderbook/events", s.getOrderbookEvents)
}

func (s *Server) EnableWalletGateway(cfg wallet.Config) error {
	if !cfg.Enabled {
		return nil
	}
	if s.walletGatewayEnabled {
		return fmt.Errorf("wallet gateway is already enabled")
	}
	service, err := wallet.NewGatewayService(cfg)
	if err != nil {
		return err
	}
	wallet.RegisterRoutes(s.Router, wallet.NewGateway(service))
	s.walletGatewayEnabled = true
	return nil
}

type broadcastTxReq struct {
	RawTx string `json:"rawTx"`
}

func (s *Server) broadcastTx(c *gin.Context) {
	var req broadcastTxReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"code": -2001, "msg": "request parameter error"})
		return
	}
	if s.bcClient == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": -2002, "msg": "blockchain client not configured"})
		return
	}

	txid, err := s.bcClient.SendRawTransaction(req.RawTx)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"code": -2003, "msg": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"code": 2000, "msg": txid})
}

func (s *Server) getTxDetail(c *gin.Context) {
	txid := strings.ToLower(strings.TrimSpace(c.Param("txid")))
	if len(txid) != 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid txid"})
		return
	}
	for _, ch := range txid {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid txid"})
			return
		}
	}

	fetch := s.getTxDetailFn
	if fetch == nil {
		if s.bcClient == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "blockchain client not configured"})
			return
		}
		fetch = s.bcClient.GetTransactionDetail
	}

	detail, err := fetch(txid)
	if err != nil {
		if errors.Is(err, blockchain.ErrTransactionNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "transaction not found"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "transaction detail unavailable"})
		return
	}
	c.JSON(http.StatusOK, detail)
}

func (s *Server) StartMempoolCore() error {
	if s.startMempoolFn == nil && (s.mempoolMgr == nil || s.bcClient == nil) {
		return fmt.Errorf("Mempool manager or blockchain client not configured")
	}
	if s.mempoolInit {
		return nil // Already started
	}

	log.Println("Starting ZMQ and mempool listener via API...")
	startFn := s.startMempoolFn
	if startFn == nil {
		startFn = s.mempoolMgr.Start
	}
	if err := startFn(); err != nil {
		return fmt.Errorf("Failed to start mempool: %w", err)
	}
	s.mempoolInit = true
	log.Println("Mempool manager started via API, listening for new transactions...")
	cleanerFn := s.startMempoolCleanerFn
	if cleanerFn == nil {
		cleanerFn = s.startMempoolCleaner
	}
	go cleanerFn()
	go s.startMempoolReconciler()

	// Initialize mempool data (load existing mempool transactions)
	go func() {
		log.Println("Starting to initialize mempool data...")
		if s.initializeMempoolFn != nil {
			s.initializeMempoolFn()
		} else {
			s.mempoolMgr.InitializeMempool(s.bcClient)
		}
		log.Println("Mempool data initialization complete")
	}()
	return nil
}

// Mempool cleaning goroutine
func (s *Server) startMempoolCleaner() {
	cleanInterval := 10 * time.Second
	for {
		select {
		case <-s.stopCh:
			return
		case <-time.After(cleanInterval):
			lastCleanHeight := 0
			lastCleanHeightBytes, err := s.metaStore.Get([]byte("last_mempool_clean_height"))
			if err == nil {
				lastCleanHeight, _ = strconv.Atoi(string(lastCleanHeightBytes))
			}
			lastIndexedHeight := 0
			lastIndexedHeightBytes, err := s.metaStore.Get([]byte("last_indexed_height"))
			if err == nil {
				lastIndexedHeight, _ = strconv.Atoi(string(lastIndexedHeightBytes))
			}
			if lastIndexedHeight > lastCleanHeight {
				log.Printf("Performing mempool cleaning from height %d to %d", lastCleanHeight+1, lastIndexedHeight)
				for height := lastCleanHeight + 1; height <= lastIndexedHeight; height++ {
					err := s.mempoolMgr.CleanByHeight(height, s.bcClient)
					if err != nil {
						log.Printf("Failed to clean height %d: %v", height, err)
					}
				}
				err := s.metaStore.Set([]byte("last_mempool_clean_height"), []byte(strconv.Itoa(lastIndexedHeight)))
				if err != nil {
					log.Printf("Failed to update last cleaned height: %v", err)
				}
			}
		}
	}
}

// startMempoolReconciler periodically drops mempool ledger entries whose
// transactions the node no longer holds. Block processing and CleanByHeight
// only retire entries on confirmation; evictions produce no event, so entries
// for evicted transactions would otherwise sit on address ledgers forever and
// drag /balance away from reality (stuck negative unconfirmed balance).
func (s *Server) startMempoolReconciler() {
	reconcileInterval := 10 * time.Minute
	// Silent mempool evictions (RBF replacement, mempoolexpiry, node
	// restart) leave phantom unconfirmed rows until this sweep runs; a
	// one-hour wrongness window on /balance was too long — 10 minutes
	// balances freshness against the sweep's abort-on-fetch-failure safety.
	staleAfter := 10 * time.Minute
	for {
		select {
		case <-s.stopCh:
			return
		case <-time.After(reconcileInterval):
			removed, err := s.mempoolMgr.ReconcileStaleEntries(s.bcClient, staleAfter)
			if err != nil {
				log.Printf("Mempool stale-entry reconciliation failed: %v", err)
				continue
			}
			if removed > 0 {
				log.Printf("Mempool reconciler removed %d stale entries", removed)
			}
		}
	}
}

// restartMempoolCore rebuilds the mempool as a clean restart: stop the old
// ZMQ clients, wipe and rebuild mempool_income/mempool_spend, start ZMQ
// listening again and re-ingest the node's current mempool. Unlike
// StartMempoolCore it does not skip when the mempool is already running, and
// it never starts a second mempool cleaner goroutine.
func (s *Server) restartMempoolCore() error {
	if s.rebuildMempoolFn == nil && (s.mempoolMgr == nil || s.bcClient == nil) {
		return fmt.Errorf("Mempool manager or blockchain client not configured")
	}

	// Stop old ZMQ clients, wipe and rebuild the mempool databases, and
	// create fresh ZMQ clients (not yet listening).
	rebuildFn := s.rebuildMempoolFn
	if rebuildFn == nil {
		rebuildFn = s.mempoolMgr.RebuildMempool
	}
	if err := rebuildFn(); err != nil {
		return fmt.Errorf("Failed to rebuild mempool: %w", err)
	}

	// Start ZMQ listening with the fresh clients.
	log.Println("Starting ZMQ and mempool listener via API...")
	startFn := s.startMempoolFn
	if startFn == nil {
		startFn = s.mempoolMgr.Start
	}
	if err := startFn(); err != nil {
		return fmt.Errorf("Failed to start mempool: %w", err)
	}
	log.Println("Mempool manager started via API, listening for new transactions...")

	// Keep exactly one cleaner goroutine even if the rebuild happens before
	// the initial start.
	if !s.mempoolInit {
		s.mempoolInit = true
		cleanerFn := s.startMempoolCleanerFn
		if cleanerFn == nil {
			cleanerFn = s.startMempoolCleaner
		}
		go cleanerFn()
		go s.startMempoolReconciler()
	}

	// Re-ingest the node's current mempool synchronously, so the API only
	// reports success once local state matches the node again.
	log.Println("Starting to initialize mempool data...")
	if s.initializeMempoolFn != nil {
		s.initializeMempoolFn()
	} else if err := s.mempoolMgr.InitializeMempoolSync(s.bcClient); err != nil {
		return fmt.Errorf("Failed to initialize mempool: %w", err)
	}
	log.Println("Mempool data initialization complete")
	return nil
}

// Start mempool API
func (s *Server) startMempool(c *gin.Context) {
	err := s.StartMempoolCore()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "Mempool started successfully",
		"status":  "running",
	})

}
func (s *Server) RebuildMempool() error {
	if s.mempoolMgr == nil {
		return fmt.Errorf("mempool manager not initialized")
	}
	return s.mempoolMgr.RebuildMempool()
}

// Rebuild mempool API
func (s *Server) rebuildMempool(c *gin.Context) {
	if err := s.restartMempoolCore(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "Mempool rebuilt successfully",
		"status":  "running",
	})
}

// getBalancePatrolStatus surfaces the balance patrol's latest run (drift
// found, samples, counters). Empty JSON when the patrol is disabled.
func (s *Server) getBalancePatrolStatus(c *gin.Context) {
	p := s.indexer.GetBalancePatrol()
	if p == nil {
		c.JSON(http.StatusOK, gin.H{
			"enabled": false,
			"reason":  "balance patrol disabled: set balance_patrol_enabled and ensure the node resolver is configured",
		})
		return
	}
	c.Data(http.StatusOK, "application/json", p.MarshalStatus())
}

// authorizeAdmin gates destructive admin endpoints. reindexBlocks can wipe
// the confirmed history stores (address/spend/balance/rank) with
// ?reset=true, so it must never be callable by anyone who can reach the API
// port. With admin_token unset in config the endpoint is disabled entirely;
// with it set, the request must carry a matching X-Admin-Token header
// (constant-time comparison).
func (s *Server) authorizeAdmin(c *gin.Context) bool {
	token := ""
	if config.GlobalConfig != nil {
		token = strings.TrimSpace(config.GlobalConfig.AdminToken)
	}
	if token == "" {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "admin endpoint disabled: set admin_token in config.yaml to enable",
		})
		return false
	}
	provided := c.GetHeader("X-Admin-Token")
	if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "invalid or missing X-Admin-Token header",
		})
		return false
	}
	return true
}

// reindexBlocks reindexes blocks in the specified range
func (s *Server) reindexBlocks(c *gin.Context) {
	if !s.authorizeAdmin(c) {
		return
	}
	// Check if blockchain client is configured
	if s.bcClient == nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Blockchain client not configured",
		})
		return
	}

	// Parse request parameters
	startHeightStr := c.Query("start")
	endHeightStr := c.Query("end")
	resetHistory := parseBoolQuery(c.Query("reset"))

	if startHeightStr == "" || endHeightStr == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "start and end parameters are required",
		})
		return
	}

	startHeight, err := strconv.Atoi(startHeightStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "start parameter must be a valid integer",
		})
		return
	}

	endHeight, err := strconv.Atoi(endHeightStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "end parameter must be a valid integer",
		})
		return
	}

	// Validate height range
	if startHeight < 0 || endHeight < startHeight {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "invalid height range, start must be greater than or equal to 0, end must be greater than or equal to start",
		})
		return
	}

	// Check current latest block height
	currentHeight, err := s.bcClient.GetBlockCount()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to get current block height: " + err.Error(),
		})
		return
	}

	if endHeight > currentHeight {
		endHeight = currentHeight
	}
	if !s.indexer.BeginReindex() {
		c.JSON(http.StatusConflict, gin.H{
			"success": false,
			"error":   "reindex is already running",
		})
		return
	}

	// Return response immediately, start reindexing in background
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": fmt.Sprintf("Starting to reindex blocks, range from %d to %d", startHeight, endHeight),
		"reset":   resetHistory,
	})

	// Start reindexing process in background
	go func() {
		defer s.indexer.EndReindex()
		log.Printf("Starting to reindex blocks, range from %d to %d", startHeight, endHeight)
		if resetHistory {
			log.Printf("Resetting confirmed UTXO history stores before reindex, range from %d to %d", startHeight, endHeight)
			if err := s.indexer.ResetConfirmedHistoryForReindex(); err != nil {
				log.Printf("Failed to reset confirmed UTXO history stores before reindex: %v", err)
				return
			}
			log.Printf("Confirmed UTXO history stores reset complete")
		}

		// Set progress bar
		blocksToProcess := endHeight - startHeight + 1
		//s.indexer.InitProgressBar(endHeight, startHeight-1)

		// Process each block
		for height := startHeight; height <= endHeight; height++ {
			// Use shared block processing function
			// For manual API reindexing, assume current height is the target height
			if err := s.bcClient.ProcessBlock(s.indexer, height, false, height, true); err != nil {
				log.Printf("Failed to process block at height %d: %v", height, err)
				continue // Continue processing next block instead of terminating entire reindexing process
			}
		}

		log.Printf("Reindexing completed, processed %d blocks, from height %d to %d", blocksToProcess, startHeight, endHeight)
	}()
}

func parseBoolQuery(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func (s *Server) getRichList(c *gin.Context) {
	pageStr := c.DefaultQuery("page", "1")
	pageSizeStr := c.Query("page_size")
	limitStr := c.Query("limit")
	dustStr := c.DefaultQuery("dust_threshold", "0")

	if limitStr != "" {
		pageSizeStr = limitStr
	}
	if pageSizeStr == "" {
		pageSizeStr = "100"
	}

	page, err := strconv.Atoi(pageStr)
	if err != nil || page < 1 {
		page = 1
	}
	pageSize, err := strconv.Atoi(pageSizeStr)
	if err != nil || pageSize < 1 {
		pageSize = 100
	}
	if pageSize > 100 {
		pageSize = 100
	}
	dustThreshold, err := strconv.ParseInt(dustStr, 10, 64)
	if err != nil || dustThreshold < 0 {
		dustThreshold = 0
	}

	list, total, err := s.indexer.GetRichList(page, pageSize, dustThreshold)
	if err != nil {
		if errors.Is(err, indexer.ErrRichListCacheNotReady) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"total":     total,
		"page":      page,
		"page_size": pageSize,
		"list":      list,
	})
}

func (s *Server) writeAddressQueryError(c *gin.Context, err error) {
	if errors.Is(err, indexer.ErrHeavyQueryBusy) {
		retryAfter := 2
		if config.GlobalConfig != nil && config.GlobalConfig.AddressQuery.RetryAfterSeconds > 0 {
			retryAfter = config.GlobalConfig.AddressQuery.RetryAfterSeconds
		}
		c.Header("Retry-After", strconv.Itoa(retryAfter))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		return
	}
	if errors.Is(err, context.Canceled) {
		c.AbortWithStatus(499)
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
}

func (s *Server) getBalance(c *gin.Context) {
	address := c.Query("address")
	if address == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "address parameter is required"})
		return
	}
	dustThresholdStr := c.DefaultQuery("unsafeValue", "600")
	dustThreshold, err := strconv.ParseInt(dustThresholdStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsafeValue parameter must be a valid integer"})
		return
	}
	balance, meta, err := s.indexer.GetBalanceWithMeta(c.Request.Context(), address, dustThreshold)
	recordAddressQueryAccessMeta(c, meta, int(balance.UTXOCount))
	if err != nil {
		s.writeAddressQueryError(c, err)
		return
	}

	c.JSON(http.StatusOK, balance)
}

func (s *Server) getUTXOs(c *gin.Context) {
	address := c.Query("address")
	if address == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "address parameter is required"})
		return
	}

	utxos, meta, err := s.indexer.GetUTXOsWithMeta(c.Request.Context(), address)
	recordAddressQueryAccessMeta(c, meta, len(utxos))
	if err != nil {
		s.writeAddressQueryError(c, err)
		return
	}
	if meta.ValidationSkipped > 0 {
		c.Header("X-UTXO-Validation-Truncated", "true")
		c.Header("X-UTXO-Validation-Skipped", strconv.Itoa(meta.ValidationSkipped))
		c.Header("X-UTXO-Validation-Checked", strconv.Itoa(meta.ValidationChecked))
	}

	c.JSON(http.StatusOK, gin.H{
		"address": address,
		"utxos":   utxos,
		"count":   len(utxos),
	})
}
func (s *Server) getSpendUTXOs(c *gin.Context) {
	address := c.Query("address")
	if address == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "address parameter is required"})
		return
	}

	utxos, meta, err := s.indexer.GetSpendUTXOsWithMeta(c.Request.Context(), address)
	recordAddressQueryAccessMeta(c, meta, len(utxos))
	if err != nil {
		s.writeAddressQueryError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"address": address,
		"utxos":   utxos,
		"count":   len(utxos),
	})
}
func (s *Server) getUtxoByTx(c *gin.Context) {
	tx := c.Query("tx")
	if tx == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tx parameter is required"})
		return
	}

	utxos, err := s.indexer.GetDbUtxoByTx(tx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"utxos": string(utxos),
	})
}
func (s *Server) getCleanedHeight(c *gin.Context) {
	dbHeight, err := s.metaStore.Get([]byte("last_mempool_clean_height"))
	if err != nil {
		dbHeight = []byte("0")
	}
	c.JSON(http.StatusOK, gin.H{
		"CleanedHeight": indexer.CleanedHeight,
		"dbHeight":      string(dbHeight),
	})
}
func (s *Server) getMempoolUTXOs(c *gin.Context) {
	address := c.Query("address")
	if address == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "address parameter is required"})
		return
	}

	imcome, spend, err := s.indexer.GetMempoolUTXOs(address)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"address": address,
		"imcome":  imcome,
		"spend":   spend,
		"count":   len(imcome) + len(spend),
	})
}

// ConfigureHTTPServer sets HTTP timeout, graceful shutdown, and access-log
// options from config. Must be called before Start.
func (s *Server) ConfigureHTTPServer(cfg config.APIServerConfig) {
	s.httpSrvMu.Lock()
	s.apiServerCfg = cfg
	s.httpSrvMu.Unlock()
	s.accessLogEnabled.Store(cfg.AccessLogEnabled)
	s.accessLogHashAddr.Store(cfg.AccessLogHashAddress)
}

func (s *Server) buildHTTPServer(addr string) *http.Server {
	s.httpSrvMu.Lock()
	cfg := s.apiServerCfg
	s.httpSrvMu.Unlock()

	srv := &http.Server{
		Addr:    addr,
		Handler: s.Router,
	}
	if cfg.ReadHeaderTimeoutSeconds > 0 {
		srv.ReadHeaderTimeout = time.Duration(cfg.ReadHeaderTimeoutSeconds) * time.Second
	}
	if cfg.ReadTimeoutSeconds > 0 {
		srv.ReadTimeout = time.Duration(cfg.ReadTimeoutSeconds) * time.Second
	}
	if cfg.WriteTimeoutSeconds > 0 {
		srv.WriteTimeout = time.Duration(cfg.WriteTimeoutSeconds) * time.Second
	}
	if cfg.IdleTimeoutSeconds > 0 {
		srv.IdleTimeout = time.Duration(cfg.IdleTimeoutSeconds) * time.Second
	}
	return srv
}

func (s *Server) Start(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", addr, err)
		return err
	}
	return s.StartWithListener(ln)
}

// StartWithListener serves HTTP on an existing net.Listener and stores the
// *http.Server so Shutdown can drain in-flight requests cleanly before Pebble
// stores close.
func (s *Server) StartWithListener(ln net.Listener) error {
	srv := s.buildHTTPServer(ln.Addr().String())
	s.httpSrvMu.Lock()
	s.httpSrv = srv
	s.httpSrvMu.Unlock()

	err := srv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("HTTP server exited with error: %v", err)
		return err
	}
	return nil
}

// Shutdown stops accepting new connections and waits for in-flight HTTP
// requests to complete until ctx expires. Safe to call if Start was never run.
func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.httpSrvMu.Lock()
	srv := s.httpSrv
	s.httpSrvMu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

func (s *Server) getHistoryUTXOs(c *gin.Context) {
	address := c.Query("address")
	if address == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "address parameter is required"})
		return
	}
	page := c.DefaultQuery("page", "1")
	limit := c.DefaultQuery("limit", "10")
	confirmedOnly := c.DefaultQuery("confirmedOnly", "false")
	sortOrder := c.DefaultQuery("sort", "desc")
	utxos, total, meta, err := s.indexer.GetHistoryUTXOsWithMeta(c.Request.Context(), address, page, limit, confirmedOnly, sortOrder)
	recordAddressQueryAccessMeta(c, meta, len(utxos))
	if err != nil {
		s.writeAddressQueryError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"address": address,
		"list":    utxos,
		"count":   len(utxos),
		"total":   total,
	})
}

// checkUtxo checks if UTXO is spent
func (s *Server) checkUtxo(c *gin.Context) {
	var req common.CheckUtxoReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"code": -2001, "msg": "request parameter error"})
		return
	}

	// 1. Parse OutPoints, build query txhash list and request mapping
	var txList []string
	var reqMap = make(map[string]struct{})
	for _, outPoint := range req.OutPoints {
		arr := strings.Split(outPoint, ":")
		if len(arr) < 2 {
			continue
		}
		txList = append(txList, arr[0])
		reqMap[outPoint] = struct{}{}
	}

	// 2. Batch query transaction UTXO data, build address mapping
	addressMap := make(map[string]string)
	for _, txHash := range txList {
		utxoData, err := s.indexer.GetDbUtxoByTx(txHash)
		if err == nil && len(utxoData) > 0 {
			addressMap[txHash] = string(utxoData)
		}
	}

	// 3. Extract address list from UTXO data
	var tmpMap = make(map[string]struct{})
	for _, outPoint := range req.OutPoints {
		arr := strings.Split(outPoint, ":")
		if len(arr) < 2 {
			continue
		}
		idx, _ := strconv.Atoi(arr[1])
		if v, ok := addressMap[arr[0]]; ok {
			// Row entries may carry explicit vouts; resolve by vout when present.
			if address, ok := storage.ExtractAddressFromUtxoRow([]byte(v), idx); ok && address != "" {
				tmpMap[address] = struct{}{}
			}
		}
	}

	var addressList []string
	for address := range tmpMap {
		addressList = append(addressList, address)
	}

	// 4. Batch query income and spend UTXOs for addresses
	txInfoMap := make(map[string]common.UtxoInfo)
	spendTxMap := make(map[string]common.UtxoInfo)

	for _, address := range addressList {
		// Query income UTXOs for address
		incomeData, _, err := s.indexer.GetIncomeStore().GetWithShard([]byte(address))
		if err == nil && len(incomeData) > 0 {
			// addressStore format: txhash@index@value@timestamp,txhash@index@value@timestamp
			// Note: data may start with comma, need to filter empty strings
			dataStr := strings.TrimPrefix(string(incomeData), ",")
			for _, income := range strings.Split(dataStr, ",") {
				if income == "" {
					continue
				}
				parts := strings.Split(income, "@")
				if len(parts) < 3 {
					continue
				}
				// Build txPoint: txhash:index
				txPoint := parts[0] + ":" + parts[1]
				if _, ok := reqMap[txPoint]; ok {
					value, _ := strconv.ParseInt(parts[2], 10, 64)
					timestamp := int64(0)
					if len(parts) >= 4 {
						timestamp, _ = strconv.ParseInt(parts[3], 10, 64)
					}
					txInfoMap[txPoint] = common.UtxoInfo{
						IsExist:     true,
						Date:        timestamp,
						Value:       value,
						TxConfirm:   true,
						Where:       "block",
						Address:     address,
						SpendStatus: "unspent",
					}
				}
			}
		}

		// Query spend UTXOs for address
		spendData, _, err := s.indexer.GetSpendStore().GetWithShard([]byte(address))
		if err == nil && len(spendData) > 0 {
			// spendStore format: txhash:index@timestamp@spendTxHash,txhash:index@timestamp@spendTxHash
			// Note: data may start with comma, need to filter empty strings
			dataStr := strings.TrimPrefix(string(spendData), ",")
			for _, spend := range strings.Split(dataStr, ",") {
				if spend == "" {
					continue
				}
				parts := strings.Split(spend, "@")
				if len(parts) < 1 {
					continue
				}
				txPoint := parts[0]
				if _, ok := reqMap[txPoint]; ok {
					timestamp := int64(0)
					spendTxHash := ""
					if len(parts) >= 2 {
						timestamp, _ = strconv.ParseInt(parts[1], 10, 64)
					}
					if len(parts) >= 3 {
						spendTxHash = parts[2]
					}
					spendTxMap[txPoint] = common.UtxoInfo{
						Date:    timestamp,
						Address: address,
						Where:   "block",
						SpendInfo: common.UtxoSpendInfo{
							SpendTx: spendTxHash,
							Date:    timestamp,
							Where:   "block",
							Address: address,
						},
					}
				}
			}
		}
	}

	// 5. Assemble results
	utxoInfoMap := make(map[string]common.UtxoInfo)
	for _, outPoint := range req.OutPoints {
		utxoInfo := common.UtxoInfo{
			SpendStatus: "unspent",
		}

		// Check if exists in blockchain
		if v, ok := txInfoMap[outPoint]; ok {
			utxoInfo = v
		} else {
			// If not found in addressStore, check mempool or utxoStore
			arr := strings.Split(outPoint, ":")
			if len(arr) >= 2 {
				index, _ := strconv.Atoi(arr[1])
				// Get from utxoStore
				if utxoData, ok := addressMap[arr[0]]; ok {
					// utxoStore data may start with comma, need to remove first
					dataStr := strings.TrimPrefix(utxoData, ",")
					ls := strings.Split(dataStr, ",")
					if len(ls) > index {
						parts := strings.Split(ls[index], "@")
						if len(parts) >= 2 {
							utxoInfo.IsExist = true
							utxoInfo.Value, _ = strconv.ParseInt(parts[1], 10, 64)
							utxoInfo.Address = parts[0]
							if len(parts) >= 3 {
								utxoInfo.Date, _ = strconv.ParseInt(parts[2], 10, 64)
							}
							// Check if in mempool
							if s.mempoolMgr != nil {
								prefix := parts[0] + "_" + outPoint
								results, err := s.mempoolMgr.MempoolIncomeDB.GetByPrefix(prefix)
								if err == nil && len(results) > 0 {
									utxoInfo.Where = "mempool"
									utxoInfo.TxConfirm = false
								} else {
									utxoInfo.Where = "block"
									utxoInfo.TxConfirm = true
								}
							} else {
								utxoInfo.Where = "block"
								utxoInfo.TxConfirm = true
							}
						}
					}
				}
			}
		}

		// Check spend status
		spendInfo := common.UtxoSpendInfo{}
		if v, ok := spendTxMap[outPoint]; ok {
			utxoInfo.SpendStatus = "spend"
			spendInfo = v.SpendInfo
		} else if s.mempoolMgr != nil && utxoInfo.Address != "" {
			// Check spend in mempool
			// Build query key: address_txhash:index
			prefix := utxoInfo.Address + "_" + outPoint
			results, err := s.mempoolMgr.MempoolSpendDB.GetByPrefix(prefix)
			if err == nil && len(results) > 0 {
				// Found spend record, value is spending txhash
				for _, spendTxHash := range results {
					spendInfo.SpendTx = string(spendTxHash)
					utxoInfo.SpendStatus = "spend"
					spendInfo.Where = "mempool"
					break
				}
			}
		}

		if utxoInfo.IsExist && utxoInfo.TxConfirm && utxoInfo.SpendStatus == "unspent" {
			unspent, err := s.isConfirmedOutPointUnspent(outPoint, utxoInfo.Address, utxoInfo.Value)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"code": -2004, "msg": err.Error()})
				return
			}
			if !unspent {
				utxoInfo.SpendStatus = "spend"
				spendInfo.Where = "block"
				spendInfo.Address = utxoInfo.Address
			}
		}

		utxoInfo.SpendInfo = spendInfo
		utxoInfoMap[outPoint] = utxoInfo
	}

	// Attach inscription carrier marks for the queried outpoints.
	if carriers := s.indexer.GetCarrierEntries(req.OutPoints); len(carriers) > 0 {
		for outPoint, entries := range carriers {
			utxoInfo, ok := utxoInfoMap[outPoint]
			if !ok {
				continue
			}
			utxoInfo.InscriptionIds, utxoInfo.InscriptionTypes = inscription.EntriesToFields(entries)
			utxoInfo.IsInscriptionCarrier = true
			utxoInfoMap[outPoint] = utxoInfo
		}
	}

	c.JSON(http.StatusOK, gin.H{"code": 2000, "msg": "ok", "data": utxoInfoMap})
}

// startCarrierBackfill triggers the historical inscription carrier backfill
// walk (GET, like the other ops endpoints). Optional params:
//   - start: first height when no recorded progress exists (default 767430,
//     the first ordinal inscription)
//   - reset=true: clear recorded progress before starting
func (s *Server) startCarrierBackfill(c *gin.Context) {
	if parseBoolQuery(c.Query("reset")) {
		if err := s.indexer.ResetCarrierBackfill(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
			return
		}
	}
	startHeight, err := strconv.ParseInt(c.Query("start"), 10, 64)
	if err != nil {
		startHeight = 0 // resolveBackfillStart picks the default
	}
	started, err := s.indexer.StartCarrierBackfill(startHeight)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
		return
	}
	running, progress, lastIndexed := s.indexer.CarrierBackfillStatus()
	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"started":     started,
		"running":     running,
		"progress":    progress,
		"lastIndexed": lastIndexed,
	})
}

// carrierBackfillStatus reports backfill progress.
func (s *Server) carrierBackfillStatus(c *gin.Context) {
	running, progress, lastIndexed := s.indexer.CarrierBackfillStatus()
	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"running":     running,
		"progress":    progress,
		"lastIndexed": lastIndexed,
	})
}

func (s *Server) isConfirmedOutPointUnspent(outPoint string, address string, amount int64) (bool, error) {
	if s == nil || s.indexer == nil {
		return true, nil
	}
	arr := strings.Split(outPoint, ":")
	if len(arr) < 2 {
		return true, nil
	}
	vout, err := strconv.ParseUint(arr[1], 10, 32)
	if err != nil {
		return false, fmt.Errorf("parse confirmed outpoint %s: %w", outPoint, err)
	}
	if amount < 0 {
		return false, fmt.Errorf("invalid negative amount for confirmed outpoint %s: %d", outPoint, amount)
	}
	return s.indexer.ValidateConfirmedUTXO(arr[0], uint32(vout), address, uint64(amount))
}
