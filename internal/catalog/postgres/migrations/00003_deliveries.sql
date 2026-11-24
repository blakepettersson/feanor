-- +goose Up
-- Single-use download links of the client provider, shared so any replica
-- can serve any link. Only the handle's hash is stored.
CREATE TABLE deliveries (
    handle_hash    text PRIMARY KEY,
    preview_id     text NOT NULL,
    name           text NOT NULL,
    archive_digest text NOT NULL,
    created_at     timestamptz NOT NULL,
    expires_at     timestamptz NOT NULL,
    used_at        timestamptz
);
CREATE INDEX deliveries_expires_idx ON deliveries (expires_at);
