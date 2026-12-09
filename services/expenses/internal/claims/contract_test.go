package claims

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	schemaPath          = "../../../../contracts/events/expense-decided.v1.schema.json"
	withdrawnSchemaPath = "../../../../contracts/events/expense-withdrawn.v1.schema.json"
	withdrawnExample    = "../../../../contracts/events/examples/expense-withdrawn.v1.json"
)

// TestEventMatchesContract validates what the producer actually emits against
// the published schema, so a change in the Go struct that breaks consumers
// fails here before it reaches the audit service.
func TestEventMatchesContract(t *testing.T) {
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	schema, err := c.Compile(schemaPath)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}

	rita := "4174a000-0000-4000-8000-000000000003"
	now := time.Now()
	for _, status := range []Status{StatusApproved, StatusRejected} {
		claim := Claim{ID: uuid.New(), EmployeeID: "a11ce000-0000-4000-8000-000000000001", AmountCents: MaxAmountCents,
			Description: "never part of the event", Status: status, CreatedAt: now, DecidedBy: &rita, DecidedAt: &now}
		ev, err := NewExpenseDecided(claim, "0f6c1d0e-5b7a-4c2e-9a1f-1a2b3c4d5e6f")
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(inst); err != nil {
			t.Fatalf("%s event violates the contract: %v\n%s", status, err, b)
		}
		// Data minimization: the free-text description is not shared.
		if bytes.Contains(b, []byte("never part of the event")) {
			t.Fatal("description leaked into the event")
		}
	}
}

// TestWithdrawnEventMatchesContract validates the produced ExpenseWithdrawn
// event, with and without a reason, and the published example against the
// schema, with format assertion on.
func TestWithdrawnEventMatchesContract(t *testing.T) {
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	schema, err := c.Compile(withdrawnSchemaPath)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	validate := func(name string, b []byte) {
		t.Helper()
		inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(inst); err != nil {
			t.Fatalf("%s violates the contract: %v\n%s", name, err, b)
		}
	}

	example, err := os.ReadFile(withdrawnExample)
	if err != nil {
		t.Fatal(err)
	}
	validate("the example", example)

	now := time.Now()
	reason := strings.Repeat("я", MaxWithdrawalReasonRunes) // the longest valid reason, in code points
	for name, r := range map[string]*string{"with a reason": &reason, "without a reason": nil} {
		claim := Claim{ID: uuid.New(), EmployeeID: "a11ce000-0000-4000-8000-000000000001", AmountCents: MaxAmountCents,
			Description: "never part of the event", Status: StatusWithdrawn, CreatedAt: now, WithdrawnAt: &now, WithdrawalReason: r}
		ev, err := NewExpenseWithdrawn(claim, "0f6c1d0e-5b7a-4c2e-9a1f-1a2b3c4d5e6f")
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		validate("event "+name, b)
		var raw struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatal(err)
		}
		if _, has := raw.Data["reason"]; has != (r != nil) {
			t.Fatalf("event %s: reason present = %v", name, has)
		}
		if raw.Data["withdrawn_by"] != raw.Data["employee_id"] {
			t.Fatalf("event %s: withdrawn_by differs from employee_id", name)
		}
		// Data minimization: the free-text description is not shared.
		if bytes.Contains(b, []byte("never part of the event")) || bytes.Contains(b, []byte(`"description"`)) {
			t.Fatalf("description leaked into the event %s", name)
		}
	}
}
