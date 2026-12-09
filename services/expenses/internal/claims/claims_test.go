package claims

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestNewClaimValidate(t *testing.T) {
	cases := []struct {
		name  string
		in    NewClaim
		field string // "" means valid
	}{
		{"taxi", NewClaim{1200, "Taxi"}, ""},
		{"max amount", NewClaim{MaxAmountCents, "Laptop"}, ""},
		{"unicode", NewClaim{500, "Такси до аэропорта"}, ""},
		{"zero", NewClaim{0, "Taxi"}, "amount_cents"},
		{"negative", NewClaim{-1, "Taxi"}, "amount_cents"},
		{"over max", NewClaim{MaxAmountCents + 1, "Taxi"}, "amount_cents"},
		{"empty description", NewClaim{1200, ""}, "description"},
		{"blank description", NewClaim{1200, " \t "}, "description"},
		{"newline", NewClaim{1200, "Taxi\nreceipt"}, "description"},
		{"nul byte", NewClaim{1200, "Taxi\x00"}, "description"},
		{"invalid utf8", NewClaim{1200, "\xff"}, "description"},
		{"max length", NewClaim{1200, strings.Repeat("я", MaxDescriptionRunes)}, ""},
		{"too long", NewClaim{1200, strings.Repeat("a", MaxDescriptionRunes+1)}, "description"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.in.Validate()
			if tc.field == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Field != tc.field {
				t.Fatalf("err = %v, want validation error on %s", err, tc.field)
			}
		})
	}
}

func TestHashDependsOnContent(t *testing.T) {
	a := NewClaim{1200, "Taxi"}.Hash()
	if a != (NewClaim{1200, "Taxi"}).Hash() {
		t.Fatal("same request, different hash")
	}
	if a == (NewClaim{1201, "Taxi"}).Hash() || a == (NewClaim{1200, "Taxi "}).Hash() {
		t.Fatal("different request, same hash")
	}
}

func TestValidIdempotencyKey(t *testing.T) {
	for _, k := range []string{uuid.NewString(), "order-2026-11-20:1", strings.Repeat("k", 128)} {
		if !ValidIdempotencyKey(k) {
			t.Errorf("%q rejected", k)
		}
	}
	for _, k := range []string{"", "short", "has space here", "semi;colon-key", strings.Repeat("k", 129)} {
		if ValidIdempotencyKey(k) {
			t.Errorf("%q accepted", k)
		}
	}
}

func TestCanView(t *testing.T) {
	c := Claim{EmployeeID: "alice"}
	if !CanView(Viewer{Subject: "alice"}, c) {
		t.Error("owner cannot view own claim")
	}
	if CanView(Viewer{Subject: "bob"}, c) {
		t.Error("another employee can view the claim")
	}
	if !CanView(Viewer{Subject: "rita", IsReviewer: true}, c) {
		t.Error("reviewer cannot view the claim")
	}
}

func TestCheckDecision(t *testing.T) {
	rita := "rita"
	now := time.Now()
	pending := Claim{EmployeeID: "alice", Status: StatusPending}
	approvedByRita := Claim{EmployeeID: "alice", Status: StatusApproved, DecidedBy: &rita, DecidedAt: &now}

	cases := []struct {
		name       string
		c          Claim
		reviewer   string
		d          Decision
		wantReplay bool
		wantErr    error
	}{
		{"first decision", pending, "rita", DecisionApproved, false, nil},
		{"self approval", Claim{EmployeeID: "rita", Status: StatusPending}, "rita", DecisionApproved, false, ErrSelfDecision},
		{"self rejection", Claim{EmployeeID: "rita", Status: StatusPending}, "rita", DecisionRejected, false, ErrSelfDecision},
		{"same reviewer retries", approvedByRita, "rita", DecisionApproved, true, nil},
		{"same reviewer flips", approvedByRita, "rita", DecisionRejected, false, ErrAlreadyDecided},
		{"second reviewer agrees", approvedByRita, "victor", DecisionApproved, false, ErrAlreadyDecided},
		{"second reviewer disagrees", approvedByRita, "victor", DecisionRejected, false, ErrAlreadyDecided},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replay, err := CheckDecision(tc.c, tc.reviewer, tc.d)
			if !errors.Is(err, tc.wantErr) || replay != tc.wantReplay {
				t.Fatalf("got (%v, %v), want (%v, %v)", replay, err, tc.wantReplay, tc.wantErr)
			}
		})
	}
}

