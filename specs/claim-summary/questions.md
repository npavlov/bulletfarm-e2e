# Clarifying questions

Asked by the Solo developer before the code.

The spec asks for GET /v1/claims/summary (group employees), returning the caller's own claim counts as pending, approved, rejected and total, counted in the database, documented in the OpenAPI contract and covered by HTTP-layer unit tests. I checked the spec against the expenses router, service, store, SQL migrations, HTTP tests and contract. Route, authorization, response shape, zero handling and ownership are all fixed by the spec or by existing behavior, so there are no questions. No project file was changed.

## Findings

Starting points for implementation:
- Route: services/expenses/internal/httpapi/router.go (NewRouter). Register GET /v1/claims/summary with authn.Require and the existing employees group, as GET /v1/claims does. The Go ServeMux prefers this literal pattern over GET /v1/claims/{id}. Take identity from viewer(r).Subject and reply with httpx.WriteJSON, which sets Cache-Control: no-store.
- Service and store: the claims.Store interface is in internal/claims/service.go. A new count method must be added to both storage.Claims (internal/storage/claims.go) and the test fake memStore (internal/httpapi/claims_test.go).
- SQL: no migration looks necessary. status is constrained to pending/approved/rejected (migration 001), index claims_employee_created_idx leads with employee_id (002) and expenses_app already has SELECT (004). One aggregate query with count(*) FILTER per status and no GROUP BY returns a row of zeros for an employee with no claims.
- Authorization today (TestAuthorizationMatrix): missing or invalid token 401; no group or reviewers only 403 on listing; a reviewer who is also an employee is an employee and must see only their own counts. Add the summary route to that matrix.
- Contract: add the path and a response schema with all four keys required to contracts/http/expenses.openapi.yaml. make api-lint (Redocly in Docker) checks it.
- Tests: memStore tests cover the HTTP layer only. The real SQL is best covered by an integration test in internal/storage (build tag integration, make test-integration, needs Docker), which is not one of the profile commands.
- Deploy: the AWS ingress already has a /v1 Prefix rule, so no ingress change looks necessary.
- Confirmed profile commands: build (go build per module), make test, make vet, make fmt-check. No rig instructions apply to services/expenses/** or the contract. The run has no bf.rework_note; its target branch is main.

No questions: the spec was clear enough to proceed.
