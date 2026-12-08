# Filter own claims by status

## Why

An employee with many claims wants to see only the ones still waiting for a
decision, or only the rejected ones, without paging through everything.

## What

`GET /v1/claims` (listOwnClaims) accepts an optional `status` query
parameter with one of the claim statuses: `pending`, `approved`, `rejected`.

- Without `status` the endpoint behaves exactly as today.
- With `status`, only the caller's own claims in that status are returned,
  still newest first and still bounded by `limit`.
- The filter is applied in the database query, not by filtering a page in
  memory, so `limit` counts matching claims.

## Acceptance criteria

1. `GET /v1/claims?status=pending` returns only the caller's pending claims,
   newest first.
2. `GET /v1/claims?status=approved` and `?status=rejected` likewise return only
   claims in that status.
3. `GET /v1/claims` without `status` returns the same result as before the
   change (existing tests keep passing).
4. With `status` and `limit=1`, exactly one matching claim is returned when
   several match.
5. Another employee's claims never appear, whatever the filter.
6. The OpenAPI contract `contracts/http/expenses.openapi.yaml` documents the
   parameter and its allowed values, and `make api-lint` would accept it.
7. Unit tests cover the new parameter at the HTTP layer; storage behaviour is
   covered where the project already tests storage queries.
