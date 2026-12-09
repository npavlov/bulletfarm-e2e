# Withdraw a pending claim

## Why

An employee sometimes submits a claim by mistake (wrong amount, duplicate,
wrong trip). Today the claim stays in the reviewers' queue until a reviewer
rejects it, which wastes reviewer time and leaves a misleading rejection in
the audit trail. The employee should be able to withdraw their own claim
while nobody has decided it yet, and the withdrawal must be auditable like a
decision.

## What

A new endpoint `POST /v1/claims/{id}/withdraw` (group employees) withdraws
the caller's own pending claim.

- Only the claim's owner may withdraw it, and only while it is `pending`.
- A withdrawn claim gets a new status `withdrawn`. It is final: it cannot be
  decided, withdrawn again or edited afterwards.
- The request accepts an optional `reason` (free text, at most 500
  characters) that is stored with the withdrawal.
- The endpoint honours the `Idempotency-Key` header the same way
  `POST /v1/claims/{id}/decision` does: a replay returns the original
  response with `Idempotent-Replayed: true`.
- Withdrawn claims no longer appear in the reviewers' queue
  (`GET /v1/review/claims`), but they still appear in the owner's own list
  and detail with their new status.
- The withdrawal is published to the audit service through the existing
  outbox, as a new versioned event contract in `contracts/events/` with an
  example. The audit service records it, and the claim's audit trail
  (`GET /v1/audit/claims/{id}/decisions`) shows the withdrawal in time order
  with the decisions, including who withdrew it, when, and the reason.

## Acceptance criteria

1. The owner withdraws their pending claim: 200 with the claim in status
   `withdrawn`, and the reason is stored.
2. Withdrawing someone else's claim returns 404, so it does not reveal that
   the claim exists (the same rule as reading another employee's claim).
3. Withdrawing a claim that is `approved`, `rejected` or already `withdrawn`
   returns 409 with the error format of `contracts/http/errors.md`.
4. A reason longer than 500 characters returns 400 with a validation error
   naming the field.
5. A caller outside the employees group gets 403.
6. A reviewer's decision on a withdrawn claim returns 409, and a withdrawal
   racing a decision on the same claim leaves exactly one of them applied
   (the database enforces it, not an in-memory check).
7. Replaying the same `Idempotency-Key` returns the original response with
   `Idempotent-Replayed: true` and does not publish a second event.
8. The review queue never lists a withdrawn claim.
9. The audit service accepts the new event, rejects a malformed one with the
   same rules it applies to decision events, and the claim's audit trail
   shows the withdrawal.
10. `contracts/http/expenses.openapi.yaml` and
    `contracts/http/audit.openapi.yaml` document the changes; the new event
    schema and its example validate.
11. Database changes are new numbered migrations; existing migrations are not
    edited.
12. Unit tests cover the endpoint at the HTTP layer and the status rules;
    the audit service has tests for the new event.
