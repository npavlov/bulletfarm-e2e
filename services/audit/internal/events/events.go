// Package events parses and validates events received by the audit service.
//
// Compatibility rules for ExpenseDecided and ExpenseWithdrawn
// (contracts/events/README.md):
//   - schema_version is the major version; only 1 is understood here.
//     Any other value, or an unknown event_type, is rejected permanently, so
//     the producer parks the event instead of retrying it forever.
//   - Unknown fields are ignored, so the producer can add optional fields
//     without a coordinated release.
//   - Removing or retyping a field requires schema_version 2.
//
// The signature proves where an event came from, not that its content is
// sane: every field is checked here, so a producer bug ends as a parked event
// rather than as a wrong or unbounded row in the audit trail. Error messages
// are fixed strings that name the field and never carry a value from the
// event, because the ingest handler logs them and returns them to the caller.
package events

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Event types the audit service accepts.
const (
	TypeExpenseDecided   = "ExpenseDecided"
	TypeExpenseWithdrawn = "ExpenseWithdrawn"
)

// SupportedSchemaVersion is the major version this build understands.
const SupportedSchemaVersion = 1

// MaxReasonRunes is the longest withdrawal reason, in Unicode code points,
// counted as the producer (utf8.RuneCountInString) and the schema count it.
const MaxReasonRunes = 500

// ErrUnsupportedVersion is returned for an unknown event type or major version.
var ErrUnsupportedVersion = errors.New("unsupported event type or schema version")

// InvalidError describes a malformed event.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "invalid event: " + e.Reason }

// Event is a validated event of one of the accepted types: Decision or
// Withdrawal.
type Event interface {
	// Type is the event_type of the event.
	Type() string
	// IDs returns the identifiers that may be logged.
	IDs() (eventID, claimID uuid.UUID, correlationID string)
	// ContentHash identifies the business content of the event.
	ContentHash() [32]byte
}

// Decision is a validated ExpenseDecided event.
type Decision struct {
	EventID       uuid.UUID
	SchemaVersion int
	OccurredAt    time.Time
	CorrelationID string
	ClaimID       uuid.UUID
	EmployeeID    string
	AmountCents   int64
	Currency      string
	Decision      string
	DecidedBy     string
	DecidedAt     time.Time
}

// Withdrawal is a validated ExpenseWithdrawn event.
type Withdrawal struct {
	EventID       uuid.UUID
	SchemaVersion int
	OccurredAt    time.Time
	CorrelationID string
	ClaimID       uuid.UUID
	EmployeeID    string
	AmountCents   int64
	Currency      string
	WithdrawnBy   string
	WithdrawnAt   time.Time
	// Reason is the owner's free text, empty when none was given. It is
	// untrusted: it must not be logged or put in an error message.
	Reason string
}

type envelope struct {
	EventID       *uuid.UUID      `json:"event_id"`
	EventType     string          `json:"event_type"`
	SchemaVersion *int            `json:"schema_version"`
	OccurredAt    *time.Time      `json:"occurred_at"`
	CorrelationID string          `json:"correlation_id"`
	Data          json.RawMessage `json:"data"`
}

type decidedData struct {
	ClaimID     *uuid.UUID `json:"claim_id"`
	EmployeeID  string     `json:"employee_id"`
	AmountCents *int64     `json:"amount_cents"`
	Currency    string     `json:"currency"`
	Decision    string     `json:"decision"`
	DecidedBy   string     `json:"decided_by"`
	DecidedAt   *time.Time `json:"decided_at"`
}

type withdrawnData struct {
	ClaimID     *uuid.UUID `json:"claim_id"`
	EmployeeID  string     `json:"employee_id"`
	AmountCents *int64     `json:"amount_cents"`
	Currency    string     `json:"currency"`
	WithdrawnBy string     `json:"withdrawn_by"`
	WithdrawnAt *time.Time `json:"withdrawn_at"`
	// Raw, so an explicit null or a non-string is told apart from an absent
	// reason.
	Reason json.RawMessage `json:"reason"`
}

