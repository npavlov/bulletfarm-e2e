# Clarifying questions

Asked by the Architect before the design.

The spec adds POST /v1/claims/{id}/withdraw: the owner withdraws their own pending claim, the claim gets the final status withdrawn, and a new versioned event carries the withdrawal through the outbox into the audit trail. I read the spec, the HTTP and event contracts, the expenses rules, HTTP layer, storage and migrations, and the audit parser, storage, HTTP layer and migrations. The change is implementable, but the spec contradicts the existing code in two places and leaves the audit trail's response shape open, so there are three questions.

## Findings

Existing behaviour the design starts from.

Expenses service
- Rules are in services/expenses/internal/claims/claims.go (Status, CheckDecision, ValidationError, NewExpenseDecided) and service.go (Store interface, Service). HTTP is services/expenses/internal/httpapi/router.go; PostgreSQL is services/expenses/internal/storage/claims.go.
- Decide locks the claim row with SELECT ... FOR UPDATE, then updates it WHERE status = 'pending' and inserts the outbox row in the same transaction. A withdrawal that uses the same lock gives the database-enforced race result of criterion 6.
- POST /v1/claims/{id}/decision takes no Idempotency-Key header. Its replay is by state: the same reviewer repeating the same decision gets 200 with Idempotent-Replayed: true. Only POST /v1/claims uses the header: it is required, scoped to the employee, stored in expenses.idempotency_keys (employee_id, key, request_hash, claim_id), and the same key with a different body is 422 idempotency_key_reused. See q1.
- Field rule violations are 422 validation_failed today (writeError); 400 is used for malformed_body, idempotency_key_* and invalid_parameter. See q2.
- httpx.DecodeJSON requires Content-Type application/json and exactly one JSON object with known fields, so a withdrawal without a reason needs an explicit rule for an absent body. I plan to accept an empty body as "no reason".
- ListPending already filters status = 'pending', so the review queue excludes withdrawn claims without a query change; criterion 8 needs a test only.
- There is no endpoint that edits a claim, and the runtime role can update only status, decided_by and decided_at, so "cannot be edited afterwards" needs no new code.

Expenses database (new migration 005, nothing edited)
- claims_status_valid allows only pending, approved, rejected.
- claims_decision_consistent requires (status = 'pending') = (decided_by IS NULL), and claims_no_self_decision forbids decided_by = employee_id, so a withdrawal cannot reuse decided_by. It needs its own columns (withdrawn_at, withdrawal_reason) and a replaced consistency constraint.
- expenses_app has column-level UPDATE on claims; the new columns need a grant.
- outbox_event_type_known allows only 'ExpenseDecided'; UNIQUE (aggregate_id, event_type) already permits one event of a second type per claim.
- storage.RequiredSchemaVersion is 4 and must follow the new migration.

Contracts
- contracts/events/ holds expense-decided.v1.schema.json, three examples and a README with the compatibility rules. services/expenses/internal/claims/contract_test.go validates produced events against the schema; the audit tests parse every example. I plan to name the new event ExpenseWithdrawn, with contracts/events/expense-withdrawn.v1.schema.json and an example, following the existing naming.
- The Claim schema in contracts/http/expenses.openapi.yaml lists status as pending, approved, rejected. I plan to add withdrawn plus two always-present nullable fields, withdrawn_at and withdrawal_reason, so criterion 1 ("the reason is stored") is observable on the claim.
- 409 codes: already_decided exists. I plan to add already_withdrawn for a withdrawn claim, used by both the withdraw and the decision endpoints.

Audit service
- services/audit/internal/events/events.go accepts only event_type ExpenseDecided with schema_version 1; anything else is 422 unsupported_schema_version, which makes the producer park the event. The audit service must therefore be deployed before expenses starts producing the new event (the rule in contracts/events/README.md).
- audit.decisions is append-only (triggers, no UPDATE or DELETE grant) and has decisions_decision_valid (approved, rejected) and decisions_no_self_decision (decided_by <> employee_id). A withdrawal is made by the owner, so it cannot go into this table without weakening those constraints. I plan a separate append-only table audit.withdrawals in a new migration 003, merged with the decisions when the trail is read.
- GET /v1/audit/claims/{id}/decisions returns {claim_id, decisions: [...]} to reviewers only. Because withdrawn is final and only a pending claim can be withdrawn, a claim has either one decision or one withdrawal, never both. See q3 for the shape.

