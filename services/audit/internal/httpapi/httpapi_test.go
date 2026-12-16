package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/npavlov/expense-platform/libs/platform/authn"
	"github.com/npavlov/expense-platform/libs/platform/sigauth"
	"github.com/npavlov/expense-platform/services/audit/internal/events"
	"github.com/npavlov/expense-platform/services/audit/internal/storage"
)

type fakeVerifier map[string]authn.Principal

func (f fakeVerifier) Verify(_ context.Context, raw string) (authn.Principal, error) {
	if p, ok := f[raw]; ok {
		return p, nil
	}
	return authn.Principal{}, authn.ErrInvalidToken
}

// memStore mirrors storage.Decisions: one row per event ID across both
// kinds, ErrConflict for a known ID with other content or of the other kind.
type memStore struct {
	mu   sync.Mutex
	rows map[uuid.UUID]events.Event
}

func (m *memStore) record(ev events.Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, _, _ := ev.IDs()
	if prev, ok := m.rows[id]; ok {
		if prev.Type() != ev.Type() || prev.ContentHash() != ev.ContentHash() {
			return false, storage.ErrConflict
		}
		return false, nil
	}
	m.rows[id] = ev
	return true, nil
}

func (m *memStore) Record(_ context.Context, d events.Decision) (bool, error) { return m.record(d) }

func (m *memStore) RecordWithdrawal(_ context.Context, w events.Withdrawal) (bool, error) {
	return m.record(w)
}

func (m *memStore) ByClaim(_ context.Context, id uuid.UUID) ([]storage.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []storage.Entry{}
	for _, ev := range m.rows {
		switch d := ev.(type) {
		case events.Decision:
			if d.ClaimID == id {
				out = append(out, storage.Entry{EventID: d.EventID, ClaimID: d.ClaimID, Decision: d.Decision, DecidedBy: d.DecidedBy, DecidedAt: d.DecidedAt})
			}
		case events.Withdrawal:
			if d.ClaimID == id {
				out = append(out, storage.Entry{EventID: d.EventID, ClaimID: d.ClaimID, EmployeeID: d.EmployeeID,
					AmountCents: d.AmountCents, Currency: d.Currency, Decision: storage.DecisionWithdrawn,
					DecidedBy: d.WithdrawnBy, DecidedAt: d.WithdrawnAt, CorrelationID: d.CorrelationID, Reason: d.Reason})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DecidedAt.Before(out[j].DecidedAt) })
	return out, nil
}

var key = []byte(strings.Repeat("s", 32))

func setup(t *testing.T) (public, internal http.Handler, store *memStore) {
	t.Helper()
	return setupWithLog(t, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func setupWithLog(t *testing.T, log *slog.Logger) (public, internal http.Handler, store *memStore) {
	t.Helper()
	store = &memStore{rows: map[uuid.UUID]events.Event{}}
	d := Deps{
		Store: store,
		Verifier: fakeVerifier{
			"rita":  {Subject: "sub-rita", Groups: []string{"employees", "reviewers"}},
			"alice": {Subject: "sub-alice", Groups: []string{"employees"}},
			// The owner of the claim in expense-withdrawn.v1.json.
			"owner": {Subject: ownerSubject, Groups: []string{"employees"}},
		},
		Signature: sigauth.Verifier{Keys: map[string][]byte{"k1": key}, MaxSkew: time.Minute},
		Log:       log,
		Metrics:   NewMetrics(prometheus.NewRegistry()),
	}
	return NewPublicRouter(d), NewInternalRouter(d), store
}

func example(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../../../contracts/events/examples/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func post(h http.Handler, body []byte, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/events", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func signed(body []byte) map[string]string {
	return map[string]string{sigauth.Header: sigauth.Signer{KeyID: "k1", Key: key}.Sign(body)}
}

func TestIngest(t *testing.T) {
	_, internal, store := setup(t)
	body := example(t, "expense-decided.v1.json")

	if rec := post(internal, body, signed(body)); rec.Code != http.StatusCreated {
		t.Fatalf("first delivery: %d %s", rec.Code, rec.Body)
	}
	// Lost acknowledgement: the producer sends the same event again.
	if rec := post(internal, body, signed(body)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "duplicate") {
		t.Fatalf("redelivery: %d %s", rec.Code, rec.Body)
	}
	if len(store.rows) != 1 {
		t.Fatalf("stored %d rows, want 1", len(store.rows))
	}

	// Same event ID, different content: refused.
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	m["data"].(map[string]any)["amount_cents"] = 999999
	tampered, _ := json.Marshal(m)
	if rec := post(internal, tampered, signed(tampered)); rec.Code != http.StatusConflict {
		t.Fatalf("conflicting redelivery: %d %s", rec.Code, rec.Body)
	}

	v2 := example(t, "expense-decided.v2.json")
	rec := post(internal, v2, signed(v2))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "unsupported_schema_version") {
		t.Fatalf("v2 event: %d %s", rec.Code, rec.Body)
	}
}

// unhandledEvent is an event type that Parse would accept and the ingest
// handler does not know.
type unhandledEvent struct{ id uuid.UUID }

func (unhandledEvent) Type() string { return "ExpenseEdited" }

func (e unhandledEvent) IDs() (uuid.UUID, uuid.UUID, string) { return e.id, uuid.New(), "req-1" }

func (unhandledEvent) ContentHash() [32]byte { return [32]byte{} }

// brokenStore fails every write, like a database that is down.
type brokenStore struct{ memStore }

func (*brokenStore) Record(context.Context, events.Decision) (bool, error) {
	return false, errors.New("connection refused")
}

func (*brokenStore) RecordWithdrawal(context.Context, events.Withdrawal) (bool, error) {
	return false, errors.New("connection refused")
}

// received returns audit_events_received_total by result, without zeros.
func received(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "audit_events_received_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			if v := m.GetCounter().GetValue(); v != 0 {
				out[m.GetLabel()[0].GetValue()] = v
			}
		}
	}
	return out
}

