-- +goose Up
-- Repositories discovery finds in git hosts (catalog.Observation). Every
-- column is added with a default or nullable, so the previous release keeps
-- reading and writing projects as it did.
ALTER TABLE projects ADD COLUMN namespace   text NOT NULL DEFAULT '';  -- GitHub org, GitLab group
ALTER TABLE projects ADD COLUMN external_id text;                    -- e.g. github.com:R_kgDO...
ALTER TABLE projects ADD COLUMN description text NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN language    text NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN topics      text[] NOT NULL DEFAULT '{}';
CREATE UNIQUE INDEX projects_external_idx ON projects (external_id) WHERE external_id IS NOT NULL;
-- Names will be unique per namespace among projects that aren't gone once
-- the global index on lower(name) goes, in a later release that no longer
-- relies on it; then a repository recreated after its first was marked gone
-- can be recorded under the same name. Until then the gone project holds it.
CREATE UNIQUE INDEX projects_namespace_name_idx ON projects (namespace, lower(name)) WHERE state <> 'gone';
-- First-time matching of a project Feanor created to its repository.
CREATE INDEX projects_repo_url_idx ON projects (lower(rtrim(repo_url, '/'))) WHERE external_id IS NULL;

-- One row per connector pass over one namespace; two complete ones in a row
-- that miss a repository mark it gone.
CREATE TABLE discovery_scans (
    connector   text NOT NULL,
    namespace   text NOT NULL,
    started_at  timestamptz NOT NULL,
    finished_at timestamptz NOT NULL,
    complete    boolean NOT NULL,
    PRIMARY KEY (connector, namespace, started_at)
);

-- A release without claims, running beside one with them during a rolling
-- deploy, wrote projects with no Feanor claims, or linked drafts without a
-- repo_url claim: 00005's backfill again, adding only what is missing. The
-- owner filter is 00005's (Go's unicode.IsSpace, spelled out).
INSERT INTO claims (project_id, attribute, source, value, confidence, observed_at, confirmed_at)
SELECT id, 'name', 'feanor', to_jsonb(name), 'declared', created_at, created_at FROM projects
UNION ALL
SELECT id, 'owner', 'feanor', to_jsonb(owner), 'declared', created_at, created_at FROM projects
WHERE owner ~ '[^\t\n\v\f\r \u0085   -     　]'
UNION ALL
SELECT id, 'repo_url', 'feanor', to_jsonb(repo_url), 'declared', created_at, created_at FROM projects WHERE btrim(repo_url) <> ''
UNION ALL
SELECT id, 'template', 'feanor',
       jsonb_build_object('name', template_name, 'version', template_version, 'digest', template_digest, 'inputs', inputs),
       'declared', created_at, created_at
FROM projects WHERE template_name <> ''
ON CONFLICT (project_id, attribute, source) DO NOTHING;