func TestNewExpenseDecided(t *testing.T) {
	rita := "rita"
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	c := Claim{ID: uuid.New(), EmployeeID: "alice", AmountCents: 1200, Status: StatusApproved, DecidedBy: &rita, DecidedAt: &at}

	e, err := NewExpenseDecided(c, "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if e.EventType != EventTypeExpenseDecided || e.SchemaVersion != 1 || e.EventID.Version() != 7 {
		t.Fatalf("bad envelope %+v", e)
	}
	if e.Data.AmountCents != 1200 || e.Data.Decision != DecisionApproved || e.Data.DecidedBy != "rita" || e.Data.Currency != "EUR" {
		t.Fatalf("bad data %+v", e.Data)
	}
	if e.OccurredAt.Location() != time.UTC {
		t.Error("times must be UTC")
	}

	if _, err := NewExpenseDecided(Claim{Status: StatusPending}, ""); err == nil {
		t.Error("event built for a pending claim")
	}
}

func TestWithdrawalValidate(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name   string
		reason *string
		valid  bool
	}{
		{"no reason", nil, true},
		{"reason", str("Submitted twice by mistake"), true},
		{"unicode", str("Дубликат, такси уже в другом отчёте"), true},
		{"max length", str(strings.Repeat("x", MaxWithdrawalReasonRunes)), true},
		{"max length in runes", str(strings.Repeat("я", MaxWithdrawalReasonRunes)), true},
		{"too long", str(strings.Repeat("x", MaxWithdrawalReasonRunes+1)), false},
		{"too long in runes", str(strings.Repeat("я", MaxWithdrawalReasonRunes+1)), false},
		{"empty", str(""), false},
		{"blank", str(" \t "), false},
		{"newline", str("Wrong\ntrip"), false},
		{"tab inside", str("Wrong\ttrip"), false},
		{"nul byte", str("Wrong\x00"), false},
		{"escape sequence", str("\x1b[31mred"), false},
		{"C1 control", str("Wrong\u0085trip"), false},
		{"invalid utf8", str("\xff"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Withdrawal{Reason: tc.reason}.Validate()
			if tc.valid {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Field != "reason" || !strings.HasPrefix(err.Error(), "reason: ") {
				t.Fatalf("err = %v, want validation error on reason", err)
			}
			// The message is returned to the client and may be logged: it
			// must not carry the submitted text.
			if tc.reason != nil && *tc.reason != "" && strings.TrimSpace(*tc.reason) != "" && strings.Contains(err.Error(), *tc.reason) {
				t.Fatalf("message echoes the reason: %v", err)
			}
		})
	}
}

func TestWithdrawalHash(t *testing.T) {
	str := func(s string) *string { return &s }
	id, other := uuid.New(), uuid.New()
	a := Withdrawal{Reason: str("Duplicate")}.Hash(id)
	if a != (Withdrawal{Reason: str("Duplicate")}).Hash(id) {
		t.Fatal("same request, different hash")
	}
	distinct := map[[32]byte]string{a: "reason"}
	for name, h := range map[string][32]byte{
		"other claim":  Withdrawal{Reason: str("Duplicate")}.Hash(other),
		"other reason": Withdrawal{Reason: str("Duplicate ")}.Hash(id),
		"no reason":    Withdrawal{}.Hash(id),
		// The submission hash space never meets the withdrawal one.
		"submission": NewClaim{AmountCents: 1200, Description: "Duplicate"}.Hash(),
	} {
		if prev, ok := distinct[h]; ok {
			t.Fatalf("%s hashes like %s", name, prev)
		}
		distinct[h] = name
	}
}

