package db

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/soyaelithia-ui/ai-usage-monitor/internal/security"
)

const (
	// RequestTTL bounds how long a browser access request may wait for a terminal decision.
	RequestTTL = 10 * time.Minute
	// MaxPendingRequests caps the pending queue so a remote client cannot flood the terminal.
	MaxPendingRequests  = 20
	MaxPendingPerClient = 3
	// RequestMaxAttempts and RequestAttemptWinMs rate-limit request creation per client IP.
	RequestMaxAttempts  = 20
	RequestAttemptWinMs = 60_000

	requestCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	requestCodeLen      = 8

	// AccessRequestStatus values.
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusDenied   = "denied"
	StatusClaimed  = "claimed"
	StatusExpired  = "expired"
)

var (
	ErrAccessRequestNotFound = errors.New("access request not found or no longer pending")
	ErrRequestAttemptLimit   = errors.New("too many request attempts")
	ErrAccessRequestLimit    = errors.New("too many pending access requests")
)

// AccessRequest is one browser access request awaiting a terminal decision.
type AccessRequest struct {
	ID        string
	Code      string
	IP        string
	UserAgent string
	CreatedMs int64
	ExpiresMs int64
	Status    string
}

// ExpiresAt formats the request expiry as an ISO-8601 UTC timestamp.
func (r AccessRequest) ExpiresAt() string {
	return time.UnixMilli(r.ExpiresMs).UTC().Format("2006-01-02T15:04:05.000Z")
}

// SessionInfo represents an active authenticated session.
type SessionInfo struct {
	SessionHash string
	RawSession  string
	CSRF        string
	ExpiresMs   int64
	ExpiresAt   string
}

