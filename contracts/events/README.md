# Event contracts

## ExpenseDecided

| | |
|---|---|
| Producer | `expenses`, written to `expenses.outbox` in the decision transaction |
| Consumer | `audit`, `POST /internal/v1/events` |
| Schema | [`expense-decided.v1.schema.json`](expense-decided.v1.schema.json) |
| Delivery | At least once, over HTTP, signed with HMAC-SHA256 (see below) |
| Ordering | Not guaranteed and not needed: one decision event per claim |

### Identity and deduplication

`event_id` (UUIDv7) is generated once, in the same transaction as the decision,
and stored with the payload. Every redelivery sends the identical bytes.
The consumer records each `event_id` at most once:

| Consumer sees | Response | Producer does |
|---|---|---|
| New `event_id` | `201 recorded` | marks delivered |
| Known `event_id`, same content | `200 duplicate` | marks delivered |
| Known `event_id`, different content | `409 event_conflict` | parks the event (producer bug) |
| Unknown `event_type` or `schema_version` | `422 unsupported_schema_version` | parks the event |
| Invalid content | `422 invalid_event` | parks the event |
| Bad or missing signature | `401 invalid_signature` | parks the event (configuration error) |
| Database unavailable | `503` | retries with backoff |
| Timeout, connection error, 5xx, 408, 429 | — | retries with backoff |

"Same content" is compared on the fields the consumer understands, so a
retry that differs only in JSON formatting is still a duplicate.

### Compatibility rules

- **Additive changes** (a new optional field) keep `schema_version: 1`.
  Consumers ignore unknown fields;
  [`examples/expense-decided.v1-additive.json`](examples/expense-decided.v1-additive.json)
  is accepted by today's consumer.
- **Breaking changes** (removing, renaming or retyping a field, changing
  semantics) increment `schema_version`. The consumer is upgraded first to
  accept both versions; only then does the producer switch.
  [`examples/expense-decided.v2.json`](examples/expense-decided.v2.json)
  shows that today's consumer rejects an unknown major version instead of
  misreading it.
- Both services test against these files: `expenses` validates the events it
  produces against the schema, `audit` parses every example.

## ExpenseWithdrawn

| | |
|---|---|
| Producer | `expenses`, written to `expenses.outbox` in the withdrawal transaction (`POST /v1/claims/{id}/withdraw`) |
| Consumer | `audit`, `POST /internal/v1/events` |
| Schema | [`expense-withdrawn.v1.schema.json`](expense-withdrawn.v1.schema.json) |
| Example | [`examples/expense-withdrawn.v1.json`](examples/expense-withdrawn.v1.json) |
| Delivery | At least once, over HTTP, signed with HMAC-SHA256 (see [Signature](#signature)) |
| Ordering | Not guaranteed and not needed: one withdrawal event per claim |

The owner withdraws their own claim while it is `pending`, and both a
withdrawal and a decision are final. **A claim therefore has one
`ExpenseDecided` event or one `ExpenseWithdrawn` event, never both.**

- `withdrawn_by` is always equal to `employee_id`: only the owner withdraws.
  The consumer rejects an event where they differ as `422 invalid_event`.
- `reason` is optional and omitted when the owner gave none. When present it
  is 1 to 500 Unicode code points (not bytes) and contains no control
  characters (Unicode category Cc, as Go's `unicode.IsControl`). The schema
  states the length; the control-character rule is in the field's
  description rather than a `pattern`, and the consumer enforces it.
- The claim description is not part of the event.

Identity and deduplication, the response table, the compatibility rules and
the signature are those of `ExpenseDecided` above. `event_id` is unique across
both event types: an `event_id` already recorded as the other type is
`409 event_conflict`. The consumer must be deployed with support for
`ExpenseWithdrawn` before the producer emits it; an older consumer answers
`422 unsupported_schema_version` and the producer parks the event.

## Signature

```
X-Expense-Signature: t=<unix seconds>,kid=<key id>,v1=<hex HMAC-SHA256(key, t + "." + raw body)>
```

The receiver accepts timestamps within ±5 minutes and any key listed in
`INGEST_SIGNING_KEYS`, so keys rotate without downtime (add new key on the
receiver, switch the sender, remove the old key). See
`libs/platform/sigauth`.

`X-Request-ID` carries the original API request ID, so the receiver's logs
use the same request ID as the producer's.