func TestCheckWithdrawal(t *testing.T) {
	rita := "rita"
	now := time.Now()
	cases := []struct {
		name  string
		c     Claim
		owner string
		want  error
	}{
		{"owner, pending", Claim{EmployeeID: "alice", Status: StatusPending}, "alice", nil},
		{"owner, approved", Claim{EmployeeID: "alice", Status: StatusApproved, DecidedBy: &rita, DecidedAt: &now}, "alice", ErrAlreadyDecided},
		{"owner, rejected", Claim{EmployeeID: "alice", Status: StatusRejected, DecidedBy: &rita, DecidedAt: &now}, "alice", ErrAlreadyDecided},
		{"owner, withdrawn", Claim{EmployeeID: "alice", Status: StatusWithdrawn, WithdrawnAt: &now}, "alice", ErrAlreadyWithdrawn},
		// A stranger learns nothing about the status.
		{"stranger, pending", Claim{EmployeeID: "alice", Status: StatusPending}, "bob", ErrNotFound},
		{"stranger, approved", Claim{EmployeeID: "alice", Status: StatusApproved, DecidedBy: &rita, DecidedAt: &now}, "bob", ErrNotFound},
		{"stranger, rejected", Claim{EmployeeID: "alice", Status: StatusRejected, DecidedBy: &rita, DecidedAt: &now}, "bob", ErrNotFound},
		{"stranger, withdrawn", Claim{EmployeeID: "alice", Status: StatusWithdrawn, WithdrawnAt: &now}, "bob", ErrNotFound},
		{"reviewer of the claim", Claim{EmployeeID: "alice", Status: StatusPending}, "rita", ErrNotFound},
		{"empty subject", Claim{EmployeeID: "alice", Status: StatusPending}, "", ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckWithdrawal(tc.c, tc.owner); !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestCheckDecisionOnWithdrawnClaim(t *testing.T) {
	now := time.Now()
	withdrawn := Claim{EmployeeID: "alice", Status: StatusWithdrawn, WithdrawnAt: &now}
	for _, d := range []Decision{DecisionApproved, DecisionRejected} {
		if replay, err := CheckDecision(withdrawn, "rita", d); !errors.Is(err, ErrAlreadyWithdrawn) || replay {
			t.Fatalf("%s: got (%v, %v), want ErrAlreadyWithdrawn", d, replay, err)
		}
	}
	// The four-eyes check still comes first.
	if _, err := CheckDecision(withdrawn, "alice", DecisionApproved); !errors.Is(err, ErrSelfDecision) {
		t.Fatalf("owner decides own withdrawn claim: %v", err)
	}
}

func TestNewExpenseWithdrawn(t *testing.T) {
	reason := "Duplicate"
	at := time.Date(2026, 11, 21, 15, 5, 0, 0, time.FixedZone("CET", 3600))
	c := Claim{ID: uuid.New(), EmployeeID: "alice", AmountCents: 4500, Description: "Taxi", Status: StatusWithdrawn,
		WithdrawnAt: &at, WithdrawalReason: &reason}

	e, err := NewExpenseWithdrawn(c, "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if e.EventType != EventTypeExpenseWithdrawn || e.SchemaVersion != 1 || e.EventID.Version() != 7 || e.CorrelationID != "req-1" {
		t.Fatalf("bad envelope %+v", e)
	}
	d := e.Data
	if d.ClaimID != c.ID || d.EmployeeID != "alice" || d.WithdrawnBy != "alice" || d.AmountCents != 4500 || d.Currency != "EUR" ||
		d.Reason == nil || *d.Reason != reason {
		t.Fatalf("bad data %+v", d)
	}
	if !e.OccurredAt.Equal(at) || e.OccurredAt.Location() != time.UTC || d.WithdrawnAt.Location() != time.UTC {
		t.Error("times must be the withdrawal time in UTC")
	}

	for name, bad := range map[string]Claim{
		"pending":          {Status: StatusPending},
		"approved":         {Status: StatusApproved, WithdrawnAt: &at},
		"no withdrawal at": {Status: StatusWithdrawn},
	} {
		if _, err := NewExpenseWithdrawn(bad, ""); err == nil {
			t.Errorf("event built for a %s claim", name)
		}
	}
}
