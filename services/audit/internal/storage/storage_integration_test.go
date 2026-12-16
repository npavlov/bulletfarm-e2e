//go:build integration

package storage

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/npavlov/expense-platform/services/audit/internal/events"
)

// TEST_DATABASE_URL is audit_app; TEST_SUPERUSER_URL is the postgres superuser.

func pool(t *testing.T, env string) *pgxpool.Pool {
	t.Helper()
	p, err := Open(context.Background(), os.Getenv(env), "audit-test")
	if err != nil {
		t.Fatalf("%s: %v", env, err)
	}
	t.Cleanup(p.Close)
	return p
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func decision() events.Decision {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return events.Decision{
		EventID: uuid.New(), SchemaVersion: 1, OccurredAt: now, CorrelationID: "req-1",
		ClaimID: uuid.New(), EmployeeID: "emp", AmountCents: 1200, Currency: "EUR",
		Decision: "approved", DecidedBy: "rev", DecidedAt: now,
	}
}

func TestRecordDeduplicates(t *testing.T) {
	s := NewDecisions(pool(t, "TEST_DATABASE_URL"))
	d := decision()

	if ins, err := s.Record(ctx(t), d); err != nil || !ins {
		t.Fatalf("first record: %v %v", ins, err)
	}
	if ins, err := s.Record(ctx(t), d); err != nil || ins {
		t.Fatalf("duplicate: inserted=%v err=%v", ins, err)
	}
	changed := d
	changed.AmountCents = 999
	if _, err := s.Record(ctx(t), changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting content: err = %v", err)
	}
	h, err := s.ByClaim(ctx(t), d.ClaimID)
	if err != nil || len(h) != 1 || h[0].AmountCents != 1200 {
		t.Fatalf("history = %+v, %v", h, err)
	}
}

// TestConcurrentRedelivery: many copies of one event arriving at once still
// produce exactly one history entry.
func TestConcurrentRedelivery(t *testing.T) {
	s := NewDecisions(pool(t, "TEST_DATABASE_URL"))
	d := decision()
	var wg sync.WaitGroup
	var mu sync.Mutex
	inserted := 0
	for range 20 {
		wg.Go(func() {
			ins, err := s.Record(ctx(t), d)
			if err != nil {
				t.Errorf("record: %v", err)
			}
			if ins {
				mu.Lock()
				inserted++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	h, _ := s.ByClaim(ctx(t), d.ClaimID)
	if inserted != 1 || len(h) != 1 {
		t.Fatalf("inserted=%d entries=%d, want 1 and 1", inserted, len(h))
	}
}

func TestHistoryIsAppendOnly(t *testing.T) {
	app := pool(t, "TEST_DATABASE_URL")
	super := pool(t, "TEST_SUPERUSER_URL")
	d := decision()
	if _, err := NewDecisions(app).Record(ctx(t), d); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		name string
		pool *pgxpool.Pool
	}{{"app role", app}, {"superuser (trigger)", super}} {
		for name, sql := range map[string]string{
			"update":   `UPDATE audit.decisions SET decision = 'rejected' WHERE event_id = $1`,
			"delete":   `DELETE FROM audit.decisions WHERE event_id = $1`,
			"truncate": `TRUNCATE audit.decisions`,
		} {
			t.Run(p.name+"/"+name, func(t *testing.T) {
				var err error
				if name == "truncate" {
					_, err = p.pool.Exec(ctx(t), sql)
				} else {
					_, err = p.pool.Exec(ctx(t), sql, d.EventID)
				}
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
					t.Fatalf("err = %v, want insufficient_privilege", err)
				}
			})
		}
	}
}

func TestRuntimeRoleIsolation(t *testing.T) {
	app := pool(t, "TEST_DATABASE_URL")
	for name, sql := range map[string]string{
		"read claims":        `SELECT count(*) FROM expenses.claims`,
		"read outbox":        `SELECT count(*) FROM expenses.outbox`,
		"create table":       `CREATE TABLE audit.evil (id int)`,
		"drop trigger":       `DROP TRIGGER decisions_no_update ON audit.decisions`,
		"rewrite migrations": `DELETE FROM audit.goose_db_version`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := app.Exec(ctx(t), sql)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Fatalf("err = %v, want insufficient_privilege", err)
			}
		})
	}
}

