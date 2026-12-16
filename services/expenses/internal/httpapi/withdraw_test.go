package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/npavlov/expense-platform/libs/platform/httpx"
	"github.com/npavlov/expense-platform/services/expenses/internal/claims"
)

func withdrawPath(id string) string { return "/v1/claims/" + id + "/withdraw" }

// withdraw sends a JSON body, or an empty body (Content-Length: 0, no
// Content-Type) when body is "".
func (a *testAPI) withdraw(user, id, body string, headers ...string) response {
	a.t.Helper()
	return a.do(http.MethodPost, withdrawPath(id), user, body, headers...)
}

func (a *testAPI) decide(user, id, decision string) response {
	a.t.Helper()
	return a.do(http.MethodPost, "/v1/claims/"+id+"/decision", user, `{"decision":"`+decision+`"}`)
}

func (a *testAPI) stored(id string) claims.Claim {
	a.t.Helper()
	a.store.mu.Lock()
	defer a.store.mu.Unlock()
	return a.store.claims[uuid.MustParse(id)]
}

// lockedBuffer collects log output written from handler goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// newLoggedTestAPI is newTestAPI with the service and access logs captured.
func newLoggedTestAPI(t *testing.T) (*testAPI, *lockedBuffer) {
	logs := &lockedBuffer{}
	store := newMemStore()
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mux := NewRouter(Deps{Claims: claims.NewService(store), Verifier: users, Log: log})
	return &testAPI{t: t, h: httpx.Wrap(mux, log, nil), store: store}, logs
}

func reasonJSON(reason string) string {
	b, _ := json.Marshal(map[string]string{"reason": reason})
	return string(b)
}

func TestWithdrawOwnPendingClaim(t *testing.T) {
	a := newTestAPI(t)
	id := a.mustSubmit("alice")

	r := a.withdraw("alice", id, `{"reason":"Submitted twice by mistake"}`)
	if r.code != http.StatusOK {
		t.Fatalf("withdraw: %d %v", r.code, r.body)
	}
	if r.body["status"] != "withdrawn" || r.body["withdrawn_at"] == nil || r.body["withdrawal_reason"] != "Submitted twice by mistake" {
		t.Fatalf("withdrawn claim = %v", r.body)
	}
	if r.body["decided_by"] != nil || r.body["decided_at"] != nil {
		t.Fatalf("withdrawn claim has a decision: %v", r.body)
	}
	if r.header.Get("Idempotent-Replayed") != "" {
		t.Fatal("first withdrawal marked as replayed")
	}

	got := a.do(http.MethodGet, "/v1/claims/"+id, "alice", "")
	if got.code != http.StatusOK || got.body["status"] != "withdrawn" || got.body["withdrawn_at"] != r.body["withdrawn_at"] ||
		got.body["withdrawal_reason"] != "Submitted twice by mistake" {
		t.Fatalf("owner detail after withdrawal: %d %v", got.code, got.body)
	}
	list := a.do(http.MethodGet, "/v1/claims", "alice", "")
	items := list.body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("own list has %d items", len(items))
	}
	if item := items[0].(map[string]any); item["status"] != "withdrawn" || item["withdrawn_at"] != r.body["withdrawn_at"] ||
		item["withdrawal_reason"] != "Submitted twice by mistake" {
		t.Fatalf("own list item after withdrawal: %v", item)
	}
	if a.store.withdrawals != 1 {
		t.Fatalf("withdrawal events = %d, want 1", a.store.withdrawals)
	}
}

