package store

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const openerEnv = "STORE_TEST_OPENER"

// TestOpenerProcess is not a test: it is the body of the processes that
// startOpener starts. It opens each path it reads and answers with the result.
func TestOpenerProcess(t *testing.T) {
	if os.Getenv(openerEnv) == "" {
		t.Skip("helper process")
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		db, err := OpenSQLite(context.Background(), in.Text())
		if err != nil {
			fmt.Println(err)
			continue
		}
		db.Close()
		fmt.Println("ok")
	}
	os.Exit(0)
}

type opener struct {
	in  io.Writer
	out *bufio.Scanner
}

func startOpener(t *testing.T) opener {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenerProcess$")
	// Without this a race-built binary sleeps a second before it exits.
	cmd.Env = append(os.Environ(), openerEnv+"=1", "GORACE=atexit_sleep_ms=0")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("opener process: %v", err)
		}
	})
	return opener{in: in, out: bufio.NewScanner(out)}
}

// openTogether has both processes open path at once and counts the failures.
func openTogether(t *testing.T, openers [2]opener, path string) (failed int, last string) {
	t.Helper()
	for _, o := range openers {
		if _, err := fmt.Fprintln(o.in, path); err != nil {
			t.Fatal(err)
		}
	}
	for _, o := range openers {
		if !o.out.Scan() {
			t.Fatalf("opener process ended early: %v", o.out.Err())
		}
		if got := o.out.Text(); got != "ok" {
			failed, last = failed+1, got
		}
	}
	return failed, last
}

// A first start and a --scrape-once run can open a file that is not in WAL
// mode yet at the same moment: a new one, or a restored backup.
func TestTwoProcessesCanOpenTheSameDatabaseAtOnce(t *testing.T) {
	const rounds = 100
	source := newDB(t)
	openers := [2]opener{startOpener(t), startOpener(t)}
	for name, prepare := range map[string]func(*testing.T, string){
		"new file":         func(*testing.T, string) {},
		"VACUUM INTO copy": func(t *testing.T, path string) { mustExec(t, source, `VACUUM INTO ?`, path) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			failed, last := 0, ""
			for i := range rounds {
				path := filepath.Join(dir, fmt.Sprintf("%d.db", i))
				prepare(t, path)
				if n, msg := openTogether(t, openers, path); n > 0 {
					failed, last = failed+n, msg
				}
			}
			if failed > 0 {
				t.Errorf("%d of %d opens failed, the last with: %s", failed, 2*rounds, last)
			}
		})
	}
}

// rollbackDB makes a database that is not in WAL mode yet.
func rollbackDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE t (x)`)
	return path, db
}

func TestOpenGivesUpOnALockThatIsNotReleased(t *testing.T) {
	// SQLite reports the first lock at once and waits itself for the second.
	for _, begin := range []string{"BEGIN IMMEDIATE", "BEGIN EXCLUSIVE"} {
		t.Run(begin, func(t *testing.T) {
			t.Parallel()
			path, holder := rollbackDB(t)
			mustExec(t, holder, begin)
			start := time.Now()
			_, err := OpenSQLite(context.Background(), path)
			if !isLocked(err) {
				t.Fatalf("err = %v, want a locked database", err)
			}
			if took := time.Since(start); took < busyTimeout || took > 2*busyTimeout {
				t.Errorf("gave up after %s, want about %s", took, busyTimeout)
			}
		})
	}
}

func TestOpenStopsWaitingWhenTheContextEnds(t *testing.T) {
	path, holder := rollbackDB(t)
	mustExec(t, holder, "BEGIN IMMEDIATE")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := OpenSQLite(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("stopped after %s", took)
	}
}

// Waiting cannot help these, so they fail at once.
func TestOpenDoesNotWaitForAnUnusableFile(t *testing.T) {
	garbage := filepath.Join(t.TempDir(), "x.db")
	if err := os.WriteFile(garbage, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	readOnlyFile, _ := rollbackDB(t)
	readOnlyDir, _ := rollbackDB(t)
	chmod(t, readOnlyFile, 0o400)
	chmod(t, filepath.Dir(readOnlyDir), 0o500)

	for name, path := range map[string]string{"not a database": garbage, "read-only file": readOnlyFile, "read-only folder": readOnlyDir} {
		t.Run(name, func(t *testing.T) {
			if name != "not a database" && os.Getuid() == 0 {
				t.Skip("root ignores file permissions")
			}
			start := time.Now()
			db, err := OpenSQLite(context.Background(), path)
			if err == nil {
				db.Close()
				t.Fatal("opened")
			}
			t.Log(err)
			if took := time.Since(start); took > time.Second {
				t.Errorf("failed after %s, want at once", took)
			}
		})
	}
}

// chmod changes the mode of path for the rest of the test.
func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, info.Mode().Perm()) })
}
