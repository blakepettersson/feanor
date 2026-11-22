package postgres

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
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