func TestWithdrawWithoutReason(t *testing.T) {
	a := newTestAPI(t)
	for name, body := range map[string]string{
		"empty body":  "",
		"empty JSON":  `{}`,
		"null reason": `{"reason":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			id := a.mustSubmit("alice")
			r := a.withdraw("alice", id, body)
			if r.code != http.StatusOK || r.body["status"] != "withdrawn" || r.body["withdrawn_at"] == nil {
				t.Fatalf("withdraw: %d %v", r.code, r.body)
			}
			if v, ok := r.body["withdrawal_reason"]; !ok || v != nil {
				t.Fatalf("withdrawal_reason = %v (present %v), want null", v, ok)
			}
			if c := a.stored(id); c.WithdrawalReason != nil || c.Status != claims.StatusWithdrawn {
				t.Fatalf("stored claim = %+v", c)
			}
		})
	}
	// The empty-body case really sent Content-Length: 0 and no Content-Type.
	id := a.mustSubmit("alice")
	req := httptest.NewRequest(http.MethodPost, withdrawPath(id), http.NoBody)
	req.Header.Set("Authorization", "Bearer alice")
	if req.ContentLength != 0 || req.Header.Get("Content-Type") != "" {
		t.Fatalf("request has Content-Length %d, Content-Type %q", req.ContentLength, req.Header.Get("Content-Type"))
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("no body: %d %s", rec.Code, rec.Body)
	}
}

func assertProblem(t *testing.T, r response, status int, code string) {
	t.Helper()
	if r.code != status || r.body["code"] != code {
		t.Fatalf("got %d %v, want %d %s", r.code, r.body, status, code)
	}
	if ct := r.header.Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json", ct)
	}
	if rid, _ := r.body["request_id"].(string); rid == "" {
		t.Fatalf("problem without request_id: %v", r.body)
	}
}

func TestWithdrawDecidedOrWithdrawnClaim(t *testing.T) {
	a := newTestAPI(t)
	approved, rejected, withdrawn := a.mustSubmit("alice"), a.mustSubmit("alice"), a.mustSubmit("alice")
	if r := a.decide("rita", approved, "approved"); r.code != http.StatusOK {
		t.Fatal(r.code)
	}
	if r := a.decide("rita", rejected, "rejected"); r.code != http.StatusOK {
		t.Fatal(r.code)
	}
	if r := a.withdraw("alice", withdrawn, ""); r.code != http.StatusOK {
		t.Fatal(r.code)
	}

	assertProblem(t, a.withdraw("alice", approved, ""), http.StatusConflict, "already_decided")
	assertProblem(t, a.withdraw("alice", rejected, `{"reason":"Changed my mind"}`), http.StatusConflict, "already_decided")
	assertProblem(t, a.withdraw("alice", withdrawn, ""), http.StatusConflict, "already_withdrawn")
	assertProblem(t, a.withdraw("alice", withdrawn, `{"reason":"Again"}`, "Idempotency-Key", uuid.NewString()), http.StatusConflict, "already_withdrawn")

	if c := a.stored(approved); c.Status != claims.StatusApproved || c.WithdrawnAt != nil {
		t.Fatalf("approved claim changed: %+v", c)
	}
	if c := a.stored(rejected); c.Status != claims.StatusRejected || c.WithdrawnAt != nil {
		t.Fatalf("rejected claim changed: %+v", c)
	}
	if a.store.withdrawals != 1 {
		t.Fatalf("withdrawal events = %d, want 1", a.store.withdrawals)
	}
}

func TestDecisionOnWithdrawnClaim(t *testing.T) {
	a := newTestAPI(t)
	id := a.mustSubmit("alice")
	pending := a.mustSubmit("bob")
	if r := a.withdraw("alice", id, `{"reason":"Wrong trip"}`); r.code != http.StatusOK {
		t.Fatal(r.code)
	}
	for _, d := range []string{"approved", "rejected"} {
		assertProblem(t, a.decide("rita", id, d), http.StatusConflict, "already_withdrawn")
	}
	if a.store.events != 0 {
		t.Fatalf("decision events = %d, want 0", a.store.events)
	}
	got := a.do(http.MethodGet, "/v1/claims/"+id, "alice", "")
	if got.body["status"] != "withdrawn" || got.body["decided_by"] != nil {
		t.Fatalf("claim after decision attempts: %v", got.body)
	}

	// The review queue lists the pending claim only.
	q := a.do(http.MethodGet, "/v1/review/claims", "rita", "")
	items := q.body["items"].([]any)
	if q.code != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["id"] != pending {
		t.Fatalf("review queue: %d %v", q.code, q.body)
	}
}

func TestWithdrawIdempotencyKey(t *testing.T) {
	a := newTestAPI(t)
	id, other := a.mustSubmit("alice"), a.mustSubmit("alice")
	key := "withdraw-" + uuid.NewString()
	body := `{"reason":"Duplicate"}`

	first := a.withdraw("alice", id, body, "Idempotency-Key", key)
	if first.code != http.StatusOK {
		t.Fatalf("first: %d %v", first.code, first.body)
	}
	again := a.withdraw("alice", id, body, "Idempotency-Key", key)
	if again.code != http.StatusOK || again.header.Get("Idempotent-Replayed") != "true" ||
		again.body["id"] != id || again.body["withdrawn_at"] != first.body["withdrawn_at"] || again.body["withdrawal_reason"] != "Duplicate" {
		t.Fatalf("replay: %d %v %v", again.code, again.header, again.body)
	}
	if a.store.withdrawals != 1 {
		t.Fatalf("withdrawal events after replay = %d, want 1", a.store.withdrawals)
	}

	assertProblem(t, a.withdraw("alice", id, `{"reason":"Another reason"}`, "Idempotency-Key", key), http.StatusUnprocessableEntity, "idempotency_key_reused")
	assertProblem(t, a.withdraw("alice", id, "", "Idempotency-Key", key), http.StatusUnprocessableEntity, "idempotency_key_reused")
	assertProblem(t, a.withdraw("alice", other, body, "Idempotency-Key", key), http.StatusUnprocessableEntity, "idempotency_key_reused")
	if c := a.stored(other); c.Status != claims.StatusPending {
		t.Fatalf("other claim changed by a reused key: %+v", c)
	}
	// A repeat without the key, or with another key, is a conflict.
	assertProblem(t, a.withdraw("alice", id, body), http.StatusConflict, "already_withdrawn")
	assertProblem(t, a.withdraw("alice", id, body, "Idempotency-Key", uuid.NewString()), http.StatusConflict, "already_withdrawn")

	// Keys share the caller's namespace with claim submission.
	submitKey := "submit-" + uuid.NewString()
	if r := a.submit("alice", submitKey, 1200, "Taxi"); r.code != http.StatusCreated {
		t.Fatal(r.code)
	}
	assertProblem(t, a.withdraw("alice", other, "", "Idempotency-Key", submitKey), http.StatusUnprocessableEntity, "idempotency_key_reused")
	if a.store.withdrawals != 1 {
		t.Fatalf("withdrawal events = %d, want 1", a.store.withdrawals)
	}
}

// TestWithdrawForeignClaim: Bob holds a valid employee token and knows
// Alice's claim IDs. In every status the answer is the one for an unknown
// claim, and nothing changes.
func TestWithdrawForeignClaim(t *testing.T) {
	a := newTestAPI(t)
	byStatus := map[string]string{
		"pending":   a.mustSubmit("alice"),
		"approved":  a.mustSubmit("alice"),
		"rejected":  a.mustSubmit("alice"),
		"withdrawn": a.mustSubmit("alice"),
	}
	a.decide("rita", byStatus["approved"], "approved")
	a.decide("rita", byStatus["rejected"], "rejected")
	a.withdraw("alice", byStatus["withdrawn"], "")

	unknown := a.withdraw("bob", uuid.NewString(), "")
	assertProblem(t, unknown, http.StatusNotFound, "not_found")
	malformed := a.withdraw("bob", "not-a-uuid", "")
	assertProblem(t, malformed, http.StatusNotFound, "not_found")
	withoutRequestID := func(b map[string]any) string {
		c := map[string]any{}
		for k, v := range b {
			if k != "request_id" {
				c[k] = v
			}
		}
		out, _ := json.Marshal(c)
		return string(out)
	}
	want := withoutRequestID(unknown.body)
	if withoutRequestID(malformed.body) != want {
		t.Fatalf("malformed ID body %v differs from unknown ID body %v", malformed.body, unknown.body)
	}

	before := map[string]claims.Claim{}
	for status, id := range byStatus {
		before[status] = a.stored(id)
	}
	withdrawals := a.store.withdrawals
	for status, id := range byStatus {
		t.Run(status, func(t *testing.T) {
			for _, r := range []response{
				a.withdraw("bob", id, ""),
				a.withdraw("bob", id, `{"reason":"Not mine"}`),
				a.withdraw("bob", id, `{"reason":"Not mine"}`, "Idempotency-Key", "bob-key-"+status),
			} {
				assertProblem(t, r, http.StatusNotFound, "not_found")
				if got := withoutRequestID(r.body); got != want {
					t.Fatalf("body %s differs from the unknown-claim body %s", got, want)
				}
				if r.header.Get("Idempotent-Replayed") != "" {
					t.Fatal("foreign claim served as a replay")
				}
			}
			if after := a.stored(id); after.Status != before[status].Status || after.WithdrawnAt != before[status].WithdrawnAt ||
				after.WithdrawalReason != before[status].WithdrawalReason {
				t.Fatalf("claim changed: %+v -> %+v", before[status], after)
			}
		})
	}
	if a.store.withdrawals != withdrawals {
		t.Fatalf("foreign withdrawals wrote %d events", a.store.withdrawals-withdrawals)
	}
	// A failed attempt does not keep Bob's key: he can use it for his own claim.
	own := a.mustSubmit("bob")
	if r := a.withdraw("bob", own, `{"reason":"Not mine"}`, "Idempotency-Key", "bob-key-pending"); r.code != http.StatusOK || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("bob's own claim with a key from a failed attempt: %d %v", r.code, r.body)
	}
}

// TestWithdrawGroupRule: authentication and the group check answer before
// the handler runs, so the claim is never read.
func TestWithdrawGroupRule(t *testing.T) {
	a := newTestAPI(t)
	id := a.mustSubmit("alice")
	reads := a.store.reads
	cases := []struct {
		user   string
		status int
		code   string
	}{
		{"victor", http.StatusForbidden, "forbidden"},
		{"nobody", http.StatusForbidden, "forbidden"},
		{"", http.StatusUnauthorized, "unauthenticated"},
		{"invalid-token", http.StatusUnauthorized, "unauthenticated"},
	}
	for _, tc := range cases {
		t.Run(tc.user, func(t *testing.T) {
			assertProblem(t, a.withdraw(tc.user, id, `{"reason":"x"}`, "Idempotency-Key", uuid.NewString()), tc.status, tc.code)
		})
	}
	if a.store.reads != reads {
		t.Fatalf("rejected callers caused %d store reads", a.store.reads-reads)
	}
	if c := a.stored(id); c.Status != claims.StatusPending {
		t.Fatalf("claim changed: %+v", c)
	}
	// A caller in both groups may withdraw their own claim.
	ritas := a.mustSubmit("rita")
	if r := a.withdraw("rita", ritas, ""); r.code != http.StatusOK {
		t.Fatalf("employee who is also a reviewer: %d %v", r.code, r.body)
	}
}

func TestWithdrawInputBoundaries(t *testing.T) {
	a := newTestAPI(t)
	id := a.mustSubmit("alice")
	reads := a.store.reads
	key := func() []string { return []string{"Idempotency-Key", uuid.NewString()} }
	cases := []struct {
		name    string
		body    string
		headers []string
		want    int
		code    string
	}{
		{"501 characters", reasonJSON(strings.Repeat("x", 501)), key(), 422, "validation_failed"},
		{"501 non-ASCII characters", reasonJSON(strings.Repeat("я", 501)), nil, 422, "validation_failed"},
		{"empty reason", `{"reason":""}`, nil, 422, "validation_failed"},
		{"blank reason", `{"reason":"  \t "}`, key(), 422, "validation_failed"},
		{"newline", reasonJSON("Wrong\ntrip"), nil, 422, "validation_failed"},
		{"bell", reasonJSON("Wrong\u0007trip"), nil, 422, "validation_failed"},
		{"NUL", `{"reason":"Wrong\u0000trip"}`, nil, 422, "validation_failed"},
		{"escape sequence", reasonJSON("\u001b[31mred"), nil, 422, "validation_failed"},
		{"C1 control", reasonJSON("Wrong\u0085trip"), nil, 422, "validation_failed"},
		{"unknown field", `{"reason":"x","status":"approved"}`, nil, 400, "malformed_body"},
		{"mass assignment: employee", `{"employee_id":"sub-bob"}`, nil, 400, "malformed_body"},
		{"reason as number", `{"reason":5}`, nil, 400, "malformed_body"},
		{"array body", `[{"reason":"x"}]`, nil, 400, "malformed_body"},
		{"two objects", `{"reason":"x"}{"reason":"y"}`, nil, 400, "malformed_body"},
		{"body too large", reasonJSON(strings.Repeat("x", 5000)), nil, 413, "body_too_large"},
		{"short key", `{"reason":"x"}`, []string{"Idempotency-Key", "abc"}, 400, "idempotency_key_invalid"},
		{"key with space", `{"reason":"x"}`, []string{"Idempotency-Key", "has space here"}, 400, "idempotency_key_invalid"},
		{"empty key", `{"reason":"x"}`, []string{"Idempotency-Key", ""}, 400, "idempotency_key_invalid"},
		{"too long key", `{"reason":"x"}`, []string{"Idempotency-Key", strings.Repeat("k", 129)}, 400, "idempotency_key_invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := a.withdraw("alice", id, tc.body, tc.headers...)
			assertProblem(t, r, tc.want, tc.code)
			if tc.code == "validation_failed" {
				if d, _ := r.body["detail"].(string); !strings.HasPrefix(d, "reason:") {
					t.Fatalf("detail %q does not name reason", d)
				}
			}
		})
	}

	// Two Idempotency-Key headers are not one well-formed key.
	req := httptest.NewRequest(http.MethodPost, withdrawPath(id), http.NoBody)
	req.Header.Set("Authorization", "Bearer alice")
	req.Header.Add("Idempotency-Key", "key-aaaaaaaa")
	req.Header.Add("Idempotency-Key", "key-bbbbbbbb")
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "idempotency_key_invalid") {
		t.Fatalf("two keys: %d %s", rec.Code, rec.Body)
	}
	// A non-JSON body is 415.
	req = httptest.NewRequest(http.MethodPost, withdrawPath(id), strings.NewReader("reason=x"))
	req.Header.Set("Authorization", "Bearer alice")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("form body: %d", rec.Code)
	}

	if a.store.reads != reads {
		t.Fatalf("rejected input caused %d store reads", a.store.reads-reads)
	}
	if c := a.stored(id); c.Status != claims.StatusPending || a.store.withdrawals != 0 {
		t.Fatalf("invalid requests changed the claim: %+v", c)
	}

	// The limit is 500 characters, not bytes: both are accepted.
	for _, reason := range []string{strings.Repeat("x", 500), strings.Repeat("я", 500)} {
		c := a.mustSubmit("alice")
		r := a.withdraw("alice", c, reasonJSON(reason))
		if r.code != http.StatusOK || r.body["withdrawal_reason"] != reason {
			t.Fatalf("500-character reason: %d %v", r.code, r.body["code"])
		}
	}
}

// TestWithdrawKeyScopedToCaller: Bob replaying Alice's key and body against
// Alice's claim is not served her claim; the same key is independent for him.
func TestWithdrawKeyScopedToCaller(t *testing.T) {
	a := newTestAPI(t)
	alices, bobs := a.mustSubmit("alice"), a.mustSubmit("bob")
	key := "shared-" + uuid.NewString()
	body := `{"reason":"Duplicate"}`
	if r := a.withdraw("alice", alices, body, "Idempotency-Key", key); r.code != http.StatusOK {
		t.Fatal(r.code)
	}

	r := a.withdraw("bob", alices, body, "Idempotency-Key", key)
	assertProblem(t, r, http.StatusNotFound, "not_found")
	if r.header.Get("Idempotent-Replayed") != "" || r.body["id"] != nil {
		t.Fatalf("bob was served alice's claim: %v %v", r.header, r.body)
	}

	r = a.withdraw("bob", bobs, body, "Idempotency-Key", key)
	if r.code != http.StatusOK || r.header.Get("Idempotent-Replayed") != "" || r.body["id"] != bobs || r.body["employee_id"] != "sub-bob" {
		t.Fatalf("bob's own withdrawal with the same key: %d %v %v", r.code, r.header, r.body)
	}
	if a.store.withdrawals != 2 {
		t.Fatalf("withdrawal events = %d, want 2", a.store.withdrawals)
	}
}

// TestWithdrawReasonNeverLogged sends a marker as the reason through every
// outcome of the endpoint and checks the service and access logs.
func TestWithdrawReasonNeverLogged(t *testing.T) {
	const marker = "MARKER-reason-7f3a9c"
	a, logs := newLoggedTestAPI(t)
	id, decided := a.mustSubmit("alice"), a.mustSubmit("alice")
	a.decide("rita", decided, "approved")
	key := "log-key-" + uuid.NewString()
	withMarker := reasonJSON(marker)

	responses := []response{
		a.withdraw("alice", id, withMarker, "Idempotency-Key", key),                    // success
		a.withdraw("alice", id, withMarker, "Idempotency-Key", key),                    // replay
		a.withdraw("alice", id, reasonJSON(marker+" changed"), "Idempotency-Key", key), // key reused
		a.withdraw("alice", id, withMarker),                                            // already withdrawn
		a.withdraw("alice", decided, withMarker),                                       // already decided
		a.withdraw("bob", id, withMarker),                                              // not the owner
		a.withdraw("alice", uuid.NewString(), withMarker),                              // unknown claim
		a.withdraw("alice", id, reasonJSON(marker+strings.Repeat("x", 500))),           // too long
		a.withdraw("alice", id, reasonJSON(marker+"\u0007")),                           // control character
		a.withdraw("alice", id, `{"reason":"`+marker+`","extra":"`+marker+`"}`),        // unknown field
		a.withdraw("alice", id, `{"reason":"`+marker+`"`),                              // truncated JSON
		a.withdraw("victor", id, withMarker),                                           // forbidden
		a.withdraw("alice", id, withMarker, "Idempotency-Key", "bad key "+marker),      // invalid key
	}
	if responses[0].code != http.StatusOK || responses[1].header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("setup: %d, replay %v", responses[0].code, responses[1].header)
	}
	for i, r := range responses[2:] {
		if r.code < 400 {
			t.Fatalf("case %d unexpectedly succeeded: %d", i+2, r.code)
		}
		// Error details never echo the submitted reason either.
		if d, _ := r.body["detail"].(string); strings.Contains(d, marker) {
			t.Fatalf("case %d: detail echoes the reason: %q", i+2, d)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "claim withdrawn") {
		t.Fatalf("expected the success log line, got:\n%s", out)
	}
	if strings.Contains(out, marker) || strings.Contains(out, "MARKER") {
		t.Fatalf("the reason was written to the log:\n%s", out)
	}
}
