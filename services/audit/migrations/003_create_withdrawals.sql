-- Withdrawal history: one row per ExpenseWithdrawn event, append-only.
-- Separate from audit.decisions, whose constraints (decision values, no
-- self-decision) stay as they are; the history read merges both tables.

-- +goose Up
CREATE TABLE audit.withdrawals (
    -- Stable event ID from the producer; redelivery cannot add a second row.
    event_id       uuid        PRIMARY KEY,
    schema_version integer     NOT NULL,
    claim_id       uuid        NOT NULL,
    employee_id    text        NOT NULL,
    amount_cents   bigint      NOT NULL,
    currency       text        NOT NULL,
    withdrawn_by   text        NOT NULL,
    withdrawn_at   timestamptz NOT NULL,
    -- The owner's free text; NULL when none was given.
    reason         text,
    occurred_at    timestamptz NOT NULL,
    correlation_id text,
    -- SHA-256 of the event content, reason included; a redelivery with the
    -- same event ID but different content is rejected, not ignored.
    content_hash   bytea       NOT NULL,
    received_at    timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT withdrawals_amount_positive CHECK (amount_cents > 0),
    CONSTRAINT withdrawals_currency_format CHECK (currency ~ '^[A-Z]{3}$'),
    -- Only the owner withdraws: the mirror of decisions_no_self_decision.
    CONSTRAINT withdrawals_by_owner        CHECK (withdrawn_by = employee_id),
    -- char_length counts code points, as the producer and the parser do.
    CONSTRAINT withdrawals_reason_length   CHECK (reason IS NULL OR char_length(reason) BETWEEN 1 AND 500),
    CONSTRAINT withdrawals_hash_size       CHECK (octet_length(content_hash) = 32)
);

CREATE INDEX withdrawals_claim_idx ON audit.withdrawals (claim_id, withdrawn_at);

-- Defence in depth for immutability: the runtime role has no UPDATE/DELETE
-- privilege, and these triggers also stop the table owner. A function of its
-- own, because audit.reject_change names audit.decisions in its message.
-- +goose StatementBegin
CREATE FUNCTION audit.reject_withdrawal_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit.withdrawals is append-only' USING ERRCODE = 'insufficient_privilege';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER withdrawals_no_update BEFORE UPDATE OR DELETE ON audit.withdrawals
    FOR EACH ROW EXECUTE FUNCTION audit.reject_withdrawal_change();
CREATE TRIGGER withdrawals_no_truncate BEFORE TRUNCATE ON audit.withdrawals
    FOR EACH STATEMENT EXECUTE FUNCTION audit.reject_withdrawal_change();

-- The runtime role appends and reads, nothing else. It does not own the
-- table, so it cannot drop the triggers or the constraints.
GRANT SELECT, INSERT ON audit.withdrawals TO audit_app;

-- +goose Down
REVOKE ALL ON audit.withdrawals FROM audit_app;
DROP TABLE audit.withdrawals;
DROP FUNCTION audit.reject_withdrawal_change();
