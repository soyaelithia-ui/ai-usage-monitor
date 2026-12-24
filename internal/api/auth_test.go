package api

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/soyaelithia-ui/ai-usage-monitor/internal/config"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/db"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/sse"
)

type testClock struct {
	mu  sync.RWMutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestEnv(t *testing.T) (*db.Store, *Server, *testClock, func()) {
	t.Helper()
	clock := &testClock{now: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	store, err := db.Open(dbPath, "", clock.Now)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}

	var mode string
	if err := store.SQL.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q (err=%v)", mode, err)
	}

	cfg := &config.Config{
		Port:         8080,
		BindAddr:     "127.0.0.1",
		AuthMode:     "approval",
		DBPath:       dbPath,
		Origin:       "http://127.0.0.1:8080",
		RateLimitMax: 600,
	}
	broker := sse.NewBroker()
	srv, err := NewServer(cfg, store, broker, nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	cleanup := func() {
		srv.Close()
		_ = store.Close()
	}
	return store, srv, clock, cleanup
}

// doReq performs one same-origin request against the server handler.
func doReq(t *testing.T, srv *Server, method, path, host, origin, remoteAddr string, secure bool, body io.Reader, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://"+host+path, body)
	req.Host = host
	req.RemoteAddr = remoteAddr
	req.Header.Set("User-Agent", "Mozilla/5.0 (test)")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
	}
	if secure {
		req.TLS = &tls.ConnectionState{}
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

// startAccess queues a browser request and returns its terminal code and browser cookie.
func startAccess(t *testing.T, srv *Server, host, origin, remoteAddr string, secure bool) (string, *http.Cookie) {
	t.Helper()
	rec := doReq(t, srv, http.MethodPost, "/auth/request", host, origin, remoteAddr, secure, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /auth/request = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeMap(t, rec)
	code, _ := out["code"].(string)
	cookie := cookieNamed(rec, RequestCookieName)
	if code == "" || cookie == nil {
		t.Fatalf("request response missing code/cookie: %v cookies=%v", out, rec.Result().Cookies())
	}
	return code, cookie
}

func TestSecurityHeadersAndFailClosedRoutes(t *testing.T) {
	_, srv, _, cleanup := newTestEnv(t)
	defer cleanup()

	// Unauthenticated GET / redirects 303 to /access
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/access" {
		t.Fatalf("expected 303 -> /access, got %d (%s)", rec.Code, rec.Header().Get("Location"))
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing X-Frame-Options: DENY")
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("missing CSP frame-ancestors 'none'")
	}

	// Unauthenticated API endpoints fail closed with 401
	for _, path := range []string{"/api/stream", "/api/usage", "/api/events", "/auth/session"} {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthenticated %s, got %d", path, w.Code)
		}
	}

	// Health returns 200
	rHealth := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/health", nil)
	wHealth := httptest.NewRecorder()
	srv.Handler.ServeHTTP(wHealth, rHealth)
	if wHealth.Code != http.StatusOK {
		t.Fatalf("expected 200 for /health, got %d", wHealth.Code)
	}
}

func TestApprovalFlowIssuesNonExpiringSession(t *testing.T) {
	store, srv, clock, cleanup := newTestEnv(t)
	defer cleanup()

	const host = "127.0.0.1:8080"
	const origin = "http://127.0.0.1:8080"
	const remote = "127.0.0.1:50000"

	code, reqCookie := startAccess(t, srv, host, origin, remote, false)

	// Pending: visible to the terminal, not claimable yet.
	pending, err := store.PendingAccessRequests()
	if err != nil || len(pending) != 1 || pending[0].Code != code {
		t.Fatalf("pending requests = %+v, err=%v (want one with code %s)", pending, err, code)
	}
	statusRec := doReq(t, srv, http.MethodGet, "/auth/request", host, "", remote, false, nil, reqCookie)
	if out := decodeMap(t, statusRec); out["status"] != "pending" {
		t.Fatalf("status = %v, want pending", out["status"])
	}
	if claim := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, remote, false, nil, reqCookie); claim.Code != http.StatusAccepted {
		t.Fatalf("claim before approval = %d, want 202", claim.Code)
	}

	// Terminal decision.
	decided, err := store.DecideAccessRequest(strings.ToLower(code), true)
	if err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}
	if decided.IP != "127.0.0.1" {
		t.Fatalf("request IP = %q", decided.IP)
	}

	claim := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, remote, false, nil, reqCookie)
	if claim.Code != http.StatusOK {
		t.Fatalf("claim = %d: %s", claim.Code, claim.Body.String())
	}
	claimOut := decodeMap(t, claim)
	if claimOut["authMode"] != "approval" || claimOut["csrf"] == "" {
		t.Fatalf("unexpected claim payload: %v", claimOut)
	}
	sessCookie := cookieNamed(claim, SessionCookieName)
	if sessCookie == nil || !sessCookie.HttpOnly || !sessCookie.Secure || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookie: %+v", sessCookie)
	}
	if clear := cookieNamed(claim, RequestCookieName); clear == nil || clear.MaxAge >= 0 {
		t.Fatalf("expected request cookie to be cleared, got %+v", clear)
	}

	// Session is stored without any expiry.
	var expires int64
	if err := store.SQL.QueryRow(`SELECT expires FROM sessions`).Scan(&expires); err != nil {
		t.Fatalf("read session: %v", err)
	}
	if expires != 0 {
		t.Fatalf("session expires = %d, want 0 (never)", expires)
	}

	// No 8-hour block: still valid well past it.
	clock.Advance(9 * 24 * time.Hour)
	sessRec := doReq(t, srv, http.MethodGet, "/auth/session", host, "", remote, false, nil, sessCookie)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("session after 9 days = %d, want 200", sessRec.Code)
	}
	if out := decodeMap(t, sessRec); out["authMode"] != "approval" {
		t.Fatalf("unexpected session payload: %v", out)
	}

	// The approved request was single use.
	again := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, remote, false, nil, reqCookie)
	if again.Code != http.StatusUnauthorized {
		t.Fatalf("second claim = %d, want 401", again.Code)
	}
}

