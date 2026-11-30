// Package runner launches the detached per-task process (`foreman __run owner/repo#N`)
// and checks whether one is still alive, and launches the detached learner
// (`foreman __learn owner/repo#N`). There is no daemon.
package runner

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/brymartinez/foreman/internal/logs"
	"github.com/brymartinez/foreman/internal/task"
)

// RunCommand is the hidden CLI verb the runner process executes.
const RunCommand = "__run"

// LaunchEnv carries the launch claim's token from Spawn to the runner.
const LaunchEnv = "FOREMAN_LAUNCH"

// LearnCommand is the hidden CLI verb the learner process executes.
const LearnCommand = "__learn"

// LearningLog is the file in LogDir every learner appends to.
const LearningLog = "learning.log"

type Processes struct {
	LogDir string
	// StopWait is how long Stop waits for the runner to exit; zero means 30 seconds.
	StopWait time.Duration
}

func (p Processes) logPath(key task.Key) string {
	if key.Source == task.Local {
		return filepath.Join(p.LogDir, fmt.Sprintf("%s-local-%s.log", strings.ReplaceAll(string(key.Repo), "/", "-"), key.ExternalID))
	}
	return filepath.Join(p.LogDir, fmt.Sprintf("%s-%d.log", strings.ReplaceAll(string(key.Repo), "/", "-"), key.Number))
}

func (p Processes) lockPath(pid int) string {
	return filepath.Join(p.LogDir, fmt.Sprintf(".runner-%d.lock", pid))
}

// Spawn starts the runner in its own session so closing the terminal does not kill it.
// Its stdout and stderr go to an append-only log per task; the runner timestamps its own lines.
func (p Processes) Spawn(key task.Key, token string) (int, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(p.LogDir, 0o755); err != nil {
		return 0, "", err
	}
	logPath := p.logPath(key)
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, "", err
	}
	defer log.Close()
	lock, err := os.CreateTemp(p.LogDir, ".runner-*.lock")
	if err != nil {
		return 0, "", err
	}
	defer lock.Close()
	defer os.Remove(lock.Name())
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return 0, "", err
	}
	// Before the fork, so a launcher that dies after it leaves a runner Launched finds.
	if _, err := lock.WriteString(token); err != nil {
		return 0, "", err
	}
	cmd := exec.Command(exe, RunCommand, keyArg(key))
	cmd.Env = append(os.Environ(), LaunchEnv+"="+token)
	// The log must be the file itself. Any other writer makes this process copy
	// the output through a pipe, and the runner dies once this process exits.
	cmd.Stdout, cmd.Stderr = log, log
	// The runner inherits this locked descriptor and holds it until it exits.
	cmd.ExtraFiles = []*os.File{lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, "", err
	}
	pid := cmd.Process.Pid
	if err := os.Rename(lock.Name(), p.lockPath(pid)); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Process.Release()
		return 0, "", err
	}
	return pid, logPath, cmd.Process.Release()
}

// SpawnLearn starts the learner for key in its own session and returns without
// waiting. Learners need no lock file: the knowledge store's repository lock keeps
// them from overlapping, and nothing stops one. All of them append to LearningLog.
func (p Processes) SpawnLearn(key task.Key) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(p.LogDir, 0o755); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(p.LogDir, LearningLog), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(exe, LearnCommand, keyArg(key))
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Wait in the background so a dashboard that lives on does not collect zombies.
	go cmd.Wait()
	return nil
}

func keyArg(key task.Key) string {
	if key.Source == task.Local {
		return fmt.Sprintf("%s#local:%s", key.Repo, key.ExternalID)
	}
	return fmt.Sprintf("%s#%d", key.Repo, key.Number)
}

// Alive reports whether pid is a running foreman runner. The inherited lock
// distinguishes it from an unrelated process that later reuses the pid.
func (p Processes) Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && err != syscall.EPERM {
		return false
	}
	lock, err := os.OpenFile(p.lockPath(pid), os.O_RDWR, 0)
	if err == nil {
		defer lock.Close()
		return syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == syscall.EWOULDBLOCK
	}
	if !os.IsNotExist(err) {
		return false
	}
	// A runner launched before lock files were introduced still needs the old check.
	out, err := exec.Command("ps", "-p", fmt.Sprint(pid), "-o", "command=").Output()
	return err == nil && bytes.Contains(out, []byte(" "+RunCommand+" "))
}

// Launched reports a live runner that was spawned with token, whether or not it has
// taken its task yet. Spawn writes the token into the lock file before it forks, and
// the runner holds that lock until it exits, so a launcher that died between the fork
// and recording the runner's pid left a runner this still finds. Runners from older
// builds have empty lock files and are not found; the token still fences them.
func (p Processes) Launched(token string) bool {
	if token == "" {
		return false
	}
	// The temporary name is covered too: a launcher killed before the rename leaves it.
	entries, err := os.ReadDir(p.LogDir)
	if err != nil {
		return !os.IsNotExist(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, ".runner-") || !strings.HasSuffix(name, ".lock") {
			continue
		}
		path := filepath.Join(p.LogDir, name)
		if raw, err := os.ReadFile(path); err == nil && string(raw) == token && locked(path) {
			return true
		}
	}
	return false
}

// locked reports a lock file some process holds.
func locked(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == syscall.EWOULDBLOCK
}

// Stop sends the runner SIGTERM, which cancels its context and so stops the agent's
// process group. It notes the request in the task log, then waits for the
// runner to exit. false means it is still running when the wait ends.
func (p Processes) Stop(key task.Key, pid int) (bool, error) {
	if !p.Alive(pid) {
		return true, nil
	}
	if f, err := os.OpenFile(p.logPath(key), os.O_WRONLY|os.O_APPEND, 0); err == nil {
		fmt.Fprintf(&logs.Writer{W: f}, "foreman: cancel requested; stopping runner %d\n", pid)
		f.Close()
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if err == syscall.ESRCH {
			return true, nil
		}
		return false, err
	}
	wait := p.StopWait
	if wait == 0 {
		wait = 30 * time.Second
	}
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if !p.Alive(pid) {
			return true, nil
		}
	}
	return !p.Alive(pid), nil
}
