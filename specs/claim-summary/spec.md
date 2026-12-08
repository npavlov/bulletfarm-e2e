# Summary of my claims by status

## Why

An employee wants to see at a glance how many of their claims are pending,
approved or rejected, without listing them all.

## What

A new endpoint `GET /v1/claims/summary` (group employees) returns the
caller's own claim counts by status:

```json
{"pending": 2, "approved": 5, "rejected": 1, "total": 8}
```

- Counts only the caller's own claims.
- Every status key is always present, with 0 when there are none.
- The counting happens in the database, not by listing claims in memory.

## Acceptance criteria

1. An employee with no claims gets all zeros and `total` 0.
2. Counts match the caller's claims in each status; `total` is their sum.
3. Another employee's claims never affect the result.
4. A caller outside the employees group gets 403, as for listing claims.
5. The OpenAPI contract `contracts/http/expenses.openapi.yaml` documents the
   endpoint and its response schema.
6. Unit tests cover the endpoint at the HTTP layer.
