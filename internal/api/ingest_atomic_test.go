package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/soyaelithia-ui/ai-usage-monitor/internal/db"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/pricing"
)

func postAtomic(t *testing.T, ts *httptest.Server, key, path string, payload map[string]any, wantStatus int) map[string]any {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("status %d, want %d: %+v", resp.StatusCode, wantStatus, result)
	}
	return result
}

func atomicUsage(at time.Time, id string) map[string]any {
	return map[string]any{
		"schema": "usage-monitor.usage.v1", "semantics": "input_includes_cache;output_includes_reasoning",
		"source": "testatomic", "agent": "Test Atomic", "provider": "custom", "model": "atomic-model",
		"responseId": id, "occurredAt": at.Format(time.RFC3339),
		"inputTokens": "1000000", "outputTokens": "0", "cachedInputTokens": "0", "cacheWriteInputTokens": "0",
		"method": "native", "tone": "mint",
		"rate": map[string]any{"input": "2", "output": "8"},
	}
}

type metadataSnapshot struct {
	agents []db.DynamicAgent
	rates  map[string]pricing.ModelRate
}

func getMetadata(t *testing.T, s *db.Store) metadataSnapshot {
	t.Helper()
	agents, err := s.GetDynamicAgents()
	if err != nil {
		t.Fatal(err)
	}
	rates, err := s.GetDynamicPricing()
	if err != nil {
		t.Fatal(err)
	}
	return metadataSnapshot{agents, rates}
}

func assertMetadata(t *testing.T, s *db.Store, want metadataSnapshot) {
	t.Helper()
	if got := getMetadata(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("metadata changed: got %+v, want %+v", got, want)
	}
}

func countRows(t *testing.T, s *db.Store, query string, want int) {
	t.Helper()
	var got int
	if err := s.SQL.QueryRow(query).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: count=%d want=%d err=%v", query, got, want, err)
	}
}

