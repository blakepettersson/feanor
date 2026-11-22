-- Applied on startup. Every statement must be idempotent and comments must not contain semicolons.
-- Replace with a migration tool (e.g. goose or atlas) once the schema starts changing.

CREATE TABLE IF NOT EXISTS projects (
    id               text PRIMARY KEY,
    name             text NOT NULL UNIQUE,
    owner            text NOT NULL,
    repo_url         text NOT NULL,
    template_name    text NOT NULL DEFAULT '',
    template_version text NOT NULL DEFAULT '',
    template_digest  text NOT NULL DEFAULT '',
    inputs           jsonb NOT NULL DEFAULT '{}',
    source           text NOT NULL,
    created_by       text NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now()
);

-- Names are looked up case-insensitively, like GitHub repo names.
CREATE UNIQUE INDEX IF NOT EXISTS projects_name_lower_idx ON projects (lower(name));
CREATE INDEX IF NOT EXISTS projects_owner_idx    ON projects (owner);
CREATE INDEX IF NOT EXISTS projects_template_idx ON projects (template_name, template_version);
CREATE INDEX IF NOT EXISTS projects_created_idx  ON projects (created_at DESC);

-- Append-only. The principal is unverified until authentication is added.
CREATE TABLE IF NOT EXISTS audit_log (
    id        bigserial PRIMARY KEY,
    at        timestamptz NOT NULL DEFAULT now(),
    principal text NOT NULL,
    client    text NOT NULL DEFAULT '',
    action    text NOT NULL,
    subject   text NOT NULL DEFAULT '',
    details   jsonb NOT NULL DEFAULT '{}'
);