// syncAccessRequestKey invalidates requests when the store opens with a different
// machine key. On upgrade, requests without a recorded key are discarded too.
func syncAccessRequestKey(sqlDB *sql.DB, sealer *security.Sealer) error {
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.Exec(`
		INSERT INTO meta(key, value) VALUES ('access_request_key', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE meta.value<>excluded.value`,
		sealer.Seal("ai-usage-monitor:access-request-key:v1"),
	)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 0 {
		if _, err := tx.Exec(`DELETE FROM access_requests`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Revoke deletes every session and pending access request.
func (s *Store) Revoke() error {
	tx, err := s.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM sessions`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM access_requests`); err != nil {
		return err
	}
	return tx.Commit()
}

func recordRequestAttempt(tx *sql.Tx, ip string, nowMs int64) (bool, error) {
	key := "request:" + ip
	var count int
	var until int64
	err := tx.QueryRow(`SELECT count, until FROM attempts WHERE key=?`, key).Scan(&count, &until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && until > nowMs && count >= RequestMaxAttempts {
		return false, nil
	}

	nextCount := 1
	nextUntil := nowMs + RequestAttemptWinMs
	if err == nil && until > nowMs {
		nextCount = count + 1
		nextUntil = until
	}
	if _, err := tx.Exec(
		`INSERT INTO attempts(key, count, until) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET count=excluded.count, until=excluded.until`,
		key, nextCount, nextUntil,
	); err != nil {
		return false, err
	}
	return true, nil
}

// CreateAccessRequest queues one browser access request for terminal approval.
func (s *Store) CreateAccessRequest(ip, userAgent string) (*AccessRequest, error) {
	tx, err := s.SQL.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	nowMs := s.NowFn().UnixMilli()
	var pending, clientPending int
	if err := tx.QueryRow(
		`SELECT COUNT(*), COUNT(CASE WHEN ip=? THEN 1 END) FROM access_requests WHERE status=? AND expires>?`,
		ip, StatusPending, nowMs,
	).Scan(&pending, &clientPending); err != nil {
		return nil, err
	}
	if pending >= MaxPendingRequests || clientPending >= MaxPendingPerClient {
		return nil, ErrAccessRequestLimit
	}

	allowed, err := recordRequestAttempt(tx, ip, nowMs)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrRequestAttemptLimit
	}
	id, err := security.GenerateSecret()
	if err != nil {
		return nil, err
	}
	code, err := uniqueRequestCode(tx, nowMs)
	if err != nil {
		return nil, err
	}
	expiresMs := nowMs + RequestTTL.Milliseconds()
	if _, err := tx.Exec(
		`INSERT INTO access_requests(id, code, ip, user_agent, created, expires, status)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, code, ip, sanitizeUserAgent(userAgent), nowMs, expiresMs, StatusPending,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &AccessRequest{
		ID: id, Code: code, IP: ip, UserAgent: sanitizeUserAgent(userAgent),
		CreatedMs: nowMs, ExpiresMs: expiresMs, Status: StatusPending,
	}, nil
}

func uniqueRequestCode(tx *sql.Tx, nowMs int64) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		code, err := generateRequestCode()
		if err != nil {
			return "", err
		}
		var dummy int
		err = tx.QueryRow(
			`SELECT 1 FROM access_requests WHERE code=? AND status IN (?, ?) AND expires>?`,
			code, StatusPending, StatusApproved, nowMs,
		).Scan(&dummy)
		if errors.Is(err, sql.ErrNoRows) {
			return code, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not allocate a unique access request code")
}

func generateRequestCode() (string, error) {
	buf := make([]byte, requestCodeLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, requestCodeLen)
	for i, b := range buf {
		out[i] = requestCodeAlphabet[int(b)%len(requestCodeAlphabet)]
	}
	return string(out), nil
}

// NormalizeRequestCode uppercases a user-typed code and drops separators.
func NormalizeRequestCode(raw string) string {
	code := strings.ToUpper(strings.TrimSpace(raw))
	code = strings.ReplaceAll(code, "-", "")
	code = strings.ReplaceAll(code, " ", "")
	return code
}

// GetAccessRequest returns the request by id with its effective status, or nil when unknown.
func (s *Store) GetAccessRequest(id string) (*AccessRequest, error) {
	if id == "" {
		return nil, nil
	}
	nowMs := s.NowFn().UnixMilli()
	req, err := scanAccessRequest(s.SQL.QueryRow(
		`SELECT id, code, ip, user_agent, created, expires, status FROM access_requests WHERE id=?`, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	req.Status = effectiveRequestStatus(req.Status, req.ExpiresMs, nowMs)
	return req, nil
}

// PendingAccessRequests lists unexpired requests still waiting for a terminal decision.
func (s *Store) PendingAccessRequests() ([]AccessRequest, error) {
	nowMs := s.NowFn().UnixMilli()
	rows, err := s.SQL.Query(
		`SELECT id, code, ip, user_agent, created, expires, status FROM access_requests
		 WHERE status=? AND expires>? ORDER BY created ASC, code ASC`,
		StatusPending, nowMs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccessRequest
	for rows.Next() {
		req, err := scanAccessRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *req)
	}
	return out, rows.Err()
}

// DecideAccessRequest approves or denies the pending request matching code.
// It is the terminal authority: it never creates a session by itself.
func (s *Store) DecideAccessRequest(code string, approve bool) (*AccessRequest, error) {
	code = NormalizeRequestCode(code)
	if code == "" {
		return nil, ErrAccessRequestNotFound
	}
	nowMs := s.NowFn().UnixMilli()
	next := StatusDenied
	if approve {
		next = StatusApproved
	}
	req, err := scanAccessRequest(s.SQL.QueryRow(
		`UPDATE access_requests SET status=? WHERE code=? AND status=? AND expires>?
		 RETURNING id, code, ip, user_agent, created, expires, status`,
		next, code, StatusPending, nowMs,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAccessRequestNotFound
	}
	if err != nil {
		return nil, err
	}
	return req, nil
}

// ClaimAccessRequest consumes an approved request for its bound browser and creates the session.
// Returns (nil, nil) when the request is not claimable (pending, denied, expired or already claimed).
func (s *Store) ClaimAccessRequest(id string) (*SessionInfo, error) {
	if id == "" {
		return nil, nil
	}
	tx, err := s.SQL.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	nowMs := s.NowFn().UnixMilli()
	var dummy int
	err = tx.QueryRow(
		`UPDATE access_requests SET status=? WHERE id=? AND status=? AND expires>? RETURNING 1`,
		StatusClaimed, id, StatusApproved, nowMs,
	).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sess, err := s.insertSessionTx(tx, 0)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return sess, nil
}

// CancelAccessRequest withdraws an unclaimed request, including one just approved.
func (s *Store) CancelAccessRequest(id string) error {
	res, err := s.SQL.Exec(`DELETE FROM access_requests WHERE id=? AND status IN (?,?,?)`, id, StatusPending, StatusDenied, StatusApproved)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrAccessRequestNotFound
	}
	return err
}

// SweepAccessRequests deletes requests that can no longer be claimed.
func (s *Store) SweepAccessRequests() error {
	nowMs := s.NowFn().UnixMilli()
	_, err := s.SQL.Exec(
		`DELETE FROM access_requests WHERE expires<=?`, nowMs-RequestTTL.Milliseconds(),
	)
	return err
}

func effectiveRequestStatus(status string, expiresMs, nowMs int64) string {
	if (status == StatusPending || status == StatusApproved) && expiresMs <= nowMs {
		return StatusExpired
	}
	return status
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccessRequest(row rowScanner) (*AccessRequest, error) {
	var req AccessRequest
	if err := row.Scan(&req.ID, &req.Code, &req.IP, &req.UserAgent, &req.CreatedMs, &req.ExpiresMs, &req.Status); err != nil {
		return nil, err
	}
	return &req, nil
}

func sanitizeUserAgent(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, raw)
	clean = strings.TrimSpace(clean)
	if len(clean) > 256 {
		clean = clean[:256]
	}
	return clean
}

// CreateSession creates a new authenticated session with no expiry (valid until revoke or logout).
func (s *Store) CreateSession() (*SessionInfo, error) {
	tx, err := s.SQL.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := s.insertSessionTx(tx, 0)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return sess, nil
}

func (s *Store) insertSessionTx(tx *sql.Tx, expiresMs int64) (*SessionInfo, error) {
	rawSession, err := security.GenerateSecret()
	if err != nil {
		return nil, err
	}
	sessionHash := s.Sealer.Seal(rawSession)
	csrf := s.Sealer.Seal(rawSession)
	if _, err := tx.Exec(
		`INSERT INTO sessions(hash, expires, csrf) VALUES (?, ?, ?)`,
		sessionHash, expiresMs, csrf,
	); err != nil {
		return nil, err
	}
	return &SessionInfo{
		SessionHash: sessionHash,
		RawSession:  rawSession,
		CSRF:        csrf,
		ExpiresMs:   expiresMs,
		ExpiresAt:   formatSessionExpiry(expiresMs),
	}, nil
}

// formatSessionExpiry renders 0 (never) as "never".
func formatSessionExpiry(expiresMs int64) string {
	if expiresMs <= 0 {
		return "never"
	}
	return time.UnixMilli(expiresMs).UTC().Format("2006-01-02T15:04:05.000Z")
}

// LookupSession validates a raw session cookie token and returns its SessionInfo if active.
// A stored expiry of 0 means the session never expires.
func (s *Store) LookupSession(rawSession string) (*SessionInfo, error) {
	if !security.SecretRegexp.MatchString(rawSession) {
		return nil, nil
	}
	nowMs := s.NowFn().UnixMilli()
	sealed := s.Sealer.Seal(rawSession)

	var expiresMs int64
	var csrf string
	err := s.SQL.QueryRow(
		`SELECT expires, csrf FROM sessions WHERE hash=? AND (expires=0 OR expires>?)`,
		sealed, nowMs,
	).Scan(&expiresMs, &csrf)
	if err == nil {
		return &SessionInfo{
			SessionHash: sealed,
			RawSession:  rawSession,
			CSRF:        s.Sealer.Seal(rawSession),
			ExpiresMs:   expiresMs,
			ExpiresAt:   formatSessionExpiry(expiresMs),
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	legacy := security.LegacyHash(rawSession)
	err = s.SQL.QueryRow(
		`SELECT expires, csrf FROM sessions WHERE hash=? AND (expires=0 OR expires>?)`,
		legacy, nowMs,
	).Scan(&expiresMs, &csrf)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// Migrate legacy row to sealed form and derived CSRF.
	if _, uErr := s.SQL.Exec(
		`UPDATE sessions SET hash=?, csrf=? WHERE hash=?`,
		sealed, sealed, legacy,
	); uErr != nil {
		return nil, uErr
	}
	return &SessionInfo{
		SessionHash: sealed,
		RawSession:  rawSession,
		CSRF:        sealed,
		ExpiresMs:   expiresMs,
		ExpiresAt:   formatSessionExpiry(expiresMs),
	}, nil
}

// IsSessionHashActive checks whether a sealed session hash still exists and has not expired.
func (s *Store) IsSessionHashActive(sessionHash string) bool {
	if sessionHash == "" {
		return false
	}
	nowMs := s.NowFn().UnixMilli()
	var dummy int
	err := s.SQL.QueryRow(
		`SELECT 1 FROM sessions WHERE hash=? AND (expires=0 OR expires>?)`, sessionHash, nowMs,
	).Scan(&dummy)
	return err == nil
}

// DeleteSession deletes the session matching rawSession (logout).
func (s *Store) DeleteSession(rawSession string) (string, error) {
	sealed := s.Sealer.Seal(rawSession)
	_, err := s.SQL.Exec(`DELETE FROM sessions WHERE hash=?`, sealed)
	return sealed, err
}

// CSRFFromSession returns the derived synchronizer CSRF token for rawSession.
func (s *Store) CSRFFromSession(rawSession string) string {
	return s.Sealer.Seal(rawSession)
}
