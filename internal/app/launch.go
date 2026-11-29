package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

// Launches counts the launches a process has under way, from the saved claim to the
// spawned runner. A process about to exit stops new ones and waits for these, so it
// leaves no task claimed with no runner. The zero value is ready to use, and a nil
// Launches tracks nothing.
type Launches struct {
	mu   sync.Mutex
	held int
	// leaving closes once the process wants to exit.
	leaving chan struct{}
	// idle is set once the process stops launching, and closes when nothing is held.
	idle chan struct{}
}

// errQuitting refuses a launch in a process that is about to exit.
var errQuitting = errors.New("foreman is quitting; nothing was launched")

// hold admits one launch. The caller takes it before the update that claims the
// launch and releases it once the runner is spawned.
func (l *Launches) hold() (release func(), err error) {
	if l == nil {
		return func() {}, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.idle != nil {
		return nil, errQuitting
	}
	l.held++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.held--; l.held == 0 && l.idle != nil {
			close(l.idle)
		}
	}, nil
}

func (l *Launches) stopping() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.idle != nil
}

// quitting closes once the process wants to exit. A nil Launches never does.
func (l *Launches) quitting() <-chan struct{} {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.leavingLocked()
}

func (l *Launches) leavingLocked() chan struct{} {
	if l.leaving == nil {
		l.leaving = make(chan struct{})
	}
	return l.leaving
}

func (l *Launches) leaveLocked() {
	select {
	case <-l.leavingLocked():
	default:
		close(l.leaving)
	}
}

// HurryLaunches says the process wants to exit, so a launch has only launchGrace
// left to prepare. It refuses nothing: a command already under way still finishes.
func (a App) HurryLaunches() {
	if l := a.Launches; l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.leaveLocked()
	}
}

// StopLaunches hurries those under way and refuses further launches. The channel it
// returns closes once those under way have recorded how they ended.
func (a App) StopLaunches() <-chan struct{} {
	l := a.Launches
	if l == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.idle == nil {
		l.idle = make(chan struct{})
		l.leaveLocked()
		if l.held == 0 {
			close(l.idle)
		}
	}
	return l.idle
}

// launchTimeout bounds a launch's preparation, and launchGrace what is left of it
// once the caller is cancelled or the process wants to exit.
var (
	launchTimeout = 5 * time.Minute
	launchGrace   = 30 * time.Second
)

var (
	errLaunchSlow    = errors.New("preparing the launch took too long")
	errLaunchAtLeave = errors.New("foreman was exiting and the launch was not ready")
)

// preparation is the context a launch prepares under. The claim is already saved, so
// the caller's cancellation does not end it at once: that would fail a launch that
// was about to finish. It ends after launchTimeout, or launchGrace after the caller
// is cancelled or the process stops launching, and its cause says which.
func (a App) preparation(ctx context.Context) (context.Context, func()) {
	limited, stopTimer := context.WithTimeoutCause(context.WithoutCancel(ctx), launchTimeout, errLaunchSlow)
	prepare, abandon := context.WithCancelCause(limited)
	quitting, grace := a.Launches.quitting(), launchGrace
	go func() {
		select {
		case <-ctx.Done():
		case <-quitting:
		case <-prepare.Done():
			return
		}
		select {
		case <-time.After(grace):
			abandon(errLaunchAtLeave)
		case <-prepare.Done():
		}
	}()
	return prepare, func() {
		abandon(nil)
		stopTimer()
	}
}

// launching reports a launch in progress: its launcher still runs and has not
// recorded a runner. A recorded runner holds starts off through liveRunner instead.
func launching(rec *task.Record) bool {
	d := rec.Delegation
	return d != nil && d.Launch != nil && processAlive(d.Launch.PID)
}

// claimLaunch gives cur's delegation a new launch claim held by this process and
// returns its token, which the spawned runner needs to take the task. The caller
// holds the task lock and has checked that no launch or runner is live, so a claim
// already there is one its launcher left behind.
func (a App) claimLaunch(cur *task.Record) (string, error) {
	token, err := newToken()
	if err != nil {
		return "", err
	}
	cur.Delegation.Launch = &task.Launch{Token: token, PID: os.Getpid(), Since: a.Now()}
	return token, nil
}

// ownsLaunch reports whether token is the task's launch claim.
func ownsLaunch(rec *task.Record, token string) bool {
	d := rec.Delegation
	return token != "" && d != nil && d.Launch != nil && d.Launch.Token == token
}

func newToken() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
