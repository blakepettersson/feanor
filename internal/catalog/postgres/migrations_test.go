package postgres

import (
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// TestMigrationFiles enforces the conventions in the migrations comment:
// sequential versions, goose Up only.
func TestMigrationFiles(t *testing.T) {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no migrations embedded")
	}
	for i, name := range names { // fs.Glob returns lexical order, which is apply order
		t.Run(name, func(t *testing.T) {
			if want := fmt.Sprintf("migrations/%05d_", i+1); !strings.HasPrefix(name, want) {
				t.Errorf("want prefix %s (5-digit, sequential, no gaps)", want)
			}
			b, err := fs.ReadFile(migrations, name)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(b), "-- +goose Up\n") {
				t.Error(`must start with "-- +goose Up"`)
			}
			if strings.Contains(string(b), "+goose Down") {
				t.Error("migrations are forward-only: remove the Down section")
			}
		})
	}
}

// Migrations 5 and 6 spell out the owner's blank characters instead of using \s,
// whose non-ASCII members depend on the database's locale. The list must be
// exactly the runes Go's unicode.IsSpace (and so strings.TrimSpace, which
// catalog.FeanorClaims uses) treats as blank.
func TestClaimsMigrationBlankIsGoSpace(t *testing.T) {
	for _, name := range []string{"migrations/00005_claims.sql", "migrations/00006_discovery.sql"} {
		t.Run(name, func(t *testing.T) { checkBlankIsGoSpace(t, name) })
	}
}

func checkBlankIsGoSpace(t *testing.T, name string) {
	t.Helper()
	b, err := fs.ReadFile(migrations, name)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`owner ~ '\[\^([^\]]*)\]'`).FindStringSubmatch(string(b))
	if m == nil {
		t.Fatalf("no owner ~ '[^...]' bracket in %s", name)
	}
	listed := map[rune]bool{}
	var runes []rune
	for rest := m[1]; rest != ""; {
		r, n, err := bracketRune(rest)
		if err != nil {
			t.Fatal(err)
		}
		rest = rest[n:]
		if hi, ok := strings.CutPrefix(rest, "-"); ok {
			last, n, err := bracketRune(hi)
			if err != nil {
				t.Fatal(err)
			}
			rest = hi[n:]
			for c := r; c <= last; c++ {
				runes = append(runes, c)
			}
			continue
		}
		runes = append(runes, r)
	}
	for _, r := range runes {
		listed[r] = true
	}
	for r := range rune(unicode.MaxRune + 1) {
		if unicode.IsSpace(r) != listed[r] {
			t.Errorf("U+%04X: unicode.IsSpace = %v, listed in the migration = %v", r, unicode.IsSpace(r), listed[r])
		}
	}
}

// bracketRune reads one character of a Postgres regex bracket expression.
// The escapes migration 5 uses (\t, \n, \v, \f, \r, \uXXXX) mean the same
// in Postgres and Go, so Go's unquoting reads them.
func bracketRune(s string) (rune, int, error) {
	r, _, tail, err := strconv.UnquoteChar(s, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("bracket at %q: %w", s, err)
	}
	return r, len(s) - len(tail), nil
}
