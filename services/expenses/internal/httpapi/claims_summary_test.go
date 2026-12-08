package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/npavlov/expense-platform/libs/platform/authn"
	"github.com/npavlov/expense-platform/libs/platform/httpx"
	"github.com/npavlov/expense-platform/services/expenses/internal/claims"
)

// countingStore is a claims.Store that can only count. Every other method comes
// from the nil embedded interface and panics, so a summary that lists or reads
// claims answers 500.
type countingStore struct {
	claims.Store
	counts claims.StatusCounts
	err    error    // returned by CountByStatus together with counts
	asked  []string // employee IDs CountByStatus was called with
}

func (s *countingStore) CountByStatus(_ context.Context, employeeID string) (claims.StatusCounts, error) {
	s.asked = append(s.asked, employeeID)
	return s.counts, s.err
}

func newCountingAPI(t *testing.T, store *countingStore, v authn.TokenVerifier) *testAPI {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := NewRouter(Deps{Claims: claims.NewService(store), Verifier: v, Log: log})
	return &testAPI{t: t, h: httpx.Wrap(mux, log, nil)}
}

// The numbers come from the store's count, only the token subject is counted
// whatever identity the request offers, and each count keeps its own key.
func TestClaimSummaryCountsTokenSubjectInStore(t *testing.T) {
	store := &countingStore{counts: claims.StatusCounts{Pending: 700, Approved: 50, Rejected: 3}}
	a := newCountingAPI(t, store, users)

	r := a.do(http.MethodGet, "/v1/claims/summary?employee_id=sub-bob&sub=sub-bob", "alice",
		`{"employee_id":"sub-bob"}`, "X-Employee-ID", "sub-bob")

	want := map[string]any{"pending": 700.0, "approved": 50.0, "rejected": 3.0, "total": 753.0}
	if r.code != http.StatusOK || !maps.Equal(r.body, want) {
		t.Fatalf("summary: %d %v, want 200 %v", r.code, r.body, want)
	}
	if !slices.Equal(store.asked, []string{"sub-alice"}) {
		t.Fatalf("counted for %q, want only sub-alice", store.asked)
	}
}

// A count that fails is an error, never numbers: zeros would tell an employee
// that they have no claims.
func TestClaimSummaryCountFailure(t *testing.T) {
	store := &countingStore{err: errors.New("database unavailable")}
	a := newCountingAPI(t, store, users)

	r := a.do(http.MethodGet, "/v1/claims/summary", "alice", "")

	if r.code != http.StatusInternalServerError || r.body["code"] != "internal" {
		t.Fatalf("summary: %d %v, want 500 internal", r.code, r.body)
	}
}

// A valid token outside the employees group gets the same 403 problem as
// listing claims, and nothing is counted.
func TestClaimSummaryForbiddenAsForListing(t *testing.T) {
	outsiders := fakeVerifier{
		"no-groups":   {Subject: "sub-none"},
		"reviewer":    {Subject: "sub-reviewer", Groups: []string{GroupReviewers}},
		"other-group": {Subject: "sub-auditor", Groups: []string{"auditors"}},
		"look-alike":  {Subject: "sub-alike", Groups: []string{"Employees", "employee", "employees-readonly"}},
	}
	store := &countingStore{}
	a := newCountingAPI(t, store, outsiders)

	for caller := range outsiders {
		// A fixed request ID makes the two problem bodies comparable whole.
		list := a.do(http.MethodGet, "/v1/claims", caller, "", httpx.RequestIDHeader, "req-403")
		summary := a.do(http.MethodGet, "/v1/claims/summary", caller, "", httpx.RequestIDHeader, "req-403")

		if summary.code != http.StatusForbidden || summary.body["code"] != "forbidden" {
			t.Errorf("%s: summary %d %v, want 403 forbidden", caller, summary.code, summary.body)
		}
		if summary.code != list.code || !maps.Equal(summary.body, list.body) ||
			summary.header.Get("Content-Type") != list.header.Get("Content-Type") {
			t.Errorf("%s: summary %d %v differs from listing %d %v", caller, summary.code, summary.body, list.code, list.body)
		}
	}
	if len(store.asked) != 0 {
		t.Errorf("forbidden callers were counted: %q", store.asked)
	}
}
