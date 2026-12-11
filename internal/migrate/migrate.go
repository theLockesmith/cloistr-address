// Package migrate applies cloistr-me's SQL migrations at pod start.
package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
)

// DefaultTable records the migrations applied. It is named for this service
// because the cloistr database is shared with other services.
const DefaultTable = "me_schema_migrations"

// DefaultLockKey is the Postgres advisory lock that lets one starter migrate
// at a time.
const DefaultLockKey int64 = 0x636c6f6973747200 // "cloistr\x00"

// ErrChecksumMismatch is returned when a migration already applied has
// changed since. Nothing is applied then.
var ErrChecksumMismatch = errors.New("an applied migration has changed")

// Runner applies the *_up.sql files in Dir, in name order.
type Runner struct {
	DB      *sql.DB
	Dir     string
	Table   string                                       // DefaultTable when empty
	LockKey int64                                        // DefaultLockKey when 0
	Apply   func(ctx context.Context, path string) error // runs one file
}

// Result lists the files a run applied and those it skipped as applied.
type Result struct {
	Applied []string
	Skipped []string
}

// Files lists the *_up.sql files in dir, in name order.
func Files(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_up.sql"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// Run applies the migrations. (Placeholder: today's behaviour, every file
// on every start.)
func (r *Runner) Run(ctx context.Context) (*Result, error) {
	files, err := Files(r.Dir)
	if err != nil {
		return nil, err
	}
	res := &Result{}
	for _, f := range files {
		if err := r.Apply(ctx, f); err != nil {
			return res, fmt.Errorf("%s: %w", filepath.Base(f), err)
		}
		res.Applied = append(res.Applied, filepath.Base(f))
	}
	return res, nil
}

// PSQL returns an Apply that runs a file with psql, stopping at the first
// failing statement, as the init container did. conninfo is passed to psql
// -d; extraEnv (such as PGPASSWORD=...) is added to its environment.
func PSQL(conninfo string, extraEnv ...string) func(ctx context.Context, path string) error {
	return func(ctx context.Context, path string) error {
		cmd := exec.CommandContext(ctx, "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-d", conninfo, "-f", path)
		cmd.Env = append(os.Environ(), extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("psql: %w: %s", err, out)
		}
		return nil
	}
}
