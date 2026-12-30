package ingest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/db"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/pricing"
)

// Antigravity stores per-conversation telemetry as protobuf blobs inside
// ~/.gemini/antigravity-cli/conversations/<conversation-id>.db. The reader
// passively decodes gen_metadata rows (one per model generation) and resolves
// each generation's UTC timestamp from the step referenced by last_step_index.
const (
	AntigravitySourceVersion = "antigravity.conversations.v1"
	AntigravityCoverage      = "provider_response_usage"
	antigravityBatchLimit    = 200
)

// pbField is a single decoded protobuf wire field.
type pbField struct {
	num  int
	wire int
	u    uint64
	b    []byte
}

// pbFields decodes a protobuf message tolerantly: it returns every complete
// field and stops silently at the first malformed byte.
func pbFields(data []byte) []pbField {
	out := make([]pbField, 0, 8)
	i := 0
	for i < len(data) {
		key, n := pbVarint(data[i:])
		if n == 0 {
			return out
		}
		i += n
		num, wire := int(key>>3), int(key&7)
		if num <= 0 {
			return out
		}
		switch wire {
		case 0:
			v, n := pbVarint(data[i:])
			if n == 0 {
				return out
			}
			i += n
			out = append(out, pbField{num: num, wire: wire, u: v})
		case 2:
			ln, n := pbVarint(data[i:])
			if n == 0 || ln > uint64(len(data)-i-n) {
				return out
			}
			i += n
			out = append(out, pbField{num: num, wire: wire, b: data[i : i+int(ln)]})
			i += int(ln)
		case 1:
			if len(data)-i < 8 {
				return out
			}
			i += 8
		case 5:
			if len(data)-i < 4 {
				return out
			}
			i += 4
		default:
			return out
		}
	}
	return out
}

// pbVarint decodes one base-128 varint, returning 0 consumed bytes on overflow.
func pbVarint(data []byte) (uint64, int) {
	var v uint64
	var shift uint
	for i := 0; i < len(data); i++ {
		b := data[i]
		if shift >= 64 {
			return 0, 0
		}
		v |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return v, i + 1
		}
		shift += 7
	}
	return 0, 0
}

func pbBytes(fs []pbField, num int) []byte {
	for _, f := range fs {
		if f.num == num && f.wire == 2 {
			return f.b
		}
	}
	return nil
}

func pbUint(fs []pbField, num int) (uint64, bool) {
	for _, f := range fs {
		if f.num == num && f.wire == 0 {
			return f.u, true
		}
	}
	return 0, false
}

// agyGeneration is the decoded usage of one model generation.
type agyGeneration struct {
	Model         string
	ResponseID    string
	SessionID     string
	LastStepIndex int64
	HasLastStep   bool
	UncachedInput uint64
	CachedInput   uint64
	Output        uint64
	Reasoning     uint64
	HasReasoning  bool
}

// parseAgyGenMetadata decodes a gen_metadata.data row.
func parseAgyGenMetadata(data []byte) (agyGeneration, bool) {
	var g agyGeneration
	top := pbFields(data)
	innerBytes := pbBytes(top, 1)
	if innerBytes == nil {
		return g, false
	}
	inner := pbFields(innerBytes)
	g.Model = string(pbBytes(inner, 19))
	if usageBytes := pbBytes(inner, 17); usageBytes != nil {
		usage := pbFields(usageBytes)
		innerUsage := usage
		// responseId lives at 17.2.7 inside the nested usage message when present.
		if nested := pbBytes(usage, 2); nested != nil {
			innerUsage = pbFields(nested)
			g.UncachedInput, _ = pbUint(innerUsage, 2)
			g.CachedInput, _ = pbUint(innerUsage, 5)
			g.Output, _ = pbUint(innerUsage, 3)
			g.Reasoning, g.HasReasoning = pbUint(innerUsage, 10)
			g.ResponseID = string(pbBytes(innerUsage, 7))
		}
		if g.UncachedInput == 0 && g.Output == 0 {
			g.UncachedInput, _ = pbUint(usage, 2)
			g.CachedInput, _ = pbUint(usage, 5)
			g.Output, _ = pbUint(usage, 3)
			g.Reasoning, g.HasReasoning = pbUint(usage, 10)
			if g.ResponseID == "" {
				g.ResponseID = string(pbBytes(usage, 7))
			}
		}
	}
	for _, f := range inner {
		if f.num != 20 || f.wire != 2 {
			continue
		}
		kv := pbFields(f.b)
		key := string(pbBytes(kv, 1))
		val := string(pbBytes(kv, 2))
		switch key {
		case "last_step_index":
			if idx, err := strconv.ParseInt(val, 10, 64); err == nil {
				g.LastStepIndex = idx
				g.HasLastStep = true
			}
		case "cascade_id":
			if g.SessionID == "" {
				g.SessionID = val
			}
		}
	}
	return g, g.Model != ""
}