func TestClaimRequiresBoundBrowserCookie(t *testing.T) {
	store, srv, _, cleanup := newTestEnv(t)
	defer cleanup()

	const host = "127.0.0.1:8080"
	const origin = "http://127.0.0.1:8080"

	code, _ := startAccess(t, srv, host, origin, "127.0.0.1:50001", false)
	code2, cookie2 := startAccess(t, srv, host, origin, "127.0.0.1:50002", false)
	if code == code2 {
		t.Fatalf("expected distinct codes, both %q", code)
	}
	if _, err := store.DecideAccessRequest(code2, true); err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}

	if rec := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, "127.0.0.1:50003", false, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("claim without cookie = %d, want 401", rec.Code)
	}
	forged := &http.Cookie{Name: RequestCookieName, Value: strings.Repeat("A", 43)}
	if rec := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, "127.0.0.1:50003", false, nil, forged); rec.Code != http.StatusUnauthorized {
		t.Fatalf("claim with forged cookie = %d, want 401", rec.Code)
	}
	if rec := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, "127.0.0.1:50002", false, nil, cookie2); rec.Code != http.StatusOK {
		t.Fatalf("claim with bound cookie = %d, want 200", rec.Code)
	}
}

func TestDeniedAndExpiredRequestsCannotClaim(t *testing.T) {
	store, srv, clock, cleanup := newTestEnv(t)
	defer cleanup()

	const host = "127.0.0.1:8080"
	const origin = "http://127.0.0.1:8080"

	code, cookie := startAccess(t, srv, host, origin, "127.0.0.1:50001", false)
	if _, err := store.DecideAccessRequest(code, false); err != nil {
		t.Fatalf("DecideAccessRequest deny: %v", err)
	}
	if out := decodeMap(t, doReq(t, srv, http.MethodGet, "/auth/request", host, "", "127.0.0.1:50001", false, nil, cookie)); out["status"] != "denied" {
		t.Fatalf("status after deny = %v", out["status"])
	}
	if rec := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, "127.0.0.1:50001", false, nil, cookie); rec.Code != http.StatusForbidden {
		t.Fatalf("claim denied = %d, want 403", rec.Code)
	}

	_, cookie2 := startAccess(t, srv, host, origin, "127.0.0.1:50002", false)
	clock.Advance(db.RequestTTL + time.Minute)
	if out := decodeMap(t, doReq(t, srv, http.MethodGet, "/auth/request", host, "", "127.0.0.1:50002", false, nil, cookie2)); out["status"] != "expired" {
		t.Fatalf("status after TTL = %v, want expired", out["status"])
	}
	if rec := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, "127.0.0.1:50002", false, nil, cookie2); rec.Code != http.StatusGone {
		t.Fatalf("claim expired = %d, want 410", rec.Code)
	}
	if rec := doReq(t, srv, http.MethodDelete, "/auth/request", host, origin, "127.0.0.1:50002", false, nil, cookie2); rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d, want 200", rec.Code)
	}
}

