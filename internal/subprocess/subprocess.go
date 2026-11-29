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