// parseAgyStepTimestamp decodes a steps.metadata row's creation timestamp
// (field 1: seconds at 1.1, nanos at 1.2).
func parseAgyStepTimestamp(data []byte) (time.Time, bool) {
	ts := pbBytes(pbFields(data), 1)
	if ts == nil {
		return time.Time{}, false
	}
	fields := pbFields(ts)
	sec, ok := pbUint(fields, 1)
	if !ok || sec == 0 {
		return time.Time{}, false
	}
	nanos, _ := pbUint(fields, 2)
	return time.Unix(int64(sec), int64(nanos)).UTC(), true
}

// AntigravityReader passively reads Antigravity conversation SQLite DBs.
type AntigravityReader struct {
	store    *db.Store
	root     string
	onChange func()

	mu          sync.Mutex
	status      CollectorStatus
	sigCache    map[string]string
	scanning    bool
	scanPending bool

	watcher    *fsnotify.Watcher
	stopCh     chan struct{}
	debounceMu sync.Mutex
	debounce   *time.Timer
}

// NewAntigravityReader constructs a passive reader rooted at the Antigravity CLI directory.
func NewAntigravityReader(store *db.Store, root string, onChange func()) *AntigravityReader {
	if onChange == nil {
		onChange = func() {}
	}
	return &AntigravityReader{
		store:    store,
		root:     root,
		onChange: onChange,
		status:   CollectorStatus{State: "starting"},
		sigCache: make(map[string]string),
		stopCh:   make(chan struct{}),
	}
}

// Status returns a snapshot of the reader status.
func (r *AntigravityReader) Status() CollectorStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Start enables fsnotify watching and periodic safety scans.
func (r *AntigravityReader) Start() {
	r.setupWatcher()
	r.Scan()
	go func() {
		ticker := time.NewTicker(RescanInterval)
		defer ticker.Stop()
		for {
			select {
			case <-r.stopCh:
				return
			case <-ticker.C:
				r.Scan()
			}
		}
	}()
}

// Stop halts watchers and timers.
func (r *AntigravityReader) Stop() {
	select {
	case <-r.stopCh:
		return
	default:
		close(r.stopCh)
	}
	r.debounceMu.Lock()
	if r.debounce != nil {
		r.debounce.Stop()
	}
	r.debounceMu.Unlock()
	if r.watcher != nil {
		_ = r.watcher.Close()
	}
}

func (r *AntigravityReader) conversationsDir() string {
	if r.root == "" {
		return ""
	}
	return filepath.Join(r.root, "conversations")
}

func (r *AntigravityReader) setupWatcher() {
	dir := r.conversationsDir()
	if dir == "" {
		return
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return
	}
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		return
	}
	r.watcher = w
	go func() {
		for {
			select {
			case <-r.stopCh:
				return
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				if strings.HasSuffix(ev.Name, ".db") && !IsAuxiliaryFile(filepath.Base(ev.Name)) {
					r.schedule(250 * time.Millisecond)
				}
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
			}
		}
	}()
}

