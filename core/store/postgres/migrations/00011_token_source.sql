-- CLI browser sign-in (RFC 8628 device grant, D178): tokens gain source
-- ("cli" for tokens minted by `kild link`) and device (JSON: client,
-- hostname, os, arch, version and the address that asked), so Settings ›
-- API tokens can list linked CLIs and rotation keeps the mark.

-- +goose Up
ALTER TABLE tokens ADD COLUMN source TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE tokens ADD COLUMN device TEXT COLLATE "C" NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE tokens DROP COLUMN device;
ALTER TABLE tokens DROP COLUMN source;