func withdrawal() events.Withdrawal {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return events.Withdrawal{
		EventID: uuid.New(), SchemaVersion: 1, OccurredAt: now, CorrelationID: "req-2",
		ClaimID: uuid.New(), EmployeeID: "emp", AmountCents: 4500, Currency: "EUR",
		WithdrawnBy: "emp", WithdrawnAt: now, Reason: "Submitted twice — ünïcödé",
	}
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestRecordWithdrawalDeduplicates(t *testing.T) {
	s := NewDecisions(pool(t, "TEST_DATABASE_URL"))
	w := withdrawal()

	if ins, err := s.RecordWithdrawal(ctx(t), w); err != nil || !ins {
		t.Fatalf("first record: %v %v", ins, err)
	}
	if ins, err := s.RecordWithdrawal(ctx(t), w); err != nil || ins {
		t.Fatalf("duplicate: inserted=%v err=%v", ins, err)
	}
	changed := w
	changed.Reason = "Another reason"
	if _, err := s.RecordWithdrawal(ctx(t), changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("different reason only: err = %v", err)
	}
	h, err := s.ByClaim(ctx(t), w.ClaimID)
	if err != nil || len(h) != 1 {
		t.Fatalf("history = %+v, %v", h, err)
	}
	e := h[0]
	if e.Decision != "withdrawn" || e.DecidedBy != w.EmployeeID || !e.DecidedAt.Equal(w.WithdrawnAt) ||
		e.Reason != w.Reason || e.AmountCents != 4500 || e.CorrelationID != "req-2" {
		t.Fatalf("entry = %+v", e)
	}

	none := withdrawal()
	none.Reason = ""
	if _, err := s.RecordWithdrawal(ctx(t), none); err != nil {
		t.Fatal(err)
	}
	h, err = s.ByClaim(ctx(t), none.ClaimID)
	if err != nil || len(h) != 1 || h[0].Reason != "" {
		t.Fatalf("history without reason = %+v, %v", h, err)
	}
	var stored *string
	if err := s.pool.QueryRow(ctx(t), `SELECT reason FROM audit.withdrawals WHERE event_id = $1`, none.EventID).Scan(&stored); err != nil || stored != nil {
		t.Fatalf("stored reason = %v, %v; want NULL", stored, err)
	}
}

// TestWithdrawalConcurrentRedelivery: many copies of one withdrawal arriving
// at once still produce exactly one history entry.
func TestWithdrawalConcurrentRedelivery(t *testing.T) {
	s := NewDecisions(pool(t, "TEST_DATABASE_URL"))
	w := withdrawal()
	var wg sync.WaitGroup
	var mu sync.Mutex
	inserted := 0
	for range 20 {
		wg.Go(func() {
			ins, err := s.RecordWithdrawal(ctx(t), w)
			if err != nil {
				t.Errorf("record: %v", err)
			}
			if ins {
				mu.Lock()
				inserted++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	h, _ := s.ByClaim(ctx(t), w.ClaimID)
	if inserted != 1 || len(h) != 1 {
		t.Fatalf("inserted=%d entries=%d, want 1 and 1", inserted, len(h))
	}
}

// TestEventIDAcrossKinds: an event ID recorded as one kind is a conflict as
// the other, also when both arrive at once.
func TestEventIDAcrossKinds(t *testing.T) {
	s := NewDecisions(pool(t, "TEST_DATABASE_URL"))

	d := decision()
	if _, err := s.Record(ctx(t), d); err != nil {
		t.Fatal(err)
	}
	w := withdrawal()
	w.EventID = d.EventID
	if _, err := s.RecordWithdrawal(ctx(t), w); !errors.Is(err, ErrConflict) {
		t.Fatalf("decision ID as withdrawal: err = %v", err)
	}

	w = withdrawal()
	if _, err := s.RecordWithdrawal(ctx(t), w); err != nil {
		t.Fatal(err)
	}
	d = decision()
	d.EventID = w.EventID
	if _, err := s.Record(ctx(t), d); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdrawal ID as decision: err = %v", err)
	}

	// Racing deliveries of one ID as both kinds: exactly one is recorded.
	for range 10 {
		d, w := decision(), withdrawal()
		w.EventID = d.EventID
		var wg sync.WaitGroup
		var errD, errW error
		var insD, insW bool
		wg.Go(func() { insD, errD = s.Record(ctx(t), d) })
		wg.Go(func() { insW, errW = s.RecordWithdrawal(ctx(t), w) })
		wg.Wait()
		if insD == insW || (insD && !errors.Is(errW, ErrConflict)) || (insW && !errors.Is(errD, ErrConflict)) {
			t.Fatalf("decision=%v/%v withdrawal=%v/%v, want one recorded and one ErrConflict", insD, errD, insW, errW)
		}
	}
}

func TestByClaimMergesInTimeOrder(t *testing.T) {
	s := NewDecisions(pool(t, "TEST_DATABASE_URL"))
	// The producer never sends both for one claim; the read must still order them.
	w := withdrawal()
	d := decision()
	d.ClaimID = w.ClaimID
	d.DecidedAt = w.WithdrawnAt.Add(-time.Minute)
	later := decision()
	later.ClaimID = w.ClaimID
	later.DecidedAt = w.WithdrawnAt.Add(time.Minute)
	for _, rec := range []func() error{
		func() error { _, err := s.Record(ctx(t), later); return err },
		func() error { _, err := s.RecordWithdrawal(ctx(t), w); return err },
		func() error { _, err := s.Record(ctx(t), d); return err },
	} {
		if err := rec(); err != nil {
			t.Fatal(err)
		}
	}
	h, err := s.ByClaim(ctx(t), w.ClaimID)
	if err != nil || len(h) != 3 {
		t.Fatalf("history = %+v, %v", h, err)
	}
	if h[0].EventID != d.EventID || h[1].EventID != w.EventID || h[2].EventID != later.EventID {
		t.Fatalf("order = %v %v %v", h[0].Decision, h[1].Decision, h[2].Decision)
	}
	if h[0].Reason != "" || h[1].Reason != w.Reason || h[1].Decision != "withdrawn" {
		t.Fatalf("entries = %+v", h)
	}
}

// asOwner runs sql in a transaction as the role that owns audit.withdrawals
// (the migrator), through the superuser connection, and rolls it back.
func asOwner(t *testing.T, super *pgxpool.Pool, sql string, args ...any) error {
	t.Helper()
	var owner string
	if err := super.QueryRow(ctx(t), `SELECT tableowner FROM pg_tables WHERE schemaname = 'audit' AND tablename = 'withdrawals'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	tx, err := super.Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx(t)) }()
	if _, err := tx.Exec(ctx(t), `SET LOCAL ROLE `+pgx.Identifier{owner}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx(t), sql, args...)
	return err
}

func TestWithdrawalsAppendOnly(t *testing.T) {
	app := pool(t, "TEST_DATABASE_URL")
	super := pool(t, "TEST_SUPERUSER_URL")
	w := withdrawal()
	if _, err := NewDecisions(app).RecordWithdrawal(ctx(t), w); err != nil {
		t.Fatal(err)
	}
	statements := map[string]string{
		"update":   `UPDATE audit.withdrawals SET reason = 'changed' WHERE event_id = $1`,
		"delete":   `DELETE FROM audit.withdrawals WHERE event_id = $1`,
		"truncate": `TRUNCATE audit.withdrawals`,
	}
	run := map[string]func(t *testing.T, sql string, args ...any) error{
		"app role": func(t *testing.T, sql string, args ...any) error {
			_, err := app.Exec(ctx(t), sql, args...)
			return err
		},
		"table owner (trigger)": func(t *testing.T, sql string, args ...any) error {
			return asOwner(t, super, sql, args...)
		},
		"superuser (trigger)": func(t *testing.T, sql string, args ...any) error {
			_, err := super.Exec(ctx(t), sql, args...)
			return err
		},
	}
	for who, exec := range run {
		for name, sql := range statements {
			t.Run(who+"/"+name, func(t *testing.T) {
				var err error
				if name == "truncate" {
					err = exec(t, sql)
				} else {
					err = exec(t, sql, w.EventID)
				}
				if pgCode(err) != "42501" {
					t.Fatalf("err = %v, want insufficient_privilege", err)
				}
			})
		}
	}
	h, err := NewDecisions(app).ByClaim(ctx(t), w.ClaimID)
	if err != nil || len(h) != 1 || h[0].Reason != w.Reason {
		t.Fatalf("history after attempts = %+v, %v", h, err)
	}
}

func TestWithdrawalsRuntimeRole(t *testing.T) {
	app := pool(t, "TEST_DATABASE_URL")
	for priv, want := range map[string]bool{
		"SELECT": true, "INSERT": true,
		"UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false,
	} {
		t.Run("privilege "+priv, func(t *testing.T) {
			var has bool
			if err := app.QueryRow(ctx(t), `SELECT has_table_privilege(current_user, 'audit.withdrawals', $1)`, priv).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has != want {
				t.Fatalf("audit_app %s = %v, want %v", priv, has, want)
			}
		})
	}
	for name, sql := range map[string]string{
		"drop update trigger":   `DROP TRIGGER withdrawals_no_update ON audit.withdrawals`,
		"drop truncate trigger": `DROP TRIGGER withdrawals_no_truncate ON audit.withdrawals`,
		"disable triggers":      `ALTER TABLE audit.withdrawals DISABLE TRIGGER ALL`,
		"drop owner check":      `ALTER TABLE audit.withdrawals DROP CONSTRAINT withdrawals_by_owner`,
		"replace function":      `CREATE OR REPLACE FUNCTION audit.reject_withdrawal_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END; $$`,
		"drop table":            `DROP TABLE audit.withdrawals`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := app.Exec(ctx(t), sql); pgCode(err) != "42501" {
				t.Fatalf("err = %v, want insufficient_privilege", err)
			}
		})
	}
}

// TestWithdrawalsCheckConstraints: a row that bypasses the parser is still
// refused by the table.
func TestWithdrawalsCheckConstraints(t *testing.T) {
	app := pool(t, "TEST_DATABASE_URL")
	insert := func(t *testing.T, mutate func(w *events.Withdrawal)) error {
		w := withdrawal()
		mutate(&w)
		hash := w.ContentHash()
		_, err := app.Exec(ctx(t), `
			INSERT INTO audit.withdrawals (event_id, schema_version, claim_id, employee_id, amount_cents, currency,
			                               withdrawn_by, withdrawn_at, reason, occurred_at, content_hash)
			VALUES ($1, 1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			w.EventID, w.ClaimID, w.EmployeeID, w.AmountCents, w.Currency, w.WithdrawnBy, w.WithdrawnAt,
			&w.Reason, w.OccurredAt, hash[:])
		return err
	}
	for name, c := range map[string]struct {
		mutate     func(w *events.Withdrawal)
		constraint string
	}{
		"withdrawn_by differs": {func(w *events.Withdrawal) { w.WithdrawnBy = "rev" }, "withdrawals_by_owner"},
		"empty reason":         {func(w *events.Withdrawal) { w.Reason = "" }, "withdrawals_reason_length"},
		"501-character reason": {func(w *events.Withdrawal) { w.Reason = strings.Repeat("é", 501) }, "withdrawals_reason_length"},
		"zero amount":          {func(w *events.Withdrawal) { w.AmountCents = 0 }, "withdrawals_amount_positive"},
		"bad currency":         {func(w *events.Withdrawal) { w.Currency = "eur" }, "withdrawals_currency_format"},
	} {
		t.Run(name, func(t *testing.T) {
			err := insert(t, c.mutate)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != c.constraint {
				t.Fatalf("err = %v, want check_violation of %s", err, c.constraint)
			}
		})
	}
	// 500 code points of a two-byte character fit: the limit is in characters.
	if err := insert(t, func(w *events.Withdrawal) { w.Reason = strings.Repeat("é", 500) }); err != nil {
		t.Fatalf("500-character reason: %v", err)
	}
}
