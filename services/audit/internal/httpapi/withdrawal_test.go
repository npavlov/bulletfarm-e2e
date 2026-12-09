package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/npavlov/expense-platform/libs/platform/httpx"
	"github.com/npavlov/expense-platform/libs/platform/sigauth"
	"github.com/npavlov/expense-platform/services/audit/internal/events"
)

// Values of contracts/events/examples/expense-withdrawn.v1.json.
const (
	ownerSubject   = "a11ce000-0000-4000-8000-000000000001"
	withdrawnClaim = "019a9f3a-1111-7aaa-8bbb-123456789abf"
	withdrawnEvent = "019aa0b2-4c3d-7e51-8f60-2a3b4c5d6e70"
)

// marker stands for reason text that must not leave the trail.
const marker = "MARKER-51b2-withdrawal-reason"

// mutateWithdrawn returns the withdrawn example with f applied to its
// envelope and data.
func mutateWithdrawn(t *testing.T, f func(env, data map[string]any)) []byte {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal(example(t, "expense-withdrawn.v1.json"), &env); err != nil {
		t.Fatal(err)
	}
	f(env, env["data"].(map[string]any))
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func withEventID(id string) func(env, data map[string]any) {
	return func(e, _ map[string]any) { e["event_id"] = id }
}

func problemCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	return p.Code
}

func TestIngestWithdrawal(t *testing.T) {
	_, internal, store := setup(t)
	body := example(t, "expense-withdrawn.v1.json")

	rec := post(internal, body, signed(body))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"recorded"`) {
		t.Fatalf("first delivery: %d %s", rec.Code, rec.Body)
	}
	if w, ok := store.rows[mustUUID(t, withdrawnEvent)].(events.Withdrawal); !ok || w.Reason == "" {
		t.Fatalf("stored %+v, want the withdrawal with its reason", store.rows)
	}
	// Lost acknowledgement: the same bytes again.
	if rec := post(internal, body, signed(body)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"duplicate"`) {
		t.Fatalf("redelivery: %d %s", rec.Code, rec.Body)
	}

	// Same event ID, different content: refused, also when only the reason differs.
	for name, f := range map[string]func(e, d map[string]any){
		"reason only":   func(_, d map[string]any) { d["reason"] = "Another reason." },
		"reason absent": func(_, d map[string]any) { delete(d, "reason") },
		"amount":        func(_, d map[string]any) { d["amount_cents"] = 4501 },
	} {
		t.Run("conflict/"+name, func(t *testing.T) {
			b := mutateWithdrawn(t, f)
			if rec := post(internal, b, signed(b)); rec.Code != http.StatusConflict || problemCode(t, rec) != "event_conflict" {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		})
	}
	// A decision's event ID sent as a withdrawal, and the reverse, conflict.
	decided := example(t, "expense-decided.v1.json")
	if rec := post(internal, decided, signed(decided)); rec.Code != http.StatusCreated {
		t.Fatalf("decision: %d %s", rec.Code, rec.Body)
	}
	var dec map[string]any
	_ = json.Unmarshal(decided, &dec)
	asWithdrawal := mutateWithdrawn(t, withEventID(dec["event_id"].(string)))
	if rec := post(internal, asWithdrawal, signed(asWithdrawal)); rec.Code != http.StatusConflict {
		t.Fatalf("decision ID as withdrawal: %d %s", rec.Code, rec.Body)
	}
	dec["event_id"] = withdrawnEvent
	asDecision, _ := json.Marshal(dec)
	if rec := post(internal, asDecision, signed(asDecision)); rec.Code != http.StatusConflict {
		t.Fatalf("withdrawal ID as decision: %d %s", rec.Code, rec.Body)
	}
	if len(store.rows) != 2 {
		t.Fatalf("stored %d rows, want 2", len(store.rows))
	}
}

