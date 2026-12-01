package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/indexer"
)

const (
	ctxKeyAddressQueryMeta = "higun.address_query_meta"
	ctxKeyAddressQueryRows = "higun.address_query_result_count"
)

type accessLogEntry struct {
	Timestamp           string `json:"ts"`
	Method              string `json:"method"`
	Route               string `json:"route"`
	Status              int    `json:"status"`
	DurationMS          int64  `json:"duration_ms"`
	InFlight            int64  `json:"in_flight"`
	ClientIP            string `json:"client_ip"`
	Address             string `json:"address,omitempty"`
	RowBytes            int    `json:"row_bytes,omitempty"`
	ResultCount         int    `json:"result_count,omitempty"`
	Heavy               bool   `json:"heavy,omitempty"`
	CacheHit            bool   `json:"cache_hit,omitempty"`
	Coalesced           bool   `json:"coalesced,omitempty"`
	ValidationChecked   int    `json:"val_checked,omitempty"`
	ValidationCacheHits int    `json:"val_cache_hits,omitempty"`
	ValidationSkipped   int    `json:"val_skipped,omitempty"`
}

func recordAddressQueryAccessMeta(c *gin.Context, meta indexer.AddressQueryMeta, resultCount int) {
	if c == nil {
		return
	}
	c.Set(ctxKeyAddressQueryMeta, meta)
	c.Set(ctxKeyAddressQueryRows, resultCount)
}

func formatLogAddress(raw string, hash bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !hash {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func (s *Server) accessLogMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		curInFlight := s.inFlightRequests.Add(1)
		defer s.inFlightRequests.Add(-1)

		if !s.accessLogEnabled.Load() {
			c.Next()
			return
		}

		start := time.Now()
		c.Next()
		elapsed := time.Since(start)

		route := c.FullPath()
		if route == "" {
			route = c.Request.URL.Path
		}
		entry := accessLogEntry{
			Timestamp:  time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
			Method:     c.Request.Method,
			Route:      route,
			Status:     c.Writer.Status(),
			DurationMS: elapsed.Milliseconds(),
			InFlight:   curInFlight,
			ClientIP:   c.ClientIP(),
			Address:    formatLogAddress(c.Query("address"), s.accessLogHashAddr.Load()),
		}
		if rawMeta, ok := c.Get(ctxKeyAddressQueryMeta); ok {
			if meta, ok := rawMeta.(indexer.AddressQueryMeta); ok {
				entry.RowBytes = meta.RowBytes
				entry.Heavy = meta.Heavy
				entry.CacheHit = meta.CacheHit
				entry.Coalesced = meta.Coalesced
				entry.ValidationChecked = meta.ValidationChecked
				entry.ValidationCacheHits = meta.ValidationCacheHits
				entry.ValidationSkipped = meta.ValidationSkipped
			}
		}
		if rawCount, ok := c.Get(ctxKeyAddressQueryRows); ok {
			if cnt, ok := rawCount.(int); ok {
				entry.ResultCount = cnt
			}
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			return
		}
		s.writeAccessLogLine(encoded)
	}
}

func (s *Server) SetAccessLogWriter(w io.Writer) {
	s.accessLogWriterMu.Lock()
	s.accessLogWriter = w
	s.accessLogWriterMu.Unlock()
}

func (s *Server) writeAccessLogLine(encoded []byte) {
	s.accessLogWriterMu.Lock()
	w := s.accessLogWriter
	s.accessLogWriterMu.Unlock()
	if w != nil {
		_, _ = w.Write(append(encoded, '\n'))
		return
	}
	log.Printf("[AccessLog] %s", string(encoded))
}
