-- +goose Up
-- The project was renamed from Forge to Feanor; projects it created keep
-- one source value, so filters by source still find them.
UPDATE projects SET source = 'feanor' WHERE source = 'forge';
