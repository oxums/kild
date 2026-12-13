-- The owner confirms saving the master key's recovery copy once (setup wizard);
-- until then the dashboard keeps asking.

-- +goose Up
ALTER TABLE instance ADD COLUMN recovery_saved_at INTEGER;

-- +goose Down
ALTER TABLE instance DROP COLUMN recovery_saved_at;
