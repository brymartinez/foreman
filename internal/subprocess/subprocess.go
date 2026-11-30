// Package subprocess runs the commands whose output Foreman captures, so that a
// cancelled or timed-out command always returns.
package subprocess

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// WaitDelay bounds the wait for a command that ignores SIGTERM, and for the output
// of a child it left behind, such as an ssh connection that holds the pipe open.
var WaitDelay = 5 * time.Second

// Command is exec.CommandContext for a captured command. Cancelling sends SIGTERM,
// so git can remove what it half made, and kills the command after WaitDelay.
func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = WaitDelay
	return cmd
}

// Run runs cmd. A command that succeeded while a child it left behind still held its
// output has succeeded.
func Run(cmd *exec.Cmd) error {
	if err := cmd.Run(); !errors.Is(err, exec.ErrWaitDelay) {
		return err
	}
	return nil
}

// Group is Command for a command whose children must stop with it. It runs in a new
// session, so a signal reaches all of them and none can wait on the terminal.
func Group(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := Command(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); !groupGone(err) {
			return err
		}
		return nil
	}
	return cmd
}

// RunGroup runs a Group command. When it fails or is cancelled it returns only after
// its children have exited, or have been killed after another WaitDelay.
func RunGroup(cmd *exec.Cmd) error {
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		return nil
	}
	if err == nil || cmd.Process == nil {
		return err
	}
	group := -cmd.Process.Pid
	_ = syscall.Kill(group, syscall.SIGTERM)
	for deadline := time.Now().Add(cmd.WaitDelay); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if groupGone(syscall.Kill(group, 0)) {
			return err
		}
	}
	for range 100 {
		if groupGone(syscall.Kill(group, syscall.SIGKILL)) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// groupGone also takes EPERM, which macOS returns for a group of only zombies. Every
// member is this user's own, so it never means a live process.
func groupGone(err error) bool {
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM)
}
