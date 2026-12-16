-- The owner withdraws a pending claim: a new final status `withdrawn`, the time
-- of the withdrawal and an optional reason, and the ExpenseWithdrawn event.

-- +goose Up
ALTER TABLE expenses.claims
    ADD COLUMN withdrawn_at      timestamptz,
    ADD COLUMN withdrawal_reason text;

ALTER TABLE expenses.claims DROP CONSTRAINT claims_status_valid;
ALTER TABLE expenses.claims
    ADD CONSTRAINT claims_status_valid CHECK (status IN ('pending', 'approved', 'rejected', 'withdrawn'));

-- Same name as in migration 002: a claim has a reviewer exactly when it is
-- approved or rejected. A withdrawn claim therefore has no reviewer.
ALTER TABLE expenses.claims DROP CONSTRAINT claims_decision_consistent;
ALTER TABLE expenses.claims
    ADD CONSTRAINT claims_decision_consistent CHECK ((status IN ('approved', 'rejected')) = (decided_by IS NOT NULL));

ALTER TABLE expenses.claims
    -- A claim has a withdrawal time exactly when it is withdrawn. Together with
    -- claims_decision_consistent, no row is both decided and withdrawn.
    ADD CONSTRAINT claims_withdrawal_consistent CHECK ((status = 'withdrawn') = (withdrawn_at IS NOT NULL)),
    -- The reason belongs to a withdrawn claim only, and mirrors the API bounds
    -- (not blank, at most 500 characters), so a bug in the service cannot
    -- store a value the contract does not allow.
    ADD CONSTRAINT claims_withdrawal_reason_valid CHECK (
        withdrawal_reason IS NULL
        OR (status = 'withdrawn' AND withdrawal_reason ~ '\S' AND char_length(withdrawal_reason) <= 500)
    );

-- One withdrawal event per claim, through the existing
-- outbox_one_event_per_claim UNIQUE (aggregate_id, event_type).
ALTER TABLE expenses.outbox DROP CONSTRAINT outbox_event_type_known;
ALTER TABLE expenses.outbox
    ADD CONSTRAINT outbox_event_type_known CHECK (event_type IN ('ExpenseDecided', 'ExpenseWithdrawn'));

-- withdrawn is final: no role changes a withdrawn claim, whatever the UPDATE
-- sets. A CHECK constraint cannot see the old row, so this is a trigger; it
-- reports check_violation with its own constraint name, like the constraints
-- above. The table owner could still drop it, the runtime role could not.
-- +goose StatementBegin
CREATE FUNCTION expenses.reject_withdrawn_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'a withdrawn claim is final'
        USING ERRCODE = 'check_violation', SCHEMA = TG_TABLE_SCHEMA, TABLE = TG_TABLE_NAME, CONSTRAINT = 'claims_withdrawn_final';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER claims_withdrawn_final BEFORE UPDATE ON expenses.claims
    FOR EACH ROW WHEN (OLD.status = 'withdrawn') EXECUTE FUNCTION expenses.reject_withdrawn_change();

-- The runtime role may set the withdrawal columns, and still nothing else:
-- the amount and description stay immutable after submission.
GRANT UPDATE (withdrawn_at, withdrawal_reason) ON expenses.claims TO expenses_app;

-- +goose Down
-- Fails while withdrawn claims or ExpenseWithdrawn events exist, which is
-- intended: they cannot be represented before this migration.
REVOKE UPDATE (withdrawn_at, withdrawal_reason) ON expenses.claims FROM expenses_app;

DROP TRIGGER claims_withdrawn_final ON expenses.claims;
DROP FUNCTION expenses.reject_withdrawn_change();

ALTER TABLE expenses.outbox DROP CONSTRAINT outbox_event_type_known;
ALTER TABLE expenses.outbox
    ADD CONSTRAINT outbox_event_type_known CHECK (event_type IN ('ExpenseDecided'));

ALTER TABLE expenses.claims
    DROP CONSTRAINT claims_withdrawal_reason_valid,
    DROP CONSTRAINT claims_withdrawal_consistent;

ALTER TABLE expenses.claims DROP CONSTRAINT claims_decision_consistent;
ALTER TABLE expenses.claims
    ADD CONSTRAINT claims_decision_consistent CHECK ((status = 'pending') = (decided_by IS NULL));

ALTER TABLE expenses.claims DROP CONSTRAINT claims_status_valid;
ALTER TABLE expenses.claims
    ADD CONSTRAINT claims_status_valid CHECK (status IN ('pending', 'approved', 'rejected'));

ALTER TABLE expenses.claims
    DROP COLUMN withdrawal_reason,
    DROP COLUMN withdrawn_at;
