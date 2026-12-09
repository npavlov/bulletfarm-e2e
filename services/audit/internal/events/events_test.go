package events

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

const examples = "../../../../contracts/events/examples"

func readExample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(examples, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestContractExamples pins the consumer to the published contract.
func TestContractExamples(t *testing.T) {
	ev, err := Parse(readExample(t, "expense-decided.v1.json"))
	if err != nil {
		t.Fatalf("v1 example rejected: %v", err)
	}
	d, ok := ev.(Decision)
	if !ok || d.AmountCents != 1200 || d.Decision != "approved" || d.Currency != "EUR" || d.CorrelationID == "" {
		t.Fatalf("v1 example misread: %+v", d)
	}

	// Additive change: unknown fields are ignored, the event is accepted.
	if _, err := Parse(readExample(t, "expense-decided.v1-additive.json")); err != nil {
		t.Fatalf("additive v1 example rejected: %v", err)
	}

	// Breaking change: an unknown major version is refused, not misread.
	if _, err := Parse(readExample(t, "expense-decided.v2.json")); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("v2 example: err = %v, want ErrUnsupportedVersion", err)
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	base := map[string]any{}
	if err := json.Unmarshal(readExample(t, "expense-decided.v1.json"), &base); err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(env, data map[string]any)) []byte {
		b, _ := json.Marshal(base)
		var env map[string]any
		_ = json.Unmarshal(b, &env)
		f(env, env["data"].(map[string]any))
		out, _ := json.Marshal(env)
		return out
	}
	cases := map[string][]byte{
		"missing event_id":   mutate(func(e, _ map[string]any) { delete(e, "event_id") }),
		"nil event_id":       mutate(func(e, _ map[string]any) { e["event_id"] = "00000000-0000-0000-0000-000000000000" }),
		"missing occurred":   mutate(func(e, _ map[string]any) { delete(e, "occurred_at") }),
		"zero amount":        mutate(func(_, d map[string]any) { d["amount_cents"] = 0 }),
		"string amount":      mutate(func(_, d map[string]any) { d["amount_cents"] = "1200" }),
		"bad decision":       mutate(func(_, d map[string]any) { d["decision"] = "maybe" }),
		"bad currency":       mutate(func(_, d map[string]any) { d["currency"] = "eur" }),
		"self decision":      mutate(func(_, d map[string]any) { d["decided_by"] = d["employee_id"] }),
		"missing claim":      mutate(func(_, d map[string]any) { delete(d, "claim_id") }),
		"data not an object": mutate(func(e, _ map[string]any) { e["data"] = "x" }),
		"not json":           []byte("{"),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			var inv *InvalidError
			if _, err := Parse(body); !errors.As(err, &inv) {
				t.Fatalf("err = %v, want InvalidError", err)
			}
		})
	}
	wrongType := mutate(func(e, _ map[string]any) { e["event_type"] = "ExpenseCreated" })
	if _, err := Parse(wrongType); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("wrong type: err = %v", err)
	}
}

func TestContentHashIgnoresFormatting(t *testing.T) {
	raw := readExample(t, "expense-decided.v1.json")
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	compact, _ := json.Marshal(m) // different whitespace and key order
	ea, err1 := Parse(raw)
	eb, err2 := Parse(compact)
	a, _ := ea.(Decision)
	b, _ := eb.(Decision)
	if err1 != nil || err2 != nil || a.ContentHash() != b.ContentHash() {
		t.Fatal("reformatted event has a different content hash")
	}
	b.AmountCents++
	if a.ContentHash() == b.ContentHash() {
		t.Fatal("changed amount, same hash")
	}
}