func storedEventJSON(t *testing.T, s *db.Store) string {
	t.Helper()
	var data string
	if err := s.SQL.QueryRow("SELECT data FROM events").Scan(&data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestIngestAtomicMetadataAndDuplicateSemantics(t *testing.T) {
	store, srv, now, key, cleanup := newIngestTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler)
	defer ts.Close()

	original := atomicUsage(*now, "a1")
	// Inline declaration must take precedence over the map and price the
	// same event using the committed value, not a stale pre-transaction rate.
	original["rates"] = map[string]any{"atomic-model": map[string]any{"input": "99", "output": "99"}}
	if result := postAtomic(t, ts, key, "/api/ingest", original, http.StatusOK); result["result"] != "inserted" {
		t.Fatalf("expected inserted, got %+v", result)
	}
	metadata := getMetadata(t, store)
	if len(metadata.agents) != 1 || metadata.agents[0].Name != "Test Atomic" || metadata.rates["atomic-model"].Input != "2" {
		t.Fatalf("metadata not committed: %+v", metadata)
	}
	before := storedEventJSON(t, store)
	var event pricing.CostEstimate
	if err := json.Unmarshal([]byte(before), &event); err != nil || event.CostUSD == nil || *event.CostUSD != "2" {
		t.Fatalf("event was not priced using inline rate: %s (%v)", before, err)
	}

	// Invalid event must not register a new dynamic agent or overwrite rates.
	invalid := atomicUsage(*now, "bad")
	invalid["source"], invalid["agent"] = "otheratomic", "Other"
	invalid["cachedInputTokens"] = "1000001"
	invalid["rate"] = map[string]any{"input": "5", "output": "9"}
	postAtomic(t, ts, key, "/api/ingest", invalid, http.StatusUnprocessableEntity)
	assertMetadata(t, store, metadata)

	// Legacy-format ingestion has the same all-or-nothing guarantee.
	delete(invalid, "schema")
	delete(invalid, "semantics")
	postAtomic(t, ts, key, "/api/ingest", invalid, http.StatusUnprocessableEntity)
	assertMetadata(t, store, metadata)

	mixed := atomicUsage(*now, "mixed")
	mixed["agent"] = "Rename"
	mixed["rates"] = map[string]any{
		"atomic-model": map[string]any{"input": "6", "output": "7"},
		"zz-invalid":   map[string]any{"input": "-1", "output": "9"},
	}
	postAtomic(t, ts, key, "/api/ingest", mixed, http.StatusUnprocessableEntity)
	assertMetadata(t, store, metadata)

	// A valid map followed by an invalid inline declaration is also rejected.
	delete(mixed["rates"].(map[string]any), "zz-invalid")
	mixed["rate"] = map[string]any{"input": "-1", "output": "9"}
	postAtomic(t, ts, key, "/api/ingest", mixed, http.StatusUnprocessableEntity)
	assertMetadata(t, store, metadata)

	// Never truncate oversized maps and silently accept a partial batch.
	oversized := atomicUsage(*now, "oversized")
	rates := make(map[string]any)
	for i := range 33 {
		rates[fmt.Sprintf("new-%d", i)] = map[string]any{"input": "3", "output": "4"}
	}
	oversized["rates"] = rates
	postAtomic(t, ts, key, "/api/ingest", oversized, http.StatusUnprocessableEntity)
	assertMetadata(t, store, metadata)
	countRows(t, store, "SELECT count(*) FROM events", 1)

	// A duplicate is accepted, can declare new rates, and does not reprice
	// historical events or add another row.
	duplicate := atomicUsage(*now, "a1")
	duplicate["tone"] = "blue"
	duplicate["rate"] = map[string]any{"input": "3", "output": "8"}
	if got := postAtomic(t, ts, key, "/api/ingest", duplicate, http.StatusOK)["result"]; got != "duplicate" {
		t.Fatalf("expected duplicate, got %v", got)
	}
	metadata = getMetadata(t, store)
	if metadata.rates["atomic-model"].Input != "3" || metadata.agents[0].Tone != "blue" {
		t.Fatalf("accepted duplicate lost declarations: %+v", metadata)
	}
	countRows(t, store, "SELECT count(*) FROM events", 1)
	if got := storedEventJSON(t, store); got != before {
		t.Fatalf("duplicate repriced history: %s", got)
	}

	// 409 conflicts must keep diagnostic information but not change the
	// accepted event, rates, or registered agent. Preserve the first native
	// conflict even when subsequent conflicting observations arrive.
	conflict := atomicUsage(*now, "a1")
	conflict["inputTokens"] = "123456"
	conflict["tone"] = "rose"
	conflict["rate"] = map[string]any{"input": "100", "output": "100"}
	if got := postAtomic(t, ts, key, "/api/ingest", conflict, http.StatusConflict)["result"]; got != "conflict" {
		t.Fatalf("expected conflict, got %v", got)
	}
	assertMetadata(t, store, metadata)
	countRows(t, store, "SELECT count(*) FROM errors WHERE kind='conflict'", 1)
	countRows(t, store, "SELECT count(*) FROM native_observations o JOIN events e ON e.identity=o.identity WHERE o.fingerprint<>e.fingerprint", 1)
	var firstConflict string
	if err := store.SQL.QueryRow("SELECT fingerprint FROM native_observations").Scan(&firstConflict); err != nil {
		t.Fatal(err)
	}
	conflict["inputTokens"] = "543210"
	postAtomic(t, ts, key, "/api/ingest", conflict, http.StatusConflict)
	var latestConflict string
	if err := store.SQL.QueryRow("SELECT fingerprint FROM native_observations").Scan(&latestConflict); err != nil || latestConflict != firstConflict {
		t.Fatalf("first conflict lost: %q != %q (%v)", latestConflict, firstConflict, err)
	}
	countRows(t, store, "SELECT count(*) FROM errors WHERE kind='conflict'", 1)
	assertMetadata(t, store, metadata)
	if got := storedEventJSON(t, store); got != before {
		t.Fatalf("conflict changed history: %s", got)
	}
}

func TestIngestRollbackOnPersistenceFailure(t *testing.T) {
	store, srv, now, key, cleanup := newIngestTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler)
	defer ts.Close()
	if err := store.UpsertDynamicPricing("atomic-model", pricing.ModelRate{Provider: "custom", Input: "1", Output: "4"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDynamicAgent(db.DynamicAgent{ID: "testatomic", Name: "Original", Reader: "contract", Provider: "custom"}); err != nil {
		t.Fatal(err)
	}
	metadata := getMetadata(t, store)
	if err := store.SaveTextMeasurement(db.TextMeasurement{Source: "testatomic", Provider: "custom", Agent: "Test Atomic", Model: "atomic-model", ResponseID: "a2", OccurredAt: now.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	// Force a database failure after agent, rate, and native observation
	// writes, proving the transaction really rolls back instead of only
	// validating before each separate standalone write.
	if _, err := store.SQL.Exec(`CREATE TRIGGER fail_event BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT, 'synthetic persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	payload := atomicUsage(*now, "a2")
	payload["rates"] = map[string]any{"another-model": map[string]any{"input": "1", "output": "2"}}
	postAtomic(t, ts, key, "/api/ingest", payload, http.StatusUnprocessableEntity)
	assertMetadata(t, store, metadata)
	countRows(t, store, "SELECT count(*) FROM events", 0)
	countRows(t, store, "SELECT count(*) FROM native_observations", 0)
	countRows(t, store, "SELECT count(*) FROM text_measurements", 1)
	if _, err := store.SQL.Exec("DROP TRIGGER fail_event"); err != nil {
		t.Fatal(err)
	}
	postAtomic(t, ts, key, "/api/ingest", payload, http.StatusOK)
	countRows(t, store, "SELECT count(*) FROM events", 1)
	countRows(t, store, "SELECT count(*) FROM native_observations", 1)
	countRows(t, store, "SELECT count(*) FROM text_measurements", 0)
}

func TestAgentRegistrationAtomicRates(t *testing.T) {
	store, srv, _, key, cleanup := newIngestTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler)
	defer ts.Close()
	metadata := getMetadata(t, store)
	payload := map[string]any{
		"id": "registeredatomic", "name": "Registration", "provider": "custom",
		"rates": map[string]any{
			"aa-good": map[string]any{"input": "5", "output": "9"},
			"zz-bad":  map[string]any{"input": "-1", "output": "9"},
		},
	}
	postAtomic(t, ts, key, "/api/agents/register", payload, http.StatusBadRequest)
	assertMetadata(t, store, metadata)
	delete(payload["rates"].(map[string]any), "zz-bad")
	if _, err := store.SQL.Exec(`CREATE TRIGGER fail_agent BEFORE INSERT ON dynamic_agents BEGIN SELECT RAISE(ABORT, 'synthetic agent failure'); END`); err != nil {
		t.Fatal(err)
	}
	postAtomic(t, ts, key, "/api/agents/register", payload, http.StatusBadRequest)
	assertMetadata(t, store, metadata)
	if _, err := store.SQL.Exec("DROP TRIGGER fail_agent"); err != nil {
		t.Fatal(err)
	}
	postAtomic(t, ts, key, "/api/agents/register", payload, http.StatusOK)
	got := getMetadata(t, store)
	if len(got.agents) != 1 || got.rates["aa-good"].Input != "5" {
		t.Fatalf("valid registration did not commit: %+v", got)
	}
}

type atomicTestResolver func(provider, model string) (pricing.ModelRate, bool)

func (r atomicTestResolver) Resolve(provider, model string) (pricing.ModelRate, bool) {
	return r(provider, model)
}

func TestIngestResolverRateIsAtomic(t *testing.T) {
	store, srv, now, key, cleanup := newIngestTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler)
	defer ts.Close()
	calls := 0
	store.SetRateResolver(atomicTestResolver(func(provider, model string) (pricing.ModelRate, bool) {
		calls++
		return pricing.ModelRate{Provider: provider, Input: "4", Output: "16"}, true
	}))
	payload := atomicUsage(*now, "resolver-atomic")
	delete(payload, "rate")
	if _, err := store.SQL.Exec(`CREATE TRIGGER fail_event BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT, 'synthetic persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	postAtomic(t, ts, key, "/api/ingest", payload, http.StatusUnprocessableEntity)
	if metadata := getMetadata(t, store); len(metadata.agents) != 0 || len(metadata.rates) != 0 || calls != 1 {
		t.Fatalf("resolver rate left behind: %+v (calls=%d)", metadata, calls)
	}
	if _, err := store.SQL.Exec("DROP TRIGGER fail_event"); err != nil {
		t.Fatal(err)
	}

	// Resolution can take time; a concurrent declaration may be registered
	// before the event transaction starts. It must take precedence over
	// the stale resolver result and must not deadlock the single connection.
	store.SetRateResolver(atomicTestResolver(func(provider, model string) (pricing.ModelRate, bool) {
		if err := store.UpsertDynamicPricing(model, pricing.ModelRate{Provider: provider, Input: "6", Output: "20"}); err != nil {
			return pricing.ModelRate{}, false
		}
		return pricing.ModelRate{Provider: provider, Input: "4", Output: "16"}, true
	}))
	postAtomic(t, ts, key, "/api/ingest", payload, http.StatusOK)
	if got := getMetadata(t, store).rates["atomic-model"].Input; got != "6" {
		t.Fatalf("resolver overwrote concurrent agent pricing: %q", got)
	}
	var stored pricing.CostEstimate
	if err := json.Unmarshal([]byte(storedEventJSON(t, store)), &stored); err != nil || stored.CostUSD == nil || *stored.CostUSD != "6" {
		t.Fatalf("event did not use current committed pricing: %+v (%v)", stored, err)
	}
}
