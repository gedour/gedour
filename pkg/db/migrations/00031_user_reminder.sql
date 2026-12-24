-- When a user gets their credential expiry reminders (023).
-- +goose Up
ALTER TABLE users
    ADD COLUMN reminder_at text NOT NULL DEFAULT '14:30' CONSTRAINT users_reminder_at_check CHECK (reminder_at ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$'),
    -- NULL until the user picks one: read as UTC.
    ADD COLUMN reminder_tz text;

-- +goose Down
ALTER TABLE users DROP COLUMN reminder_at, DROP COLUMN reminder_tz;
