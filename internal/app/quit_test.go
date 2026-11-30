package app

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

// cancelledStore refuses a write from a cancelled caller, as SQLite does.
type cancelledStore struct{ TaskStore }

func (s cancelledStore) Update(ctx context.Context, key task.Key, fn func(*task.Record) (*task.Record, error)) (*task.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.TaskStore.Update(ctx, key, fn)
}

// removing runs Remove the way git does: it stops when its context ends.
type removing struct {
	*fakeWorktrees
	remove func(ctx context.Context) error
}

func (r removing) Remove(ctx context.Context, req WorktreeRemoval) error {
	if err := r.remove(ctx); err != nil {
		return err
	}
	return r.fakeWorktrees.Remove(ctx, req)
}

func launchTimes(t *testing.T, timeout, grace time.Duration) {
	t.Helper()
	was, wasGrace := launchTimeout, launchGrace
	launchTimeout, launchGrace = timeout, grace
	t.Cleanup(func() { launchTimeout, launchGrace = was, wasGrace })
}

func TestAResetCancelledWhileItRemovesTheRunFinishes(t *testing.T) {
	launchTimes(t, time.Hour, time.Hour)
	f := newFixture()
	rec := failedTask(t, f, 912)
	f.app.Launches = &Launches{}
	f.app.Store = cancelledStore{f.app.Store}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.app.Worktrees = removing{f.wt, func(removal context.Context) error {
		cancel()
		select {
		case <-f.app.StopLaunches():
			t.Error("the exit did not wait for the removal")
		default:
		}
		return removal.Err()
	}}
	got, err := f.app.Reset(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reset == nil || got.Reset.Cleanup != nil || len(f.wt.removed) != 1 {
		t.Fatalf("reset %+v removed %d", got.Reset, len(f.wt.removed))
	}
	if _, err := os.Stat(rec.Delegation.RunnerLog); !os.IsNotExist(err) {
		t.Fatalf("runner log kept: %v", err)
	}
	select {
	case <-f.app.StopLaunches():
	case <-time.After(time.Second):
		t.Fatal("the reset is still held")
	}
}

func TestAResetWhoseRemovalStallsRecordsWhatIsLeft(t *testing.T) {
	launchTimes(t, time.Hour, time.Millisecond)
	f := newFixture()
	rec := failedTask(t, f, 912)
	d := *rec.Delegation
	f.app.Launches = &Launches{}
	f.app.Store = cancelledStore{f.app.Store}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.app.Worktrees = removing{f.wt, func(removal context.Context) error {
		cancel()
		select {
		case <-removal.Done():
		case <-time.After(5 * time.Second):
			t.Error("the removal has no limit")
		}
		return errors.New("signal: terminated")
	}}
	got, err := f.app.Reset(ctx, rec)
	if err == nil || !strings.Contains(err.Error(), "remove them by hand") {
		t.Fatalf("err = %v", err)
	}
	c := f.store.recs[rec.Key].Reset.Cleanup
	if got == nil || c == nil || c.Worktree != d.Worktree || c.Branch != d.Branch || c.PID != 0 || !c.Since.IsZero() {
		t.Fatalf("cleanup = %+v", c)
	}
}

func TestAResetStoppedBeforeItSavesDeletesNothing(t *testing.T) {
	for name, stop := range map[string]func(f fixture, cancel func()){
		"cancelled": func(_ fixture, cancel func()) { cancel() },
		"exiting":   func(f fixture, _ func()) { f.app.StopLaunches() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			rec := failedTask(t, f, 912)
			f.app.Launches = &Launches{}
			f.app.Store = cancelledStore{f.app.Store}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stop(f, cancel)
			if _, err := f.app.Reset(ctx, rec); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
				t.Fatalf("err = %v", err)
			}
			unchanged(t, f, rec)
			select {
			case <-f.app.StopLaunches():
			case <-time.After(time.Second):
				t.Fatal("the reset is still held")
			}
		})
	}
}

// stalledRepositories answers only once its caller gives up, as a stalled clone does.
type stalledRepositories struct {
	RepositoryManager
	entered chan struct{}
}

func (s stalledRepositories) Ensure(ctx context.Context, _ task.Repo, _ string) (RepoInfo, error) {
	close(s.entered)
	<-ctx.Done()
	return RepoInfo{}, ctx.Err()
}

func TestAStartStoppedBeforeItsClaimSavesNothing(t *testing.T) {
	f := newFixture()
	f.app.Launches = &Launches{}
	f.app.Store = cancelledStore{f.app.Store}
	s := stalledRepositories{entered: make(chan struct{})}
	f.app.Repositories = s
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	req := startReq(t)
	req.Repo, req.Dir = "testorg/example", ""
	go func() {
		_, err := f.app.Start(ctx, req)
		done <- err
	}()
	<-s.entered
	f.app.HurryLaunches()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(f.store.recs) != 0 || len(f.runners.spawned) != 0 {
		t.Fatalf("records %d spawned %d", len(f.store.recs), len(f.runners.spawned))
	}
	<-f.app.StopLaunches()
}

func TestACancelledCancelStillRecordsTheStoppedRunner(t *testing.T) {
	f := newFixture()
	rec := runningTask(t, f)
	f.app.Store = cancelledStore{f.app.Store}
	ctx, cancel := context.WithCancel(context.Background())
	f.runners.onStop = func(int) { cancel() }
	got, err := f.app.Cancel(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != task.Failed || got.LastOutcome.Status != Cancelled || got.Delegation.RunnerPID != 0 {
		t.Fatalf("state %s outcome %+v pid %d", got.State, got.LastOutcome, got.Delegation.RunnerPID)
	}
}
