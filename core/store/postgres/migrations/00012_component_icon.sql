-- A component instance can carry its own icon (Settings › AI, the component
-- page): JSON {kind, value, color} like a project's; '{}' shows the catalog's.

-- +goose Up
ALTER TABLE component_instances ADD COLUMN icon TEXT COLLATE "C" NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE component_instances DROP COLUMN icon;
