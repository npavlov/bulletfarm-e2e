// Package storage persists the decision history, decisions and withdrawals,
// in PostgreSQL.
package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/npavlov/expense-platform/services/audit/internal/events"
)

// ErrConflict means an event ID was seen before with different content.
var ErrConflict = errors.New("event ID already recorded with different content")

// RequiredSchemaVersion is the newest migration this build depends on.
const RequiredSchemaVersion = 3

// Open creates a lazily-connecting pool.
func Open(ctx context.Context, dsn, appName string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	cfg.MaxConns = 10
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.ConnConfig.RuntimeParams["application_name"] = appName
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	return pgxpool.NewWithConfig(ctx, cfg)
}

// Ready checks that the database answers and the schema is migrated.
func Ready(ctx context.Context, pool *pgxpool.Pool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var applied bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM audit.goose_db_version WHERE version_id >= $1 AND is_applied)`,
		RequiredSchemaVersion).Scan(&applied)
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("schema version %d not applied", RequiredSchemaVersion)
	}
	return nil
}

// Decisions is the decision history.
type Decisions struct {
	pool *pgxpool.Pool
}

// NewDecisions returns the store.
func NewDecisions(pool *pgxpool.Pool) *Decisions { return &Decisions{pool: pool} }

// Record stores the decision once. It returns inserted=false for a duplicate
// delivery of the same event, and ErrConflict if the same event ID arrives
// with different content or was already recorded as a withdrawal.
func (s *Decisions) Record(ctx context.Context, d events.Decision) (inserted bool, err error) {
	hash := d.ContentHash()
	return s.recordOnce(ctx, d.EventID, hash, recordQueries{
		elsewhere: `SELECT EXISTS (SELECT 1 FROM audit.withdrawals WHERE event_id = $1)`,
		stored:    `SELECT content_hash FROM audit.decisions WHERE event_id = $1`,
		insert: `
		INSERT INTO audit.decisions (event_id, schema_version, claim_id, employee_id, amount_cents, currency,
		                             decision, decided_by, decided_at, occurred_at, correlation_id, content_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (event_id) DO NOTHING`},
		d.EventID, d.SchemaVersion, d.ClaimID, d.EmployeeID, d.AmountCents, d.Currency,
		d.Decision, d.DecidedBy, d.DecidedAt, d.OccurredAt, nullable(d.CorrelationID), hash[:])
}

// RecordWithdrawal stores the withdrawal once, with the semantics of Record:
// inserted=false for a duplicate delivery, ErrConflict for the same event ID
// with different content or already recorded as a decision.
func (s *Decisions) RecordWithdrawal(ctx context.Context, w events.Withdrawal) (inserted bool, err error) {
	hash := w.ContentHash()
	return s.recordOnce(ctx, w.EventID, hash, recordQueries{
		elsewhere: `SELECT EXISTS (SELECT 1 FROM audit.decisions WHERE event_id = $1)`,
		stored:    `SELECT content_hash FROM audit.withdrawals WHERE event_id = $1`,
		insert: `
		INSERT INTO audit.withdrawals (event_id, schema_version, claim_id, employee_id, amount_cents, currency,
		                               withdrawn_by, withdrawn_at, reason, occurred_at, correlation_id, content_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (event_id) DO NOTHING`},
		w.EventID, w.SchemaVersion, w.ClaimID, w.EmployeeID, w.AmountCents, w.Currency,
		w.WithdrawnBy, w.WithdrawnAt, nullable(w.Reason), w.OccurredAt, nullable(w.CorrelationID), hash[:])
}

// recordQueries are the statements of one record path, each taking the event
// ID as $1 (insert takes all event columns).
type recordQueries struct {
	elsewhere string // does the event ID exist in the other kind's table
	stored    string // content hash of the row with this event ID
	insert    string // must use ON CONFLICT (event_id) DO NOTHING
}

// recordOnce inserts an event once, unless its ID is recorded as the other
// kind. Both record paths take a transaction-scoped advisory lock on the event
// ID first, so two deliveries of one ID as different kinds cannot both pass
// the check on the other table.
func (s *Decisions) recordOnce(ctx context.Context, eventID uuid.UUID, hash [32]byte, q recordQueries, args ...any) (inserted bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey(eventID)); err != nil {
		return false, err
	}
	var elsewhere bool
	if err := tx.QueryRow(ctx, q.elsewhere, eventID).Scan(&elsewhere); err != nil {
		return false, err
	}
	if elsewhere {
		return false, ErrConflict
	}
	tag, err := tx.Exec(ctx, q.insert, args...)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		var stored []byte
		if err := tx.QueryRow(ctx, q.stored, eventID).Scan(&stored); err != nil {
			return false, err
		}
		if string(stored) != string(hash[:]) {
			return false, ErrConflict
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// lockKey maps an event ID to an advisory lock key. Two IDs sharing a key
// only serialize their recording.
func lockKey(id uuid.UUID) int64 {
	return int64(binary.BigEndian.Uint64(id[8:]))
}

// Entry is one recorded decision or withdrawal. A withdrawal has decision
// "withdrawn", decided_by the owner who withdrew the claim, decided_at the
// withdrawal time and the owner's reason, if one was given.
type Entry struct {
	EventID       uuid.UUID `json:"event_id"`
	ClaimID       uuid.UUID `json:"claim_id"`
	EmployeeID    string    `json:"employee_id"`
	AmountCents   int64     `json:"amount_cents"`
	Currency      string    `json:"currency"`
	Decision      string    `json:"decision"`
	DecidedBy     string    `json:"decided_by"`
	DecidedAt     time.Time `json:"decided_at"`
	RecordedAt    time.Time `json:"recorded_at"`
	CorrelationID string    `json:"correlation_id,omitempty"`
	Reason        string    `json:"reason,omitempty"`
}

// DecisionWithdrawn is the decision value of a withdrawal in the history; the
// query in ByClaim spells it out.
const DecisionWithdrawn = "withdrawn"

// ByClaim returns the history of one claim, decisions and withdrawals, in
// time order.
func (s *Decisions) ByClaim(ctx context.Context, claimID uuid.UUID) ([]Entry, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT event_id, claim_id, employee_id, amount_cents, currency, decision, decided_by,
		       decided_at, received_at, coalesce(correlation_id, ''), NULL::text AS reason
		FROM audit.decisions WHERE claim_id = $1
		UNION ALL
		SELECT event_id, claim_id, employee_id, amount_cents, currency, 'withdrawn', withdrawn_by,
		       withdrawn_at, received_at, coalesce(correlation_id, ''), reason
		FROM audit.withdrawals WHERE claim_id = $1
		ORDER BY 8, 1`, claimID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		var reason *string
		if err := rows.Scan(&e.EventID, &e.ClaimID, &e.EmployeeID, &e.AmountCents, &e.Currency, &e.Decision,
			&e.DecidedBy, &e.DecidedAt, &e.RecordedAt, &e.CorrelationID, &reason); err != nil {
			return nil, err
		}
		e.DecidedAt, e.RecordedAt = e.DecidedAt.UTC(), e.RecordedAt.UTC()
		if reason != nil {
			e.Reason = *reason
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
