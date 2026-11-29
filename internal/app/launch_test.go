package app

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

// holdSpawn makes the next spawn wait at the moment it would start a runner. It
// returns once launch is held there; call the returned func to let it go on.
func holdSpawn(t *testing.T, f fixture, launch func() (*task.Record, error)) (resume func() error) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	f.runners.entered, f.runners.release = entered, release
	done := make(chan error, 1)
	go func() {
		_, err := launch()
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("the first launch ended before it spawned: %v", err)
	}
	return func() error {
		close(release)
		return <-done
	}
}

// deadPID is the PID of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestASecondStartWhileTheFirstIsSpawningIsRefusedAndOneRunnerStarts(t *testing.T) {
	f := newFixture()
	req := startReq(t)
	resume := holdSpawn(t, f, func() (*task.Record, error) { return f.app.Start(context.Background(), req) })
	key := task.Key{Repo: "testorg/example", Number: 825}
	claim := f.store.recs[key].Delegation.Launch
	if claim == nil || claim.Token == "" || claim.PID != os.Getpid() {
		t.Fatalf("the first start spawned without a launch claim: %+v", claim)
	}

	_, err := f.app.Start(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "already starting") {
		t.Fatalf("second start err = %v", err)
	}
	if got := f.store.recs[key].Delegation.Launch; got == nil || *got != *claim {
		t.Fatalf("the second start changed the claim: %+v, want %+v", got, claim)
	}
	if err := resume(); err != nil {
		t.Fatal(err)
	}

	if len(f.runners.spawned) != 1 || f.runners.tokens[0] != claim.Token {
		t.Fatalf("spawned %d runners with tokens %q", len(f.runners.spawned), f.runners.tokens)
	}
	d := f.store.recs[key].Delegation
	if d.RunnerPID != 4242 || d.Launch == nil || d.Launch.Token != claim.Token {
		t.Fatalf("the first launch lost its runner: pid %d, claim %+v", d.RunnerPID, d.Launch)
	}
	if err := f.app.RunTask(context.Background(), key, 4242, claim.Token, io.Discard); err != nil {
		t.Fatalf("the spawned runner could not take the task: %v", err)
	}
}

func TestAStartWhileAResumeIsSpawningIsRefused(t *testing.T) {
	f := newFixture()
	key := waiting(t, f)
	spawned := len(f.runners.spawned)
	resume := holdSpawn(t, f, func() (*task.Record, error) { return f.app.Resume(context.Background(), key) })
	claim := f.store.recs[key].Delegation.Launch
	if claim == nil {
		t.Fatal("the resume spawned without a launch claim")
	}

	if _, err := f.app.Start(context.Background(), startReq(t)); err == nil || !strings.Contains(err.Error(), "already starting") {
		t.Fatalf("start err = %v", err)
	}
	if err := resume(); err != nil {
		t.Fatal(err)
	}
	if got := len(f.runners.spawned) - spawned; got != 1 {
		t.Fatalf("spawned %d runners", got)
	}
	if d := f.store.recs[key].Delegation; d.Launch == nil || d.Launch.Token != claim.Token || d.RunnerPID != 4242 {
		t.Fatalf("the resume lost its runner: pid %d, claim %+v", d.RunnerPID, d.Launch)
	}
}

func TestARunnerWithoutTheLaunchTokenDoesNotTakeTheTask(t *testing.T) {
	for _, tc := range []struct{ name, token string }{
		{"another launch's token", "other"},
		{"no token", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			rec, err := f.app.Start(context.Background(), startReq(t))
			if err != nil {
				t.Fatal(err)
			}
			before := *f.store.recs[rec.Key].Delegation

			err = f.app.RunTask(context.Background(), rec.Key, 4243, tc.token, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "launch") {
				t.Fatalf("err = %v", err)
			}
			d := f.store.recs[rec.Key].Delegation
			if d.RunnerPID != before.RunnerPID || d.Launch != before.Launch || f.store.recs[rec.Key].State != task.Planning {
				t.Fatalf("the refused runner changed the task: pid %d, claim %+v", d.RunnerPID, d.Launch)
			}
			if f.claude.starts != 0 {
				t.Fatalf("the refused runner ran the agent %d times", f.claude.starts)
			}
		})
	}
}

