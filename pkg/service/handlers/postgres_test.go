package handlers

import (
	"runtime"
	"testing"

	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testPostgres returns a migrated Postgres database of the test's own, in a
// container the package's tests share. It skips the test where Docker is not
// available. CI on Linux always has Docker, so a test is never skipped
// everywhere.
func testPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if !testutil.IsDockerAvailable(t) {
		if testutil.IsRunningInCI(t) && runtime.GOOS == "linux" {
			t.Fatalf("docker is expected in CI linux testing environments, but wasn't found")
		}
		t.SkipNow()
	}
	return testutil.CreateSharedPostgres(t)
}