func (r *AntigravityReader) schedule(d time.Duration) {
	r.debounceMu.Lock()
	defer r.debounceMu.Unlock()
	if r.debounce != nil {
		r.debounce.Stop()
	}
	r.debounce = time.AfterFunc(d, func() {
		select {
		case <-r.stopCh:
			return
		default:
			r.Scan()
		}
	})
}

// Scan executes a single-flight passive read across all conversation DBs.
func (r *AntigravityReader) Scan() bool {
	r.mu.Lock()
	if r.scanning {
		r.scanPending = true
		r.mu.Unlock()
		return false
	}
	r.scanning = true
	r.mu.Unlock()

	changed := r.scanBody()

	r.mu.Lock()
	r.scanning = false
	rescan := r.scanPending
	r.scanPending = false
	r.mu.Unlock()

	if rescan {
		r.schedule(100 * time.Millisecond)
	}
	return changed
}

func (r *AntigravityReader) scanBody() bool {
	now := r.store.NowFn()
	nowISO := now.UTC().Format("2006-01-02T15:04:05.000Z")
	dir := r.conversationsDir()
	entries, err := os.ReadDir(dir)
	if dir == "" || err != nil {
		r.mu.Lock()
		r.status = CollectorStatus{State: "waiting", Reason: "Sin base de datos", LastScan: nowISO}
		r.mu.Unlock()
		return false
	}

	files := 0
	records := 0
	changed := false
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".db") || IsAuxiliaryFile(entry.Name()) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !IsRegularFile(path) {
			continue
		}
		files++
		n, ch := r.scanFile(path, now)
		records += n
		if ch {
			changed = true
		}
	}

	r.mu.Lock()
	r.status = CollectorStatus{
		State:       "running",
		Version:     AntigravitySourceVersion,
		LastScan:    nowISO,
		Files:       files,
		RecordsRead: records,
	}
	r.mu.Unlock()

	if changed {
		r.onChange()
	}
	return changed
}

