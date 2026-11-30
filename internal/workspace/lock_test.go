package workspace

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/config"
	"github.com/brymartinez/foreman/internal/db"
	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/localissues"
	"github.com/brymartinez/foreman/internal/store"
)

const publishTestLock = "publish:test"

func workspaceLockDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func startWorkspaceLockProcess(t *testing.T, path, mode string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkspaceLockProcess$")
	cmd.Env = append(os.Environ(), "FOREMAN_WORKSPACE_LOCK_HELPER="+mode, "FOREMAN_WORKSPACE_LOCK_DB="+path)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	defer writer.Close()
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	_ = writer.Close()
	if err := out.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(out)
	if !lines.Scan() || lines.Text() != "ready" {
		t.Fatalf("%s helper: got %q (%v)", mode, lines.Text(), lines.Err())
	}
	return cmd
}

func TestWorkspaceLockProcess(t *testing.T) {
	mode := os.Getenv("FOREMAN_WORKSPACE_LOCK_HELPER")
	if mode == "" {
		return
	}
	var releases []func()
	if mode != "unrelated" {
		d := workspaceLockDB(t, os.Getenv("FOREMAN_WORKSPACE_LOCK_DB"))
		for _, name := range []string{publishTestLock, MoveLock} {
			if mode == "legacy" {
				if _, err := d.Exec("INSERT INTO locks VALUES (?, ?, ?, ?)", name, os.Getpid(), "legacy", ""); err != nil {
					t.Fatal(err)
				}
			} else {
				s := Sync{DB: d}
				release, err := s.lock(context.Background(), name)
				if err != nil {
					t.Fatal(err)
				}
				releases = append(releases, release)
			}
		}
	}
	fmt.Println("ready")
	bufio.NewScanner(os.Stdin).Scan()
	for _, release := range releases {
		release()
	}
}

func killWorkspaceLockProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("owner exited without being killed")
	}
}

func TestIssue116ReusedPID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	d := workspaceLockDB(t, path)
	owner := startWorkspaceLockProcess(t, path, "owner")
	killWorkspaceLockProcess(t, owner)
	unrelated := startWorkspaceLockProcess(t, path, "unrelated")
	if pid := unrelated.Process.Pid; pid == owner.Process.Pid || !pidAlive(pid) {
		t.Fatalf("need a different live PID, got %d", pid)
	}
	if _, err := d.Exec("UPDATE locks SET pid = ?", unrelated.Process.Pid); err != nil {
		t.Fatal(err)
	}

	if running, err := MoveRunning(d); running || err != nil {
		t.Errorf("abandoned move: running=%v err=%v", running, err)
	}
	if err := Gate(d, config.Storage{}); err != nil {
		t.Errorf("gate refused abandoned move: %v", err)
	}
	s := Sync{DB: d, LockWait: 50 * time.Millisecond}
	unlock, err := s.lock(context.Background(), publishTestLock)
	if err != nil {
		t.Errorf("abandoned publish could not be taken over: %v", err)
	} else {
		unlock()
	}

	storage := config.Storage{Backend: config.BackendObsidian}
	s.Backend = &Memory{}
	s.Issues = localissues.Store{DB: d}
	s.Knowledge = knowledge.SQLStore{DB: d}
	s.Tasks = store.SQLite{DB: d}
	m := Move{Sync: &s, Storage: storage}
	if _, err := m.Run(context.Background()); err != nil {
		t.Fatalf("abandoned move could not be taken over: %v", err)
	}
	if err := Gate(d, config.Storage{}); err == nil || !strings.Contains(err.Error(), "already moved") {
		t.Fatalf("gate ignored cutover marker: %v", err)
	}
	if result, err := m.Run(context.Background()); err != nil || !result.AlreadyMoved {
		t.Fatalf("repeat move: result=%+v err=%v", result, err)
	}
}

func TestLegacyWorkspaceLockExcludesLiveOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	d := workspaceLockDB(t, path)
	legacy := startWorkspaceLockProcess(t, path, "legacy")
	s := Sync{DB: d, LockWait: 50 * time.Millisecond}
	for _, name := range []string{publishTestLock, MoveLock} {
		if unlock, err := s.lock(context.Background(), name); err == nil || !strings.Contains(err.Error(), "still running") {
			if unlock != nil {
				unlock()
			}
			t.Fatalf("legacy lock %q did not exclude: %v", name, err)
		}
	}
	if running, err := MoveRunning(d); !running || err != nil {
		t.Fatalf("live legacy move: running=%v err=%v", running, err)
	}
	killWorkspaceLockProcess(t, legacy)
	if running, err := MoveRunning(d); running || err != nil {
		t.Fatalf("dead legacy move: running=%v err=%v", running, err)
	}
	for _, name := range []string{publishTestLock, MoveLock} {
		unlock, err := s.lock(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		var pid int
		var token string
		err = d.QueryRow("SELECT pid, token FROM locks WHERE name = ?", name).Scan(&pid, &token)
		unlock()
		if err != nil || !pidAlive(pid) {
			t.Fatalf("old publisher would bypass new lock %q: pid=%d err=%v", name, pid, err)
		}
		if !strings.HasPrefix(token, "flock:") {
			t.Errorf("new lock %q has legacy token %q", name, token)
		}
	}
}

func TestMoveGateIgnoresConcurrentProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	d := workspaceLockDB(t, path)
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := canonical + ".locks"
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(dir, fmt.Sprintf("%x.lock", sha256.Sum256([]byte("workspace:"+MoveLock)))))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("INSERT INTO locks VALUES (?, ?, ?, ?)", MoveLock, os.Getpid(), "flock:abandoned", ""); err != nil {
		t.Fatal(err)
	}
	if running, err := MoveRunning(d); running || err != nil {
		t.Fatalf("concurrent move probe: running=%v err=%v", running, err)
	}
}

func TestWorkspaceLockCancellationAndWriteFailureRelease(t *testing.T) {
	d := workspaceLockDB(t, filepath.Join(t.TempDir(), "state.db"))
	s := Sync{DB: d, LockWait: 100 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if release, err := s.lock(ctx, publishTestLock); !errors.Is(err, context.Canceled) {
		if release != nil {
			release()
		}
		t.Errorf("canceled acquisition returned %v", err)
	}
	if _, err := d.Exec(`CREATE TRIGGER reject_lock BEFORE INSERT ON locks
		BEGIN SELECT RAISE(ABORT, 'reject lock'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.lock(context.Background(), publishTestLock); err == nil || !strings.Contains(err.Error(), "reject lock") {
		t.Fatalf("missing write failure: %v", err)
	}
	if _, err := d.Exec("DROP TRIGGER reject_lock"); err != nil {
		t.Fatal(err)
	}
	release, err := s.lock(context.Background(), publishTestLock)
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	var rows int
	if err := d.QueryRow("SELECT count(*) FROM locks").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("lock records remaining: rows=%d err=%v", rows, err)
	}
}
