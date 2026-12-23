package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/soyaelithia-ui/ai-usage-monitor/internal/config"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/db"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/security"
)

type contextKey string

const (
	sessionContextKey   contextKey = "session"
	LocalLANSessionHash            = "__local_lan_session__"

	// RequestCookieName binds a pending browser access request to the browser that created it.
	RequestCookieName = "usage-monitor-request"
	// RequestCookiePath limits the request cookie to the auth endpoints.
	RequestCookiePath = "/auth"

	// sessionCookieMaxAge keeps an approved browser signed in for a year; the stored
	// session itself has no expiry and lives until revoke or logout.
	sessionCookieMaxAge = 365 * 24 * 60 * 60
)

func SessionFromContext(ctx context.Context) *db.SessionInfo {
	v, _ := ctx.Value(sessionContextKey).(*db.SessionInfo)
	return v
}

func isLANEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	if cfg.AllowLAN || cfg.AuthMode == "local" || cfg.LANListenAddr != "" {
		return true
	}
	if cfg.BindAddr != "" {
		if addr, err := netip.ParseAddr(cfg.BindAddr); err == nil && !addr.IsLoopback() {
			return true
		}
	}
	return false
}

func (s *Server) isLocalAuthMode() bool {
	return s.Cfg != nil && s.Cfg.AuthMode == "local"
}

func (s *Server) effectiveAuthMode() string {
	if s.isLocalAuthMode() {
		return "local"
	}
	return "approval"
}

func (s *Server) isRequestHTTPS(r *http.Request) bool {
	if r.TLS != nil || strings.EqualFold(r.URL.Scheme, "https") {
		return true
	}
	if r.URL.Scheme == "" && s.Cfg != nil && strings.HasPrefix(strings.ToLower(s.Cfg.Origin), "https://") {
		if u, err := url.Parse(s.Cfg.Origin); err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host) {
			return true
		}
	}
	return false
}

func (s *Server) isRequestLoopbackHost(r *http.Request) bool {
	if r.Host != "" {
		return security.IsLoopbackHost(r.Host)
	}
	return security.IsLoopbackHost(r.RemoteAddr)
}

func (s *Server) sessionCookieSpec(r *http.Request) (string, bool) {
	if isLANEnabled(s.Cfg) && !s.isRequestHTTPS(r) && !s.isRequestLoopbackHost(r) {
		return LANSessionCookieName, false
	}
	return SessionCookieName, true
}

func (s *Server) authenticate(r *http.Request) (*db.SessionInfo, bool) {
	if s.isLocalAuthMode() {
		if !security.IsLocalNetworkAddr(r.RemoteAddr) {
			return nil, false
		}
		return &db.SessionInfo{SessionHash: LocalLANSessionHash}, true
	}
	cookieName, _ := s.sessionCookieSpec(r)
	var rawTokens []string
	for _, c := range r.Cookies() {
		if c.Name == cookieName {
			rawTokens = append(rawTokens, c.Value)
		}
	}
	if len(rawTokens) != 1 {
		return nil, false
	}
	token := strings.TrimSpace(rawTokens[0])
	if !security.SecretRegexp.MatchString(token) {
		return nil, false
	}
	sess, err := s.Store.LookupSession(token)
	if err != nil || sess == nil {
		return nil, false
	}
	return sess, true
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, rawSession string) {
	name, secure := s.sessionCookieSpec(r)
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    rawSession,
		Path:     "/",
		MaxAge:   sessionCookieMaxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	name, secure := s.sessionCookieSpec(r)
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) setRequestCookie(w http.ResponseWriter, r *http.Request, id string) {
	_, secure := s.sessionCookieSpec(r)
	http.SetCookie(w, &http.Cookie{
		Name:     RequestCookieName,
		Value:    id,
		Path:     RequestCookiePath,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) clearRequestCookie(w http.ResponseWriter, r *http.Request) {
	_, secure := s.sessionCookieSpec(r)
	http.SetCookie(w, &http.Cookie{
		Name:     RequestCookieName,
		Value:    "",
		Path:     RequestCookiePath,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) requestCookieID(r *http.Request) string {
	c, err := r.Cookie(RequestCookieName)
	if err != nil || c == nil {
		return ""
	}
	id := strings.TrimSpace(c.Value)
	if !security.SecretRegexp.MatchString(id) {
		return ""
	}
	return id
}

// clientIP returns the remote host without port; it never trusts proxy headers.
func clientIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

func (s *Server) requireSessionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isLocalAuthMode() && !security.IsLocalNetworkAddr(r.RemoteAddr) {
			writeJSONError(w, http.StatusForbidden, "Acceso permitido solo desde red local")
			return
		}
		sess, ok := s.authenticate(r)
		if !ok {
			if r.URL.Path == "/" && r.Method == http.MethodGet {
				http.Redirect(w, r, "/access", http.StatusSeeOther)
				return
			}
			s.clearSessionCookie(w, r)
			writeJSONError(w, http.StatusUnauthorized, "Acceso caducado o no iniciado")
			return
		}
		ctx := context.WithValue(r.Context(), sessionContextKey, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) requireCSRF(r *http.Request, sess *db.SessionInfo) bool {
	if sess == nil {
		return false
	}
	provided := r.Header.Get("X-CSRF-Token")
	expected := s.Store.CSRFFromSession(sess.RawSession)
	return security.EqualConst(provided, expected)
}

func (s *Server) accessRequestPayload(req *db.AccessRequest) map[string]any {
	return map[string]any{
		"status":    req.Status,
		"code":      req.Code,
		"expiresAt": req.ExpiresAt(),
	}
}

// handleAuthRequest queues (or resumes) a browser access request awaiting terminal approval.
func (s *Server) handleAuthRequest(w http.ResponseWriter, r *http.Request) {
	if s.isLocalAuthMode() {
		writeJSONError(w, http.StatusBadRequest, "El modo local no requiere aprobación")
		return
	}
	ip := clientIP(r.RemoteAddr)
	if id := s.requestCookieID(r); id != "" {
		if req, err := s.Store.GetAccessRequest(id); err == nil && req != nil &&
			(req.Status == db.StatusPending || req.Status == db.StatusApproved) {
			writeJSON(w, http.StatusOK, s.accessRequestPayload(req))
			return
		}
	}
	req, err := s.Store.CreateAccessRequest(ip, r.UserAgent())
	if errors.Is(err, db.ErrRequestAttemptLimit) {
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "Demasiadas solicitudes. Espera un minuto.")
		return
	}
	if errors.Is(err, db.ErrAccessRequestLimit) {
		writeJSONError(w, http.StatusTooManyRequests, "Demasiadas solicitudes pendientes")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Error de autenticación")
		return
	}
	s.setRequestCookie(w, r, req.ID)
	writeJSON(w, http.StatusOK, s.accessRequestPayload(req))
}

// handleAuthRequestStatus reports the state of the request bound to this browser.
func (s *Server) handleAuthRequestStatus(w http.ResponseWriter, r *http.Request) {
	req, err := s.Store.GetAccessRequest(s.requestCookieID(r))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Error de autenticación")
		return
	}
	if req == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "none"})
		return
	}
	writeJSON(w, http.StatusOK, s.accessRequestPayload(req))
}

