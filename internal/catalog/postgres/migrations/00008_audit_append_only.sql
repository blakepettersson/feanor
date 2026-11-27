-- +goose Up
-- The audit log is a record of what happened, so the database itself keeps
-- it: rows can be added, never changed or removed, whoever connects. The
-- app's role owns the table, so revoking its privileges wouldn't hold;
-- undoing this takes a deliberate schema change, which is what should be
-- needed. Nothing in Feanor updates or deletes audit rows.
-- +goose StatementBegin
CREATE FUNCTION audit_log_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_log is append-only: % refused', TG_OP
        USING ERRCODE = 'insufficient_privilege';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_no_change BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_append_only();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION audit_log_append_only();
