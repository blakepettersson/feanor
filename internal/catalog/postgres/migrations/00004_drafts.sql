-- +goose Up
-- Drafts: projects a client provider handed to a caller, kept until they
-- are pushed and claimed or until draft_expires_at. Defaults keep rows and
-- older binaries working: '' is a project with a repository.
ALTER TABLE projects ADD COLUMN state text NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN draft_expires_at timestamptz;
CREATE INDEX projects_draft_expires_idx ON projects (draft_expires_at) WHERE draft_expires_at IS NOT NULL;

-- Who asked for a download link, so the draft it registers says so.
ALTER TABLE deliveries ADD COLUMN created_by text NOT NULL DEFAULT '';
