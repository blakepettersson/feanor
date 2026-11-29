-- +goose Up
-- Stored previews (internal/preview): what preview_project rendered, kept
-- so create_project names it by an opaque ID and any replica can create it.
-- Written once, by the replica that made the preview; only sweep_after
-- changes, raised to a download link's expiry. Rows are deleted on insert
-- once sweep_after passes, so no job sweeps them.
CREATE TABLE previews (
    id              text PRIMARY KEY,   -- pv3_ and 128 random bits
    template        text NOT NULL,
    version         text NOT NULL,
    repository      text NOT NULL DEFAULT '',  -- empty for a directory source
    manifest_digest text NOT NULL DEFAULT '',  -- empty for a directory source
    content_digest  text NOT NULL,
    inputs          jsonb NOT NULL,
    provider        text NOT NULL,
    directory       text NOT NULL DEFAULT '',
    revision        bigint,             -- the package list revision served; null unless in database mode
    created_at      timestamptz NOT NULL,
    sweep_after     timestamptz NOT NULL
);
CREATE INDEX previews_sweep_after ON previews (sweep_after);
-- The bound counts previews made within the last hour.
CREATE INDEX previews_created_at ON previews (created_at);