func FuzzParse(f *testing.F) {
	for _, name := range []string{"expense-decided.v1.json", "expense-decided.v1-additive.json", "expense-decided.v2.json", "expense-withdrawn.v1.json"} {
		b, err := os.ReadFile(filepath.Join(examples, name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		ev, err := Parse(body)
		if err != nil {
			return
		}
		// Whatever parses must satisfy the invariants the database relies on.
		switch d := ev.(type) {
		case Decision:
			if d.AmountCents <= 0 || d.DecidedBy == d.EmployeeID || (d.Decision != "approved" && d.Decision != "rejected") {
				t.Fatalf("invalid event accepted: %+v", d)
			}
		case Withdrawal:
			n := utf8.RuneCountInString(d.Reason)
			if d.AmountCents <= 0 || d.WithdrawnBy != d.EmployeeID || d.EmployeeID == "" || len(d.EmployeeID) > 128 ||
				n > MaxReasonRunes || strings.ContainsFunc(d.Reason, unicode.IsControl) {
				t.Fatalf("invalid withdrawal accepted: %+v", d)
			}
		default:
			t.Fatalf("unexpected event type %T", ev)
		}
	})
}

// withdrawal returns the withdrawn example with f applied to its envelope and
// data, re-encoded.
func withdrawal(t *testing.T, f func(env, data map[string]any)) []byte {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal(readExample(t, "expense-withdrawn.v1.json"), &env); err != nil {
		t.Fatal(err)
	}
	f(env, env["data"].(map[string]any))
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func parseWithdrawn(t *testing.T, body []byte) Withdrawal {
	t.Helper()
	ev, err := Parse(body)
	if err != nil {
		t.Fatalf("withdrawal rejected: %v", err)
	}
	w, ok := ev.(Withdrawal)
	if !ok {
		t.Fatalf("parsed as %T, want Withdrawal", ev)
	}
	return w
}

func TestWithdrawnContractExample(t *testing.T) {
	w := parseWithdrawn(t, readExample(t, "expense-withdrawn.v1.json"))
	if w.Type() != TypeExpenseWithdrawn || w.AmountCents != 4500 || w.Currency != "EUR" ||
		w.WithdrawnBy != w.EmployeeID || w.EmployeeID != "a11ce000-0000-4000-8000-000000000001" ||
		w.CorrelationID == "" || w.Reason == "" ||
		!w.WithdrawnAt.Equal(time.Date(2026, 11, 21, 14, 5, 0, 0, time.UTC)) {
		t.Fatalf("withdrawn example misread: %+v", w)
	}
	id, claim, corr := w.IDs()
	if id != w.EventID || claim != w.ClaimID || corr != w.CorrelationID {
		t.Fatal("IDs do not match the event")
	}
}

func TestParseWithdrawalAccepts(t *testing.T) {
	t.Run("no reason", func(t *testing.T) {
		w := parseWithdrawn(t, withdrawal(t, func(_, d map[string]any) { delete(d, "reason") }))
		if w.Reason != "" {
			t.Fatalf("reason = %q, want none", w.Reason)
		}
	})
	t.Run("500 non-ASCII characters", func(t *testing.T) {
		long := strings.Repeat("ж", MaxReasonRunes) // 1000 bytes, 500 code points
		w := parseWithdrawn(t, withdrawal(t, func(_, d map[string]any) { d["reason"] = long }))
		if w.Reason != long {
			t.Fatal("reason changed")
		}
	})
	t.Run("500 astral characters", func(t *testing.T) {
		parseWithdrawn(t, withdrawal(t, func(_, d map[string]any) { d["reason"] = strings.Repeat("😀", MaxReasonRunes) }))
	})
	t.Run("unknown fields", func(t *testing.T) {
		w := parseWithdrawn(t, withdrawal(t, func(e, d map[string]any) {
			e["producer_build"] = "x"
			d["description"] = "not part of the contract"
			d["attachments"] = []any{1, 2}
		}))
		if w.AmountCents != 4500 {
			t.Fatalf("misread: %+v", w)
		}
	})
}

func TestParseWithdrawalUnsupported(t *testing.T) {
	for name, body := range map[string][]byte{
		"schema_version 2":   withdrawal(t, func(e, _ map[string]any) { e["schema_version"] = 2 }),
		"no schema_version":  withdrawal(t, func(e, _ map[string]any) { delete(e, "schema_version") }),
		"unknown event_type": withdrawal(t, func(e, _ map[string]any) { e["event_type"] = "ExpenseWithdrawnLater" }),
		"no event_type":      withdrawal(t, func(e, _ map[string]any) { delete(e, "event_type") }),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(body); !errors.Is(err, ErrUnsupportedVersion) {
				t.Fatalf("err = %v, want ErrUnsupportedVersion", err)
			}
		})
	}
}

// marker stands for untrusted reason text that must never reach an error.
const marker = "MARKER-7f3c-secret-reason"

type invalidCase struct {
	body  []byte
	field string // the error must name it
}

