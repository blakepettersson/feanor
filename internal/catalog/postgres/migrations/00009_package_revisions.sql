-- +goose Up
-- The template package list as numbered revisions: each change writes a new
-- revision holding the whole list, and replicas serve the latest
-- (internal/templates/packagelist). Nothing reads these tables until serve
-- learns database mode, so the previous release runs beside them untouched.
--
-- A revision is numbered one past the revision it was made from, so history
-- is a single chain without a lock: two writers from the same revision both
-- claim the same number, and the second fails on the primary key, as does a
-- second first write (a seed racing another).
CREATE TABLE package_revisions (
    revision       bigint PRIMARY KEY,
    created_at     timestamptz NOT NULL DEFAULT now(),
    created_by     text NOT NULL,   -- recorded, not verified, until authentication
    kind           text NOT NULL CHECK (kind IN ('import', 'add', 'remove', 'default', 'rollback')),
    reason         text NOT NULL DEFAULT '',
    based_on       bigint UNIQUE REFERENCES package_revisions,
    rolled_back_to bigint REFERENCES package_revisions,
    CHECK (revision = COALESCE(based_on, 0) + 1),
    CHECK ((kind = 'rollback') = (rolled_back_to IS NOT NULL)),
    CHECK (rolled_back_to < revision)
);

CREATE TABLE package_entries (
    revision   bigint NOT NULL REFERENCES package_revisions,
    template   text NOT NULL,     -- the repository's last path segment
    version    text NOT NULL,     -- the version its manifest declares, read at write
    ref        text NOT NULL,     -- as a packages file writes it, pinned or a tag
    digest     text NOT NULL,     -- the manifest digest ref resolved to at write
    is_default boolean NOT NULL DEFAULT false,
    PRIMARY KEY (revision, template, version)
);
-- At most one default per template in a revision; the writer's validation
-- requires exactly one.
CREATE UNIQUE INDEX package_entries_one_default ON package_entries (revision, template) WHERE is_default;

-- History is the record of who chose what code goes into new repositories,
-- so, like audit_log (migration 8), it can be added to and never changed.
-- +goose StatementBegin
CREATE FUNCTION package_list_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only: % refused', TG_TABLE_NAME, TG_OP
        USING ERRCODE = 'insufficient_privilege';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER package_revisions_no_change BEFORE UPDATE OR DELETE ON package_revisions
    FOR EACH ROW EXECUTE FUNCTION package_list_append_only();
CREATE TRIGGER package_revisions_no_truncate BEFORE TRUNCATE ON package_revisions
    FOR EACH STATEMENT EXECUTE FUNCTION package_list_append_only();
CREATE TRIGGER package_entries_no_change BEFORE UPDATE OR DELETE ON package_entries
    FOR EACH ROW EXECUTE FUNCTION package_list_append_only();
CREATE TRIGGER package_entries_no_truncate BEFORE TRUNCATE ON package_entries
    FOR EACH STATEMENT EXECUTE FUNCTION package_list_append_only();