Verification
- Profile commands: build, make test, make vet, make fmt-check. They do not run make api-lint (Redocly, Docker) or make test-integration (PostgreSQL, Docker), which are the checks that cover the OpenAPI files, the migrations and the race in criterion 6.
- scripts/** is on no profile surface, so scripts/demo.sh stays as it is.

## q1. The spec says the withdraw endpoint honours Idempotency-Key "the same way POST /v1/claims/{id}/decision does", but the decision endpoint takes no Idempotency-Key header: it replays by state (the same reviewer repeating the same decision). Only POST /v1/claims uses the header, where it is required. Should withdraw use a key the way POST /v1/claims does, and is the header required or optional?

Why it matters: It decides whether the endpoint rejects a request without the header (400 idempotency_key_required), where the key is stored, and what a repeated withdrawal returns. Replay by state alone would contradict criterion 3, which wants 409 for an already withdrawn claim.

Default: Key-based, like POST /v1/claims, but optional. When the header is sent it must match the existing format (otherwise 400 idempotency_key_invalid) and is stored with the withdrawal, scoped to the caller. The same key for the same claim and reason returns 200 with the claim and Idempotent-Replayed: true, and no second event. The same key with a different claim or reason returns 422 idempotency_key_reused. A repeat without the header, or with another key, returns 409.

Answer (accepted default): Key-based, like POST /v1/claims, but optional. When the header is sent it must match the existing format (otherwise 400 idempotency_key_invalid) and is stored with the withdrawal, scoped to the caller. The same key for the same claim and reason returns 200 with the claim and Idempotent-Replayed: true, and no second event. The same key with a different claim or reason returns 422 idempotency_key_reused. A repeat without the header, or with another key, returns 409.

## q2. Criterion 4 asks for 400 when the reason is longer than 500 characters. The existing API answers field rule violations with 422 validation_failed (for example a description over 500 characters) and keeps 400 for malformed bodies and bad headers. Which status should an over-long reason return?

Why it matters: It changes the handler's error mapping, the rows added to contracts/http/errors.md and the OpenAPI responses, and it is what the tests for criterion 4 assert.

Default: 400, as the spec states, with code validation_failed and a detail that names the reason field. contracts/http/errors.md will say that the withdraw endpoint returns this code with 400, while claim submission keeps 422.

Answer: Follow the existing API convention: an over-long reason returns 422 validation_failed naming the reason field, like other field rule violations; 400 stays for malformed bodies and bad headers. Treat criterion 4's 400 as a mistake in the spec.

## q3. How should the withdrawal appear in the response of GET /v1/audit/claims/{id}/decisions? Today each entry has decision (approved or rejected), decided_by and decided_at. The withdrawal can be one more entry of the same decisions array that reuses those fields, or an entry with its own fields (for example withdrawn_by and withdrawn_at), or a separate array.

Why it matters: It is a public contract that existing readers of the trail parse: it sets the fields in contracts/http/audit.openapi.yaml, the entry type the audit service returns and how the two kinds of record are merged and ordered.

Default: One more entry in the existing decisions array, in time order: decision is "withdrawn", decided_by is the owner's subject, decided_at is the time of the withdrawal, and an optional reason field carries the reason (omitted when none was given). The other fields keep their meaning. The decision enum in the audit contract gains the value withdrawn.

Answer (accepted default): One more entry in the existing decisions array, in time order: decision is "withdrawn", decided_by is the owner's subject, decided_at is the time of the withdrawal, and an optional reason field carries the reason (omitted when none was given). The other fields keep their meaning. The decision enum in the audit contract gains the value withdrawn.