var currencyFormat = regexp.MustCompile(`^[A-Z]{3}$`)

// Parse decodes and validates an event. It returns a Decision for
// ExpenseDecided and a Withdrawal for ExpenseWithdrawn, ErrUnsupportedVersion
// for any other type or major version, and an *InvalidError otherwise.
func Parse(body []byte) (Event, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, &InvalidError{"not a JSON object"}
	}
	if env.SchemaVersion == nil || *env.SchemaVersion != SupportedSchemaVersion {
		return nil, ErrUnsupportedVersion
	}
	var parse func(envelope) (Event, error)
	switch env.EventType {
	case TypeExpenseDecided:
		parse = parseDecision
	case TypeExpenseWithdrawn:
		parse = parseWithdrawal
	default:
		return nil, ErrUnsupportedVersion
	}
	if env.EventID == nil || *env.EventID == uuid.Nil {
		return nil, &InvalidError{"event_id is required"}
	}
	if env.OccurredAt == nil {
		return nil, &InvalidError{"occurred_at is required"}
	}
	if len(env.CorrelationID) > 64 {
		return nil, &InvalidError{"correlation_id is too long"}
	}
	return parse(env)
}

func parseDecision(env envelope) (Event, error) {
	var d decidedData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return nil, &InvalidError{"data must be an object"}
	}
	switch {
	case d.ClaimID == nil || *d.ClaimID == uuid.Nil:
		return nil, &InvalidError{"data.claim_id is required"}
	case d.EmployeeID == "" || len(d.EmployeeID) > 128:
		return nil, &InvalidError{"data.employee_id is invalid"}
	case d.DecidedBy == "" || len(d.DecidedBy) > 128:
		return nil, &InvalidError{"data.decided_by is invalid"}
	case d.DecidedBy == d.EmployeeID:
		return nil, &InvalidError{"data.decided_by equals data.employee_id"}
	case d.AmountCents == nil || *d.AmountCents <= 0:
		return nil, &InvalidError{"data.amount_cents must be positive"}
	case !currencyFormat.MatchString(d.Currency):
		return nil, &InvalidError{"data.currency must be an ISO 4217 code"}
	case d.Decision != "approved" && d.Decision != "rejected":
		return nil, &InvalidError{"data.decision must be approved or rejected"}
	case d.DecidedAt == nil:
		return nil, &InvalidError{"data.decided_at is required"}
	}
	return Decision{
		EventID:       *env.EventID,
		SchemaVersion: *env.SchemaVersion,
		OccurredAt:    env.OccurredAt.UTC(),
		CorrelationID: env.CorrelationID,
		ClaimID:       *d.ClaimID,
		EmployeeID:    d.EmployeeID,
		AmountCents:   *d.AmountCents,
		Currency:      d.Currency,
		Decision:      d.Decision,
		DecidedBy:     d.DecidedBy,
		DecidedAt:     d.DecidedAt.UTC(),
	}, nil
}

