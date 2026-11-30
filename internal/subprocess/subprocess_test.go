package subprocess

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func shortWait(t *testing.T) {
	t.Helper()
	was := WaitDelay
	WaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { WaitDelay = was })
}

func TestAChildHoldingTheOutputDoesNotOutlastTheDeadline(t *testing.T) {
	shortWait(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	cmd := Command(ctx, "sh", "-c", "sleep 30 & wait")
	cmd.Stdout = &out
	start := time.Now()
	if err := Run(cmd); err == nil {
		t.Fatal("a cancelled command succeeded")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("returned after %s", took)
	}
}

func TestACommandThatLeavesAChildBehindSucceeds(t *testing.T) {
	shortWait(t)
	var out bytes.Buffer
	cmd := Command(context.Background(), "sh", "-c", "echo done; sleep 30 &")
	cmd.Stdout = &out
	start := time.Now()
	if err := Run(cmd); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 10*time.Second || strings.TrimSpace(out.String()) != "done" {
		t.Fatalf("returned %q after %s", out.String(), took)
	}
}

func TestCancellingLetsACommandCleanUp(t *testing.T) {
	cleaned := filepath.Join(t.TempDir(), "cleaned")
	ready := cleaned + ".ready"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	cmd := Command(ctx, "sh", "-c", `trap 'touch "$1"; exit 1' TERM; touch "$2"; while :; do sleep 0.05; done`, "sh", cleaned, ready)
	if err := Run(cmd); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatalf("the command was not told to stop before it was killed: %v", err)
	}
}

// childScript runs an inner shell that writes its pid to file when it is up and then
// loops, started by an outer shell with the extra shell code after it.
func childScript(trap, file, after string) []string {
	inner := trap + `; echo $$ > "$1.tmp"; mv "$1.tmp" "$1"; while :; do sleep 0.05; done`
	return []string{"-c", `sh -c "$1" sh "$2" & ` + after, "sh", inner, file}
}

func readPID(t *testing.T, file string) int {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if raw, err := os.ReadFile(file); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			return pid
		}
	}
	t.Fatal("the child never started")
	return 0
}

// gone reports a process that no longer runs. An exited child whose parent has not
// reaped it yet still answers signal 0, so a zombie counts as gone.
func gone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	state := strings.TrimSpace(string(out))
	return err != nil || state == "" || strings.HasPrefix(state, "Z")
}

func TestCancellingAGroupStopsItsChildren(t *testing.T) {
	for name, trap := range map[string]string{"the child obeys SIGTERM": ":", "the child ignores SIGTERM": `trap "" TERM`} {
		t.Run(name, func(t *testing.T) {
			shortWait(t)
			file := filepath.Join(t.TempDir(), "pid")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var out bytes.Buffer
			cmd := Group(ctx, "sh", childScript(trap, file, "wait")...)
			cmd.Stdout = &out
			done := make(chan error, 1)
			start := time.Now()
			go func() { done <- RunGroup(cmd) }()
			pid := readPID(t, file)
			cancel()
			if err := <-done; err == nil {
				t.Fatal("a cancelled command succeeded")
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("returned after %s", took)
			}
			if !gone(pid) {
				t.Fatalf("the child (pid %d) is still running", pid)
			}
		})
	}
}

func TestARunWithGroupReportsTheCommandsOwnResult(t *testing.T) {
	shortWait(t)
	var out bytes.Buffer
	cmd := Group(context.Background(), "sh", "-c", "sleep 30 & echo $!")
	cmd.Stdout = &out
	err := RunGroup(cmd)
	if pid, perr := strconv.Atoi(strings.TrimSpace(out.String())); perr == nil {
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	if err != nil {
		t.Fatalf("a command that succeeded while a child held its output failed: %v", err)
	}
	if err := RunGroup(Group(context.Background(), "sh", "-c", "exit 3")); err == nil {
		t.Fatal("a failing command succeeded")
	}
	if err := RunGroup(Group(context.Background(), "/no/such/binary")); err == nil {
		t.Fatal("a missing binary succeeded")
	}
}

func TestAGroupChildStillRunningWhenItsParentFailsIsStopped(t *testing.T) {
	shortWait(t)
	file := filepath.Join(t.TempDir(), "pid")
	cmd := Group(context.Background(), "sh", childScript(":", file, `while [ ! -e "$2" ]; do sleep 0.01; done; exit 3`)...)
	err := RunGroup(cmd)
	if err == nil {
		t.Fatal("a failing command succeeded")
	}
	pid := readPID(t, file)
	if !gone(pid) {
		t.Fatalf("the child (pid %d) is still running", pid)
	}
}
