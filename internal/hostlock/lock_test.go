package hostlock

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/db"
)

func take(t *testing.T, dir Dir, name string) *os.File {
	t.Helper()
	f, err := dir.Try(name)
	if err != nil || f == nil {
		t.Fatalf("take %q: file=%v err=%v", name, f, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func retake(t *testing.T, dir Dir, name string) *os.File {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		f, err := dir.Try(name)
		if err != nil {
			t.Fatal(err)
		}
		if f != nil {
			t.Cleanup(func() { _ = f.Close() })
			return f
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q remained locked after release", name)
		}
		runtime.Gosched()
	}
}

func TestIndependentOpensKeepOneOwnerAndTwoNames(t *testing.T) {
	dir := Dir(t.TempDir())
	first := take(t, dir, "first")
	probe := make(chan error, 1)
	go func() {
		f, err := dir.Try("first")
		if f != nil {
			_ = f.Close()
			err = fmt.Errorf("independent opener acquired a held name")
		}
		probe <- err
	}()
	if err := <-probe; err != nil {
		t.Fatal(err)
	}
	second := take(t, dir, "second")
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if f, err := dir.Try("first"); f != nil || err != nil {
		t.Fatalf("first lock lost: file=%v err=%v", f, err)
	}
	info, err := first.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := retake(t, dir, "first").Stat()
	if err != nil || !os.SameFile(info, reopened) {
		t.Fatalf("named file changed: %v", err)
	}
}

func TestIndependentOpensShareProbesButExcludeOwners(t *testing.T) {
	dir := Dir(t.TempDir())
	file := take(t, dir, "name")
	if held, err := dir.Held("name"); !held || err != nil {
		t.Fatalf("exclusive owner: held=%v err=%v", held, err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	file = retake(t, dir, "name")
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	if held, err := dir.Held("name"); held || err != nil {
		t.Fatalf("another probe: held=%v err=%v", held, err)
	}
}

func TestWorkspaceLockDirectoryUsesCanonicalDatabase(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "shared.db")
	open := func(path string) Dir {
		t.Helper()
		d, err := db.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		dir, err := ForDB(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	original := open(path)
	for _, name := range []string{"one.db", "two.db"} {
		if err := os.Symlink(path, filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
	}
	take(t, open(filepath.Join(base, "one.db")), "same")
	alias := open(filepath.Join(base, "two.db"))
	if alias != original {
		t.Fatalf("alias %q differs from canonical %q", alias, original)
	}
	if f, err := alias.Try("same"); f != nil || err != nil {
		t.Fatalf("alias bypassed lock: file=%v err=%v", f, err)
	}
	take(t, open(filepath.Join(base, "other.db")), "same")
}

func TestLockIsNotInheritedByAnExecedChild(t *testing.T) {
	dir := Dir(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHostLockProcess$")
	cmd.Env = append(os.Environ(), "FOREMAN_HOSTLOCK_HELPER=owner", "FOREMAN_HOSTLOCK_DIR="+string(dir))
	cmd.Stderr = os.Stderr
	// Keep the pipe open across Wait to continue talking to the execed child.
	output, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	// Stdin also needs to outlive cmd.Wait.
	input, childInput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer childInput.Close()
	cmd.Stdin, cmd.Stdout = input, writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = input.Close()
	_ = writer.Close()
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if err := output.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(output)
	read := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("child acknowledgment: got %q (%v), want %q", lines.Text(), lines.Err(), want)
		}
	}
	read("ready")
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("owner exited without being killed")
	}
	if _, err := fmt.Fprintln(childInput, "check"); err != nil {
		t.Fatal(err)
	}
	read("alive")
	retake(t, dir, "parent")
}

func TestHostLockProcess(t *testing.T) {
	switch os.Getenv("FOREMAN_HOSTLOCK_HELPER") {
	case "owner":
		dir := Dir(os.Getenv("FOREMAN_HOSTLOCK_DIR"))
		take(t, dir, "parent")
		cmd := exec.Command(os.Args[0], "-test.run=^TestHostLockProcess$")
		cmd.Env = append(os.Environ(), "FOREMAN_HOSTLOCK_HELPER=child")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	case "child":
		fmt.Println("ready")
		scan := bufio.NewScanner(os.Stdin)
		if scan.Scan() && scan.Text() == "check" {
			fmt.Println("alive")
			scan.Scan()
		}
	}
}
