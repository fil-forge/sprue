package testutil

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/fil-forge/sprue/internal/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.uber.org/zap"
)

// sharedPostgres is the Postgres container the tests of one test binary
// share, and the migrated database each test's own database is copied from.
var sharedPostgres struct {
	start sync.Once
	err   error
	// dsn connects to the template database.
	dsn *url.URL
	// admin connects to the maintenance database, to create databases. No
	// connection to the template stays open: Postgres copies a database
	// only while nothing else is connected to it.
	admin *pgxpool.Pool

	mu sync.Mutex
	n  int
}

// CreateSharedPostgres returns a connection pool on a database of the test's
// own, with the sprue migrations applied, in a Postgres container that every
// test of the test binary shares. It suits a package with many tests that
// each need an empty database: a test costs a database copy and not a
// container start. The container is removed when the test binary exits.
func CreateSharedPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	s := &sharedPostgres
	s.start.Do(func() { s.err = startSharedPostgres() })
	require.NoError(t, s.err)

	ctx := t.Context()
	s.mu.Lock()
	s.n++
	name := fmt.Sprintf("test_%d", s.n)
	_, err := s.admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s TEMPLATE %s`, name, testPostgresDB))
	s.mu.Unlock()
	require.NoError(t, err)

	dsn := *s.dsn
	dsn.Path = "/" + name
	t.Logf("Postgres DSN: %s", dsn.Redacted())
	pool, err := pgxpool.New(ctx, dsn.String())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// startSharedPostgres starts the shared container and migrates the template
// database. The container outlives the test that happens to start it, so it
// is left to testcontainers' reaper, which removes it once the test binary
// has gone.
func startSharedPostgres() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	container, err := tcpostgres.Run(ctx,
		"postgres:16-alpine",
		tcpostgres.WithDatabase(testPostgresDB),
		tcpostgres.WithUsername(testPostgresUser),
		tcpostgres.WithPassword(testPostgresPass),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second),
		),
	)
	if err != nil {
		return fmt.Errorf("run postgres: %w", err)
	}
	raw, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return fmt.Errorf("getting connection string: %w", err)
	}
	dsn, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parsing connection string: %w", err)
	}

	template, err := pgxpool.New(ctx, dsn.String())
	if err != nil {
		return fmt.Errorf("connecting to the template database: %w", err)
	}
	db := stdlib.OpenDBFromPool(template)
	err = migrations.UpDB(ctx, db, zap.NewNop())
	db.Close()
	template.Close()
	if err != nil {
		return fmt.Errorf("migrating the template database: %w", err)
	}

	adminDSN := *dsn
	adminDSN.Path = "/postgres"
	admin, err := pgxpool.New(context.Background(), adminDSN.String())
	if err != nil {
		return fmt.Errorf("connecting to the maintenance database: %w", err)
	}
	sharedPostgres.dsn, sharedPostgres.admin = dsn, admin
	return nil
}
