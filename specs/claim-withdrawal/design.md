# Withdraw a pending claim: technical design

## Revision 2

The design review returned one finding: `audit-withdrawal` implements
protections (validation of a new inbound event, the tamper protection and
grants of a new audit table) but was staffed as a Backend unit with no
protection criteria. Changed:

- `audit-withdrawal` is now a **Security** unit. Its protection criteria moved
  out of `acceptance` into a new `security_acceptance`; they are not repeated.
- New section "Protections" under "Audit service" states the rules those
  criteria test. Two of them are new decisions: the reason is counted in
  Unicode code points on both sides, and the audit parser rejects a reason
  with a control character (mirrored as one sentence in the contract).
- "Units and crew" and "Verification" follow.

Nothing else changed: the expenses unit, the contract shapes, the surfaces
and the dependencies are those of revision 1.

## Summary

`POST /v1/claims/{id}/withdraw` lets the owner move their own `pending` claim
to the new final status `withdrawn`, with an optional reason. The withdrawal
and a new `ExpenseWithdrawn` v1 event commit in one transaction under the same
row lock decisions use, so a withdrawal racing a decision leaves exactly one
applied. The audit service accepts the new event into a separate append-only
table and returns it in the existing `decisions` array of the claim's trail as
an entry with `decision: "withdrawn"`.

Three units: the contracts first, then the expenses service and the audit
service in parallel, each with a Security Hand and a Tester.

## Open questions

None. The three clarifying questions are answered in `questions.md`; this
design follows them (optional key-based idempotency, 422 for an over-long
reason, one more entry in the `decisions` array).

## Binding answers and where the design departs from the spec text

- Criterion 4 is implemented as **422** `validation_failed`, not 400 (q2).
- "Honours `Idempotency-Key` the same way the decision endpoint does" is
  implemented as the key-based scheme of `POST /v1/claims`, with the header
  optional (q1). The decision endpoint keeps its replay by state.

## Expenses service

### Rules (`internal/claims/claims.go`, `service.go`)

- `StatusWithdrawn`. `Claim` gains `WithdrawnAt *time.Time` and
  `WithdrawalReason *string`. `MaxWithdrawalReasonRunes = 500`.
- `Withdrawal{Reason *string}` with `Validate` and `Hash(claimID)`. An absent
  or `null` reason means none. A given reason must be valid UTF-8, 1 to 500
  characters, not blank and free of control characters (the description
  rules); a violation is a `ValidationError` on field `reason`. The hash is
  SHA-256 over the literal prefix `withdraw`, the claim ID and the reason,
  NUL-separated. The prefix keeps it apart from `NewClaim.Hash`, whose input
  starts with a digit.
- `CheckWithdrawal(c, owner)`: not the owner → `ErrNotFound`; `pending` → ok;
  `withdrawn` → new `ErrAlreadyWithdrawn`; `approved`/`rejected` →
  `ErrAlreadyDecided`. Ownership is checked first, so a stranger never learns
  the status.
- `CheckDecision` returns `ErrAlreadyWithdrawn` for a withdrawn claim (after
  the existing self-decision check).
- `ExpenseWithdrawnV1` / `ExpenseWithdrawnData` and `NewExpenseWithdrawn(c,
  correlationID)`, shaped by the contract below; `occurred_at` is the
  withdrawal time and `reason` is omitted when there is none.
- `Store.Withdraw(ctx, id, owner, key, hash, reason, correlationID) (Claim,
  replayed, error)` and `Service.Withdraw`, which validates and hashes first.

### Storage (`internal/storage/claims.go`, `storage.go`)

`Withdraw` is one transaction:

1. With a key: insert `(owner, key, hash, claim_id)` into the existing
   `expenses.idempotency_keys`, `ON CONFLICT DO NOTHING`. If the row existed:
   a different hash → `ErrIdempotencyKeyReused`; the same hash → return the
   stored claim with `replayed = true` and write nothing.
2. `SELECT … FOR UPDATE` the claim (missing → `ErrNotFound`), then
   `CheckWithdrawal`.
3. `UPDATE … SET status = 'withdrawn', withdrawn_at = now(),
   withdrawal_reason = $reason WHERE id = $id AND status = 'pending'`.
4. Insert the `ExpenseWithdrawn` outbox row.

