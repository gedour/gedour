-- Credentials get an optional expiry date and a note (023). The accounts' columns are in 00031: locking both tables here
-- could deadlock with a transfer or a purge, which take users first.
-- +goose Up
ALTER TABLE credentials
    ADD COLUMN expires_on       date,
    ADD COLUMN expiry_warn_days smallint NOT NULL DEFAULT 14 CONSTRAINT credentials_expiry_warn_days_check CHECK (expiry_warn_days BETWEEN 1 AND 365),
    -- In clear, and never audited: the audit log is append-only.
    ADD COLUMN note             text NOT NULL DEFAULT '' CONSTRAINT credentials_note_check CHECK (char_length(note) <= 1000),
    -- When a message first warned of the current secret and date; cleared by a new secret, date or owner.
    ADD COLUMN expiry_warned_at timestamptz,
    -- No reminder try before this time.
    ADD COLUMN expiry_notice_at timestamptz;

-- +goose Down
ALTER TABLE credentials
    DROP COLUMN expires_on,
    DROP COLUMN expiry_warn_days,
    DROP COLUMN note,
    DROP COLUMN expiry_warned_at,
    DROP COLUMN expiry_notice_at;