func TestRequestRateLimitAndLocalModeRejection(t *testing.T) {
	_, srv, _, cleanup := newTestEnv(t)
	defer cleanup()

	const host = "127.0.0.1:8080"
	const origin = "http://127.0.0.1:8080"
	for i := 0; i < db.RequestMaxAttempts; i++ {
		_, cookie := startAccess(t, srv, host, origin, "127.0.0.1:60000", false)
		if rec := doReq(t, srv, http.MethodDelete, "/auth/request", host, origin, "127.0.0.1:60000", false, nil, cookie); rec.Code != 200 {
			t.Fatal(rec.Code)
		}
	}
	if rec := doReq(t, srv, http.MethodPost, "/auth/request", host, origin, "127.0.0.1:60000", false, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request over limit = %d, want 429", rec.Code)
	}
}

func TestTokenExchangeRouteIsGone(t *testing.T) {
	store, srv, _, cleanup := newTestEnv(t)
	defer cleanup()

	token := strings.Repeat("A", 43)
	body, _ := json.Marshal(map[string]string{"token": token})
	rec := doReq(t, srv, http.MethodPost, "/auth/exchange", "127.0.0.1:8080", "http://127.0.0.1:8080", "127.0.0.1:50000", false, bytes.NewReader(body))
	if rec.Code == http.StatusOK {
		t.Fatalf("POST /auth/exchange still succeeds: %s", rec.Body.String())
	}
	var sessions int
	if err := store.SQL.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("removed exchange route created sessions=%d err=%v", sessions, err)
	}
}

func TestLogoutRequiresCSRFAndRevokesSSE(t *testing.T) {
	store, srv, _, cleanup := newTestEnv(t)
	defer cleanup()

	const host = "127.0.0.1:8080"
	const origin = "http://127.0.0.1:8080"
	const remote = "127.0.0.1:50000"

	ts := httptest.NewServer(srv.Handler)
	defer ts.Close()
	_ = host

	code, reqCookie := startAccess(t, srv, host, origin, remote, false)
	if _, err := store.DecideAccessRequest(code, true); err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}
	claim := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, remote, false, nil, reqCookie)
	sessCookie := cookieNamed(claim, SessionCookieName)
	csrf, _ := decodeMap(t, claim)["csrf"].(string)
	if sessCookie == nil || csrf == "" {
		t.Fatalf("missing session/csrf: %s", claim.Body.String())
	}

	// Authenticated SSE stream.
	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/stream", nil)
	sseReq.Header.Set("User-Agent", "Mozilla/5.0")
	sseReq.AddCookie(sessCookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE response: %d %s", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(sseResp.Body)
	if line, _ := reader.ReadString('\n'); strings.TrimSpace(line) != "event: ready" {
		t.Fatalf("expected event: ready, got %q", line)
	}

	bad := doReq(t, srv, http.MethodPost, "/auth/logout", host, origin, remote, false, strings.NewReader("{}"), sessCookie)
	if bad.Code != http.StatusForbidden {
		t.Fatalf("logout with wrong CSRF = %d, want 403", bad.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/auth/logout", strings.NewReader("{}"))
	req.RemoteAddr = remote
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(sessCookie)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout = %d: %s", rec.Code, rec.Body.String())
	}

	// The open SSE stream receives event: expired and closes.
	gotExpired := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			l, err := reader.ReadString('\n')
			if strings.TrimSpace(l) == "event: expired" {
				gotExpired = true
			}
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE stream did not close after logout")
	}
	if !gotExpired {
		t.Fatal("expected event: expired after logout")
	}

	if rec := doReq(t, srv, http.MethodGet, "/auth/session", host, "", remote, false, nil, sessCookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session after logout = %d, want 401", rec.Code)
	}
}