Any error rolls the key row back, so a key is kept only with a successful
withdrawal; a later request with that key for another claim or reason is 422
whether or not the other claim exists, which reveals nothing. Keys share one
namespace per caller with claim submission: a key already used to submit a
claim is `idempotency_key_reused` here, and the reverse. Lock order is key
row, then claim row; `Decide` takes only the claim row, so there is no cycle.

`claimColumns` and `scanClaim` gain the two columns. `ListPending` already
filters on `pending`. `RequiredSchemaVersion` becomes 5.

### Migration `services/expenses/migrations/005_claim_withdrawal.sql`

- `claims`: add `withdrawn_at timestamptz` and `withdrawal_reason text`.
- Replace `claims_status_valid` to allow `withdrawn`.
- Replace `claims_decision_consistent` under the same name with
  `(status IN ('approved','rejected')) = (decided_by IS NOT NULL)`; the
  existing integration test asserts that name.
- Add `claims_withdrawal_consistent`: `(status = 'withdrawn') = (withdrawn_at
  IS NOT NULL)`. With the previous constraint a row can never be both decided
  and withdrawn.
- Add `claims_withdrawal_reason_valid`: the reason is null, or the status is
  `withdrawn` and the reason is non-blank and at most 500 characters.
- Replace `outbox_event_type_known` to allow `ExpenseWithdrawn`. The existing
  `UNIQUE (aggregate_id, event_type)` then allows one withdrawal event per
  claim.
- `GRANT UPDATE (withdrawn_at, withdrawal_reason) ON expenses.claims TO
  expenses_app`. No other privilege changes; `idempotency_keys` is unchanged.
- `Down` reverses all of it and fails while withdrawn rows exist, which is
  intended.

Existing rows satisfy every new constraint. The constraint swaps take a brief
exclusive lock on two small tables.

### HTTP (`internal/httpapi/router.go`)

Route `POST /v1/claims/{id}/withdraw`, `authn.Require` with the employees
group only. Handler order: parse the ID (invalid → 404), check the optional
`Idempotency-Key` format (→ 400 `idempotency_key_invalid`), decode the body,
call the service.

- Body: a request with `Content-Length: 0` means no reason and needs no
  `Content-Type`. Any other body goes through `httpx.DecodeJSON` into
  `{reason}`; `{}` and `{"reason": null}` mean no reason; unknown fields are
  400 `malformed_body`. `libs/platform` is not changed.
- 200 with the claim; `Idempotent-Replayed: true` on a key replay.
- `claimResponse` gains always-present, nullable `withdrawn_at` and
  `withdrawal_reason`.
- `writeError` maps `ErrAlreadyWithdrawn` to 409 `already_withdrawn`.
- The success log line carries request ID, claim ID and subject, never the
  reason text.

| Case | Response |
|---|---|
| Owner, pending claim | 200, status `withdrawn` |
| Not the owner, or no such claim | 404 `not_found` |
| Claim approved or rejected | 409 `already_decided` |
| Claim already withdrawn (no key, or another key) | 409 `already_withdrawn` |
| Same key, same claim and reason | 200, `Idempotent-Replayed: true`, no event |
| Same key, different claim or reason | 422 `idempotency_key_reused` |
| Reason over 500 characters, blank or with control characters | 422 `validation_failed`, detail starts with `reason:` |
| Caller not in `employees` | 403 `forbidden` |
| Decision on a withdrawn claim | 409 `already_withdrawn` |

## Event contract `ExpenseWithdrawn` v1

`contracts/events/expense-withdrawn.v1.schema.json`, with the envelope of
`ExpenseDecided` (`event_id`, `event_type` const `ExpenseWithdrawn`,
`schema_version` const 1, `occurred_at`, optional `correlation_id` ≤ 64).

| `data` field | Type | Required | Rule |
|---|---|---|---|
| `claim_id` | uuid string | yes | |
| `employee_id` | string, 1–128 | yes | owner's subject |
| `amount_cents` | integer, 1–10000000 | yes | amount of the withdrawn claim |
| `currency` | string, `^[A-Z]{3}$` | yes | |
| `withdrawn_by` | string, 1–128 | yes | always equal to `employee_id` |
| `withdrawn_at` | date-time string | yes | |
| `reason` | string, 1–500 | no | omitted when no reason was given; no control characters |

Lengths are in Unicode code points (`minLength`/`maxLength`). The
control-character rule is stated in the field's `description` and in the
README, not as a `pattern`, because validators disagree on Unicode classes in
patterns. The claim description is not part of the event. One example,
`contracts/events/examples/expense-withdrawn.v1.json`, carries a reason and a
correlation ID and uses a claim ID other than the decision examples'.
Identity, deduplication, signature and compatibility rules are those of
`ExpenseDecided`; the README gains a section that says so and states that a
claim has one decision event or one withdrawal event, never both.

