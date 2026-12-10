package backup

import (
	"context"
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
)

// newDB opens a database at <temp>/x.db holding three rows.
func newDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := store.OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO t (name) VALUES ('a'), ('b'), ('it''s')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return db, path
}

func newBackup(t *testing.T, db *sql.DB, dir, dbPath string, now time.Time) *Backup {
	t.Helper()
	b, err := New(db, dir, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return now }
	return b
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("not a backup"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// rows opens a copy of the database at path (so the backup directory gets
// no -wal or -shm file) and returns its rows of t.
func rows(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(restored, data, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLite(context.Background(), restored)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var check string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check = %q, %v", check, err)
	}
	rs, err := db.Query(`SELECT name FROM t ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

var at = time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC)

func TestRunWritesAConsistentCopy(t *testing.T) {
	db, dbPath := newDB(t)
	dir := filepath.Join(t.TempDir(), "backups") // created by the run
	if err := newBackup(t, db, dir, dbPath, at).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := names(t, dir), []string{"x-20261207T033000Z.db"}; !slices.Equal(got, want) {
		t.Fatalf("backup dir holds %v, want %v", got, want)
	}
	path := filepath.Join(dir, "x-20261207T033000Z.db")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("backup mode %v, want 0600", perm)
	}
	if got, want := rows(t, path), []string{"a", "b", "it's"}; !slices.Equal(got, want) {
		t.Errorf("backup rows %v, want %v", got, want)
	}
}

// touchDays creates backups stamped 03:30 UTC on days 1..n of the month and
// returns their names.
func touchDays(t *testing.T, dir string, year int, month time.Month, n int) []string {
	t.Helper()
	var names []string
	for day := 1; day <= n; day++ {
		name := "x-" + time.Date(year, month, day, 3, 30, 0, 0, time.UTC).Format(stampLayout) + ".db"
		touch(t, filepath.Join(dir, name))
		names = append(names, name)
	}
	return names
}

func TestRunKeepsTheNewestAndLeavesOtherFilesAlone(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	// Eight older backups, so with the new one there is two too many.
	old := touchDays(t, dir, 2026, 11, 8)
	unrelated := []string{
		"notes.txt",
		"x-latest.db",
		"x-20261101T033000Z.db.bak",
		"y-20261101T033000Z.db", // another database's backup
		"x-2026-11-01.db",
		"x.db",
	}
	for _, n := range unrelated {
		touch(t, filepath.Join(dir, n))
	}

	if err := newBackup(t, db, dir, dbPath, at).Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := append(slices.Clone(unrelated), old[2:]...)
	want = append(want, "x-20261207T033000Z.db")
	slices.Sort(want)
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Errorf("backup dir holds\n%v\nwant\n%v", got, want)
	}
}

func TestRunRemovesATempFileLeftByACrash(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "x-20261206T033000Z.db.tmp")) // a run that died
	touch(t, filepath.Join(dir, "unrelated.tmp"))

	if err := newBackup(t, db, dir, dbPath, at).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := names(t, dir), []string{"unrelated.tmp", "x-20261207T033000Z.db"}; !slices.Equal(got, want) {
		t.Errorf("backup dir holds %v, want %v", got, want)
	}
}

func TestAFailedCopyLeavesNoTempFile(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := newBackup(t, db, dir, dbPath, at).Run(ctx); err == nil {
		t.Fatal("Run with a cancelled context succeeded")
	}
	if got := names(t, dir); len(got) != 0 {
		t.Errorf("backup dir holds %v after a failed run, want nothing", got)
	}
}

func TestRunFailsOnADirectoryItCannotWrite(t *testing.T) {
	db, dbPath := newDB(t)
	file := filepath.Join(t.TempDir(), "a-file")
	touch(t, file)
	cases := map[string]string{"under a regular file": filepath.Join(file, "backups"), "a regular file": file}
	if os.Geteuid() != 0 { // root writes anywhere
		ro := filepath.Join(t.TempDir(), "read-only")
		if err := os.Mkdir(ro, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(ro, 0o700) })
		cases["read-only"] = ro
	}
	for name, dir := range cases {
		t.Run(name, func(t *testing.T) {
			if err := newBackup(t, db, dir, dbPath, at).Run(context.Background()); err == nil {
				t.Fatalf("Run into %s succeeded", dir)
			}
		})
	}
}

// A quote in the path must not break, or get into, the SQL.
func TestAPathWithAQuoteWorks(t *testing.T) {
	db, dbPath := newDB(t)
	dir := filepath.Join(t.TempDir(), "it's'; DROP TABLE t; --")
	if err := newBackup(t, db, dir, dbPath, at).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := rows(t, filepath.Join(dir, "x-20261207T033000Z.db")), []string{"a", "b", "it's"}; !slices.Equal(got, want) {
		t.Errorf("backup rows %v, want %v", got, want)
	}
}

func TestNewRefusesAPathItCannotUse(t *testing.T) {
	db, dbPath := newDB(t)
	for _, dir := range []string{"", "backups", "./backups", "/backups\x00/x"} {
		if _, err := New(db, dir, dbPath); err == nil {
			t.Errorf("New(%q) accepted it", dir)
		}
	}
}

func TestLoadLatestFindsTheNewestBackup(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	b := newBackup(t, db, dir, dbPath, at)
	if _, ok := b.loadLatest(); ok {
		t.Error("loadLatest found a backup in an empty directory")
	}
	if _, ok := b.Latest(); ok {
		t.Error("Latest found a backup in an empty directory")
	}
	touch(t, filepath.Join(dir, "x-20261205T033000Z.db"))
	touch(t, filepath.Join(dir, "x-20261206T033000Z.db"))
	touch(t, filepath.Join(dir, "x-20261209T000000Z.db.tmp"))
	touch(t, filepath.Join(dir, "y-20261209T000000Z.db"))
	want := time.Date(2026, 12, 6, 3, 30, 0, 0, time.UTC)
	if got, ok := b.loadLatest(); !ok || !got.Equal(want) {
		t.Errorf("loadLatest = %v, %v; want %v", got, ok, want)
	}
	if got, ok := b.Latest(); !ok || !got.Equal(want) {
		t.Errorf("Latest = %v, %v; want %v", got, ok, want)
	}
}

// A name stamped more than a day after now (the clock jumped once) is not
// the latest backup: it would hide a stale backup from the start-up check
// and from the metric for good. One stamped less than a day ahead is.
func TestLoadLatestIgnoresBackupsStampedInTheFuture(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	b := newBackup(t, db, dir, dbPath, at)
	touch(t, filepath.Join(dir, "x-20261209T000000Z.db")) // 44h30 after at
	if _, ok := b.loadLatest(); ok {
		t.Error("loadLatest took a backup stamped two days ahead as the latest")
	}
	touch(t, filepath.Join(dir, "x-20261206T033000Z.db"))
	touch(t, filepath.Join(dir, "x-20261208T023000Z.db")) // 23h after at
	want := time.Date(2026, 12, 8, 2, 30, 0, 0, time.UTC)
	if got, ok := b.loadLatest(); !ok || !got.Equal(want) {
		t.Errorf("loadLatest = %v, %v; want %v", got, ok, want)
	}
}

// Backups stamped more than a day ahead neither count toward Keep nor are
// pruned; a run names them in one warning so the owner can remove them.
func TestRunLeavesBackupsStampedInTheFutureAndWarns(t *testing.T) {
	w := watchLog(t)
	db, dbPath := newDB(t)
	dir := t.TempDir()
	old := touchDays(t, dir, 2026, 11, 7)
	future := touchDays(t, dir, 2027, 1, 7)

	b := newBackup(t, db, dir, dbPath, at)
	if err := b.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := append(slices.Clone(old[1:]), future...)
	want = append(want, "x-20261207T033000Z.db")
	slices.Sort(want)
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Errorf("backup dir holds\n%v\nwant\n%v", got, want)
	}
	if got, ok := b.Latest(); !ok || !got.Equal(at) {
		t.Errorf("Latest = %v, %v; want %v", got, ok, at)
	}
	logged := w.String()
	if n := strings.Count(logged, "WARNING"); n != 1 {
		t.Errorf("logged %d warnings, want 1:\n%s", n, logged)
	}
	for _, name := range future {
		if !strings.Contains(logged, name) {
			t.Errorf("the warning does not name %s:\n%s", name, logged)
		}
	}
}

// The metric is served from memory: a scrape never reads BACKUP_DIR, which
// on a hung NFS mount would block it.
func TestLatestDoesNotReadTheDirectory(t *testing.T) {
	db, dbPath := newDB(t)
	dir := filepath.Join(t.TempDir(), "backups")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b := newBackup(t, db, dir, dbPath, at)
	touch(t, filepath.Join(dir, "x-20261206T033000Z.db"))
	b.loadLatest()

	// The directory is gone, and a file stands in its place.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	touch(t, dir)
	want := time.Date(2026, 12, 6, 3, 30, 0, 0, time.UTC)
	if got, ok := b.Latest(); !ok || !got.Equal(want) {
		t.Errorf("Latest = %v, %v; want %v (from memory)", got, ok, want)
	}
}

func TestRunSetsLatest(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	b := newBackup(t, db, dir, dbPath, at)
	if err := b.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, ok := b.Latest(); !ok || !got.Equal(at) {
		t.Errorf("Latest = %v, %v; want %v", got, ok, at)
	}
}

// A temp file this run did not create (here a directory in its way, which
// the clean-up of unfinished copies leaves alone) is not removed.
func TestRunDoesNotRemoveATempFileItDidNotCreate(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	tmp := filepath.Join(dir, "x-20261207T033000Z.db.tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := newBackup(t, db, dir, dbPath, at).Run(context.Background()); err == nil {
		t.Fatal("Run succeeded with its temp file's name taken")
	}
	if fi, err := os.Stat(tmp); err != nil || !fi.IsDir() {
		t.Errorf("the directory in the way is gone: %v", err)
	}
}

// A copy cut off midway (the run's context ends while VACUUM INTO is
// writing) leaves no temp file behind.
func TestACopyInterruptedMidwayLeavesNoTempFile(t *testing.T) {
	db, dbPath := newDB(t)
	// About 5 MB, more than SQLite's 2 MB page cache, so the copy
	// spills to the file as it goes and takes a moment to finish.
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 5000)
		INSERT INTO t (name) SELECT randomblob(1000) FROM n`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tmp := filepath.Join(dir, "x-20261207T033000Z.db.tmp")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// Cancel once the copy has started writing.
		for ctx.Err() == nil {
			if fi, err := os.Stat(tmp); err == nil && fi.Size() > 0 {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	err := newBackup(t, db, dir, dbPath, at).Run(ctx)
	if err == nil {
		t.Skip("the copy finished before it could be cancelled")
	}
	if got := names(t, dir); len(got) != 0 {
		t.Errorf("backup dir holds %v after an interrupted copy, want nothing", got)
	}
}

// logWatch collects the log and signals each time the scheduler says when
// it runs next, which is when a run (if any) is over.
type logWatch struct {
	mu   sync.Mutex
	buf  strings.Builder
	next chan struct{}
}

func watchLog(t *testing.T) *logWatch {
	w := &logWatch{next: make(chan struct{}, 1)}
	log.SetOutput(w)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return w
}

func (w *logWatch) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf.Write(p)
	w.mu.Unlock()
	if strings.Contains(string(p), "next run at") {
		select {
		case w.next <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func (w *logWatch) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *logWatch) waitForSchedule(t *testing.T) {
	t.Helper()
	select {
	case <-w.next:
	case <-time.After(10 * time.Second):
		t.Fatalf("the backup scheduler did not get to its next run; log:\n%s", w.String())
	}
}

func stop(t *testing.T, cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the backup scheduler did not stop")
	}
}

func TestStartIsOffWithoutBackupDir(t *testing.T) {
	w := watchLog(t)
	db, dbPath := newDB(t)
	done, b := Start(context.Background(), db, "", dbPath)
	if b != nil {
		t.Error("Start without BACKUP_DIR returned a Backup")
	}
	select {
	case <-done:
	default:
		t.Fatal("Start without BACKUP_DIR left something running")
	}
	for _, n := range names(t, filepath.Dir(dbPath)) {
		if !strings.HasPrefix(n, "x.db") {
			t.Errorf("the database directory holds %s", n)
		}
	}
	if strings.Contains(w.String(), "ERROR") {
		t.Errorf("Start without BACKUP_DIR logged an error:\n%s", w.String())
	}
}

func TestStartRefusesABadDirWithoutStopping(t *testing.T) {
	w := watchLog(t)
	db, dbPath := newDB(t)
	done, b := Start(context.Background(), db, "relative/backups", dbPath)
	if b != nil {
		t.Error("Start with a relative BACKUP_DIR returned a Backup")
	}
	<-done
	if !strings.Contains(w.String(), "ERROR") || !strings.Contains(w.String(), "BACKUP_DIR") {
		t.Errorf("log does not name the bad BACKUP_DIR:\n%s", w.String())
	}
}

func TestStartRunsAtOnceWithoutARecentBackup(t *testing.T) {
	w := watchLog(t)
	db, dbPath := newDB(t)
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "x-"+time.Now().UTC().Add(-25*time.Hour).Format(stampLayout)+".db"))

	ctx, cancel := context.WithCancel(context.Background())
	done, b := Start(ctx, db, dir, dbPath)
	w.waitForSchedule(t)
	stop(t, cancel, done)

	if got := names(t, dir); len(got) != 2 {
		t.Errorf("backup dir holds %v, want the old backup and a new one", got)
	}
	if latest, ok := b.Latest(); !ok || time.Since(latest) > time.Minute {
		t.Errorf("Latest = %v, %v; want about now", latest, ok)
	}
}

// A pod that restarts often must not churn through the kept copies.
func TestStartWaitsForTheTickAfterARecentBackup(t *testing.T) {
	w := watchLog(t)
	db, dbPath := newDB(t)
	dir := t.TempDir()
	recent := "x-" + time.Now().UTC().Add(-time.Hour).Format(stampLayout) + ".db"
	touch(t, filepath.Join(dir, recent))

	ctx, cancel := context.WithCancel(context.Background())
	done, _ := Start(ctx, db, dir, dbPath)
	w.waitForSchedule(t)
	stop(t, cancel, done)

	if got := names(t, dir); !slices.Equal(got, []string{recent}) {
		t.Errorf("backup dir holds %v, want only %s", got, recent)
	}
}

// A failing backup is logged and the scheduler, and its caller, go on.
func TestAFailingBackupIsLoggedAndTheSchedulerGoesOn(t *testing.T) {
	w := watchLog(t)
	db, dbPath := newDB(t)
	file := filepath.Join(t.TempDir(), "a-file")
	touch(t, file)

	ctx, cancel := context.WithCancel(context.Background())
	done, _ := Start(ctx, db, filepath.Join(file, "backups"), dbPath)
	w.waitForSchedule(t)
	if !strings.Contains(w.String(), "ERROR backup failed") {
		t.Errorf("log lacks the failure:\n%s", w.String())
	}
	stop(t, cancel, done)
	// The database is still usable.
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&n); err != nil || n != 3 {
		t.Errorf("after the failed backup: %d rows, %v", n, err)
	}
}

func TestNewNamesTheBackupsAfterTheDatabaseFile(t *testing.T) {
	db, _ := newDB(t)
	for dbPath, want := range map[string]string{
		"/data/scanner.sqlite": "scanner",
		"/data/scanner":        "scanner",
		"":                     "database",
		"/":                    "database",
	} {
		b, err := New(db, t.TempDir(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if b.name != want {
			t.Errorf("New(.., %q).name = %q, want %q", dbPath, b.name, want)
		}
	}
}

func TestRunRefusesToOverwriteTheBackupOfTheSameSecond(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	existing := filepath.Join(dir, "x-20261207T033000Z.db")
	touch(t, existing)
	err := newBackup(t, db, dir, dbPath, at).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("Run error = %v, want already exists", err)
	}
	if got, _ := os.ReadFile(existing); string(got) != "not a backup" {
		t.Error("the existing backup was overwritten")
	}
}

func TestBackupListingIgnoresDirectoriesNamedLikeBackups(t *testing.T) {
	db, dbPath := newDB(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "x-20261201T033000Z.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	b := newBackup(t, db, dir, dbPath, at)
	if got, ok := b.loadLatest(); ok {
		t.Errorf("loadLatest = %v, want none: a directory is not a backup", got)
	}
}

func TestRunLogsAnUnfinishedCopyItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	w := watchLog(t)
	db, dbPath := newDB(t)
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "x-20261206T033000Z.db.tmp"))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Errorf("restore permissions: %v", err)
		}
	})

	if err := newBackup(t, db, dir, dbPath, at).Run(context.Background()); err == nil {
		t.Error("Run in a read-only directory succeeded")
	}
	if !strings.Contains(w.String(), "could not remove the unfinished x-20261206T033000Z.db.tmp") {
		t.Errorf("log = %q, want the failed removal named", w.String())
	}
}
