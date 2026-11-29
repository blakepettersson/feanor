package postgres

import (
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrationFiles enforces the conventions in the migrations comment:
// sequential versions, goose Up only.
func TestMigrationFiles(t *testing.T) {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	require.NoError(t, err)
	require.NotEmpty(t, names, "no migrations embedded")
	for i, name := range names { // fs.Glob returns lexical order, which is apply order
		t.Run(name, func(t *testing.T) {
			want := fmt.Sprintf("migrations/%05d_", i+1)
			assert.True(t, strings.HasPrefix(name, want), "want prefix %s (5-digit, sequential, no gaps)", want)
			b, err := fs.ReadFile(migrations, name)
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(string(b), "-- +goose Up\n"), `must start with "-- +goose Up"`)
			assert.NotContains(t, string(b), "+goose Down", "migrations are forward-only: remove the Down section")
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
	require.NoError(t, err)
	m := regexp.MustCompile(`owner ~ '\[\^([^\]]*)\]'`).FindStringSubmatch(string(b))
	require.NotNil(t, m, "no owner ~ '[^...]' bracket in %s", name)
	listed := map[rune]bool{}
	var runes []rune
	for rest := m[1]; rest != ""; {
		r, n, err := bracketRune(rest)
		require.NoError(t, err)
		rest = rest[n:]
		if hi, ok := strings.CutPrefix(rest, "-"); ok {
			last, n, err := bracketRune(hi)
			require.NoError(t, err)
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
		assert.Equal(t, unicode.IsSpace(r), listed[r], "U+%04X: unicode.IsSpace vs listed in the migration", r)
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
