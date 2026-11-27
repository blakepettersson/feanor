-- +goose Up
-- A download in progress holds its link until claimed_until, so two at once
-- can't both send it; attempts bounds how many downloads one link starts.
-- Both have defaults, so the previous release keeps working beside them;
-- until every replica runs this release, though, an old one neither claims
-- links nor keeps held ones, so a link may still be sent twice meanwhile.
ALTER TABLE deliveries ADD COLUMN claimed_until timestamptz;
ALTER TABLE deliveries ADD COLUMN attempts integer NOT NULL DEFAULT 0;