func TestRevokeClearsSessions(t *testing.T) {
	store, srv, _, cleanup := newTestEnv(t)
	defer cleanup()

	const host = "127.0.0.1:8080"
	const origin = "http://127.0.0.1:8080"
	const remote = "127.0.0.1:50000"
	code, reqCookie := startAccess(t, srv, host, origin, remote, false)
	if _, err := store.DecideAccessRequest(code, true); err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}
	claim := doReq(t, srv, http.MethodPost, "/auth/claim", host, origin, remote, false, nil, reqCookie)
	sessCookie := cookieNamed(claim, SessionCookieName)
	if err := store.Revoke(); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if rec := doReq(t, srv, http.MethodGet, "/auth/session", host, "", remote, false, nil, sessCookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session after revoke = %d, want 401", rec.Code)
	}
}

func TestLocalTokenlessModeAndRemoteAddrEnforcement(t *testing.T) {
	now := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "local.db")
	store, err := db.Open(dbPath, "", func() time.Time { return now })
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	cfg := &config.Config{
		Port:         8080,
		BindAddr:     "0.0.0.0",
		AuthMode:     "local",
		AllowLAN:     true,
		DBPath:       dbPath,
		Origin:       "http://127.0.0.1:8080",
		RateLimitMax: 600,
	}
	srv, err := NewServer(cfg, store, sse.NewBroker(), nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	// Local RFC1918 and loopback IPs are allowed without any token.
	for _, remoteAddr := range []string{"127.0.0.1:50000", "192.168.1.42:51234", "10.0.0.7:4444", "[::1]:60000"} {
		rec := doReq(t, srv, http.MethodGet, "/auth/session", "192.168.1.50:8080", "", remoteAddr, false, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("remoteAddr=%s /auth/session = %d, want 200", remoteAddr, rec.Code)
		}
		out := decodeMap(t, rec)
		if out["authMode"] != "local" || out["csrf"] != "" || out["tokenRequired"] != nil || out["expiresAt"] != nil {
			t.Fatalf("unexpected local /auth/session payload: %v", out)
		}

		if root := doReq(t, srv, http.MethodGet, "/", "192.168.1.50:8080", "", remoteAddr, false, nil); root.Code != http.StatusOK {
			t.Fatalf("remoteAddr=%s GET / = %d, want 200 (no /access redirect)", remoteAddr, root.Code)
		}
		if usage := doReq(t, srv, http.MethodGet, "/api/usage", "192.168.1.50:8080", "", remoteAddr, false, nil); usage.Code != http.StatusOK {
			t.Fatalf("remoteAddr=%s GET /api/usage = %d, want 200", remoteAddr, usage.Code)
		}
		if nf := doReq(t, srv, http.MethodGet, "/api/missing", "192.168.1.50:8080", "", remoteAddr, false, nil); nf.Code != http.StatusNotFound {
			t.Fatalf("remoteAddr=%s GET /api/missing = %d, want 404", remoteAddr, nf.Code)
		}
	}

	// Local mode requires no browser approval.
	if rec := doReq(t, srv, http.MethodPost, "/auth/request", "192.168.1.50:8080", "http://192.168.1.50:8080", "192.168.1.42:51234", false, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /auth/request in local mode = %d, want 400", rec.Code)
	}

	// Logout in local mode succeeds without CSRF.
	if rec := doReq(t, srv, http.MethodPost, "/auth/logout", "192.168.1.50:8080", "http://192.168.1.50:8080", "192.168.1.42:51234", false, strings.NewReader(`{}`)); rec.Code != http.StatusOK {
		t.Fatalf("local mode POST /auth/logout = %d, want 200", rec.Code)
	}

	// Non-local public IPs must fail closed with 403 across all routes.
	for _, publicIP := range []string{"203.0.113.10:12345", "8.8.8.8:5555", "[2001:db8::1]:9999"} {
		for _, path := range []string{"/auth/session", "/", "/api/usage", "/api/stream", "/health"} {
			if rec := doReq(t, srv, http.MethodGet, path, "192.168.1.50:8080", "", publicIP, false, nil); rec.Code != http.StatusForbidden {
				t.Fatalf("publicIP=%s path=%s got %d, want 403", publicIP, path, rec.Code)
			}
		}
	}

	// External Origin still fails closed with 403 even from a local IP.
	if rec := doReq(t, srv, http.MethodGet, "/api/usage", "192.168.1.50:8080", "https://evil.com", "192.168.1.42:51234", false, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for evil.com Origin in local mode, got %d", rec.Code)
	}

	// Local SSE stream stays alive across the session sweep.
	ts := httptest.NewServer(srv.Handler)
	defer ts.Close()
	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/stream", nil)
	sseReq.Header.Set("User-Agent", "Mozilla/5.0")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("local SSE connect: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for local SSE, got %d", sseResp.StatusCode)
	}
	reader := bufio.NewReader(sseResp.Body)
	if line, _ := reader.ReadString('\n'); strings.TrimSpace(line) != "event: ready" {
		t.Fatalf("expected event: ready, got %q", line)
	}
	time.Sleep(700 * time.Millisecond)
	srv.Broker.BroadcastChange()
	gotChange := make(chan bool, 1)
	go func() {
		for {
			l, err := reader.ReadString('\n')
			if strings.TrimSpace(l) == "event: change" {
				gotChange <- true
				return
			}
			if err != nil {
				gotChange <- false
				return
			}
		}
	}()
	select {
	case ok := <-gotChange:
		if !ok {
			t.Fatal("local SSE stream closed unexpectedly during sweep")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for change event on local SSE stream")
	}
}

