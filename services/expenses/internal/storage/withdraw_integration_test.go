//go:build integration

package storage

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/npavlov/expense-platform/services/expenses/internal/claims"
)

func withdrawal(reason string) claims.Withdrawal {
	if reason == "" {
		return claims.Withdrawal{}
	}
	return claims.Withdrawal{Reason: &reason}
}

func withdraw(s *Claims, t *testing.T, c claims.Claim, owner, key, reason, correlationID string) (claims.Claim, bool, error) {
	t.Helper()
	w := withdrawal(reason)
	return s.Withdraw(testCtx(t), c.ID, owner, key, w.Hash(c.ID), w.Reason, correlationID)
}

func outboxEvents(t *testing.T, s *Claims, claimID uuid.UUID, eventType string) int {
	t.Helper()
	var n int
	err := s.pool.QueryRow(testCtx(t), `SELECT count(*) FROM expenses.outbox WHERE aggregate_id = $1 AND event_type = $2`, claimID, eventType).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestWithdrawWritesClaimAndEventTogether: the status change and the
// ExpenseWithdrawn outbox row are one transaction.
func TestWithdrawWritesClaimAndEventTogether(t *testing.T) {
	pool := appPool(t)
	s := NewClaims(pool)
	ctx := testCtx(t)
	emp := "emp-" + uuid.NewString()

	for _, reason := range []string{"Submitted twice by mistake", ""} {
		c := submit(t, s, emp)
		got, replayed, err := withdraw(s, t, c, emp, "", reason, "req-w1")
		if err != nil || replayed {
			t.Fatalf("withdraw: replayed=%v err=%v", replayed, err)
		}
		if got.Status != claims.StatusWithdrawn || got.WithdrawnAt == nil || got.DecidedBy != nil {
			t.Fatalf("withdrawn claim = %+v", got)
		}
		if (reason == "") != (got.WithdrawalReason == nil) || (reason != "" && *got.WithdrawalReason != reason) {
			t.Fatalf("stored reason = %v, want %q", got.WithdrawalReason, reason)
		}

		var payload []byte
		var requestID, eventType string
		err = pool.QueryRow(ctx, `SELECT payload, request_id, event_type FROM expenses.outbox WHERE aggregate_id = $1`, c.ID).
			Scan(&payload, &requestID, &eventType)
		if err != nil {
			t.Fatalf("outbox row: %v", err)
		}
		var e claims.ExpenseWithdrawnV1
		if err := json.Unmarshal(payload, &e); err != nil {
			t.Fatal(err)
		}
		if eventType != claims.EventTypeExpenseWithdrawn || e.Data.ClaimID != c.ID || e.Data.WithdrawnBy != emp ||
			e.Data.EmployeeID != emp || e.Data.AmountCents != 1200 || e.CorrelationID != "req-w1" || requestID != "req-w1" ||
			!e.Data.WithdrawnAt.Equal(*got.WithdrawnAt) {
			t.Fatalf("event = %s %+v", eventType, e)
		}
		if (reason == "") != (e.Data.Reason == nil) {
			t.Fatalf("event reason = %v, want %q", e.Data.Reason, reason)
		}
		if strings.Contains(string(payload), "Taxi") {
			t.Fatalf("description leaked into the event: %s", payload)
		}
	}

	// A failure after the update rolls the claim back: the outbox insert
	// fails because a withdrawal event already exists for this claim.
	c := submit(t, s, emp)
	super := superPool(t)
	if _, err := super.Exec(ctx, `
		INSERT INTO expenses.outbox (event_id, event_type, aggregate_id, payload, delivered_at)
		VALUES (gen_random_uuid(), 'ExpenseWithdrawn', $1, '{}', now())`, c.ID); err != nil {
		t.Fatalf("seed conflicting outbox row: %v", err)
	}
	if _, _, err := withdraw(s, t, c, emp, "", "Duplicate", ""); err == nil {
		t.Fatal("withdrawal committed although its event could not be written")
	}
	after, err := s.Get(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != claims.StatusPending || after.WithdrawnAt != nil || after.WithdrawalReason != nil {
		t.Fatalf("claim changed without its event: %+v", after)
	}

	// Lists show the withdrawal; the review queue does not.
	mine, err := s.ListByEmployee(ctx, emp, 10)
	if err != nil {
		t.Fatal(err)
	}
	var withdrawn int
	for _, m := range mine {
		if m.Status == claims.StatusWithdrawn && m.WithdrawnAt != nil {
			withdrawn++
		}
	}
	if withdrawn != 2 {
		t.Fatalf("own list shows %d withdrawn claims, want 2", withdrawn)
	}
	queue, err := s.ListPending(ctx, "rev-"+uuid.NewString(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range queue {
		if q.Status != claims.StatusPending {
			t.Fatalf("review queue lists a %s claim %v", q.Status, q.ID)
		}
	}
}

func TestWithdrawRules(t *testing.T) {
	s := NewClaims(appPool(t))
	ctx := testCtx(t)
	emp := "emp-" + uuid.NewString()

	approved := submit(t, s, emp)
	if _, _, err := s.Decide(ctx, approved.ID, "rev-1", claims.DecisionApproved, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := withdraw(s, t, approved, emp, "", "", ""); !errors.Is(err, claims.ErrAlreadyDecided) {
		t.Fatalf("withdraw approved: %v", err)
	}

	c := submit(t, s, emp)
	if _, _, err := withdraw(s, t, c, "emp-"+uuid.NewString(), "", "", ""); !errors.Is(err, claims.ErrNotFound) {
		t.Fatalf("withdraw by another employee: %v", err)
	}
	if _, _, err := s.Withdraw(ctx, uuid.New(), emp, "", [32]byte{}, nil, ""); !errors.Is(err, claims.ErrNotFound) {
		t.Fatalf("withdraw unknown claim: %v", err)
	}
	if _, _, err := withdraw(s, t, c, emp, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := withdraw(s, t, c, emp, "", "", ""); !errors.Is(err, claims.ErrAlreadyWithdrawn) {
		t.Fatalf("withdraw twice: %v", err)
	}
	if _, _, err := s.Decide(ctx, c.ID, "rev-1", claims.DecisionApproved, ""); !errors.Is(err, claims.ErrAlreadyWithdrawn) {
		t.Fatalf("decide withdrawn: %v", err)
	}
	after, err := s.Get(ctx, c.ID)
	if err != nil || after.Status != claims.StatusWithdrawn || after.DecidedBy != nil {
		t.Fatalf("claim after decision attempt: %+v %v", after, err)
	}
	if n := outboxEvents(t, s, c.ID, claims.EventTypeExpenseDecided); n != 0 {
		t.Fatalf("decision events for a withdrawn claim: %d", n)
	}
}

// TestWithdrawIdempotencyKey: a replay writes no second event, a key is
// scoped to the caller and shares the namespace with claim submission, and a
// key from a failed attempt is not kept.
func TestWithdrawIdempotencyKey(t *testing.T) {
	s := NewClaims(appPool(t))
	alice, bob := "emp-"+uuid.NewString(), "emp-"+uuid.NewString()
	a1, a2, b1 := submit(t, s, alice), submit(t, s, alice), submit(t, s, bob)
	key := "key-" + uuid.NewString()

	first, replayed, err := withdraw(s, t, a1, alice, key, "Duplicate", "")
	if err != nil || replayed {
		t.Fatalf("first: replayed=%v err=%v", replayed, err)
	}
	again, replayed, err := withdraw(s, t, a1, alice, key, "Duplicate", "")
	if err != nil || !replayed || again.ID != a1.ID || !again.WithdrawnAt.Equal(*first.WithdrawnAt) {
		t.Fatalf("replay: %+v replayed=%v err=%v", again, replayed, err)
	}
	if n := outboxEvents(t, s, a1.ID, claims.EventTypeExpenseWithdrawn); n != 1 {
		t.Fatalf("withdrawal events after replay = %d, want 1", n)
	}
	if _, _, err := withdraw(s, t, a1, alice, key, "Other reason", ""); !errors.Is(err, claims.ErrIdempotencyKeyReused) {
		t.Fatalf("other reason: %v", err)
	}
	if _, _, err := withdraw(s, t, a2, alice, key, "Duplicate", ""); !errors.Is(err, claims.ErrIdempotencyKeyReused) {
		t.Fatalf("other claim: %v", err)
	}
	if _, _, err := withdraw(s, t, a1, alice, "", "Duplicate", ""); !errors.Is(err, claims.ErrAlreadyWithdrawn) {
		t.Fatalf("repeat without key: %v", err)
	}

	// Bob with Alice's key and request on Alice's claim: not found, not a replay.
	if c, replayed, err := withdraw(s, t, a1, bob, key, "Duplicate", ""); !errors.Is(err, claims.ErrNotFound) || replayed || c.ID != uuid.Nil {
		t.Fatalf("bob with alice's key: %+v replayed=%v err=%v", c, replayed, err)
	}
	// The failed attempt kept nothing, so the key is free for Bob's own claim.
	if c, replayed, err := withdraw(s, t, b1, bob, key, "Duplicate", ""); err != nil || replayed || c.ID != b1.ID {
		t.Fatalf("bob's own claim: %+v replayed=%v err=%v", c, replayed, err)
	}

	// A key used to submit a claim is reused here.
	submitKey := "key-" + uuid.NewString()
	n := claims.NewClaim{AmountCents: 1200, Description: "Taxi"}
	if _, _, err := s.Create(testCtx(t), uuid.Must(uuid.NewV7()), alice, submitKey, n.Hash(), n); err != nil {
		t.Fatal(err)
	}
	if _, _, err := withdraw(s, t, a2, alice, submitKey, "", ""); !errors.Is(err, claims.ErrIdempotencyKeyReused) {
		t.Fatalf("submission key: %v", err)
	}
	if c, err := s.Get(testCtx(t), a2.ID); err != nil || c.Status != claims.StatusPending {
		t.Fatalf("a2 after rejected attempts: %+v %v", c, err)
	}
}

// TestConcurrentWithdrawWithSameKey: in-flight retries of one request write
// one event.
func TestConcurrentWithdrawWithSameKey(t *testing.T) {
	s := NewClaims(appPool(t))
	emp := "emp-" + uuid.NewString()
	c := submit(t, s, emp)
	key := "key-" + uuid.NewString()

	var wg sync.WaitGroup
	var mu sync.Mutex
	applied := 0
	for range 20 {
		wg.Go(func() {
			_, replayed, err := withdraw(s, t, c, emp, key, "Duplicate", "")
			if err != nil {
				t.Errorf("withdraw: %v", err)
				return
			}
			if !replayed {
				mu.Lock()
				applied++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if applied != 1 {
		t.Fatalf("%d withdrawals applied, want 1", applied)
	}
	if n := outboxEvents(t, s, c.ID, claims.EventTypeExpenseWithdrawn); n != 1 {
		t.Fatalf("withdrawal events = %d, want 1", n)
	}
}

// TestWithdrawalRacesDecisions races the owner's withdrawals against two
// reviewers' decisions on one claim. Exactly one change may win, and the
// outbox holds exactly the one event of the winner.
func TestWithdrawalRacesDecisions(t *testing.T) {
	s := NewClaims(appPool(t))
	ctx := testCtx(t)
	for round := range 5 {
		emp := "emp-" + uuid.NewString()
		c := submit(t, s, emp)

		type result struct {
			withdrawal bool
			decision   claims.Decision
			reviewer   string
			replayed   bool
			err        error
		}
		results := make(chan result, 40)
		var wg sync.WaitGroup
		for i := range 40 {
			if i%2 == 0 {
				wg.Go(func() {
					_, replayed, err := withdraw(s, t, c, emp, "", "Changed my mind", "")
					results <- result{withdrawal: true, replayed: replayed, err: err}
				})
				continue
			}
			reviewer := []string{"rev-a", "rev-b"}[(i/2)%2]
			decision := []claims.Decision{claims.DecisionApproved, claims.DecisionRejected}[(i/4)%2]
			wg.Go(func() {
				_, replayed, err := s.Decide(ctx, c.ID, reviewer, decision, "")
				results <- result{decision: decision, reviewer: reviewer, replayed: replayed, err: err}
			})
		}
		wg.Wait()
		close(results)

		var winners []result
		for r := range results {
			switch {
			case r.err == nil && !r.replayed:
				winners = append(winners, r)
			case r.err == nil && r.replayed,
				errors.Is(r.err, claims.ErrAlreadyDecided),
				errors.Is(r.err, claims.ErrAlreadyWithdrawn):
			default:
				t.Errorf("round %d: unexpected error: %v", round, r.err)
			}
		}
		if len(winners) != 1 {
			t.Fatalf("round %d: %d changes applied, want exactly 1", round, len(winners))
		}
		final, err := s.Get(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		w := winners[0]
		decided, withdrawnEvents := outboxEvents(t, s, c.ID, claims.EventTypeExpenseDecided), outboxEvents(t, s, c.ID, claims.EventTypeExpenseWithdrawn)
		if w.withdrawal {
			if final.Status != claims.StatusWithdrawn || final.DecidedBy != nil || decided != 0 || withdrawnEvents != 1 {
				t.Fatalf("round %d: withdrawal won, final %+v, events decided=%d withdrawn=%d", round, final, decided, withdrawnEvents)
			}
		} else {
			if string(final.Status) != string(w.decision) || final.DecidedBy == nil || *final.DecidedBy != w.reviewer ||
				final.WithdrawnAt != nil || decided != 1 || withdrawnEvents != 0 {
				t.Fatalf("round %d: decision %+v won, final %+v, events decided=%d withdrawn=%d", round, w, final, decided, withdrawnEvents)
			}
		}
	}
}

// TestDatabaseEnforcesWithdrawalRules writes directly with the runtime role,
// bypassing the service: the constraints of migration 005 and the column
// privileges still hold.
func TestDatabaseEnforcesWithdrawalRules(t *testing.T) {
	pool := appPool(t)
	s := NewClaims(pool)
	ctx := testCtx(t)
	emp := "emp-" + uuid.NewString()
	pending := submit(t, s, emp)
	approved := submit(t, s, emp)
	if _, _, err := s.Decide(ctx, approved.ID, "rev-1", claims.DecisionApproved, ""); err != nil {
		t.Fatal(err)
	}
	withdrawn := submit(t, s, emp)
	if _, _, err := withdraw(s, t, withdrawn, emp, "", "Duplicate", ""); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		sql        string
		id         uuid.UUID
		wantCode   string
		constraint string
	}{
		{"withdrawn without withdrawn_at", `UPDATE expenses.claims SET status = 'withdrawn' WHERE id = $1`, pending.ID, checkViolation, "claims_withdrawal_consistent"},
		{"withdrawn_at on a pending claim", `UPDATE expenses.claims SET withdrawn_at = now() WHERE id = $1`, pending.ID, checkViolation, "claims_withdrawal_consistent"},
		{"decided and withdrawn", `UPDATE expenses.claims SET status = 'withdrawn', withdrawn_at = now() WHERE id = $1`, approved.ID, checkViolation, "claims_decision_consistent"},
		{"withdrawn with a reviewer", `UPDATE expenses.claims SET status = 'withdrawn', withdrawn_at = now(), decided_by = 'rev-1', decided_at = now() WHERE id = $1`, pending.ID, checkViolation, "claims_decision_consistent"},
		{"reason on a pending claim", `UPDATE expenses.claims SET withdrawal_reason = 'x' WHERE id = $1`, pending.ID, checkViolation, "claims_withdrawal_reason_valid"},
		{"reason on an approved claim", `UPDATE expenses.claims SET withdrawal_reason = 'x' WHERE id = $1`, approved.ID, checkViolation, "claims_withdrawal_reason_valid"},
		{"blank reason", `UPDATE expenses.claims SET status = 'withdrawn', withdrawn_at = now(), withdrawal_reason = '   ' WHERE id = $1`, pending.ID, checkViolation, "claims_withdrawal_reason_valid"},
		{"501-character reason", `UPDATE expenses.claims SET status = 'withdrawn', withdrawn_at = now(), withdrawal_reason = repeat('я', 501) WHERE id = $1`, pending.ID, checkViolation, "claims_withdrawal_reason_valid"},
		{"unknown status", `UPDATE expenses.claims SET status = 'cancelled' WHERE id = $1`, pending.ID, checkViolation, "claims_status_valid"},
		{"amount changed after withdrawal", `UPDATE expenses.claims SET amount_cents = 1 WHERE id = $1`, withdrawn.ID, insufficientPrivilege, ""},
		{"description changed after withdrawal", `UPDATE expenses.claims SET description = 'Dinner' WHERE id = $1`, withdrawn.ID, insufficientPrivilege, ""},
		{"owner changed", `UPDATE expenses.claims SET employee_id = 'someone-else' WHERE id = $1`, withdrawn.ID, insufficientPrivilege, ""},
		{"delete withdrawn claim", `DELETE FROM expenses.claims WHERE id = $1`, withdrawn.ID, insufficientPrivilege, ""},
		{"rewrite withdrawal event", `UPDATE expenses.outbox SET payload = '{}' WHERE aggregate_id = $1`, withdrawn.ID, insufficientPrivilege, ""},
		{"second withdrawal event", `INSERT INTO expenses.outbox (event_id, event_type, aggregate_id, payload) VALUES (gen_random_uuid(), 'ExpenseWithdrawn', $1, '{}')`, withdrawn.ID, "23505", "outbox_one_event_per_claim"},
		{"unknown event type", `INSERT INTO expenses.outbox (event_id, event_type, aggregate_id, payload) VALUES (gen_random_uuid(), 'ExpenseEdited', $1, '{}')`, pending.ID, checkViolation, "outbox_event_type_known"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, tc.sql, tc.id)
			assertPgError(t, err, tc.wantCode, tc.constraint)
		})
	}

	// A 500-character reason is within the bound.
	if _, err := pool.Exec(ctx, `UPDATE expenses.claims SET status = 'withdrawn', withdrawn_at = now(), withdrawal_reason = repeat('я', 500) WHERE id = $1`, pending.ID); err != nil {
		t.Fatalf("500-character reason: %v", err)
	}

	// expenses_app may update exactly the decision and withdrawal columns.
	updatable := map[string]bool{"status": true, "decided_by": true, "decided_at": true, "withdrawn_at": true, "withdrawal_reason": true}
	for _, col := range []string{"id", "employee_id", "amount_cents", "description", "status", "created_at", "decided_by", "decided_at", "withdrawn_at", "withdrawal_reason"} {
		var can bool
		if err := pool.QueryRow(ctx, `SELECT has_column_privilege('expenses.claims', $1, 'UPDATE')`, col).Scan(&can); err != nil {
			t.Fatal(err)
		}
		if can != updatable[col] {
			t.Errorf("UPDATE on expenses.claims.%s = %v, want %v", col, can, updatable[col])
		}
	}
}

// claimRow returns the whole stored row as text, to compare before and after.
func claimRow(t *testing.T, s *Claims, id uuid.UUID) string {
	t.Helper()
	var row string
	if err := s.pool.QueryRow(testCtx(t), `SELECT to_jsonb(c)::text FROM expenses.claims c WHERE id = $1`, id).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

// TestWithdrawnIsFinalInTheDatabase writes directly, bypassing the service.
// Apart from the trigger every UPDATE here is valid: it satisfies all CHECK
// constraints and uses only columns expenses_app may set. The trigger refuses
// it for the runtime role, the table owner and a superuser alike.
func TestWithdrawnIsFinalInTheDatabase(t *testing.T) {
	app := appPool(t)
	s := NewClaims(app)
	ctx := testCtx(t)
	emp := "emp-" + uuid.NewString()
	withdrawn := submit(t, s, emp)
	if _, _, err := withdraw(s, t, withdrawn, emp, "", "Duplicate", ""); err != nil {
		t.Fatal(err)
	}
	before := claimRow(t, s, withdrawn.ID)

	roles := []struct {
		name string
		pool *pgxpool.Pool
	}{
		{"expenses_app", app},
		{"expenses_migrator", testPool(t, "TEST_MIGRATOR_URL")},
		{"postgres", superPool(t)},
	}
	updates := []struct{ name, set string }{
		{"approve", `status = 'approved', decided_by = 'rev-1', decided_at = now(), withdrawn_at = NULL, withdrawal_reason = NULL`},
		{"reopen", `status = 'pending', withdrawn_at = NULL, withdrawal_reason = NULL`},
		{"change the reason", `withdrawal_reason = 'Another reason'`},
		{"change withdrawn_at", `withdrawn_at = withdrawn_at - interval '1 day'`},
	}
	for _, role := range roles {
		var user string
		var owner, super bool
		err := role.pool.QueryRow(ctx, `
			SELECT current_user, current_user = tableowner, (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)
			FROM pg_tables WHERE schemaname = 'expenses' AND tablename = 'claims'`).Scan(&user, &owner, &super)
		if err != nil {
			t.Fatal(err)
		}
		if user != role.name || owner != (role.name == "expenses_migrator") || super != (role.name == "postgres") {
			t.Fatalf("connected as %s (owner=%v superuser=%v), want %s", user, owner, super, role.name)
		}
		for _, u := range updates {
			t.Run(role.name+"/"+u.name, func(t *testing.T) {
				_, err := role.pool.Exec(ctx, `UPDATE expenses.claims SET `+u.set+` WHERE id = $1`, withdrawn.ID)
				assertPgError(t, err, checkViolation, "claims_withdrawn_final")
				if after := claimRow(t, s, withdrawn.ID); after != before {
					t.Fatalf("withdrawn claim changed:\n%s\nwant\n%s", after, before)
				}
			})
		}
	}

	// The runtime role cannot get the protection out of the way.
	for name, sql := range map[string]string{
		"drop trigger":     `DROP TRIGGER claims_withdrawn_final ON expenses.claims`,
		"disable trigger":  `ALTER TABLE expenses.claims DISABLE TRIGGER claims_withdrawn_final`,
		"replace function": `CREATE OR REPLACE FUNCTION expenses.reject_withdrawn_change() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'`,
		"drop function":    `DROP FUNCTION expenses.reject_withdrawn_change() CASCADE`,
		"skip triggers":    `SET session_replication_role = replica`,
	} {
		t.Run("expenses_app/"+name, func(t *testing.T) {
			_, err := app.Exec(ctx, sql)
			assertPgError(t, err, insufficientPrivilege, "")
		})
	}
	var enabled string
	if err := app.QueryRow(ctx, `SELECT tgenabled::text FROM pg_trigger WHERE tgrelid = 'expenses.claims'::regclass AND tgname = 'claims_withdrawn_final'`).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != "O" {
		t.Fatalf("trigger state = %q, want O (enabled)", enabled)
	}
}

// TestPendingClaimIsNotFinal: the trigger leaves a pending claim alone; the
// runtime role can still approve, reject or withdraw it.
func TestPendingClaimIsNotFinal(t *testing.T) {
	app := appPool(t)
	s := NewClaims(app)
	for status, set := range map[claims.Status]string{
		claims.StatusApproved:  `status = 'approved', decided_by = 'rev-1', decided_at = now()`,
		claims.StatusRejected:  `status = 'rejected', decided_by = 'rev-1', decided_at = now()`,
		claims.StatusWithdrawn: `status = 'withdrawn', withdrawn_at = now(), withdrawal_reason = 'Duplicate'`,
	} {
		t.Run(string(status), func(t *testing.T) {
			c := submit(t, s, "emp-"+uuid.NewString())
			if _, err := app.Exec(testCtx(t), `UPDATE expenses.claims SET `+set+` WHERE id = $1`, c.ID); err != nil {
				t.Fatal(err)
			}
			if got, err := s.Get(testCtx(t), c.ID); err != nil || got.Status != status {
				t.Fatalf("claim = %+v %v, want status %s", got, err, status)
			}
		})
	}
}
