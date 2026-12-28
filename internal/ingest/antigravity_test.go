package ingest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/soyaelithia-ui/ai-usage-monitor/internal/db"
)

func pbTestTag(num, wire int) []byte {
	return pbTestVarint(uint64(num)<<3 | uint64(wire))
}

func pbTestVarint(v uint64) []byte {
	out := make([]byte, 0, 10)
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func pbTestVarintField(num int, v uint64) []byte {
	return append(pbTestTag(num, 0), pbTestVarint(v)...)
}

func pbTestBytesField(num int, b []byte) []byte {
	out := append(pbTestTag(num, 2), pbTestVarint(uint64(len(b)))...)
	return append(out, b...)
}

func pbTestMsg(fields ...[]byte) []byte {
	var out []byte
	for _, f := range fields {
		out = append(out, f...)
	}
	return out
}

func TestAntigravityReaderIngestsProtobufUsage(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store, err := db.Open(filepath.Join(dir, "mon.db"), "", func() time.Time { return now })
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	root := filepath.Join(dir, "antigravity-cli")
	convDir := filepath.Join(root, "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatalf("mkdir conversations: %v", err)
	}
	convPath := filepath.Join(convDir, "conv-1.db")
	conv, err := sql.Open("sqlite", convPath)
	if err != nil {
		t.Fatalf("open conversation db: %v", err)
	}
	_, err = conv.Exec(`
		CREATE TABLE gen_metadata (idx integer, data blob, size integer NOT NULL DEFAULT 0, PRIMARY KEY (idx));
		CREATE TABLE steps (idx integer, step_type integer NOT NULL DEFAULT 0, status integer NOT NULL DEFAULT 0, has_subtrajectory numeric NOT NULL DEFAULT false, metadata blob, PRIMARY KEY (idx));
	`)
	if err != nil {
		t.Fatalf("create conversation schema: %v", err)
	}

	stepTS := now.Add(time.Minute)
	stepMeta := pbTestMsg(pbTestBytesField(1, pbTestMsg(
		pbTestVarintField(1, uint64(stepTS.Unix())),
		pbTestVarintField(2, 0),
	)))
	if _, err := conv.Exec(`INSERT INTO steps(idx, metadata) VALUES (2, ?)`, stepMeta); err != nil {
		t.Fatalf("insert step: %v", err)
	}

	usage := pbTestMsg(
		pbTestVarintField(2, 2770), // uncached input
		pbTestVarintField(3, 1231), // output
		pbTestVarintField(5, 231),  // cached input
		pbTestVarintField(10, 546), // reasoning output
		pbTestBytesField(7, []byte("resp-abc")),
	)
	inner := pbTestMsg(
		pbTestBytesField(17, pbTestMsg(pbTestBytesField(2, usage))),
		pbTestBytesField(19, []byte("gemini-4-hydrogen-tiered-high")),
		pbTestBytesField(20, pbTestMsg(pbTestBytesField(1, []byte("cascade_id")), pbTestBytesField(2, []byte("conv-1")))),
		pbTestBytesField(20, pbTestMsg(pbTestBytesField(1, []byte("last_step_index")), pbTestBytesField(2, []byte("2")))),
	)
	if _, err := conv.Exec(`INSERT INTO gen_metadata(idx, data) VALUES (0, ?)`, pbTestMsg(pbTestBytesField(1, inner))); err != nil {
		t.Fatalf("insert gen_metadata: %v", err)
	}
	_ = conv.Close()

	rdr := NewAntigravityReader(store, root, nil)
	if !rdr.Scan() {
		t.Fatal("expected first scan to ingest an event")
	}
	if rdr.Scan() {
		t.Fatal("expected second scan to be a no-op")
	}

	var count int
	if err := store.SQL.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&count); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 event, got %d", count)
	}

	var dataJSON string
	if err := store.SQL.QueryRow(`SELECT data FROM events LIMIT 1`).Scan(&dataJSON); err != nil {
		t.Fatalf("read event: %v", err)
	}
	var stored struct {
		Model             string  `json:"model"`
		ResponseID        string  `json:"responseId"`
		InputTokens       string  `json:"inputTokens"`
		OutputTokens      string  `json:"outputTokens"`
		CachedInputTokens string  `json:"cachedInputTokens"`
		ReasoningTokens   *string `json:"reasoningOutputTokens"`
		OccurredAt        string  `json:"occurredAt"`
		CostUSD           *string `json:"costUsd"`
	}
	if err := json.Unmarshal([]byte(dataJSON), &stored); err != nil {
		t.Fatalf("decode stored event: %v", err)
	}
	if stored.Model != "gemini-4-hydrogen-tiered-high" {
		t.Fatalf("unexpected model %q", stored.Model)
	}
	if stored.ResponseID != "resp-abc" {
		t.Fatalf("unexpected responseId %q", stored.ResponseID)
	}
	if stored.InputTokens != "3001" { // 2770 uncached + 231 cached
		t.Fatalf("unexpected inputTokens %q", stored.InputTokens)
	}
	if stored.OutputTokens != "1231" || stored.CachedInputTokens != "231" {
		t.Fatalf("unexpected output/cached tokens: %q/%q", stored.OutputTokens, stored.CachedInputTokens)
	}
	if stored.ReasoningTokens == nil || *stored.ReasoningTokens != "546" {
		t.Fatalf("unexpected reasoning tokens: %v", stored.ReasoningTokens)
	}
	wantTS := stepTS.UTC().Format("2006-01-02T15:04:05.000Z")
	if stored.OccurredAt != wantTS {
		t.Fatalf("expected occurredAt %s, got %s", wantTS, stored.OccurredAt)
	}
	if stored.CostUSD == nil || *stored.CostUSD == "0" {
		t.Fatalf("expected a priced event via tiered model normalization, got costUsd=%v", stored.CostUSD)
	}
}

