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