func TestTheRunnerWithTheLaunchTokenTakesTheTaskOver(t *testing.T) {
	f := newFixture()
	rec, err := f.app.Start(context.Background(), startReq(t))
	if err != nil {
		t.Fatal(err)
	}
	var took *task.Delegation
	f.claude.during = func() {
		d := *f.store.recs[rec.Key].Delegation
		took = &d
	}
	if err := f.app.RunTask(context.Background(), rec.Key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	if took == nil || took.Launch != nil || took.RunnerPID != 4242 {
		t.Fatalf("while running: %+v", took)
	}
}

func TestAFailedSpawnReleasesTheClaimSoTheTaskCanStartAgain(t *testing.T) {
	f := newFixture()
	f.runners.spawnErr = errors.New("fork: resource unavailable")
	rec, err := f.app.Start(context.Background(), startReq(t))
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != task.Failed || rec.Delegation.Launch != nil {
		t.Fatalf("state %s, claim %+v", rec.State, rec.Delegation.Launch)
	}
	f.runners.spawnErr = nil
	if _, err := f.app.Start(context.Background(), startReq(t)); err != nil {
		t.Fatalf("restart: %v", err)
	}
}

func TestAClaimItsLauncherLeftBehindIsReplacedByTheNextStart(t *testing.T) {
	f := newFixture()
	rec, err := f.app.Start(context.Background(), startReq(t))
	if err != nil {
		t.Fatal(err)
	}
	// The launcher died before it spawned: no runner was recorded.
	old := "stale"
	f.store.recs[rec.Key].Delegation.Launch = &task.Launch{Token: old, PID: deadPID(t), Since: now}
	f.store.recs[rec.Key].Delegation.RunnerPID = 0

	if _, err := f.app.Start(context.Background(), startReq(t)); err != nil {
		t.Fatalf("a dead launcher's claim still blocks: %v", err)
	}
	claim := f.store.recs[rec.Key].Delegation.Launch
	if claim == nil || claim.Token == old || len(f.runners.tokens) != 2 || claim.Token != f.runners.tokens[1] {
		t.Fatalf("claim = %+v", claim)
	}
	if err := f.app.RunTask(context.Background(), rec.Key, 4243, old, io.Discard); err == nil {
		t.Fatal("a runner of the replaced launch took the task")
	}
}

func TestARunnerThatDiedBeforeTakingTheTaskDoesNotBlockARestartWhileTheLauncherRuns(t *testing.T) {
	f := newFixture()
	rec, err := f.app.Start(context.Background(), startReq(t))
	if err != nil {
		t.Fatal(err)
	}
	// This process, like a dashboard, outlives the launch. The runner died before it
	// took the task, and the next refresh recorded its exit.
	if d := f.store.recs[rec.Key].Delegation; d.Launch == nil || d.Launch.PID != 0 {
		t.Fatalf("the launch still holds its claim after it recorded the runner: %+v", d.Launch)
	}
	refresh(t, f)
	if got := f.store.recs[rec.Key]; got.State != task.Failed || got.Delegation.RunnerPID != 0 {
		t.Fatalf("setup: state %s pid %d", got.State, got.Delegation.RunnerPID)
	}
	if _, err := f.app.Start(context.Background(), startReq(t)); err != nil {
		t.Fatalf("restart: %v", err)
	}
}

func TestARunnerThatTakesTheTaskBeforeItsLaunchFinishesKeepsItsRecordAndLog(t *testing.T) {
	f := newFixture()
	f.claude.turn = prTurn("sid-1")
	req := startReq(t)
	resume := holdSpawn(t, f, func() (*task.Record, error) { return f.app.Start(context.Background(), req) })
	key := task.Key{Repo: "testorg/example", Number: 825}
	if err := f.app.RunTask(context.Background(), key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	ran := *f.store.recs[key]
	if err := resume(); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != ran.State || got.Delegation.RunnerPID != 0 || got.Delegation.Launch != nil {
		t.Fatalf("the launch overwrote the finished run: state %s pid %d claim %+v", got.State, got.Delegation.RunnerPID, got.Delegation.Launch)
	}
	if got.Delegation.RunnerLog == "" {
		t.Fatal("the runner log was not recorded")
	}
}

// stalledAccounts stops answering once armed reports a saved launch claim, as a
// command waiting on a dead connection does until it is cancelled.
type stalledAccounts struct {
	AccountProvider
	armed   func() bool
	entered chan struct{}
}

func (s stalledAccounts) ActiveAccount(ctx context.Context) (Account, error) {
	if !s.armed() {
		return s.AccountProvider.ActiveAccount(ctx)
	}
	close(s.entered)
	<-ctx.Done()
	return Account{}, ctx.Err()
}

func TestAStalledLaunchEndsAndRecordsWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		timeout, grace time.Duration
		leave          func(f fixture, cancel context.CancelFunc)
		why            error
	}{
		"the dashboard quits":     {time.Hour, 20 * time.Millisecond, func(f fixture, _ context.CancelFunc) { f.app.StopLaunches() }, errLaunchAtLeave},
		"a quit waits for it":     {time.Hour, 20 * time.Millisecond, func(f fixture, _ context.CancelFunc) { f.app.HurryLaunches() }, errLaunchAtLeave},
		"the caller is cancelled": {time.Hour, 20 * time.Millisecond, func(_ fixture, cancel context.CancelFunc) { cancel() }, errLaunchAtLeave},
		"nothing interrupts it":   {50 * time.Millisecond, time.Hour, func(fixture, context.CancelFunc) {}, errLaunchSlow},
	} {
		t.Run(name, func(t *testing.T) {
			timeout, grace := launchTimeout, launchGrace
			launchTimeout, launchGrace = tc.timeout, tc.grace
			defer func() { launchTimeout, launchGrace = timeout, grace }()
			f := newFixture()
			f.app.Launches = &Launches{}
			claimed := func() bool {
				for _, rec := range f.store.recs {
					if rec.Delegation != nil && rec.Delegation.Launch != nil {
						return true
					}
				}
				return false
			}
			stalled := stalledAccounts{AccountProvider: f.accts, armed: claimed, entered: make(chan struct{})}
			f.app.Accounts = stalled
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type outcome struct {
				rec *task.Record
				err error
			}
			done := make(chan outcome, 1)
			req := startReq(t)
			go func() {
				rec, err := f.app.Start(ctx, req)
				done <- outcome{rec, err}
			}()
			<-stalled.entered
			tc.leave(f, cancel)
			var got outcome
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the launch never ended")
			}
			if got.err != nil {
				t.Fatal(got.err)
			}
			d := got.rec.Delegation
			if got.rec.State != task.Failed || d.Launch != nil || len(f.runners.spawned) != 0 {
				t.Fatalf("state %s launch %+v spawned %d", got.rec.State, d.Launch, len(f.runners.spawned))
			}
			if summary := got.rec.LastOutcome.Summary; !strings.Contains(summary, tc.why.Error()) {
				t.Fatalf("summary = %q, want %q", summary, tc.why)
			}
			select {
			case <-f.app.StopLaunches():
			case <-time.After(time.Second):
				t.Fatal("the launch is still held")
			}
		})
	}
}

