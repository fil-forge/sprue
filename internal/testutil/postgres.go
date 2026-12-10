package testutil

import (
	"context"
	"errors"
	"fmt"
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

const (
	testPostgresDB   = "sprue"
	testPostgresUser = "sprue"
	testPostgresPass = "sprue"
)

// CreatePostgres starts a throwaway Postgres container, runs the sprue
// migrations against it, and returns a connection pool. The container is
// cleaned up when the test finishes.
func CreatePostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return createPostgres(t, 0)
}

// CreatePostgresAt is CreatePostgres stopped at a migration version, so a test
// can populate the schema as an older deployment left it and then apply the
// next migration itself.
func CreatePostgresAt(t *testing.T, version int64) *pgxpool.Pool {
	t.Helper()
	return createPostgres(t, version)
}

func createPostgres(t *testing.T, upTo int64) *pgxpool.Pool {
	t.Helper()

	ctx := t.Context()
	container, err := runPostgres(ctx)
	testcontainers.CleanupContainer(t, container)
	require.NoError(t, err)

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	t.Logf("Postgres DSN: %s", dsn)

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	if upTo > 0 {
		require.NoError(t, migrations.UpToDB(ctx, db, upTo, zap.NewNop()))
	} else {
		require.NoError(t, migrations.UpDB(ctx, db, zap.NewNop()))
	}
	return pool
}

// runPostgresAttempts is how many times a Postgres container is started
// before the failure is reported.
const runPostgresAttempts = 4

// runPostgres starts a Postgres container, trying again when it fails to
// start.
//
// The test binaries of one `go test` run share a testcontainers reaper,
// which removes itself once no binary has been connected to it for a while.
// A binary that starts a container just then finds the reaper on its way
// out and fails. By the next attempt the old reaper has gone and a new one
// is started.
func runPostgres(ctx context.Context) (*tcpostgres.PostgresContainer, error) {
	var errs []error
	for attempt := range runPostgresAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, errors.Join(append(errs, ctx.Err())...)
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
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
		if err == nil {
			return container, nil
		}
		errs = append(errs, fmt.Errorf("attempt %d: %w", attempt+1, err))
		// A container that was created and then failed is not left behind.
		if container != nil {
			_ = testcontainers.TerminateContainer(container)
		}
	}
	return nil, errors.Join(errs...)
}
