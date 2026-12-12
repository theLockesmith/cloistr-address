package migrate

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// Real-Postgres tests. Each test gets its own record table and log table,
// and migration files that append a row to the log every time they run, so
// the log shows exactly how often each file was applied.

type fixture struct {
	t        *testing.T
	url      string
	dir      string
	table    string
	logTable string
	lockKey  int64
}

func newFixture(t *testing.T, n int) *fixture {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-integration test")
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(b)
	f := &fixture{t: t, url: url, dir: t.TempDir(), table: "mig_" + id, logTable: "miglog_" + id,
		lockKey: int64(b[0])<<40 | int64(b[1])<<32 | int64(b[2])<<24 | int64(b[3])<<16 | int64(b[4])<<8 | int64(b[5])}
	db := f.open()
	if _, err := db.Exec(fmt.Sprintf(`CREATE TABLE %s (file TEXT NOT NULL)`, f.logTable)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s, %s`, f.logTable, f.table))
	})
	for i := 1; i <= n; i++ {
		f.write(i, "")
	}
	return f
}

func (f *fixture) open() *sql.DB {
	f.t.Helper()
	db, err := sql.Open("postgres", f.url)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = db.Close() })
	return db
}

// write makes migration i, which logs each run; extra is more SQL in it.
func (f *fixture) write(i int, extra string) {
	f.t.Helper()
	name := fmt.Sprintf("%03d_up.sql", i)
	sql := fmt.Sprintf("SELECT pg_sleep(0.05);\nINSERT INTO %s (file) VALUES ('%s');\n%s", f.logTable, name, extra)
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(sql), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) runner() *Runner {
	return &Runner{DB: f.open(), Dir: f.dir, Table: f.table, LockKey: f.lockKey, Apply: PSQL(f.url)}
}

// runs returns how many times each file was applied.
func (f *fixture) runs() map[string]int {
	f.t.Helper()
	rows, err := f.open().Query(fmt.Sprintf(`SELECT file, COUNT(*) FROM %s GROUP BY file`, f.logTable))
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var file string
		var n int
		if err := rows.Scan(&file, &n); err != nil {
			f.t.Fatal(err)
		}
		got[file] = n
	}
	return got
}

func (f *fixture) wantEachOnce(n int) {
	f.t.Helper()
	got := f.runs()
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("%03d_up.sql", i)
		if got[name] != 1 {
			f.t.Errorf("%s applied %d times, want 1", name, got[name])
		}
	}
}

func TestRun_FirstStartAppliesEveryFile(t *testing.T) {
	f := newFixture(t, 3)
	res, err := f.runner().Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Applied) != 3 {
		t.Errorf("applied %v, want all 3", res.Applied)
	}
	f.wantEachOnce(3)
}

func TestRun_SecondStartAppliesNothing(t *testing.T) {
	f := newFixture(t, 3)
	if _, err := f.runner().Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	res, err := f.runner().Run(context.Background())
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(res.Applied) != 0 || len(res.Skipped) != 3 {
		t.Errorf("second start applied %v, skipped %v; want nothing applied, 3 skipped", res.Applied, res.Skipped)
	}
	f.wantEachOnce(3)
}

func TestRun_ANewFileIsAppliedAlone(t *testing.T) {
	f := newFixture(t, 2)
	if _, err := f.runner().Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	f.write(3, "")
	res, err := f.runner().Run(context.Background())
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if strings.Join(res.Applied, ",") != "003_up.sql" {
		t.Errorf("applied %v, want only 003_up.sql", res.Applied)
	}
	f.wantEachOnce(3)
}

func TestRun_ConcurrentStartersApplyEachFileOnce(t *testing.T) {
	f := newFixture(t, 4)
	const starters = 3
	var wg sync.WaitGroup
	errs := make(chan error, starters)
	for i := 0; i < starters; i++ {
		r := f.runner()
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Run(context.Background()); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("Run: %v", err)
	}
	f.wantEachOnce(4)
}

func TestRun_AChangedAppliedFileIsRefused(t *testing.T) {
	f := newFixture(t, 3)
	if _, err := f.runner().Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	f.write(2, "SELECT 1;") // edited after it was applied
	f.write(4, "")          // and a new file, which must not run either
	res, err := f.runner().Run(context.Background())
	if !errors.Is(err, ErrChecksumMismatch) || !strings.Contains(err.Error(), "002_up.sql") {
		t.Fatalf("err = %v, want ErrChecksumMismatch naming 002_up.sql", err)
	}
	if res != nil && len(res.Applied) != 0 {
		t.Errorf("applied %v alongside a changed file, want nothing", res.Applied)
	}
	f.wantEachOnce(3)
	if got := f.runs()["004_up.sql"]; got != 0 {
		t.Errorf("004_up.sql applied %d times, want 0", got)
	}
}

// A file that fails is not recorded, so the next start runs it again; files
// before it stay recorded.
func TestRun_AFailedFileIsRetriedNextStart(t *testing.T) {
	f := newFixture(t, 1)
	f.write(2, "SELECT no_such_column FROM no_such_table;")
	if _, err := f.runner().Run(context.Background()); err == nil || !strings.Contains(err.Error(), "002_up.sql") {
		t.Fatalf("err = %v, want a failure naming 002_up.sql", err)
	}
	f.write(2, "")
	res, err := f.runner().Run(context.Background())
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if strings.Join(res.Applied, ",") != "002_up.sql" {
		t.Errorf("applied %v, want only 002_up.sql", res.Applied)
	}
	if got := f.runs()["001_up.sql"]; got != 1 {
		t.Errorf("001_up.sql applied %d times, want 1", got)
	}
}

// withIdleSessionTimeout returns url with idle_session_timeout set for every
// session it opens, as Patroni sets it cluster-wide (300 s in production).
func withIdleSessionTimeout(t *testing.T, url, timeout string) string {
	t.Helper()
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	return url + sep + "options=" + strings.ReplaceAll("-c idle_session_timeout="+timeout, " ", "%20")
}

// A file that runs longer than idle_session_timeout must not let the idle
// lock session be killed: that releases the lock, and a second starter then
// applies the same file at the same time.
func TestRun_LockSurvivesIdleSessionTimeout(t *testing.T) {
	f := newFixture(t, 2)
	f.write(1, "SELECT pg_sleep(2.5);") // longer than the 1 s timeout below
	url := withIdleSessionTimeout(t, f.url, "1000")

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			db, err := sql.Open("postgres", url)
			if err != nil {
				errs[i] = err
				return
			}
			defer func() { _ = db.Close() }()
			r := &Runner{DB: db, Dir: f.dir, Table: f.table, LockKey: f.lockKey, Apply: PSQL(f.url)}
			_, errs[i] = r.Run(context.Background())
		}(i)
		time.Sleep(300 * time.Millisecond) // the first one takes the lock
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("starter %d: %v", i, err)
		}
	}
	f.wantEachOnce(2)
}

// A starter that waits on a hung holder gives up after LockTimeout, loudly,
// instead of waiting forever.
func TestRun_LockWaitHasADeadline(t *testing.T) {
	f := newFixture(t, 1)
	holder, err := f.open().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, f.lockKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = holder.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, f.lockKey)
		_ = holder.Close()
	})

	r := f.runner()
	r.LockTimeout = 500 * time.Millisecond
	done := make(chan error, 1)
	go func() { _, err := r.Run(context.Background()); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrLockTimeout) {
			t.Fatalf("err = %v, want ErrLockTimeout", err)
		}
		if !strings.Contains(err.Error(), "500ms") {
			t.Errorf("error %q does not say how long it waited", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for the lock after 5s; LockTimeout was 500ms")
	}
	if got := f.runs(); len(got) != 0 {
		t.Errorf("applied %v while another starter held the lock", got)
	}
}

// A .sql file the runner would skip is refused, so nobody adds one by mistake.
func TestRun_AStraySQLFileIsRefused(t *testing.T) {
	f := newFixture(t, 2)
	if err := os.WriteFile(filepath.Join(f.dir, "003_extra.sql"), []byte("SELECT 1;"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.runner().Run(context.Background())
	if !errors.Is(err, ErrStrayFile) {
		t.Fatalf("err = %v, want ErrStrayFile", err)
	}
	if !strings.Contains(err.Error(), "003_extra.sql") {
		t.Errorf("error %q does not name the file", err)
	}
	if got := f.runs(); len(got) != 0 {
		t.Errorf("applied %v despite the stray file", got)
	}
}

// *_down.sql files are allowed in the folder and never run.
func TestRun_DownFilesAreAllowedAndNotRun(t *testing.T) {
	f := newFixture(t, 1)
	if err := os.WriteFile(filepath.Join(f.dir, "001_down.sql"), []byte("SELECT 1/0;"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner().Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.wantEachOnce(1)
}

// The repository's own migrations folder holds only files the runner runs.
func TestRepoMigrationsFolderHasNoStrayFiles(t *testing.T) {
	if _, err := Files(filepath.Join("..", "..", "db", "migrations")); err != nil {
		t.Fatal(err)
	}
}
