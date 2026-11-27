package postgres

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestWithTLSDefault(t *testing.T) {
	// A pg service, named in the dsn, may set sslmode in its file: left as is.
	for _, dsn := range []string{"service=feanor", "postgres:///feanor?service=feanor"} {
		if got, err := WithTLSDefault(dsn, false); err != nil || got != dsn {
			t.Errorf("%s: %s", dsn, got)
		}
	}
	// Other parameters (a mounted CA, as CloudNativePG's) are kept. pgx
	// reads that file when parsing, so this one is checked as text.
	if got, _ := WithTLSDefault("postgres://feanor:pw@db/feanor?sslrootcert=/etc/feanor/db-ca/ca.crt", false); got != "postgres://feanor:pw@db/feanor?sslmode=verify-full&sslrootcert=%2Fetc%2Ffeanor%2Fdb-ca%2Fca.crt" {
		t.Errorf("with a CA: %s", got)
	}
	for _, tc := range []struct {
		dsn     string
		envMode bool
		want    string // sslmode pgx ends up with: "verify-full" or "disable"
	}{
		{"postgres://feanor:pw@feanor-db-rw:5432/feanor", false, "verify-full"},
		{"postgres://feanor:pw@localhost:5432/feanor?sslmode=disable", false, "disable"},
		{"postgresql://feanor@localhost/feanor?sslmode=disable&application_name=x", false, "disable"},
		{"host=db user=feanor dbname=feanor", false, "verify-full"},
		{"host=db user=feanor sslmode=disable", false, "disable"},
		{"host=db sslmode = disable user=feanor", false, "disable"},
		// A value that looks like a key or a URL is still a value.
		{"host=db user=feanor password='x sslmode=disable' dbname=feanor", false, "verify-full"},
		{`host=db user=feanor password='it\'s sslmode=disable' dbname=feanor`, false, "verify-full"},
		{"host=db user=feanor password=a://b dbname=feanor", false, "verify-full"},
		{"postgres://feanor@localhost/feanor", true, ""}, // PGSSLMODE or PGSERVICE decides
	} {
		got, err := WithTLSDefault(tc.dsn, tc.envMode)
		if err != nil {
			t.Fatalf("%s: %v", tc.dsn, err)
		}
		if tc.envMode {
			if got != tc.dsn {
				t.Errorf("%s with PGSSLMODE set: %s", tc.dsn, got)
			}
			continue
		}
		cfg, err := pgconn.ParseConfig(got)
		if err != nil {
			t.Fatalf("%s: %v", got, err)
		}
		// verify-full: TLS with the server's name checked, and no plaintext
		// fallback; disable: no TLS at all.
		full := cfg.TLSConfig != nil && !cfg.TLSConfig.InsecureSkipVerify && cfg.TLSConfig.ServerName != "" && len(cfg.Fallbacks) == 0
		off := cfg.TLSConfig == nil && len(cfg.Fallbacks) == 0
		if (tc.want == "verify-full" && !full) || (tc.want == "disable" && !off) {
			t.Errorf("%s → %s: TLS %+v, %d fallbacks; want %s", tc.dsn, got, cfg.TLSConfig != nil, len(cfg.Fallbacks), tc.want)
		}
	}
}

// A URL net/url can't read fails, rather than reaching pgx without the
// default, and the error doesn't quote it (it holds the password).
func TestWithTLSDefaultRefusesUnreadableURL(t *testing.T) {
	_, err := WithTLSDefault("postgres://feanor:s3cret%zz@db/feanor", false)
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("err = %v", err)
	}
}
