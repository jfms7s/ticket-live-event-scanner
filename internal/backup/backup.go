// Package backup writes a copy of the SQLite database to BACKUP_DIR once a
// day and keeps the newest Keep copies. The database is the app's only
// state: losing it, or going back to an old copy, loses the "already
// notified" rows and the shared channel is sent every session again.
//
// A copy is made with VACUUM INTO, which reads one consistent snapshot of
// the database. In WAL mode a reader never blocks the writer, so the API's
// immediate transactions and the scraper go on while it runs.
package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/schedule"
)

// Keep is how many backups are kept: a week of daily copies.
const Keep = 7

// stampLayout is the UTC time in a backup's name: <name>-<stamp>.db.
const stampLayout = "20060102T150405Z"

// tmpSuffix marks a copy being written. A run renames it to its final name
// once it is complete, so a file without it is always a whole backup.
const tmpSuffix = ".tmp"

// futureSlack is how far after now a backup's stamp may be and still count.
// A name stamped later than that was written while the clock was wrong; it
// is neither the latest backup nor pruned (see list).
const futureSlack = 24 * time.Hour

// runTimeout bounds one backup. The database is a few megabytes; a run
// this long is stuck.
const runTimeout = 10 * time.Minute

// Backup copies one database into one directory.
type Backup struct {
	db  *sql.DB
	dir string
	// name is the database file's name without its extension; backups are
	// <name>-<stamp>.db, and nothing else in dir is touched.
	name string
	now  func() time.Time
	// latest is when the newest backup was taken, nil when there is none:
	// loaded from dir at start-up and set by each run that writes one, so
	// Latest (the /metrics scrape) never reads dir, which on a hung NFS
	// mount would block it.
	latest atomic.Pointer[time.Time]
}

// New returns a Backup of db (the database at dbPath) into dir. dir must be
// an absolute path without NUL; it is created at the first run if need be.
func New(db *sql.DB, dir, dbPath string) (*Backup, error) {
	if dir == "" {
		return nil, errors.New("no backup directory")
	}
	if strings.ContainsRune(dir, 0) {
		return nil, fmt.Errorf("backup directory %q contains a NUL byte", dir)
	}
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("backup directory %q is not an absolute path", dir)
	}
	name := strings.TrimSuffix(filepath.Base(dbPath), filepath.Ext(dbPath))
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "database"
	}
	return &Backup{db: db, dir: filepath.Clean(dir), name: name, now: time.Now}, nil
}

// Start runs the daily backup in the background until ctx is cancelled,
// when dir (BACKUP_DIR) is set. The returned channel is closed once it has
// stopped; the Backup is nil when backups are off. A bad dir is logged and
// turns backups off rather than stopping the process, and a failed run is
// logged and tried again the next day.
//
// A backup runs every day at 03:30 UTC, between two hourly scrapes, and at
// start-up when the newest backup is more than a day old (or there is
// none), so a pod that never lives until 03:30 is still backed up, while
// one that restarts often does not push the older copies out.
func Start(ctx context.Context, db *sql.DB, dir, dbPath string) (<-chan struct{}, *Backup) {
	done := make(chan struct{})
	if dir == "" {
		log.Println("Database backups are OFF (BACKUP_DIR is not set)")
		close(done)
		return done, nil
	}
	b, err := New(db, dir, dbPath)
	if err != nil {
		log.Printf("ERROR database backups are DISABLED: BACKUP_DIR: %v", err)
		close(done)
		return done, nil
	}
	latest, ok := b.loadLatest()
	atStart := !ok || b.now().Sub(latest) >= 24*time.Hour
	go func() {
		defer close(done)
		schedule.Run(ctx, schedule.System{}, schedule.Job{
			Name: "backup", Timeout: runTimeout, Run: b.Run,
		}, schedule.DailyAt(time.UTC, 3, 30), atStart)
	}()
	return done, b
}