func TestIngestWithdrawalVariants(t *testing.T) {
	_, internal, store := setup(t)
	long := strings.Repeat("ü", events.MaxReasonRunes) // 500 code points, 1000 bytes
	accepted := map[string]struct {
		body   []byte
		reason string
	}{
		"no reason": {mutateWithdrawn(t, func(e, d map[string]any) {
			e["event_id"] = "019aa0b2-4c3d-7e51-8f60-000000000001"
			delete(d, "reason")
		}), ""},
		"500 non-ASCII characters": {mutateWithdrawn(t, func(e, d map[string]any) {
			e["event_id"] = "019aa0b2-4c3d-7e51-8f60-000000000002"
			d["reason"] = long
		}), long},
		"unknown fields": {mutateWithdrawn(t, func(e, d map[string]any) {
			e["event_id"] = "019aa0b2-4c3d-7e51-8f60-000000000003"
			e["trace"] = map[string]any{"span": "x"}
			d["description"] = "not part of the contract"
		}), "Submitted twice by mistake; the same taxi receipt is on another claim."},
	}
	for name, c := range accepted {
		t.Run(name, func(t *testing.T) {
			rec := post(internal, c.body, signed(c.body))
			if rec.Code != http.StatusCreated {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			var ack struct {
				EventID string `json:"event_id"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &ack)
			if w := store.rows[mustUUID(t, ack.EventID)].(events.Withdrawal); w.Reason != c.reason {
				t.Fatalf("stored reason %q, want %q", w.Reason, c.reason)
			}
		})
	}
	for name, b := range map[string][]byte{
		"schema_version 2":   mutateWithdrawn(t, func(e, _ map[string]any) { e["schema_version"] = 2 }),
		"unknown event_type": mutateWithdrawn(t, func(e, _ map[string]any) { e["event_type"] = "ExpenseArchived" }),
	} {
		t.Run(name, func(t *testing.T) {
			rec := post(internal, b, signed(b))
			if rec.Code != http.StatusUnprocessableEntity || problemCode(t, rec) != "unsupported_schema_version" {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		})
	}
	if len(store.rows) != len(accepted) {
		t.Fatalf("stored %d rows, want %d", len(store.rows), len(accepted))
	}
}

// invalidWithdrawals are the bodies of the security criterion: signed, well
// formed JSON, but content the audit trail must not accept. Each carries the
// marker in its reason unless the case replaces the reason.
func invalidWithdrawals(t *testing.T) map[string][]byte {
	long := strings.Repeat("s", 129)
	m := func(f func(e, d map[string]any)) []byte {
		return mutateWithdrawn(t, func(e, d map[string]any) { d["reason"] = marker; f(e, d) })
	}
	return map[string][]byte{
		"missing event_id":       m(func(e, _ map[string]any) { delete(e, "event_id") }),
		"missing occurred_at":    m(func(e, _ map[string]any) { delete(e, "occurred_at") }),
		"missing claim_id":       m(func(_, d map[string]any) { delete(d, "claim_id") }),
		"missing employee_id":    m(func(_, d map[string]any) { delete(d, "employee_id") }),
		"missing withdrawn_by":   m(func(_, d map[string]any) { delete(d, "withdrawn_by") }),
		"missing withdrawn_at":   m(func(_, d map[string]any) { delete(d, "withdrawn_at") }),
		"missing amount_cents":   m(func(_, d map[string]any) { delete(d, "amount_cents") }),
		"employee_id 129 bytes":  m(func(_, d map[string]any) { d["employee_id"], d["withdrawn_by"] = long, long }),
		"withdrawn_by 129 bytes": m(func(_, d map[string]any) { d["withdrawn_by"] = long }),
		"zero amount":            m(func(_, d map[string]any) { d["amount_cents"] = 0 }),
		"negative amount":        m(func(_, d map[string]any) { d["amount_cents"] = -1 }),
		"lower-case currency":    m(func(_, d map[string]any) { d["currency"] = "eur" }),
		"four-letter currency":   m(func(_, d map[string]any) { d["currency"] = "EURO" }),
		"withdrawn_by not owner": m(func(_, d map[string]any) { d["withdrawn_by"] = "sub-rita" }),
		"empty reason":           m(func(_, d map[string]any) { d["reason"] = "" }),
		"501-character reason":   m(func(_, d map[string]any) { d["reason"] = marker + strings.Repeat("ß", 501-len(marker)) }),
		"reason with NUL":        m(func(_, d map[string]any) { d["reason"] = marker + "\x00" }),
		"reason with newline":    m(func(_, d map[string]any) { d["reason"] = marker + "\nlevel=INFO msg=forged" }),
		"reason with escape":     m(func(_, d map[string]any) { d["reason"] = "\x1b]0;" + marker }),
	}
}

func TestIngestWithdrawalRejectsInvalid(t *testing.T) {
	_, internal, store := setup(t)
	for name, b := range invalidWithdrawals(t) {
		t.Run(name, func(t *testing.T) {
			rec := post(internal, b, signed(b))
			if rec.Code != http.StatusUnprocessableEntity || problemCode(t, rec) != "invalid_event" {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if strings.Contains(rec.Body.String(), marker) {
				t.Fatalf("422 echoes the reason: %s", rec.Body)
			}
		})
	}
	if len(store.rows) != 0 {
		t.Fatalf("invalid events stored: %d", len(store.rows))
	}
}

func TestIngestWithdrawalRequiresValidSignature(t *testing.T) {
	_, internal, store := setup(t)
	body := example(t, "expense-withdrawn.v1.json")
	other := []byte(strings.Repeat("o", 32))
	cases := map[string]map[string]string{
		"no signature":            nil,
		"wrong key":               {sigauth.Header: sigauth.Signer{KeyID: "k1", Key: other}.Sign(body)},
		"unknown key ID":          {sigauth.Header: sigauth.Signer{KeyID: "k2", Key: key}.Sign(body)},
		"signature of other body": {sigauth.Header: sigauth.Signer{KeyID: "k1", Key: key}.Sign(example(t, "expense-decided.v1.json"))},
		"user token instead":      {"Authorization": "Bearer owner"},
		"reviewer token instead":  {"Authorization": "Bearer rita"},
		"stale timestamp":         {sigauth.Header: sigauth.Signer{KeyID: "k1", Key: key, Now: func() time.Time { return time.Now().Add(-time.Hour) }}.Sign(body)},
		"future timestamp":        {sigauth.Header: sigauth.Signer{KeyID: "k1", Key: key, Now: func() time.Time { return time.Now().Add(time.Hour) }}.Sign(body)},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			rec := post(internal, body, h)
			if rec.Code != http.StatusUnauthorized || problemCode(t, rec) != "invalid_signature" {
				t.Fatalf("status = %d %s, want 401 invalid_signature", rec.Code, rec.Body)
			}
		})
	}
	// A valid signature on the decision example does not cover a withdrawal body.
	decided := example(t, "expense-decided.v1.json")
	if rec := post(internal, body, signed(decided)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("swapped body: %d", rec.Code)
	}
	if len(store.rows) != 0 {
		t.Fatal("unauthenticated event was stored")
	}
}

func getHistory(h http.Handler, claim, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/audit/claims/"+claim+"/decisions", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHistoryShowsWithdrawal(t *testing.T) {
	public, internal, _ := setup(t)
	body := mutateWithdrawn(t, func(_, d map[string]any) { d["reason"] = marker })
	if rec := post(internal, body, signed(body)); rec.Code != http.StatusCreated {
		t.Fatalf("ingest: %d %s", rec.Code, rec.Body)
	}

	rec := getHistory(public, withdrawnClaim, "rita")
	if rec.Code != http.StatusOK {
		t.Fatalf("reviewer: %d %s", rec.Code, rec.Body)
	}
	var resp struct {
		ClaimID   string           `json:"claim_id"`
		Decisions []map[string]any `json:"decisions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ClaimID != withdrawnClaim || len(resp.Decisions) != 1 {
		t.Fatalf("history = %s", rec.Body)
	}
	e := resp.Decisions[0]
	if e["decision"] != "withdrawn" || e["decided_by"] != ownerSubject || e["decided_at"] != "2026-11-21T14:05:00Z" || e["reason"] != marker {
		t.Fatalf("entry = %v", e)
	}

	// Without a reason the entry has no reason key.
	noReason := mutateWithdrawn(t, func(e, d map[string]any) {
		e["event_id"] = "019aa0b2-4c3d-7e51-8f60-0000000000aa"
		d["claim_id"] = "019a9f3a-1111-7aaa-8bbb-0000000000aa"
		delete(d, "reason")
	})
	if rec := post(internal, noReason, signed(noReason)); rec.Code != http.StatusCreated {
		t.Fatalf("ingest: %d %s", rec.Code, rec.Body)
	}
	rec = getHistory(public, "019a9f3a-1111-7aaa-8bbb-0000000000aa", "rita")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"reason"`) || !strings.Contains(rec.Body.String(), `"withdrawn"`) {
		t.Fatalf("history without reason: %d %s", rec.Code, rec.Body)
	}
}

func TestHistoryWithWithdrawalIsReviewersOnly(t *testing.T) {
	public, internal, _ := setup(t)
	body := mutateWithdrawn(t, func(_, d map[string]any) { d["reason"] = marker })
	post(internal, body, signed(body))

	for name, c := range map[string]struct {
		token string
		want  int
	}{
		"no token":      {"", http.StatusUnauthorized},
		"invalid token": {"forged", http.StatusUnauthorized},
		"employee":      {"alice", http.StatusForbidden},
		"claim owner":   {"owner", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			rec := getHistory(public, withdrawnClaim, c.token)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d", rec.Code, c.want)
			}
			if strings.Contains(rec.Body.String(), marker) {
				t.Fatalf("response contains the reason: %s", rec.Body)
			}
		})
	}
	// The ingest signature does not open the public read.
	req := httptest.NewRequest(http.MethodGet, "/v1/audit/claims/"+withdrawnClaim+"/decisions", nil)
	req.Header.Set(sigauth.Header, sigauth.Signer{KeyID: "k1", Key: key}.Sign(nil))
	rec := httptest.NewRecorder()
	public.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), marker) {
		t.Fatalf("signed read: %d %s", rec.Code, rec.Body)
	}
}

// TestWithdrawalReasonNeverLogged captures everything the service logger
// writes, through the same middleware as production, while the reason is
// recorded, redelivered, refused as a conflict and rejected as invalid.
func TestWithdrawalReasonNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	public, internal, store := setupWithLog(t, log)
	reg := prometheus.NewRegistry()
	internal = httpx.Wrap(internal.(*http.ServeMux), log, httpx.NewMetrics(reg, "internal"))
	public = httpx.Wrap(public.(*http.ServeMux), log, httpx.NewMetrics(reg, "public"))

	withMarker := mutateWithdrawn(t, func(_, d map[string]any) { d["reason"] = "Duplicate: " + marker })
	conflicting := mutateWithdrawn(t, func(_, d map[string]any) { d["reason"] = "Changed: " + marker })
	tooLong := mutateWithdrawn(t, func(e, d map[string]any) {
		e["event_id"] = "019aa0b2-4c3d-7e51-8f60-0000000000b1"
		d["reason"] = marker + strings.Repeat("x", 501-len(marker))
	})
	notOwner := mutateWithdrawn(t, func(e, d map[string]any) {
		e["event_id"] = "019aa0b2-4c3d-7e51-8f60-0000000000b2"
		d["withdrawn_by"] = "sub-rita"
		d["reason"] = marker
	})
	steps := []struct {
		name string
		body []byte
		want int
	}{
		{"recorded", withMarker, http.StatusCreated},
		{"redelivered", withMarker, http.StatusOK},
		{"conflict", conflicting, http.StatusConflict},
		{"reason over 500 characters", tooLong, http.StatusUnprocessableEntity},
		{"withdrawn_by differs", notOwner, http.StatusUnprocessableEntity},
	}
	for _, s := range steps {
		before := logs.Len()
		rec := post(internal, s.body, signed(s.body))
		if rec.Code != s.want {
			t.Fatalf("%s: status %d %s, want %d", s.name, rec.Code, rec.Body, s.want)
		}
		if logs.Len() == before {
			t.Fatalf("%s: nothing was logged, the capture is not working", s.name)
		}
		if strings.Contains(rec.Body.String(), marker) {
			t.Errorf("%s: response echoes the reason: %s", s.name, rec.Body)
		}
	}
	// Reading the trail logs who looked, not what they saw.
	if rec := getHistory(public, withdrawnClaim, "rita"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), marker) {
		t.Fatalf("history: %d %s", rec.Code, rec.Body)
	}
	if len(store.rows) != 1 {
		t.Fatalf("stored %d rows, want 1", len(store.rows))
	}
	if strings.Contains(logs.String(), marker) {
		t.Fatalf("the reason reached the log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "withdrawal recorded") || !strings.Contains(logs.String(), withdrawnEvent) {
		t.Fatalf("expected log lines missing:\n%s", logs.String())
	}
}

func mustUUID(t *testing.T, s string) uuid.UUID {
	t.Helper()
	u, err := uuid.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
