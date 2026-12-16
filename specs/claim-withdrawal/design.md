# Withdraw a pending claim: technical design

## Revision 3

The change is implemented and published (revision 2 of this design). Three
findings are open; this revision fixes them and changes nothing else. The plan
at the end holds only this remaining work, as one unit.

1. **Deploy order** (Code Review, medium). Both deploy scripts now finish
   audit's migration and rollout before they apply the new expenses build. See
   "Release order".
2. **Ingest fallback.** An event type that `Parse` accepts but the handler does
   not know is refused for good with 422, not 503. See "Audit service".
3. **Finality of `withdrawn`.** A trigger in migration 005 refuses every UPDATE
   of a withdrawn claim, for every role. See "Migration".

Revision 2 made `audit-withdrawal` a Security unit and added "Protections".

## Summary

`POST /v1/claims/{id}/withdraw` lets the owner move their own `pending` claim
to the new final status `withdrawn`, with an optional reason. The withdrawal
and a new `ExpenseWithdrawn` v1 event commit in one transaction under the same
row lock decisions use, so a withdrawal racing a decision leaves exactly one
applied. The audit service accepts the new event into a separate append-only
table and returns it in the existing `decisions` array of the claim's trail as
an entry with `decision: "withdrawn"`.

The database itself keeps a withdrawn claim withdrawn, and the deploy scripts
release audit before the expenses build that emits the new event.

Remaining work: one unit, with a Security Hand and a Tester.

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
- **Finality (revision 3).** Trigger `claims_withdrawn_final`, `BEFORE UPDATE
  ... FOR EACH ROW WHEN (OLD.status = 'withdrawn')`, calls the new function
  `expenses.reject_withdrawn_change()`, which raises `check_violation` with
  constraint name `claims_withdrawn_final`, so callers and tests see it like
  the CHECK constraints. It refuses any UPDATE of such a row, also one that
  changes nothing. It binds the runtime role, the table owner and a superuser
  alike; as in audit, an owner can still drop the trigger by DDL. The service
  is unaffected: both its UPDATEs filter on `pending`, and row locks do not
  fire the trigger. DELETE needs no trigger: `expenses_app` has no privilege,
  and the outbox foreign key stops everyone else while the event exists.
- `GRANT UPDATE (withdrawn_at, withdrawal_reason) ON expenses.claims TO
  expenses_app`. No other privilege changes; `idempotency_keys` is unchanged.
- `Down` reverses all of it, trigger and function included, and fails while
  withdrawn rows exist, which is intended.
- 005 is edited in place because it is not released. A database that already
  ran the earlier 005 of this branch does not get the trigger from goose: run
  `migrate down` and `up` there, or recreate the stand.

The trigger fires before CHECK constraints, so four checks in
`TestDatabaseEnforcesWithdrawalRules` that update an already withdrawn claim
(reviewer added, blank reason, 501 and 500 characters) must reach their
constraint from a pending claim, in the one UPDATE that withdraws it.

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
- **Unhandled type (revision 3).** The `default` branch of the handler's type
  switch answers 422 `unsupported_schema_version`, counts as `invalid` and
  stores nothing: a retry cannot succeed, so the producer must park the event.
  `Parse` never returns such a type today, so the part of the handler after
  parsing moves into an unexported function that takes an `events.Event`; the
  test calls it with a type of its own. `Deps` gets no test seam. A store
  failure stays 503.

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

## Release order

An older audit build answers `ExpenseWithdrawn` with 422 and the outbox parks
the event at once. `scripts/deploy-local.sh` and `scripts/aws/deploy.sh` apply
everything together today, so either service can become ready first.

Both scripts call one new helper in `scripts/lib.sh`,
`apply_release GEN TIMEOUT` (`GEN` is the generated kustomization):

1. Delete the finished setup jobs, as today.
2. Apply `GEN` with the selector `app.kubernetes.io/name!=expenses`. That is
   everything, both migrate jobs included, except the expenses Deployment and
   Service, the only objects with that label value.
3. Wait for PostgreSQL, `db-bootstrap`, both migrate jobs, then
   `rollout status deployment/audit`.
4. Apply `GEN` without a selector, then wait for the expenses rollout.

- **Any failure stops the helper before step 4**, so the previous expenses
  build keeps serving and emits no new event. The local script's
  `| grep -v unchanged || true` hides a failed apply, after which `rollout
  status` would pass on the old audit build; the helper must not do that.
- **First installation:** audit does not need expenses to become ready. Until
  step 4 the AWS ingress points at a Service that does not exist yet; the
  public health check runs after it.
- **Repeated run:** step 4 finds the jobs unchanged and does not run them
  again. The previous expenses build runs against schema 5 during step 3,
  which it already had to support.
- The local script still waits for `devidp` and Prometheus, after the helper.

Not covered: the order holds for the images of one run. Passing a new
`EXPENSES_IMAGE` with an old `AUDIT_IMAGE`, or rolling both back, is still the
operator's responsibility; a parked event is recovered with
`scripts/outbox.sh requeue`.

## Units and crew

The contracts, the expenses service and the audit service are built and merged
(units `contracts`, `expenses-withdraw`, `audit-withdrawal` of revision 2).

**review-fixes** is one unit: three small fixes, no shared interfaces, and
splitting them would cost more than it saves. It is a Security unit because the
trigger is a protection of the claim record and the 422 decides what happens to
an event the service cannot handle. A Tester checks both, and the release
order, independently.