// watchedStore calls saved after every update that wrote a record.
type watchedStore struct {
	TaskStore
	saved func(*task.Record)
}

func (s watchedStore) Update(ctx context.Context, key task.Key, fn func(*task.Record) (*task.Record, error)) (*task.Record, error) {
	rec, err := s.TaskStore.Update(ctx, key, fn)
	if err == nil && rec != nil {
		s.saved(rec)
	}
	return rec, err
}

func TestAFinalCheckIsClaimedByTheWriteThatAsksForIt(t *testing.T) {
	for name, replies := range map[string]bool{"replies off": false, "replies on": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			key := gatedReviewed(t, f)
			f.app.ReplyToPRFeedback = replies
			saw := false
			f.app.Store = watchedStore{f.app.Store, func(rec *task.Record) {
				if rec.State != task.Implementing {
					return
				}
				saw = true
				if d := rec.Delegation; d.Launch == nil && d.RunnerPID == 0 {
					t.Errorf("saved %s with no claim and no runner", rec.State)
				}
			}}
			if _, _, err := f.app.Status(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !saw || f.store.recs[key].Delegation.RunnerPID == 0 {
				t.Fatalf("the final check did not start: %+v", f.store.recs[key])
			}
		})
	}
}

func TestQuittingBeforeAFinalCheckLeavesTheTaskForTheNextRefresh(t *testing.T) {
	for name, replies := range map[string]bool{"replies off": false, "replies on": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			key := gatedReviewed(t, f)
			f.app.ReplyToPRFeedback = replies
			spawned := len(f.runners.spawned)
			quitting := f.app
			quitting.Launches = &Launches{}
			// The quit arrives during the refresh's first write, before the hand back.
			inner, app := f.app.Store, quitting
			quitting.Store = watchedStore{inner, func(*task.Record) { app.StopLaunches() }}
			if _, _, err := quitting.Status(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := f.store.recs[key]; got.State != task.Reviewed || len(f.runners.spawned) != spawned {
				t.Fatalf("state %s, spawned %d", got.State, len(f.runners.spawned)-spawned)
			}
			if _, _, err := f.app.Status(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := f.store.recs[key]; got.State != task.Implementing || len(f.runners.spawned) != spawned+1 {
				t.Fatalf("the next refresh: state %s, spawned %d", got.State, len(f.runners.spawned)-spawned)
			}
		})
	}
}