// scanFile ingests new generations from one conversation DB, returning the
// number of rows read and whether any event was inserted.
func (r *AntigravityReader) scanFile(path string, now time.Time) (int, bool) {
	sig, err := SQLiteSignature(path)
	if err != nil {
		return 0, false
	}

	r.mu.Lock()
	if r.sigCache[path] == sig.Key {
		r.mu.Unlock()
		return 0, false
	}
	delete(r.sigCache, path)
	r.mu.Unlock()

	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(50)", strings.ReplaceAll(url.PathEscape(absPath), "%2F", "/"))
	srcDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		r.store.RecordError("antigravity_scan_failed", path)
		return 0, false
	}
	defer srcDB.Close()

	cur := sqliteCursor{At: -1}
	var curRaw string
	err = r.store.SQL.QueryRow(`SELECT data FROM cursors WHERE path=?`, path).Scan(&curRaw)
	if err != nil && err != sql.ErrNoRows {
		r.store.RecordError("antigravity_scan_failed", path)
		return 0, false
	}
	if curRaw != "" && json.Unmarshal([]byte(curRaw), &cur) != nil {
		// Replay from the start rather than relying on a partial cursor.
		r.store.RecordError("antigravity_scan_failed", path)
		cur = sqliteCursor{At: -1}
	}
	inodeStr := strconv.FormatUint(sig.Inode, 10)
	if cur.Inode != inodeStr {
		cur.At = -1
		cur.Inode = inodeStr
	}

	stepTimes := r.loadStepTimes(srcDB)

	rows, err := srcDB.Query(`SELECT idx, data FROM gen_metadata WHERE idx > ? ORDER BY idx LIMIT ?`, cur.At, antigravityBatchLimit)
	if err != nil {
		r.store.RecordError("antigravity_scan_failed", path)
		return 0, false
	}
	defer rows.Close()

	activationMs := r.store.ActivationTime().UnixMilli()
	rowCount := 0
	changed := false
	lastIdx := cur.At
	fileMtime := now
	if info, err := os.Stat(path); err == nil {
		fileMtime = info.ModTime()
	}

	for rows.Next() {
		var idx int64
		var blob []byte
		if err := rows.Scan(&idx, &blob); err != nil {
			r.store.RecordError("antigravity_scan_failed", path)
			return rowCount, changed
		}
		rowCount++
		lastIdx = idx
		gen, ok := parseAgyGenMetadata(blob)
		if !ok {
			r.store.RecordError("antigravity_invalid_usage", fmt.Sprintf("%s:%d", filepath.Base(path), idx))
			continue
		}
		occurred := fileMtime
		if gen.HasLastStep {
			if ts, ok := stepTimes[gen.LastStepIndex]; ok {
				occurred = ts
			}
		}
		if occurred.UnixMilli() < activationMs {
			continue
		}

		responseID := gen.ResponseID
		if responseID == "" {
			responseID = fmt.Sprintf("%s:%d", gen.SessionID, idx)
		}
		cached := strconv.FormatUint(gen.CachedInput, 10)
		zero := "0"
		raw := pricing.RawEvent{
			Source:                "antigravity",
			Provider:              antigravityProvider(gen.Model),
			Agent:                 "antigravity",
			Model:                 gen.Model,
			ResponseID:            responseID,
			SessionID:             gen.SessionID,
			Method:                "native",
			SourceVersion:         AntigravitySourceVersion,
			Coverage:              AntigravityCoverage,
			OccurredAt:            occurred.UTC().Format("2006-01-02T15:04:05.000Z"),
			InputTokens:           strconv.FormatUint(gen.UncachedInput+gen.CachedInput, 10),
			OutputTokens:          strconv.FormatUint(gen.Output, 10),
			CachedInputTokens:     &cached,
			CacheWriteInputTokens: &zero,
		}
		if gen.HasReasoning {
			reasoning := strconv.FormatUint(gen.Reasoning, 10)
			raw.ReasoningOutputTokens = &reasoning
		}

		res, err := r.store.InsertEvent(raw)
		if err != nil {
			r.store.RecordError("antigravity_invalid_usage", responseID)
			continue
		}
		if res == "inserted" {
			changed = true
		}
	}
	if err := rows.Err(); err != nil {
		r.store.RecordError("antigravity_scan_failed", path)
		return rowCount, changed
	}

	if rowCount > 0 {
		cur.At = lastIdx
		curBytes, err := json.Marshal(cur)
		if err == nil {
			_, err = r.store.SQL.Exec(
				`INSERT INTO cursors(path, data) VALUES (?, ?) ON CONFLICT(path) DO UPDATE SET data=excluded.data`,
				path, string(curBytes),
			)
		}
		if err != nil {
			r.store.RecordError("antigravity_scan_failed", path)
			return rowCount, changed
		}
	}

	r.mu.Lock()
	// A full batch may have a tail even when the file never changes again.
	// Let Scan coalesce follow-ups across files, one batch per file per pass.
	if rowCount == antigravityBatchLimit {
		r.scanPending = true
	} else {
		r.sigCache[path] = sig.Key
	}
	r.mu.Unlock()
	return rowCount, changed
}

// loadStepTimes maps step idx to its creation timestamp.
func (r *AntigravityReader) loadStepTimes(srcDB *sql.DB) map[int64]time.Time {
	out := make(map[int64]time.Time)
	rows, err := srcDB.Query(`SELECT idx, metadata FROM steps`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var idx int64
		var meta []byte
		if err := rows.Scan(&idx, &meta); err != nil {
			continue
		}
		if ts, ok := parseAgyStepTimestamp(meta); ok {
			out[idx] = ts
		}
	}
	return out
}

// antigravityProvider infers the provider from the model family.
func antigravityProvider(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.HasPrefix(m, "claude"):
		return "anthropic"
	case strings.HasPrefix(m, "gpt"), strings.HasPrefix(m, "o"):
		return "openai"
	default:
		return "google"
	}
}