// TestIngestUnhandledTypeIsPermanent: a type that passes Parse but has no
// case in the handler is refused for good. 503 would make the producer retry
// an event that can never succeed.
func TestIngestUnhandledTypeIsPermanent(t *testing.T) {
	reg := prometheus.NewRegistry()
	store := &memStore{rows: map[uuid.UUID]events.Event{}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := Deps{Store: store, Log: log, Metrics: NewMetrics(reg)}

	rec := httptest.NewRecorder()
	ingest(d, log, rec, httptest.NewRequest(http.MethodPost, "/internal/v1/events", nil), unhandledEvent{uuid.New()})

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d %s, want 422", rec.Code, rec.Body)
	}
	if code := problemCode(t, rec); code != "unsupported_schema_version" {
		t.Errorf("code = %q, want unsupported_schema_version", code)
	}
	if len(store.rows) != 0 {
		t.Errorf("stored %d rows, want none", len(store.rows))
	}
	if got := received(t, reg); len(got) != 1 || got["invalid"] != 1 {
		t.Errorf("received counters = %v, want only invalid=1", got)
	}
}

// TestIngestStoreFailureIsRetryable: for a type the handler knows, a store
// failure is temporary, so the producer must try again.
func TestIngestStoreFailureIsRetryable(t *testing.T) {
	for _, name := range []string{"expense-decided.v1.json", "expense-withdrawn.v1.json"} {
		t.Run(name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			internal := NewInternalRouter(Deps{
				Store:     &brokenStore{},
				Signature: sigauth.Verifier{Keys: map[string][]byte{"k1": key}, MaxSkew: time.Minute},
				Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				Metrics:   NewMetrics(reg),
			})
			body := example(t, name)
			rec := post(internal, body, signed(body))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d %s, want 503", rec.Code, rec.Body)
			}
			if code := problemCode(t, rec); code != "unavailable" {
				t.Errorf("code = %q, want unavailable", code)
			}
			if got := received(t, reg); len(got) != 1 || got["error"] != 1 {
				t.Errorf("received counters = %v, want only error=1", got)
			}
		})
	}
}

func TestIngestRequiresValidSignature(t *testing.T) {
	_, internal, store := setup(t)
	body := example(t, "expense-decided.v1.json")
	other := []byte(strings.Repeat("o", 32))
	cases := map[string]map[string]string{
		"no signature":            nil,
		"wrong key":               {sigauth.Header: sigauth.Signer{KeyID: "k1", Key: other}.Sign(body)},
		"signature of other body": {sigauth.Header: sigauth.Signer{KeyID: "k1", Key: key}.Sign([]byte("{}"))},
		"user token instead":      {"Authorization": "Bearer rita"},
		"stale timestamp":         {sigauth.Header: sigauth.Signer{KeyID: "k1", Key: key, Now: func() time.Time { return time.Now().Add(-time.Hour) }}.Sign(body)},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			if rec := post(internal, body, h); rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
	}
	if len(store.rows) != 0 {
		t.Fatal("unauthenticated event was stored")
	}
}

func TestHistoryAccess(t *testing.T) {
	public, internal, _ := setup(t)
	body := example(t, "expense-decided.v1.json")
	post(internal, body, signed(body))
	path := "/v1/audit/claims/019a9f3a-1111-7aaa-8bbb-123456789abc/decisions"

	get := func(h http.Handler, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(public, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous: %d", rec.Code)
	}
	if rec := get(public, "alice"); rec.Code != http.StatusForbidden {
		t.Errorf("employee: %d", rec.Code)
	}
	rec := get(public, "rita")
	if rec.Code != http.StatusOK {
		t.Fatalf("reviewer: %d", rec.Code)
	}
	var resp struct {
		Decisions []storage.Entry `json:"decisions"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Decisions) != 1 || resp.Decisions[0].Decision != "approved" {
		t.Fatalf("history = %+v", resp)
	}

	// Each listener only serves its own routes.
	if rec := get(internal, "rita"); rec.Code != http.StatusNotFound {
		t.Errorf("history on internal listener: %d", rec.Code)
	}
	if rec := post(public, body, signed(body)); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("ingest on public listener: %d", rec.Code)
	}
}