// invalidWithdrawals are the cases of the security criterion and a few more.
// Every body carries marker as or in its reason unless the case removes it.
func invalidWithdrawals(t *testing.T) map[string]invalidCase {
	long := strings.Repeat("a", 129)
	set := func(field string, f func(e, d map[string]any)) invalidCase {
		return invalidCase{withdrawal(t, func(e, d map[string]any) { d["reason"] = marker; f(e, d) }), field}
	}
	return map[string]invalidCase{
		"missing event_id":        set("event_id", func(e, _ map[string]any) { delete(e, "event_id") }),
		"nil event_id":            set("event_id", func(e, _ map[string]any) { e["event_id"] = "00000000-0000-0000-0000-000000000000" }),
		"missing occurred_at":     set("occurred_at", func(e, _ map[string]any) { delete(e, "occurred_at") }),
		"long correlation_id":     set("correlation_id", func(e, _ map[string]any) { e["correlation_id"] = strings.Repeat("c", 65) }),
		"data not an object":      set("data", func(e, _ map[string]any) { e["data"] = marker }),
		"missing claim_id":        set("claim_id", func(_, d map[string]any) { delete(d, "claim_id") }),
		"missing employee_id":     set("employee_id", func(_, d map[string]any) { delete(d, "employee_id") }),
		"long employee_id":        set("employee_id", func(_, d map[string]any) { d["employee_id"], d["withdrawn_by"] = long, long }),
		"missing withdrawn_by":    set("withdrawn_by", func(_, d map[string]any) { delete(d, "withdrawn_by") }),
		"long withdrawn_by":       set("withdrawn_by", func(_, d map[string]any) { d["withdrawn_by"] = long }),
		"withdrawn_by not owner":  set("withdrawn_by", func(_, d map[string]any) { d["withdrawn_by"] = "sub-rita" }),
		"missing withdrawn_at":    set("withdrawn_at", func(_, d map[string]any) { delete(d, "withdrawn_at") }),
		"missing amount_cents":    set("amount_cents", func(_, d map[string]any) { delete(d, "amount_cents") }),
		"zero amount_cents":       set("amount_cents", func(_, d map[string]any) { d["amount_cents"] = 0 }),
		"negative amount_cents":   set("amount_cents", func(_, d map[string]any) { d["amount_cents"] = -4500 }),
		"string amount_cents":     set("data", func(_, d map[string]any) { d["amount_cents"] = "4500" }),
		"missing currency":        set("currency", func(_, d map[string]any) { delete(d, "currency") }),
		"lower-case currency":     set("currency", func(_, d map[string]any) { d["currency"] = "eur" }),
		"two-letter currency":     set("currency", func(_, d map[string]any) { d["currency"] = "EU" }),
		"empty reason":            set("reason", func(_, d map[string]any) { d["reason"] = "" }),
		"null reason":             set("reason", func(_, d map[string]any) { d["reason"] = nil }),
		"non-string reason":       set("reason", func(_, d map[string]any) { d["reason"] = []any{marker} }),
		"501-character reason":    set("reason", func(_, d map[string]any) { d["reason"] = marker + strings.Repeat("é", 501-len(marker)) }),
		"reason with NUL":         set("reason", func(_, d map[string]any) { d["reason"] = marker + "\x00" }),
		"reason with newline":     set("reason", func(_, d map[string]any) { d["reason"] = marker + "\nforged log line" }),
		"reason with escape":      set("reason", func(_, d map[string]any) { d["reason"] = "\x1b[2J" + marker }),
		"reason with DEL":         set("reason", func(_, d map[string]any) { d["reason"] = marker + "\x7f" }),
		"reason with C1 control":  set("reason", func(_, d map[string]any) { d["reason"] = marker + "\u0085" }),
		"reason with tab":         set("reason", func(_, d map[string]any) { d["reason"] = "\t" + marker }),
		"reason with CR":          set("reason", func(_, d map[string]any) { d["reason"] = marker + "\r" }),
		"not json, reason inside": {[]byte(`{"reason":"` + marker + `"`), "JSON"},
	}
}

func TestParseWithdrawalRejectsInvalid(t *testing.T) {
	for name, c := range invalidWithdrawals(t) {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(c.body)
			var inv *InvalidError
			if !errors.As(err, &inv) {
				t.Fatalf("err = %v, want InvalidError", err)
			}
			if !strings.Contains(err.Error(), c.field) {
				t.Errorf("error %q does not name %s", err, c.field)
			}
			// The handler logs the error and returns it as the problem detail.
			if strings.Contains(err.Error(), marker) {
				t.Errorf("error echoes the reason: %q", err)
			}
		})
	}
}

func TestWithdrawalContentHash(t *testing.T) {
	raw := readExample(t, "expense-withdrawn.v1.json")
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["extra"] = "ignored"
	compact, _ := json.Marshal(m) // different whitespace, key order and an unknown field
	a := parseWithdrawn(t, raw)
	b := parseWithdrawn(t, compact)
	if a.ContentHash() != b.ContentHash() {
		t.Fatal("reformatted event has a different content hash")
	}
	// Each business field changes the hash, the reason included.
	for name, change := range map[string]func(w *Withdrawal){
		"reason":       func(w *Withdrawal) { w.Reason += "." },
		"no reason":    func(w *Withdrawal) { w.Reason = "" },
		"amount":       func(w *Withdrawal) { w.AmountCents++ },
		"currency":     func(w *Withdrawal) { w.Currency = "USD" },
		"withdrawn_at": func(w *Withdrawal) { w.WithdrawnAt = w.WithdrawnAt.Add(time.Microsecond) },
		"withdrawn_by": func(w *Withdrawal) { w.WithdrawnBy, w.EmployeeID = "x", "x" },
		"claim":        func(w *Withdrawal) { w.ClaimID[0] ^= 1 },
	} {
		c := a
		change(&c)
		if c.ContentHash() == a.ContentHash() {
			t.Errorf("changed %s, same hash", name)
		}
	}
	// The same field values as a decision never share a hash with it.
	d := Decision{EventID: a.EventID, SchemaVersion: 1, ClaimID: a.ClaimID, EmployeeID: a.EmployeeID,
		AmountCents: a.AmountCents, Currency: a.Currency, DecidedBy: a.WithdrawnBy, DecidedAt: a.WithdrawnAt}
	if d.ContentHash() == a.ContentHash() {
		t.Fatal("decision and withdrawal share a hash")
	}
	// Free text cannot imitate another field layout: the reason is last.
	x, y := a, a
	x.Currency, x.Reason = "EUR", "a|b"
	y.Currency, y.Reason = "EUR", "a"
	if x.ContentHash() == y.ContentHash() {
		t.Fatal("different reasons, same hash")
	}
}
