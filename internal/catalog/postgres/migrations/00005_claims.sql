-- +goose Up
-- What each source says about each project (catalog.Claim). projects stays
-- the resolved view, so the previous release, which reads and writes only
-- projects, keeps working beside this one. ON DELETE CASCADE because that
-- release deletes expired drafts from projects without knowing claims exist.
CREATE TABLE claims (
    project_id   text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    attribute    text NOT NULL,
    source       text NOT NULL,
    value        jsonb NOT NULL,
    confidence   text NOT NULL,         -- declared | observed | inferred
    observed_at  timestamptz NOT NULL,  -- first seen with this value
    confirmed_at timestamptz NOT NULL,  -- last time the source said it
    PRIMARY KEY (project_id, attribute, source)
);

-- Every project so far was created through Feanor: its fields become
-- Feanor's claims, as of when it was created. The template value has the
-- shape of catalog.TemplateClaim. A blank owner is no claim; "blank" is
-- Go's unicode.IsSpace, listed rather than [:space:] or \s, whose non-ASCII
-- members depend on the database's locale.
INSERT INTO claims (project_id, attribute, source, value, confidence, observed_at, confirmed_at)
SELECT id, 'name', 'feanor', to_jsonb(name), 'declared', created_at, created_at FROM projects
UNION ALL
SELECT id, 'owner', 'feanor', to_jsonb(owner), 'declared', created_at, created_at FROM projects
WHERE owner ~ '[^\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]'
UNION ALL
SELECT id, 'repo_url', 'feanor', to_jsonb(repo_url), 'declared', created_at, created_at FROM projects WHERE btrim(repo_url) <> ''
UNION ALL
SELECT id, 'template', 'feanor',
       jsonb_build_object('name', template_name, 'version', template_version, 'digest', template_digest, 'inputs', inputs),
       'declared', created_at, created_at
FROM projects WHERE template_name <> '';