## Audit service

- `internal/events/events.go`: `TypeExpenseWithdrawn`, a `Withdrawal` type
  with `ContentHash` (reason last in the hashed string, because it is free
  text), and `Parse` dispatching on `event_type` after the shared envelope
  checks. It returns one of the two event kinds; the Hand chooses the Go
  shape, since nothing outside the audit module depends on it. An unknown
  type or version stays `ErrUnsupportedVersion`. Withdrawal data is checked
  like decision data; the rules are under "Protections" below. Each violation
  is an `InvalidError`, hence 422 `invalid_event`.
- Migration `services/audit/migrations/003_create_withdrawals.sql`:
  `audit.withdrawals` with the columns of `audit.decisions`, except
  `withdrawn_by`, `withdrawn_at` and nullable `reason` in place of the
  decision columns. Checks: positive amount, currency format, hash size,
  `withdrawn_by = employee_id`, reason length 1–500. Index on `(claim_id,
  withdrawn_at)`. Append-only triggers for UPDATE, DELETE and TRUNCATE through
  a new trigger function with its own message (the existing function names
  `audit.decisions` and migration 001 is not edited). `GRANT SELECT, INSERT`
  to `audit_app` in the same migration. `audit.decisions` and its constraints
  are not touched. `RequiredSchemaVersion` becomes 3.
- `internal/storage/storage.go`: `RecordWithdrawal` with the insert-once and
  content-hash semantics of `Record`. Both record paths answer `ErrConflict`
  when the event ID already exists in the other table, so "known event ID,
  different content → 409" holds across the two types. `ByClaim` reads both
  tables in one query ordered by time, then event ID. `Entry` gains `Reason`
  (`json:"reason,omitempty"`); a withdrawal row maps to `decision =
  "withdrawn"`, `decided_by = withdrawn_by`, `decided_at = withdrawn_at`.
- `internal/httpapi/httpapi.go`: the `Store` interface and the ingest handler
  cover both kinds; responses, metric labels and the reviewers-only read are
  unchanged.

### Protections

The event arrives signed, but the audit service does not trust its content:
a producer bug must end as a parked event, never as a wrong or unbounded row
in the audit trail. The unit owns these rules, and its `security_acceptance`
tests them.

- **Order of checks.** Signature over the raw bytes first (401
  `invalid_signature`), then parsing. Nothing is stored on either failure.
  The withdrawal path adds no way around the signature and accepts no user
  token.
- **Event validation.** Required: `event_id`, `occurred_at`, `claim_id`,
  `employee_id`, `withdrawn_by`, `withdrawn_at`, `amount_cents`, `currency`.
  Bounds: the subjects are 1–128 bytes (as for decisions), the amount is
  positive, the currency is three capitals, `correlation_id` is at most 64.
  `withdrawn_by` must equal `employee_id`: only the owner withdraws, the
  mirror of the four-eyes rule on decisions.
- **The reason is untrusted free text** that reviewers will read. When
  present it must be 1–500 Unicode code points, counted the way the producer
  (`utf8.RuneCountInString`) and the schema count them, not in bytes, so a
  500-character non-ASCII reason the producer accepted is not parked here. It
  must contain no control character (`unicode.IsControl`), the producer's own
  rule. Besides keeping terminal and log control sequences out of the trail,
  this keeps a NUL from reaching PostgreSQL, which would fail the insert,
  answer 503 and make the producer retry for ever instead of parking.
- **No reason text in logs or error details.** The ingest handler writes
  `err.Error()` of a rejected event both to the log and to the problem
  `detail`. Every `InvalidError` for a withdrawal is therefore a fixed string
  that names the field and carries no value from the event. Log lines for a
  withdrawal carry the request, event, claim and correlation IDs and the
  result, nothing else.
- **Tamper protection of `audit.withdrawals`.** The table owner is stopped by
  the triggers, the runtime role by its grants (`SELECT`, `INSERT` only; it
  does not own the table, so it cannot drop the triggers). The CHECK
  constraints repeat the owner-only and reason-length rules, so a row that
  bypasses the parser is still refused. Length in the database is
  `char_length`, which counts code points.
