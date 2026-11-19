package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/config"
)

func reindexAuthTestServer() (*Server, *gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	s := &Server{Router: gin.New()}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/blocks/reindex?start=0&end=10", nil)
	return s, c, rec
}

func TestReindexBlocksDisabledWithoutAdminToken(t *testing.T) {
	oldCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{}
	t.Cleanup(func() { config.GlobalConfig = oldCfg })

	s, c, rec := reindexAuthTestServer()
	s.reindexBlocks(c)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 with unset admin_token, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestReindexBlocksRejectsWrongAdminToken(t *testing.T) {
	oldCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{AdminToken: "secret"}
	t.Cleanup(func() { config.GlobalConfig = oldCfg })

	s, c, rec := reindexAuthTestServer()
	s.reindexBlocks(c)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 with missing header, got %d: %s", rec.Code, rec.Body.String())
	}

	// Wrong header value.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/blocks/reindex?start=0&end=10", nil)
	c2.Request.Header.Set("X-Admin-Token", "wrong")
	s.reindexBlocks(c2)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 with wrong header, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestReindexBlocksPassesAuthGateWithCorrectToken(t *testing.T) {
	oldCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{AdminToken: "secret"}
	t.Cleanup(func() { config.GlobalConfig = oldCfg })

	gin.SetMode(gin.TestMode)
	s := &Server{Router: gin.New()}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/blocks/reindex?start=0&end=10", nil)
	c.Request.Header.Set("X-Admin-Token", "secret")
	// bcClient is nil here: passing the auth gate surfaces the next check
	// ("Blockchain client not configured"), which proves the gate opened.
	s.reindexBlocks(c)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 (auth passed, bcClient nil), got %d: %s", rec.Code, rec.Body.String())
	}
}