func TestLANHTTPCookieFallbackVsHTTPSAndLoopback(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)}
	dbPath := filepath.Join(t.TempDir(), "lan.db")
	store, err := db.Open(dbPath, "", clock.Now)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	cfg := &config.Config{
		Port: 8080, BindAddr: "0.0.0.0", AuthMode: "approval", AllowLAN: true,
		DBPath: dbPath, Origin: "http://127.0.0.1:8080", RateLimitMax: 600,
	}
	srv, err := NewServer(cfg, store, sse.NewBroker(), nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	// 1. Plain HTTP on a non-loopback LAN host -> "usage-monitor", Secure: false.
	code, reqCookie := startAccess(t, srv, "192.168.1.50:8080", "http://192.168.1.50:8080", "192.168.1.42:12345", false)
	if _, err := store.DecideAccessRequest(code, true); err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}
	lanClaim := doReq(t, srv, http.MethodPost, "/auth/claim", "192.168.1.50:8080", "http://192.168.1.50:8080", "192.168.1.42:12345", false, nil, reqCookie)
	if lanClaim.Code != http.StatusOK {
		t.Fatalf("LAN HTTP claim = %d: %s", lanClaim.Code, lanClaim.Body.String())
	}
	lanCookie := cookieNamed(lanClaim, LANSessionCookieName)
	if lanCookie == nil || lanCookie.Secure || !lanCookie.HttpOnly || lanCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected non-Secure %s cookie for LAN HTTP, got %+v", LANSessionCookieName, lanClaim.Result().Cookies())
	}
	if usage := doReq(t, srv, http.MethodGet, "/api/usage", "192.168.1.50:8080", "", "192.168.1.42:12345", false, nil, lanCookie); usage.Code != http.StatusOK {
		t.Fatalf("LAN HTTP /api/usage with %s cookie = %d, want 200", LANSessionCookieName, usage.Code)
	}

	// 2. HTTPS on a LAN host -> "__Host-usage-monitor", Secure: true.
	code, reqCookie = startAccess(t, srv, "192.168.1.50:8443", "https://192.168.1.50:8443", "192.168.1.42:12345", true)
	if _, err := store.DecideAccessRequest(code, true); err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}
	tlsClaim := doReq(t, srv, http.MethodPost, "/auth/claim", "192.168.1.50:8443", "https://192.168.1.50:8443", "192.168.1.42:12345", true, nil, reqCookie)
	if tlsClaim.Code != http.StatusOK {
		t.Fatalf("LAN HTTPS claim = %d: %s", tlsClaim.Code, tlsClaim.Body.String())
	}
	tlsCookie := cookieNamed(tlsClaim, SessionCookieName)
	if tlsCookie == nil || !tlsCookie.Secure || !tlsCookie.HttpOnly {
		t.Fatalf("expected Secure %s cookie for HTTPS, got %+v", SessionCookieName, tlsClaim.Result().Cookies())
	}

	// 3. Loopback HTTP even with AllowLAN=true -> "__Host-usage-monitor", Secure: true.
	code, reqCookie = startAccess(t, srv, "127.0.0.1:8080", "http://127.0.0.1:8080", "127.0.0.1:12345", false)
	if _, err := store.DecideAccessRequest(code, true); err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}
	loopClaim := doReq(t, srv, http.MethodPost, "/auth/claim", "127.0.0.1:8080", "http://127.0.0.1:8080", "127.0.0.1:12345", false, nil, reqCookie)
	if loopClaim.Code != http.StatusOK {
		t.Fatalf("Loopback HTTP claim = %d: %s", loopClaim.Code, loopClaim.Body.String())
	}
	loopCookie := cookieNamed(loopClaim, SessionCookieName)
	if loopCookie == nil || !loopCookie.Secure {
		t.Fatalf("expected Secure %s cookie on loopback HTTP, got %+v", SessionCookieName, loopClaim.Result().Cookies())
	}
}