func parseWithdrawal(env envelope) (Event, error) {
	var d withdrawnData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return nil, &InvalidError{"data must be an object"}
	}
	switch {
	case d.ClaimID == nil || *d.ClaimID == uuid.Nil:
		return nil, &InvalidError{"data.claim_id is required"}
	case d.EmployeeID == "" || len(d.EmployeeID) > 128:
		return nil, &InvalidError{"data.employee_id is invalid"}
	case d.WithdrawnBy == "" || len(d.WithdrawnBy) > 128:
		return nil, &InvalidError{"data.withdrawn_by is invalid"}
	case d.WithdrawnBy != d.EmployeeID:
		// Only the owner withdraws: the mirror of the four-eyes rule.
		return nil, &InvalidError{"data.withdrawn_by differs from data.employee_id"}
	case d.AmountCents == nil || *d.AmountCents <= 0:
		return nil, &InvalidError{"data.amount_cents must be positive"}
	case !currencyFormat.MatchString(d.Currency):
		return nil, &InvalidError{"data.currency must be an ISO 4217 code"}
	case d.WithdrawnAt == nil:
		return nil, &InvalidError{"data.withdrawn_at is required"}
	}
	reason, err := parseReason(d.Reason)
	if err != nil {
		return nil, err
	}
	return Withdrawal{
		EventID:       *env.EventID,
		SchemaVersion: *env.SchemaVersion,
		OccurredAt:    env.OccurredAt.UTC(),
		CorrelationID: env.CorrelationID,
		ClaimID:       *d.ClaimID,
		EmployeeID:    d.EmployeeID,
		AmountCents:   *d.AmountCents,
		Currency:      d.Currency,
		WithdrawnBy:   d.WithdrawnBy,
		WithdrawnAt:   d.WithdrawnAt.UTC(),
		Reason:        reason,
	}, nil
}

// parseReason returns "" for an absent reason. A present reason must be a
// string of 1 to MaxReasonRunes code points without control characters.
// A control character would put terminal or log control sequences in front of
// the reviewers who read the trail, and a NUL would fail the PostgreSQL insert
// and make the producer retry for ever instead of parking the event.
func parseReason(raw json.RawMessage) (string, error) {
	if raw == nil {
		return "", nil
	}
	var reason string
	if err := json.Unmarshal(raw, &reason); err != nil || string(raw) == "null" {
		return "", &InvalidError{"data.reason must be a string"}
	}
	n := utf8.RuneCountInString(reason)
	switch {
	case n == 0:
		return "", &InvalidError{"data.reason must not be empty"}
	case n > MaxReasonRunes:
		return "", &InvalidError{"data.reason is longer than 500 characters"}
	case !utf8.ValidString(reason):
		return "", &InvalidError{"data.reason is not valid UTF-8"}
	}
	for _, r := range reason {
		if unicode.IsControl(r) {
			return "", &InvalidError{"data.reason contains a control character"}
		}
	}
	return reason, nil
}

// Type implements Event.
func (Decision) Type() string { return TypeExpenseDecided }

// IDs implements Event.
func (d Decision) IDs() (uuid.UUID, uuid.UUID, string) {
	return d.EventID, d.ClaimID, d.CorrelationID
}

// ContentHash identifies the business content of the event, independent of
// JSON formatting and of fields this version does not know.
func (d Decision) ContentHash() [32]byte {
	s := fmt.Sprintf("%s|%d|%s|%s|%d|%s|%s|%s|%s",
		d.EventID, d.SchemaVersion, d.ClaimID, d.EmployeeID, d.AmountCents, d.Currency,
		d.Decision, d.DecidedBy, d.DecidedAt.UTC().Format(time.RFC3339Nano))
	return sha256.Sum256([]byte(s))
}

// Type implements Event.
func (Withdrawal) Type() string { return TypeExpenseWithdrawn }

// IDs implements Event.
func (w Withdrawal) IDs() (uuid.UUID, uuid.UUID, string) {
	return w.EventID, w.ClaimID, w.CorrelationID
}

// ContentHash identifies the business content of the event, independent of
// JSON formatting and of fields this version does not know. The reason is
// free text and may contain the separator, so it comes last: every other
// field has a fixed position. An absent reason is the empty string, which a
// present reason can never be.
func (w Withdrawal) ContentHash() [32]byte {
	s := fmt.Sprintf("%s|%s|%d|%s|%s|%d|%s|%s|%s|%s",
		TypeExpenseWithdrawn, w.EventID, w.SchemaVersion, w.ClaimID, w.EmployeeID, w.AmountCents, w.Currency,
		w.WithdrawnBy, w.WithdrawnAt.UTC().Format(time.RFC3339Nano), w.Reason)
	return sha256.Sum256([]byte(s))
}