- **Read access.** The trail now returns the employee's reason. The route
  keeps `authn.Require` with the reviewers group; the claim's owner cannot
  read it, as before. The merged read stays one parameterised query.

## HTTP contracts

- `expenses.openapi.yaml`: operation `withdrawClaim` with an optional
  `Idempotency-Key` parameter (the existing component is `required: true`, so
  a second component), optional body `{reason}` with `additionalProperties:
  false`, and responses 200, 400, 401, 403, 404, 409, 413, 415, 422. `Claim`
  gains `withdrawn` in `status` and the required nullable `withdrawn_at` and
  `withdrawal_reason`. `decideClaim` documents 409 `already_withdrawn`.
- `audit.openapi.yaml`: `decision` enum gains `withdrawn`, entries gain the
  optional `reason`, the ingest body becomes `oneOf` the two event schemas.
- `errors.md`: new row 409 `already_withdrawn` (withdraw and decision);
  `already_decided`, `idempotency_key_invalid`, `idempotency_key_reused` and
  `validation_failed` mention the withdraw endpoint.

Compatibility: both changes are additive, but they widen two enums (`status`
and the trail's `decision`) that existing clients may switch on.

## Units and crew

One Hand could do this, but the change spans two separately built and
deployed Go modules whose only coupling is the event contract. Fixing that
contract first lets the two services proceed in parallel against committed
files instead of prose. Each service unit implements protections of its own,
so each gets a Security Hand with its own protection criteria.

- **contracts** (backend, no Tester): six contract files, fully specified
  above. No profile command reads them on their own, so a feature-local
  Tester has nothing to run; the durable checks land in the two service units
  (schema and example in the expenses contract test, example parsing in the
  audit tests).
- **expenses-withdraw** (security, Tester): it implements the protections of
  this feature: owner-only access that does not reveal other claims, the
  group rule, validation of untrusted free text that ends up in the audit
  trail, caller-scoped idempotency keys and the runtime role's column grants.
  An independent Tester checks those criteria at the HTTP layer.
- **audit-withdrawal** (security, Tester): besides storage and the merged
  read, it implements new protections: validation of a new inbound event with
  untrusted free text, the owner-only invariant, a new append-only table with
  its trigger function, CHECK constraints and runtime-role grants, and it
  widens what the reviewers-only read returns. The HMAC check and the group
  rule are existing code, but the unit must show they hold for the new event
  and the new data. A Tester independently checks criterion 9 and the
  protection criteria against the committed example.

Both service units need `contracts`; they do not need each other.

## Verification

Profile commands: build, `make test`, `make vet`, `make fmt-check`. They cover
criteria 1–5, 7–9, 12, the first half of 6 and the event half of 10.

Not covered by the profile, so each Hand runs them when Docker is available
and records in its receipt whether it did:

- `make test-integration`: the withdrawal-versus-decision race (second half of
  criterion 6), the migrations (11) and the database constraints and grants.
  `make vet` only compiles these tests.
- `make api-lint`: the two OpenAPI files (criterion 10). Without Docker, the
  Redocly CLI at the version pinned in the `Makefile` with
  `contracts/http/redocly.yaml` gives the same result.

Where neither can run, those points are reserved for Manual QA. When this
revision was written, Docker was not running on the host and no local
PostgreSQL was installed. Unless Docker is started before the units run, the
database-level protection criteria (expenses-withdraw's fifth,
audit-withdrawal's third), the race and the migrations are written and
compiled but not executed, and go to Manual QA.

## Rollout

Deploy the audit service (migration 003 and the new build) before the
expenses service starts producing. An older audit build answers the new event
with 422, the worker parks it, and an operator has to requeue it through the
outbox admin endpoint. Expenses pods wait for migration 005 through the
readiness check. Older expenses pods keep working during the rollout: they do
not read the new columns and answer a decision on a withdrawn claim with 409
`already_decided`.

```bulletfarm-plan
{
  "schema": 2,
  "token_budget": 4000000,
  "not_needed": [
    {"work": "A new table for withdrawal idempotency keys", "reason": "expenses.idempotency_keys already holds (employee, key, hash, claim); a prefixed hash separates withdrawals from submissions."},
    {"work": "A query change for the review queue", "reason": "ListPending already filters status = 'pending'; criterion 8 needs a test only."},
    {"work": "Code to block edits of a withdrawn claim", "reason": "No endpoint edits a claim and the runtime role can update only the decision and withdrawal columns."},
    {"work": "Changing audit.decisions or its constraints", "reason": "Withdrawals go to a separate append-only table, so the four-eyes constraint on decisions stays as it is."},
    {"work": "Changes to libs/platform (empty-body handling in httpx.DecodeJSON)", "reason": "The withdraw handler treats Content-Length 0 as no reason before decoding; no shared code changes."},
    {"work": "Outbox worker and delivery changes", "reason": "The worker sends stored payloads whatever their event type."},
    {"work": "End-to-end tests, scripts/demo.sh and deploy manifests", "reason": "Integrated behaviour is left to on-demand Manual QA; migrations are embedded, so the migrate jobs pick them up unchanged."},
    {"work": "docs/architecture.md and README wording", "reason": "The spec asks for the contracts only; the role table and event name there can follow in a documentation change."}
  ],
  "units": [
    {
      "id": "contracts",
      "role": "backend",
      "tester": false,
      "title": "Publish the ExpenseWithdrawn v1 contract and document both HTTP APIs",
      "surface": [
        "contracts/**",
        "contracts/events/expense-withdrawn.v1.schema.json",
        "contracts/events/examples/expense-withdrawn.v1.json"
      ],
      "acceptance": [
        "contracts/events/expense-withdrawn.v1.schema.json is a draft 2020-12 schema with the envelope and data fields of the design's table, and contracts/events/examples/expense-withdrawn.v1.json validates against it with format assertion on; the receipt names the validator used.",
        "The example has withdrawn_by equal to employee_id, a reason, a correlation_id and a claim_id that no ExpenseDecided example uses.",
        "contracts/events/README.md has an ExpenseWithdrawn section naming producer, consumer, schema, the rule that a claim has one decision event or one withdrawal event, and that reason is 1 to 500 Unicode code points without control characters; the schema's description of reason says the same.",
        "contracts/http/expenses.openapi.yaml documents POST /v1/claims/{id}/withdraw with the optional Idempotency-Key, the optional reason body and responses 200, 400, 401, 403, 404, 409, 413, 415 and 422; Claim.status includes withdrawn and Claim requires nullable withdrawn_at and withdrawal_reason.",
        "contracts/http/audit.openapi.yaml lists withdrawn in the decision enum, documents the optional reason on an entry and accepts either event schema on POST /internal/v1/events.",
        "contracts/http/errors.md lists 409 already_withdrawn and mentions the withdraw endpoint for validation_failed, idempotency_key_invalid and idempotency_key_reused.",
        "Both OpenAPI files pass the Redocly lint of make api-lint (or the same pinned CLI without Docker), and make test still passes."
      ],
      "needs": []
    },
    {
      "id": "expenses-withdraw",
      "role": "security",
      "tester": true,
      "title": "Withdraw endpoint, status rules, storage and migration 005 in the expenses service",
      "surface": [
        "services/expenses/**",
        "services/expenses/migrations/005_claim_withdrawal.sql",
        "services/expenses/internal/httpapi/withdraw_test.go",
        "services/expenses/internal/storage/withdraw_integration_test.go"
      ],
      "acceptance": [
        "The owner's POST /v1/claims/{id}/withdraw on a pending claim returns 200 with status withdrawn, a non-null withdrawn_at and the sent withdrawal_reason; GET /v1/claims and GET /v1/claims/{id} then show the same for the owner.",
        "A withdrawal with no body (Content-Length 0), with {} or with a null reason succeeds and stores a null reason.",
        "Withdrawing an approved or rejected claim returns 409 already_decided, and an already withdrawn claim returns 409 already_withdrawn, both as application/problem+json with code and request_id.",
        "A reviewer's decision on a withdrawn claim returns 409 already_withdrawn and leaves the claim withdrawn.",
        "With an Idempotency-Key, repeating the same claim and reason returns 200 with Idempotent-Replayed: true and the store holds one ExpenseWithdrawn event; the same key with another reason or claim returns 422 idempotency_key_reused; a repeat without the key returns 409.",
        "GET /v1/review/claims does not list a withdrawn claim.",
        "The produced ExpenseWithdrawn event, with and without a reason, and contracts/events/examples/expense-withdrawn.v1.json validate against contracts/events/expense-withdrawn.v1.schema.json in the contract test, and the event does not contain the claim description.",
        "Migration 005 is a new file, migrations 001 to 004 are byte-identical to the base, and storage.RequiredSchemaVersion is 5.",
        "Integration tests (build tag integration) cover: the claim update and the outbox row commit together; a withdrawal racing decisions on one claim leaves exactly one applied and exactly one outbox row for the claim; a key replay writes no second event. They compile under make vet, and the receipt states whether make test-integration was run.",
        "make test, make vet and make fmt-check pass, with unit tests for CheckWithdrawal, CheckDecision on a withdrawn claim, reason validation and the HTTP cases above."
      ],
      "security_acceptance": [
        "Withdrawing another employee's claim returns 404 not_found with the same body as an unknown claim ID, whatever that claim's status, and changes nothing.",
        "A caller who is only in the reviewers group gets 403 forbidden, and a request without a valid token gets 401, before the claim is read.",
        "A reason of 501 characters, a blank reason and a reason with a control character each return 422 validation_failed with a detail naming reason; 500 characters is accepted. An unknown body field returns 400 malformed_body.",
        "A malformed Idempotency-Key returns 400 idempotency_key_invalid, and a key is scoped to the caller: another employee using the same key is not served the first employee's claim.",
        "The database rejects, by constraint, a withdrawn claim without withdrawn_at, a claim that is both decided and withdrawn, and a reason on a claim that is not withdrawn; expenses_app gains UPDATE on withdrawn_at and withdrawal_reason only and still cannot change amount_cents or description. Integration tests assert these.",
        "The withdrawal reason is never written to the service log."
      ],
      "needs": ["contracts"]
    },
    {
      "id": "audit-withdrawal",
      "role": "security",
      "tester": true,
      "title": "Accept ExpenseWithdrawn in the audit service and show it in the claim's trail",
      "surface": [
        "services/audit/**",
        "services/audit/migrations/003_create_withdrawals.sql"
      ],
      "acceptance": [
        "POST /internal/v1/events with the signed contracts/events/examples/expense-withdrawn.v1.json returns 201 recorded; the same bytes again return 200 duplicate; the same event_id with different content, including a different reason only, returns 409 event_conflict.",
        "The same event without a reason is accepted, and so is one whose reason is 500 non-ASCII characters. Unknown extra fields are ignored. schema_version 2 or an unknown event_type returns 422 unsupported_schema_version.",
        "ExpenseDecided events, their three examples and the existing tests behave as before.",
        "GET /v1/audit/claims/{id}/decisions, called by a reviewer, returns the withdrawal as an entry of the decisions array with decision withdrawn, decided_by the owner's subject, decided_at the withdrawal time and reason when one was given (no reason key otherwise); entries are in time order.",
        "Migration 003 is a new file, migrations 001 and 002 are byte-identical to the base, and storage.RequiredSchemaVersion is 3.",
        "Integration tests (build tag integration) cover: a withdrawal is recorded once under concurrent redelivery; an event ID already recorded as the other kind returns ErrConflict; ByClaim returns a stored withdrawal with its reason. They compile under make vet, and the receipt states whether make test-integration was run.",
        "make test, make vet and make fmt-check pass, with unit tests for parsing, the content hash and the HTTP cases above."
      ],
      "security_acceptance": [
        "A correctly signed withdrawal event returns 422 invalid_event and nothing is stored when event_id, occurred_at, claim_id, employee_id, withdrawn_by, withdrawn_at or amount_cents is missing, employee_id or withdrawn_by is longer than 128 bytes, amount_cents is not positive, currency is not three capital letters, withdrawn_by differs from employee_id, or reason is empty, longer than 500 characters or contains a control character.",
        "A withdrawal event with no signature, a signature made with another key or over another body, a stale timestamp, or a user token in place of the signature returns 401 invalid_signature and nothing is stored.",
        "Integration tests assert that UPDATE, DELETE and TRUNCATE on audit.withdrawals fail with insufficient_privilege for audit_app and for the table owner; that audit_app holds only SELECT and INSERT on the table and cannot drop its triggers; and that a direct INSERT is refused by CHECK constraints when withdrawn_by differs from employee_id, when reason is empty and when reason has 501 characters.",
        "GET /v1/audit/claims/{id}/decisions for a claim with a recorded withdrawal returns 401 without a valid token and 403 to a caller outside the reviewers group, the claim's owner included; neither response contains the reason.",
        "A unit test that captures the service logger shows that a marker string sent as the reason appears in no log line when the event is recorded, redelivered, refused as a conflict, or rejected as invalid (reason over 500 characters; withdrawn_by different from employee_id), and that the 422 response does not echo it."
      ],
      "needs": ["contracts"]
    }
  ]
}
```