func TestConfigLoadingAuthModeAndLAN(t *testing.T) {
	// Verify config/backend.example.json loads cleanly.
	examplePath := filepath.Join("..", "..", "config", "backend.example.json")
	t.Setenv("USAGE_MONITOR_CONFIG", examplePath)
	cfgEx, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load(backend.example.json): %v", err)
	}
	if cfgEx.BindAddr != "127.0.0.1" || cfgEx.AuthMode != "approval" || cfgEx.AllowLAN {
		t.Fatalf("unexpected defaults from backend.example.json: %+v", cfgEx)
	}

	// AuthMode normalization + non-loopback bind enables AllowLAN and LAN origins.
	t.Setenv("USAGE_MONITOR_CONFIG", "")
	t.Setenv("PULSE_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AUTH_MODE", "no-token")
	t.Setenv("BIND_ADDR", "0.0.0.0")
	t.Setenv("ORIGIN", "http://192.168.1.50:8080")
	cfgLAN, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load LAN: %v", err)
	}
	if cfgLAN.AuthMode != "local" || !cfgLAN.AllowLAN {
		t.Fatalf("unexpected LAN config: %+v", cfgLAN)
	}

	// Invalid authMode rejected; the removed "token" mode is no longer accepted.
	for _, bad := range []string{"bogus", "token"} {
		t.Setenv("AUTH_MODE", bad)
		if _, err := config.Load(); err == nil {
			t.Fatalf("expected AUTH_MODE=%q to fail", bad)
		}
	}

	// Strict mode rejects a non-loopback HTTP origin.
	t.Setenv("AUTH_MODE", "approval")
	t.Setenv("BIND_ADDR", "127.0.0.1")
	t.Setenv("ALLOW_LAN", "false")
	if _, err := config.Load(); err == nil {
		t.Fatal("expected strict mode to reject http://192.168.1.50:8080")
	}
}

func TestLocalModeDNSRebindingHostRejection(t *testing.T) {
	now := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "rebinding.db")
	store, err := db.Open(dbPath, "", func() time.Time { return now })
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	cfg := &config.Config{
		Port:           8080,
		BindAddr:       "0.0.0.0",
		AuthMode:       "local",
		AllowLAN:       true,
		DBPath:         dbPath,
		Origin:         "http://127.0.0.1:8080",
		AllowedOrigins: []string{"https://dashboard.example.com"},
		RateLimitMax:   600,
	}
	srv, err := NewServer(cfg, store, sse.NewBroker(), nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	// DNS rebinding attempts from local client IPs with an evil Host fail closed with 403.
	for _, remoteAddr := range []string{"127.0.0.1:50000", "192.168.1.50:51234"} {
		for _, path := range []string{"/", "/auth/session", "/api/usage", "/health", "/api/missing"} {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
			req.RemoteAddr = remoteAddr
			req.Host = "evil-rebind.com:8080"
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("remoteAddr=%s host=evil-rebind.com:8080 path=%s got %d, want 403", remoteAddr, path, rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "Host no permitido") {
				t.Fatalf("expected Host no permitido error, got %q", rec.Body.String())
			}
		}
	}

	// Legitimate local network, loopback, IPv6, mDNS, and configured origin Hosts succeed.
	for _, host := range []string{
		"127.0.0.1:8080",
		"192.168.1.71:8080",
		"[::1]:8080",
		"mybox.local:8080",
		"dashboard.example.com:8080",
	} {
		for _, remoteAddr := range []string{"127.0.0.1:50000", "192.168.1.50:51234"} {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/usage", nil)
			req.RemoteAddr = remoteAddr
			req.Host = host
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("remoteAddr=%s host=%s /api/usage got %d, want 200 (%s)", remoteAddr, host, rec.Code, rec.Body.String())
			}
		}
	}
}

