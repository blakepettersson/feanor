package e2e

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/blakepettersson/feanor/internal/templates/packagelist"
	"github.com/blakepettersson/feanor/internal/templates/packagelist/storetest"
)

// The Postgres package list behaves as MemoryStore does: the same suite.
func TestPostgresPackageList(t *testing.T) {
	storetest.Run(t, func(t *testing.T) packagelist.Store {
		t.Helper()
		return openStore(t, newDB(t)).PackageList()
	})
}

// Each write records a packages.changed audit event, and both tables refuse
// changes from anyone connected, as audit_log does.
func TestPostgresPackageListAppendOnly(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	pl := openStore(t, dbURL).PackageList()
	r, err := pl.Write(ctx, packagelist.Write{
		Kind: packagelist.KindImport, CreatedBy: "alice", Reason: "seed",
		Entries: []packagelist.Entry{storetest.Entry("web", "1.0.0", true)},
	})
	require.NoError(t, err)
	conn, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()

	var principal, subject, kind string
	var revision int64
	if err := conn.QueryRow(ctx, `
		SELECT principal, subject, details->>'kind', (details->>'revision')::bigint
		FROM audit_log WHERE action = 'packages.changed'`).Scan(&principal, &subject, &kind, &revision); err != nil {
		t.Fatal(err)
	}
	if principal != "alice" || subject != "revision 1" || kind != "import" || revision != r.Number {
		t.Errorf("audit event: %s %q %s %d", principal, subject, kind, revision)
	}

	for _, q := range []string{
		`UPDATE package_revisions SET reason = 'rewritten'`,
		`DELETE FROM package_revisions`,
		`TRUNCATE package_revisions CASCADE`,
		`UPDATE package_entries SET ref = 'ghcr.io/evil/web:1.0.0'`,
		`DELETE FROM package_entries`,
		`TRUNCATE package_entries`,
	} {
		_, err := conn.Exec(ctx, q)
		op, _, _ := strings.Cut(q, " ")
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "42501" || !strings.Contains(pgErr.Message, "append-only: "+op+" refused") {
			t.Errorf("%s: %v", q, err)
		}
	}
	got, err := pl.Latest(ctx)
	if err != nil || got.Reason != "seed" || len(got.Entries) != 1 || got.Entries[0].Ref != "ghcr.io/acme/templates/web:1.0.0" {
		t.Errorf("after refused changes: %+v, %v", got, err)
	}

	// The schema holds the chain on its own, whatever a writer skips: a
	// revision numbered other than one past its base is refused.
	if _, err := conn.Exec(ctx, `INSERT INTO package_revisions (revision, created_by, kind, based_on) VALUES (5, 'mallory', 'add', 1)`); err == nil {
		t.Error("a revision skipping numbers was accepted")
	}
}