// handleAuthClaim exchanges an approved request for a session cookie. Single use.
func (s *Server) handleAuthClaim(w http.ResponseWriter, r *http.Request) {
	id := s.requestCookieID(r)
	sess, err := s.Store.ClaimAccessRequest(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Error de autenticación")
		return
	}
	if sess == nil {
		req, err := s.Store.GetAccessRequest(id)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "Error de autenticación")
			return
		}
		switch {
		case req == nil:
			writeJSONError(w, http.StatusUnauthorized, "Solicitud de acceso no encontrada")
		case req.Status == db.StatusPending || req.Status == db.StatusApproved:
			writeJSONError(w, http.StatusAccepted, "Aprobación pendiente")
		case req.Status == db.StatusExpired:
			writeJSONError(w, http.StatusGone, "La solicitud caducó")
		case req.Status == db.StatusClaimed:
			writeJSONError(w, http.StatusUnauthorized, "La solicitud ya fue utilizada")
		default:
			writeJSONError(w, http.StatusForbidden, "Solicitud denegada")
		}
		return
	}
	s.setSessionCookie(w, r, sess.RawSession)
	s.clearRequestCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"authMode": s.effectiveAuthMode(),
		"csrf":     sess.CSRF,
	})
}

// handleAuthRequestCancel drops the pending request bound to this browser.
func (s *Server) handleAuthRequestCancel(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.CancelAccessRequest(s.requestCookieID(r)); errors.Is(err, db.ErrAccessRequestNotFound) {
		writeJSONError(w, http.StatusNotFound, "Solicitud no encontrada")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Error de autenticación")
		return
	}
	s.clearRequestCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if s.isLocalAuthMode() {
		if !security.IsLocalNetworkAddr(r.RemoteAddr) {
			writeJSONError(w, http.StatusForbidden, "Acceso permitido solo desde red local")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"authMode": "local",
			"csrf":     "",
		})
		return
	}
	sess, ok := s.authenticate(r)
	if !ok {
		s.clearSessionCookie(w, r)
		writeJSONError(w, http.StatusUnauthorized, "Acceso caducado o no iniciado")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authMode": "approval",
		"csrf":     s.Store.CSRFFromSession(sess.RawSession),
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if s.isLocalAuthMode() {
		if !security.IsLocalNetworkAddr(r.RemoteAddr) {
			writeJSONError(w, http.StatusForbidden, "Acceso permitido solo desde red local")
			return
		}
		s.clearSessionCookie(w, r)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	sess := SessionFromContext(r.Context())
	if !s.requireCSRF(r, sess) {
		writeJSONError(w, http.StatusForbidden, "CSRF inválido")
		return
	}
	sessionHash, err := s.Store.DeleteSession(sess.RawSession)
	if err == nil && sessionHash != "" {
		s.Broker.RevokeSession(sessionHash)
	}
	s.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
