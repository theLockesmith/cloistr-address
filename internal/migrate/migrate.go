// Package migrate applies cloistr-me's SQL migrations at pod start.
package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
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

// ErrLockTimeout is returned when another starter held the migration lock
// for longer than the Runner's LockTimeout. Nothing is applied then.
var ErrLockTimeout = errors.New("timed out waiting for the migration lock")

// ErrStrayFile is returned when the migrations folder holds a .sql file that
// is neither *_up.sql nor *_down.sql: the runner would silently skip it.
var ErrStrayFile = errors.New("migrations folder has a .sql file the runner does not run")

// DefaultLockTimeout is how long a starter waits for another to finish.
const DefaultLockTimeout = 15 * time.Minute

// Runner applies the *_up.sql files in Dir, in name order.
type Runner struct {
	DB      *sql.DB
	Dir     string
	Table   string                                       // DefaultTable when empty
	LockKey int64                                        // DefaultLockKey when 0
	Apply   func(ctx context.Context, path string) error // runs one file
	// LockTimeout bounds the wait for another starter's lock;
	// DefaultLockTimeout when 0.
	LockTimeout time.Duration
}

// Result lists the files a run applied and those it skipped as applied.
type Result struct {
	Applied []string
	Skipped []string
}

// Files lists the *_up.sql files in dir, in name order. Any other .sql file
// except *_down.sql is refused with ErrStrayFile, so a migration in a style
// the runner ignores cannot be added unnoticed.
func Files(dir string) ([]string, error) {
	all, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil {
		return nil, err
	}
	var files, stray []string
	for _, f := range all {
		switch name := filepath.Base(f); {
		case strings.HasSuffix(name, "_up.sql"):
			files = append(files, f)
		case strings.HasSuffix(name, "_down.sql"):
		default:
			stray = append(stray, name)
		}
	}
	if len(stray) > 0 {
		sort.Strings(stray)
		return nil, fmt.Errorf("%w: %s; name migrations NNN_up.sql", ErrStrayFile, strings.Join(stray, ", "))
	}
	sort.Strings(files)
	return files, nil
}

// Run applies the migrations not yet recorded, holding an advisory lock so
// that a second starter waits and then finds them applied. A file is recorded
// with its sha256 after psql applies it; a file that fails is not recorded,
// and the next start runs it again. If a file already recorded has changed,
// Run refuses before applying anything: an applied migration is never edited,
// a new file is added instead.
//
// The first run against a database with no record applies every file, as
// every start did before; the files are idempotent.
func (r *Runner) Run(ctx context.Context) (*Result, error) {
	table := r.Table
	if table == "" {
		table = DefaultTable
	}
	key := r.LockKey
	if key == 0 {
		key = DefaultLockKey
	}
	lockTimeout := r.LockTimeout
	if lockTimeout == 0 {
		lockTimeout = DefaultLockTimeout
	}
	files, err := Files(r.Dir)
	if err != nil {
		return nil, err
	}

	// One connection for the lock: a session-level advisory lock belongs to
	// the session that took it, and is released if that connection drops.
	conn, err := r.DB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// This session sits idle while psql applies each file. The server's
	// idle_session_timeout (Patroni sets 300 s) would end it during a slow
	// file, dropping the lock and letting a second starter apply the same
	// file at once; switch it off for this session.
	if _, err := conn.ExecContext(ctx, `SET idle_session_timeout = 0`); err != nil {
		return nil, fmt.Errorf("disable idle_session_timeout on the lock session: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `RESET idle_session_timeout`)
	}()

	waitStart := time.Now()
	lockCtx, cancel := context.WithTimeout(ctx, lockTimeout)
	_, err = conn.ExecContext(lockCtx, `SELECT pg_advisory_lock($1)`, key)
	timedOut := lockCtx.Err() == context.DeadlineExceeded
	cancel()
	if err != nil {
		if timedOut {
			return nil, fmt.Errorf("%w: another starter held it for %s; it may be hung (check pg_locks for advisory lock %d)",
				ErrLockTimeout, lockTimeout, key)
		}
		return nil, fmt.Errorf("take migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, key)
	}()
	slog.Info("migration lock taken", "waited_ms", time.Since(waitStart).Milliseconds())

	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			filename    TEXT PRIMARY KEY,
			checksum    TEXT NOT NULL,
			applied_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			duration_ms BIGINT NOT NULL
		)`, pq.QuoteIdentifier(table))); err != nil {
		return nil, fmt.Errorf("create %s: %w", table, err)
	}
	applied, err := recorded(ctx, conn, table)
	if err != nil {
		return nil, err
	}

	// Check every recorded file first, so a changed one stops the run before
	// anything is applied.
	sums := make(map[string]string, len(files))
	var changed []string
	for _, f := range files {
		sum, err := checksum(f)
		if err != nil {
			return nil, err
		}
		name := filepath.Base(f)
		sums[name] = sum
		if old, ok := applied[name]; ok && old != sum {
			changed = append(changed, fmt.Sprintf("%s (recorded %s, now %s)", name, short(old), short(sum)))
		}
	}
	if len(changed) > 0 {
		return nil, fmt.Errorf("%w: %s; add a new migration instead of editing an applied one",
			ErrChecksumMismatch, strings.Join(changed, ", "))
	}

	res := &Result{}
	for _, f := range files {
		name := filepath.Base(f)
		if _, ok := applied[name]; ok {
			res.Skipped = append(res.Skipped, name)
			continue
		}
		start := time.Now()
		if err := r.Apply(ctx, f); err != nil {
			slog.Error("migration failed", "file", name, "duration_ms", time.Since(start).Milliseconds(), "error", err)
			return res, fmt.Errorf("%s: %w", name, err)
		}
		took := time.Since(start).Milliseconds()
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(
			`INSERT INTO %s (filename, checksum, duration_ms) VALUES ($1, $2, $3)`, pq.QuoteIdentifier(table)),
			name, sums[name], took); err != nil {
			return res, fmt.Errorf("record %s: %w", name, err)
		}
		slog.Info("migration applied", "file", name, "duration_ms", took)
		res.Applied = append(res.Applied, name)
	}
	return res, nil
}

func recorded(ctx context.Context, conn *sql.Conn, table string) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`SELECT filename, checksum FROM %s`, pq.QuoteIdentifier(table)))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]string{}
	for rows.Next() {
		var name, sum string
		if err := rows.Scan(&name, &sum); err != nil {
			return nil, fmt.Errorf("read %s: %w", table, err)
		}
		got[name] = sum
	}
	return got, rows.Err()
}

func checksum(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func short(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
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