// Run writes one backup and prunes the old ones. Every step that fails
// leaves no partial file behind.
func (b *Backup) Run(ctx context.Context) error {
	if err := os.MkdirAll(b.dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", b.dir, err)
	}
	b.removeTemps()

	stamp := b.now().UTC()
	final := filepath.Join(b.dir, b.fileName(stamp))
	if _, err := os.Lstat(final); err == nil {
		return fmt.Errorf("%s already exists", final)
	}
	tmp := final + tmpSuffix
	// Create the copy's file with mode 0600, so it is never readable by
	// others, not even while being written. A file already there is not
	// this run's, and is left alone.
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	f.Close()
	if err := b.copyTo(ctx, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	b.syncDir()
	b.setLatest(stamp)
	if fi, err := os.Stat(final); err == nil {
		log.Printf("backup: wrote %s (%d bytes)", final, fi.Size())
	}
	return b.prune()
}

// syncDir makes the rename durable. A file system that cannot sync a
// directory is not an error: the backup itself is synced.
func (b *Backup) syncDir() {
	d, err := os.Open(b.dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = d.Sync()
}

// copyTo writes the database into tmp, an empty file.
func (b *Backup) copyTo(ctx context.Context, tmp string) error {
	// VACUUM INTO accepts an empty file as its target. The path is a bound
	// parameter, never part of the SQL text. It is absolute, so SQLite never
	// reads it as a "file:" URI.
	if _, err := b.db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return fmt.Errorf("copy the database to %s: %w", tmp, err)
	}
	f, err := os.OpenFile(tmp, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", tmp, err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", tmp, err)
	}
	return nil
}

// removeTemps removes the copies a run that died left half-written.
func (b *Backup) removeTemps() {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		n, ok := strings.CutSuffix(e.Name(), tmpSuffix)
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if _, ok := b.stamp(n); !ok {
			continue
		}
		if err := os.Remove(filepath.Join(b.dir, e.Name())); err != nil {
			log.Printf("backup: could not remove the unfinished %s: %v", e.Name(), err)
		} else {
			log.Printf("backup: removed the unfinished %s", e.Name())
		}
	}
}

// prune removes all but the newest Keep backups. Backups stamped in the
// future are not counted and not removed, but named in a warning.
func (b *Backup) prune() error {
	all, future, err := b.list()
	if err != nil {
		return err
	}
	if len(future) > 0 {
		names := make([]string, len(future))
		for i, f := range future {
			names[i] = f.name
		}
		log.Printf("WARNING backup: %s in %s are stamped more than a day after now (the clock was wrong when they were written?); they are neither the latest backup nor pruned: remove them by hand",
			strings.Join(names, ", "), b.dir)
	}
	var errs []error
	for _, f := range all[min(Keep, len(all)):] {
		if err := os.Remove(filepath.Join(b.dir, f.name)); err != nil {
			errs = append(errs, fmt.Errorf("prune: %w", err))
			continue
		}
		log.Printf("backup: removed the old %s", f.name)
	}
	return errors.Join(errs...)
}

type file struct {
	name string
	at   time.Time
}

// list returns the backups in dir, newest first, and apart those stamped
// more than futureSlack after now. Such a name, written once while the
// clock was ahead, would otherwise rank newest for good: never pruned,
// hiding a stale backup from the start-up check and the metric, and with
// Keep of them every new backup would be pruned as soon as written.
func (b *Backup) list() (backups, future []file, err error) {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return nil, nil, err
	}
	limit := b.now().Add(futureSlack)
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		at, ok := b.stamp(e.Name())
		switch {
		case !ok:
		case at.After(limit):
			future = append(future, file{e.Name(), at})
		default:
			backups = append(backups, file{e.Name(), at})
		}
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].at.After(backups[j].at) })
	sort.Slice(future, func(i, j int) bool { return future[i].name < future[j].name })
	return backups, future, nil
}

// loadLatest reads when the newest backup in dir was taken into memory,
// and returns it; false when there is none or dir can't be read.
func (b *Backup) loadLatest() (time.Time, bool) {
	all, _, err := b.list()
	if err != nil || len(all) == 0 {
		return time.Time{}, false
	}
	b.setLatest(all[0].at)
	return all[0].at, true
}

// setLatest records at as the newest backup unless a newer one is known.
func (b *Backup) setLatest(at time.Time) {
	for {
		old := b.latest.Load()
		if old != nil && !at.After(*old) {
			return
		}
		if b.latest.CompareAndSwap(old, &at) {
			return
		}
	}
}

// Latest returns when the newest backup was taken; false when there is
// none. It reads what start-up found and the runs since wrote, never dir.
func (b *Backup) Latest() (time.Time, bool) {
	at := b.latest.Load()
	if at == nil {
		return time.Time{}, false
	}
	return *at, true
}

func (b *Backup) fileName(at time.Time) string {
	return b.name + "-" + at.UTC().Format(stampLayout) + ".db"
}

// stamp parses a backup's file name; false when name is not exactly
// <name>-<stamp>.db.
func (b *Backup) stamp(name string) (time.Time, bool) {
	s, ok := strings.CutPrefix(name, b.name+"-")
	if !ok {
		return time.Time{}, false
	}
	s, ok = strings.CutSuffix(s, ".db")
	if !ok {
		return time.Time{}, false
	}
	at, err := time.Parse(stampLayout, s)
	if err != nil || at.Format(stampLayout) != s {
		return time.Time{}, false
	}
	return at, true
}