func TestParseAgyGenMetadataRejectsMalformed(t *testing.T) {
	if _, ok := parseAgyGenMetadata([]byte{0xff, 0xff}); ok {
		t.Fatal("malformed blob must not decode")
	}
	if _, ok := parseAgyStepTimestamp([]byte{0xff}); ok {
		t.Fatal("malformed step metadata must not decode")
	}
}

func antigravityBatchReader(t *testing.T, count int) (*AntigravityReader, string) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().Add(-time.Hour)
	store, err := db.Open(filepath.Join(dir, "mon.db"), "", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := os.Mkdir(filepath.Join(dir, "conversations"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "conversations", "batch.db")
	src, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.Exec(`CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE steps(idx INTEGER PRIMARY KEY, metadata BLOB)`); err != nil {
		t.Fatal(err)
	}
	tx, err := src.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < count; i++ {
		usage := pbTestMsg(pbTestVarintField(2, 10), pbTestVarintField(3, 2),
			pbTestBytesField(7, []byte(fmt.Sprintf("response-%d", i))))
		inner := pbTestMsg(pbTestBytesField(17, pbTestMsg(pbTestBytesField(2, usage))),
			pbTestBytesField(19, []byte("gemini-4-hydrogen-tiered-high")))
		if _, err := tx.Exec(`INSERT INTO gen_metadata VALUES (?, ?)`, i, pbTestBytesField(1, inner)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	reader := NewAntigravityReader(store, dir, nil)
	t.Cleanup(reader.Stop)
	return reader, path
}

func TestAntigravityDrainsUnchangedSource(t *testing.T) {
	for _, count := range []int{201, 400, 401} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			r, path := antigravityBatchReader(t, count)
			for offset := 0; offset <= count; offset += antigravityBatchLimit {
				r.scanPending = false
				n, changed := r.scanFile(path, r.store.NowFn())
				want := min(antigravityBatchLimit, count-offset)
				if r.scanPending != (want == antigravityBatchLimit) {
					t.Fatalf("at %d: pending follow-up = %t", offset, r.scanPending)
				}
				if n != want || changed != (want > 0) {
					t.Fatalf("at %d: read %d, changed %t, want %d rows", offset, n, changed, want)
				}
			}
			if r.sigCache[path] == "" {
				t.Fatal("missing signature after last batch")
			}
			if n, changed := r.scanFile(path, r.store.NowFn()); n != 0 || changed {
				t.Fatalf("idle scan read %d, changed %t", n, changed)
			}
			var got int
			if err := r.store.SQL.QueryRow("SELECT COUNT(*) FROM events").Scan(&got); err != nil || got != count {
				t.Fatalf("stored %d events, want %d: %v", got, count, err)
			}
		})
	}
}

func TestAntigravityRetriesFailedCursorWrite(t *testing.T) {
	r, path := antigravityBatchReader(t, 1)
	if _, err := r.store.SQL.Exec(`CREATE TRIGGER fail_cursor BEFORE INSERT ON cursors
		BEGIN SELECT RAISE(FAIL, 'cursor unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if n, changed := r.scanFile(path, r.store.NowFn()); n != 1 || !changed {
		t.Fatalf("first scan read %d, changed %t", n, changed)
	}
	if _, err := r.store.SQL.Exec("DROP TRIGGER fail_cursor"); err != nil {
		t.Fatal(err)
	}
	if n, changed := r.scanFile(path, r.store.NowFn()); n != 1 || changed {
		t.Fatalf("retry read %d, changed %t", n, changed)
	}
}