## Verification

Profile commands: build, `make test`, `make vet`, `make fmt-check`. Final
checks: `make test-integration` and `make api-lint`. Docker is available, so
the Hand and the Tester run both and report the results. Before this revision
both passed on the run branch.

- **Order:** `tests/manifests/deploy_order_test.go` (runs in `make test`)
  sources `lib.sh` in bash with a stub `kubectl` that records its calls, and
  renders the overlays to check what the selector leaves out.
- **Scripts for real:** `deploy-local.sh` twice on a throwaway kind cluster
  (`KIND_CLUSTER`). The `docker-desktop` context holds the operator's own
  stand and must not be touched. The AWS script has no stand to run against;
  it is covered by the helper test and `bash -n`.
- **Finality:** integration tests. `scripts/test-integration.sh` also runs
  `migrate up`, `down`, `up` for each service before the tests, which shows
  that the newest `Down` works and leaves nothing behind.

A scratch copy of the branch with this trigger and round trip behaved as
described: all three roles were refused, 005 and audit's 003 went down and up,
and only the four checks named under "Migration" failed.

```bulletfarm-plan
{
  "schema": 2,
  "token_budget": 2000000,
  "not_needed": [
    {
      "work": "Rebuilding the contracts, expenses and audit units of revision 2",
      "reason": "They are merged and published; the findings do not touch their behaviour otherwise."
    },
    {
      "work": "Database finality for approved and rejected claims",
      "reason": "Not in the findings; those states and their constraints predate this change."
    },
    {
      "work": "A feature flag or an audit version check in the expenses service",
      "reason": "The scripts can hold the order without a new setting or a runtime dependency between the services."
    },
    {
      "work": "Automatic requeue of parked events",
      "reason": "With the order enforced a release no longer parks them; scripts/outbox.sh requeue covers the rest."
    },
    {
      "work": "Changes to contracts/**",
      "reason": "contracts/events/README.md already states the 422 answer and the audit-first rule."
    },
    {
      "work": "Changes to the Kubernetes manifests",
      "reason": "The existing app.kubernetes.io/name label already separates the expenses Deployment and Service."
    },
    {
      "work": "A DELETE or TRUNCATE trigger on expenses.claims",
      "reason": "expenses_app has neither privilege and the outbox foreign key blocks deleting a claim that has an event."
    }
  ],
  "units": [
    {
      "id": "review-fixes",
      "role": "security",
      "tester": true,
      "title": "Enforce the release order, reject unhandled event types for good and make withdrawn final in the database",
      "surface": [
        "scripts/lib.sh",
        "scripts/deploy-local.sh",
        "scripts/aws/deploy.sh",
        "scripts/test-integration.sh",
        "tests/manifests/deploy_order_test.go",
        "services/audit/internal/httpapi/httpapi.go",
        "services/audit/internal/httpapi/httpapi_test.go",
        "services/expenses/migrations/005_claim_withdrawal.sql",
        "services/expenses/internal/storage/withdraw_integration_test.go"
      ],
      "acceptance": [
        "A test with a stub kubectl shows that apply_release applies with the selector app.kubernetes.io/name!=expenses, then waits for postgres, db-bootstrap, expenses-migrate, audit-migrate and the audit rollout, and only then applies without the selector and waits for the expenses rollout.",
        "The same test shows that when the first apply, the wait for audit-migrate or the audit rollout fails, the helper returns non-zero and the second apply is never called.",
        "A test over the local, local-observability and aws overlays shows that the only objects labelled app.kubernetes.io/name=expenses are the expenses Deployment and Service.",
        "scripts/deploy-local.sh and scripts/aws/deploy.sh both release through apply_release and contain no other apply of the generated kustomization; both pass bash -n, and the helper works with bash 3.2.",
        "On a throwaway kind cluster, scripts/deploy-local.sh succeeds on a first installation and again on a second run; the receipt gives the result, or says why it was not run. The docker-desktop context is not used.",
        "make test-integration applies, rolls back and re-applies the newest migration of both services before the tests, and passes; make api-lint passes. The receipt reports both results.",
        "Withdrawing, deciding, replaying a key and the withdrawal-versus-decision race behave as before: their existing tests pass unchanged.",
        "The four checks of TestDatabaseEnforcesWithdrawalRules named in the design still assert their original constraints, reached from a pending claim, and a 500-character reason is still accepted.",
        "Only the files of this unit's surface change, .bulletfarm/profile.toml is not among them, and make test, make vet and make fmt-check pass."
      ],
      "security_acceptance": [
        "Integration tests show that for a withdrawn claim an UPDATE that approves it, one that reopens it as pending, one that changes its reason and one that changes withdrawn_at each fail with SQLSTATE 23514 and constraint claims_withdrawn_final, as expenses_app, as expenses_migrator (the table owner) and as the superuser, and that the row is unchanged afterwards.",
        "The same trigger does not affect a pending claim: it can still be approved, rejected or withdrawn by expenses_app.",
        "expenses_app has the same column privileges on expenses.claims as before and cannot drop or disable the trigger.",
        "A unit test passes an event type the handler does not know to the ingest code after parsing and gets 422 with code unsupported_schema_version, nothing stored and the invalid counter increased; a store failure on a known type still returns 503."
      ],
      "needs": []
    }
  ]
}
```
