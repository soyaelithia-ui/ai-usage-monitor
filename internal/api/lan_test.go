package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLANHandlerBlocksIngestionRoutes(t *testing.T) {
	_, srv, _, cleanup := newTestEnv(t)
	defer cleanup()
	srv.Cfg.IngestKey = "test-ingest-key"

	paths := []string{"/api/ingest", "/api/agents/register", "/api/hooks/antigravity"}
	for _, path := range paths {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.RemoteAddr = "192.168.1.50:12345"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-ingest-key")
		rec := httptest.NewRecorder()
		srv.LANHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s on LAN handler = %d, want 403", path, rec.Code)
		}
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body["error"] != "Solo disponible en loopback" {
			t.Fatalf("%s on LAN handler: unexpected error %q", path, body["error"])
		}
	}

	// The loopback listener keeps routing the same request into the ingest handler.
	req := httptest.NewRequest(http.MethodPost, "/api/ingest", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-ingest-key")
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("primary handler unexpectedly blocked ingestion: %s", rec.Body.String())
	}
}