// approveBrowserSession drives one browser approval against a live test server
// (request -> terminal approval -> claim) and returns the session cookie.
func approveBrowserSession(t *testing.T, store *db.Store, baseURL string) *http.Cookie {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/auth/request", nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Origin", "http://127.0.0.1:8080")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /auth/request: %v", err)
	}
	var out struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	var reqCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == RequestCookieName {
			reqCookie = c
		}
	}
	resp.Body.Close()
	if out.Code == "" || reqCookie == nil {
		t.Fatal("access request did not return a code and cookie")
	}
	if _, err := store.DecideAccessRequest(out.Code, true); err != nil {
		t.Fatalf("DecideAccessRequest: %v", err)
	}
	claim, _ := http.NewRequest(http.MethodPost, baseURL+"/auth/claim", nil)
	claim.Header.Set("User-Agent", "Mozilla/5.0")
	claim.Header.Set("Origin", "http://127.0.0.1:8080")
	claim.Header.Set("Content-Type", "application/json")
	claim.AddCookie(reqCookie)
	cresp, err := http.DefaultClient.Do(claim)
	if err != nil {
		t.Fatalf("POST /auth/claim: %v", err)
	}
	defer cresp.Body.Close()
	if cresp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth/claim = %d", cresp.StatusCode)
	}
	for _, c := range cresp.Cookies() {
		if c.Name == SessionCookieName {
			return c
		}
	}
	t.Fatal("claim did not set a session cookie")
	return nil
}

func TestPendingAdmissionAndCleanup(t *testing.T) {
	store, srv, clock, cleanup := newTestEnv(t)
	defer cleanup()
	const host = "127.0.0.1:8080"
	const origin = "http://127.0.0.1:8080"
	const remote = "127.0.0.1:60000"
	code, cookie := startAccess(t, srv, host, origin, remote, false)
	for i := 1; i < db.MaxPendingPerClient; i++ {
		startAccess(t, srv, host, origin, remote, false)
	}
	if r := doReq(t, srv, http.MethodPost, "/auth/request", host, origin, remote, false, nil); r.Code != 429 {
		t.Fatal(r.Code)
	}
	if r := doReq(t, srv, http.MethodPost, "/auth/request", host, origin, remote, false, nil, cookie); r.Code != 200 || decodeMap(t, r)["code"] != code {
		t.Fatal("resume at capacity failed")
	}
	if _, err := store.DecideAccessRequest(code, true); err != nil {
		t.Fatal(err)
	}
	if r := doReq(t, srv, http.MethodDelete, "/auth/request", host, origin, remote, false, nil, cookie); r.Code != 200 {
		t.Fatal(r.Code)
	}
	if sess, err := store.ClaimAccessRequest(cookie.Value); err != nil || sess != nil {
		t.Fatal("cancelled approval remained claimable", err)
	}
	code, cookie = startAccess(t, srv, host, origin, remote, false)
	if _, err := store.DecideAccessRequest(code, true); err != nil {
		t.Fatal(err)
	}
	clock.Advance(db.RequestTTL)
	if err := store.SweepAccessRequests(); err != nil {
		t.Fatal(err)
	}
	if req, err := store.GetAccessRequest(cookie.Value); err != nil || req == nil || req.Status != db.StatusExpired {
		t.Fatal("missing expiry grace", err)
	}
	clock.Advance(db.RequestTTL)
	if err := store.SweepAccessRequests(); err != nil {
		t.Fatal(err)
	}
	if req, err := store.GetAccessRequest(cookie.Value); err != nil || req != nil {
		t.Fatal("expired approval not cleaned", err)
	}
}

func TestConcurrentPendingAdmissions(t *testing.T) {
	store, _, _, cleanup := newTestEnv(t)
	defer cleanup()
	results := make(chan error, 2*db.MaxPendingRequests)
	start := make(chan struct{})
	for i := 0; i < cap(results); i++ {
		go func() {
			<-start
			_, err := store.CreateAccessRequest(fmt.Sprintf("192.0.2.%d", i+1), "test")
			results <- err
		}()
	}
	close(start)
	admitted := 0
	for i := 0; i < cap(results); i++ {
		if err := <-results; err == nil {
			admitted++
		} else if !errors.Is(err, db.ErrAccessRequestLimit) {
			t.Fatal(err)
		}
	}
	if admitted != db.MaxPendingRequests {
		t.Fatalf("admitted %d concurrent requests; want %d", admitted, db.MaxPendingRequests)
	}
}
