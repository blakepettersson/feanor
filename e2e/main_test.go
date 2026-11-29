// Package e2e runs Feanor against real dependencies: Postgres in a container
// (testcontainers) and the feanor binary driven over MCP. It needs Docker.
package e2e

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

var (
	adminURL  string // the container's default database; used to create one database per test
	feanorBin string // the feanor binary built from this checkout
	repoRoot  string
	dbCounter atomic.Int64
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	// TestMain has no *testing.T, so no t.Context(); this context lasts for
	// the whole run.
	ctx := context.Background()

	_, file, _, _ := runtime.Caller(0)
	repoRoot = filepath.Dir(filepath.Dir(file))

	bin, err := os.MkdirTemp("", "feanor-e2e-bin")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(bin) }()
	feanorBin = filepath.Join(bin, "feanor")
	build := exec.CommandContext(ctx, "go", "build", "-o", feanorBin, "./cmd/feanor")
	build.Dir = repoRoot
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build feanor:", err)
		return 1
	}

	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine",
		tcpostgres.WithDatabase("feanor"),
		tcpostgres.WithUsername("feanor"),
		tcpostgres.WithPassword("feanor"),
		tcpostgres.BasicWaitStrategies(),
	)
	defer func() {
		if err := testcontainers.TerminateContainer(pg); err != nil {
			fmt.Fprintln(os.Stderr, "terminate postgres:", err)
		}
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start postgres (is Docker running?):", err)
		return 1
	}
	adminURL, err = pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// newDB creates an empty database for one test and returns its URL, so tests
// share a container but not state.
func newDB(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	name := fmt.Sprintf("t%d", dbCounter.Add(1))
	conn, err := pgx.Connect(ctx, adminURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(adminURL)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}
