package postgres

import (
	"strings"
	"testing"
)

func TestSchemaStatements(t *testing.T) {
	stmts := schemaStatements()
	if len(stmts) == 0 {
		t.Fatal("no statements")
	}
	for _, s := range stmts {
		if !strings.HasPrefix(s, "CREATE ") {
			t.Errorf("statement does not start with CREATE: %q", s)
		}
	}
}