func TestAFinalCheckLeftWithoutARunnerIsRestartedOnce(t *testing.T) {
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	for name, claim := range map[string]*task.Launch{
		"no claim":                   nil,
		"a claim whose process died": {Token: "t", PID: exited.Process.Pid},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			key := gatedReviewed(t, f)
			rec := f.store.recs[key]
			// What an earlier version saved when it quit before claiming the launch.
			handBackOrHold(rec, now)
			rec.Delegation.RunnerPID, rec.Delegation.Launch = 0, claim
			spawned := len(f.runners.spawned)
			refresh := func() {
				t.Helper()
				if _, _, err := f.app.Status(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			refresh()
			if len(f.runners.spawned) != spawned+1 {
				t.Fatalf("spawned %d, want the final check restarted", len(f.runners.spawned)-spawned)
			}
			// The new runner exits without recording anything: do not keep starting it.
			got := f.store.recs[key]
			got.Delegation.RunnerPID, got.Delegation.Launch = 0, nil
			refresh()
			if len(f.runners.spawned) != spawned+1 {
				t.Fatalf("spawned %d, want one restart", len(f.runners.spawned)-spawned)
			}
		})
	}
}

func TestAQueuedStartInANamedRepositoryIgnoresOtherLinks(t *testing.T) {
	f, unbound, triage := queuedFixture(t)
	if err := triage.Save(unbound, "Compare https://github.com/testorg/example with https://github.com/testorg/other."); err != nil {
		t.Fatal(err)
	}
	named := unbound
	named.Repo = "testorg/example"
	ws := &fakeWorkspace{pull: WorkspacePull{Queued: []WorkspaceQueued{{Key: named, Token: "ref-1"}}}}
	f.app.Workspace = ws
	if warns := f.app.refreshWorkspace(context.Background()); len(warns) != 0 {
		t.Fatal(warns)
	}
	if rec := f.store.recs[named]; rec == nil || rec.Delegation == nil || len(ws.blocked) != 0 {
		t.Fatalf("blocked %v, records %v", ws.blocked, f.store.recs)
	}
}

func TestHurryingLaunchesRefusesNothing(t *testing.T) {
	f := newFixture()
	f.app.Launches = &Launches{}
	f.app.HurryLaunches()
	f.app.HurryLaunches()
	if _, err := f.app.Start(context.Background(), startReq(t)); err != nil || len(f.runners.spawned) != 1 {
		t.Fatalf("spawned %d, err = %v", len(f.runners.spawned), err)
	}
	<-f.app.StopLaunches()
}
