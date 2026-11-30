package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

type fixtureSlots struct {
	store         TaskStore
	mu            sync.Mutex
	held          map[*fixtureSlot]task.Key
	registrations int
}

type fixtureSlot struct{ slots *fixtureSlots }

func (s *fixtureSlots) Acquire(ctx context.Context, key task.Key, max int) (StartSlot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if max > 0 {
		recs, err := s.store.List(ctx)
		if err != nil {
			return nil, err
		}
		distinct := map[task.Key]bool{}
		for _, key := range s.held {
			distinct[key] = true
		}
		used := 0
		for _, r := range recs {
			if r.State.Active() || r.State == task.LegacyWorking || r.State == task.LegacyReviewing {
				used++
				delete(distinct, task.SlotKey(r.Key))
			}
		}
		if used += len(distinct); used >= max {
			return nil, fmt.Errorf("%w: %d runs are active and auto.max_concurrent is %d", ErrNoSlot, used, max)
		}
	}
	slot := &fixtureSlot{slots: s}
	if s.held == nil {
		s.held = map[*fixtureSlot]task.Key{}
	}
	s.held[slot] = task.SlotKey(key)
	s.registrations++
	return slot, nil
}

func (s *fixtureSlot) Rekey(ctx context.Context, key task.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.slots.mu.Lock()
	defer s.slots.mu.Unlock()
	s.slots.held[s] = task.SlotKey(key)
	return nil
}

func (s *fixtureSlot) Release() {
	s.slots.mu.Lock()
	defer s.slots.mu.Unlock()
	delete(s.slots.held, s)
}

type checkoutFunc struct {
	GitHubClient
	repoAt func(context.Context) (RepoInfo, error)
}

func (c checkoutFunc) RepoAt(ctx context.Context, _ string) (RepoInfo, error) { return c.repoAt(ctx) }

func TestReservationRekeysAfterCheckoutLookup(t *testing.T) {
	f := newFixture()
	slots := &fixtureSlots{store: f.store}
	f.app.Slots, f.app.MaxConcurrent = slots, 1
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	atCheckout, resolve := make(chan struct{}), make(chan struct{})
	atSpawn, spawn := make(chan struct{}), make(chan struct{})
	f.app.GitHub = checkoutFunc{f.gh, func(ctx context.Context) (RepoInfo, error) {
		close(atCheckout)
		select {
		case <-resolve:
			return f.gh.repo, nil
		case <-ctx.Done():
			return RepoInfo{}, ctx.Err()
		}
	}}
	f.runners.onSpawn = func() {
		close(atSpawn)
		select {
		case <-spawn:
		case <-ctx.Done():
		}
	}
	result := make(chan error, 1)
	req := startReq(t)
	go func() {
		_, err := f.app.Start(ctx, req)
		result <- err
	}()
	await := func(barrier <-chan struct{}, stage string) {
		t.Helper()
		select {
		case <-barrier:
		case err := <-result:
			t.Fatalf("start exited before %s: %v", stage, err)
		case <-ctx.Done():
			t.Fatalf("start never reached %s", stage)
		}
	}
	await(atCheckout, "checkout")
	other := task.Key{Repo: f.gh.repo.Repo, Number: 9}
	if slot, err := f.app.ReserveSlot(ctx, other); !errors.Is(err, ErrNoSlot) {
		if slot != nil {
			slot.Release()
		}
		t.Errorf("manual start not counted before checkout resolved: %v", err)
	}
	close(resolve)
	await(atSpawn, "spawn")
	resolved := task.Key{Repo: f.gh.repo.Repo, Number: req.Issue}
	if r := f.store.recs[resolved]; r == nil || !r.State.Active() || r.Delegation.Launch == nil {
		t.Fatal("spawn reached without a committed active claim")
	}
	for _, key := range slots.held {
		if key != resolved {
			t.Errorf("reservation key = %+v, want %+v", key, resolved)
		}
	}
	if len(slots.held) != 1 {
		t.Errorf("held %d reservations, want 1", len(slots.held))
	}
	auto := f.app
	auto.MaxConcurrent = 2
	if slot, err := auto.ReserveSlot(ctx, other); err != nil {
		t.Errorf("reservation and active task used both slots: %v", err)
	} else {
		slot.Release()
	}
	close(spawn)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("start never returned")
	}
}

func TestManualStartReleasesReservationOnEarlyExit(t *testing.T) {
	for _, name := range []string{"worktree", "cancellation", "spawn"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := newFixture()
			slots := &fixtureSlots{store: f.store}
			f.app.Slots, f.app.MaxConcurrent = slots, 1
			cause := errors.New("injected " + name + " failure")
			switch name {
			case "worktree":
				f.wt.ensureErr = cause
			case "cancellation":
				f.app.GitHub = checkoutFunc{f.gh, func(ctx context.Context) (RepoInfo, error) {
					cancel()
					return RepoInfo{}, ctx.Err()
				}}
			case "spawn":
				f.runners.spawnErr = cause
			}
			rec, err := f.app.Start(ctx, startReq(t))
			switch name {
			case "worktree":
				if !errors.Is(err, cause) {
					t.Fatalf("worktree error: %v", err)
				}
			case "cancellation":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			case "spawn":
				if err != nil || rec == nil || rec.State != task.Failed || !strings.Contains(rec.LastOutcome.Summary, cause.Error()) {
					t.Fatalf("spawn failure: rec=%+v err=%v", rec, err)
				}
			}
			if slots.registrations != 1 || len(slots.held) != 0 {
				t.Errorf("manual start: registered %d, still held %d", slots.registrations, len(slots.held))
			}
			slot, err := f.app.ReserveSlot(context.Background(), task.Key{Repo: f.gh.repo.Repo, Number: 9})
			if err != nil {
				t.Fatal(err)
			}
			slot.Release()
		})
	}
}

func TestQueuedReservationOwnedThroughRouteAndStart(t *testing.T) {
	for _, wait := range []bool{true, false} {
		t.Run(fmt.Sprintf("wait=%v", wait), func(t *testing.T) {
			ctx := context.Background()
			f, unbound, triage := queuedFixture(t)
			if err := triage.Save(unbound, "Implement in https://github.com/testorg/example."); err != nil {
				t.Fatal(err)
			}
			slots := &fixtureSlots{store: f.store}
			f.app.Slots, f.app.MaxConcurrent = slots, 1
			if wait {
				f.app.Routing = starterRouting(t)
				f.app.Quota = fakeQuota{q: map[task.Agent]Quota{task.Claude: {Status: QuotaExhausted}}}
			}
			ws := &fakeWorkspace{}
			f.app.Workspace = ws
			if warns := f.app.startQueued(ctx, []WorkspaceQueued{{Key: unbound}}); len(warns) != 0 {
				t.Fatal(warns)
			}
			if slots.registrations != 1 || len(slots.held) != 0 {
				t.Errorf("queued start: registered %d, still held %d", slots.registrations, len(slots.held))
			}
			if wait {
				if len(ws.acks) != 0 || !strings.Contains(ws.blocked[unbound], "quota exhausted") || len(f.runners.spawned) != 0 {
					t.Fatalf("route wait: acked %d, blocked %q, spawned %d", len(ws.acks), ws.blocked[unbound], len(f.runners.spawned))
				}
				slot, err := f.app.ReserveSlot(ctx, task.Key{Repo: f.gh.repo.Repo, Number: 9})
				if err != nil {
					t.Fatal(err)
				}
				slot.Release()
			} else if len(ws.acks) != 1 || len(f.runners.spawned) != 1 {
				t.Fatalf("queued start: acked %d, spawned %d", len(ws.acks), len(f.runners.spawned))
			}
		})
	}
}

type admissionFailure struct{ cause error }

func (a admissionFailure) Acquire(context.Context, task.Key, int) (StartSlot, error) {
	return nil, a.cause
}

func TestAdmissionFailureDoesNotStartOrReportFull(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	cause := errors.New("reservation storage failed")
	f.app.Slots = admissionFailure{cause}
	f.app.RoutingErr = errors.New("routing ran before admission")
	f.app.GitHub = checkoutFunc{f.gh, func(context.Context) (RepoInfo, error) {
		t.Error("checkout ran after admission failed")
		return RepoInfo{}, errors.New("checkout reached")
	}}
	req := startReq(t)
	if _, err := f.app.Start(ctx, req); !errors.Is(err, cause) || err == cause || errors.Is(err, ErrNoSlot) {
		t.Errorf("manual admission: %v", err)
	}
	key := task.Key{Repo: f.gh.repo.Repo, Number: req.Issue}
	ws := &fakeWorkspace{}
	f.app.Workspace = ws
	warns := f.app.startQueued(ctx, []WorkspaceQueued{{Key: key}})
	if len(warns) != 1 || !errors.Is(warns[0], cause) || errors.Is(warns[0], ErrNoSlot) {
		t.Errorf("queue admission: %v", warns)
	}
	if len(ws.acks) != 0 || len(ws.blocked) != 0 || len(f.wt.reqs) != 0 || len(f.runners.spawned) != 0 {
		t.Fatal("admission failure caused work or changed the queued request")
	}
}

func TestAManualStartIgnoresTheLimitAndCountsAgainstIt(t *testing.T) {
	f := newFixture()
	f.app.MaxConcurrent = 1
	ctx := context.Background()
	other := task.Key{Repo: f.gh.repo.Repo, Number: 9}
	held, err := f.app.ReserveSlot(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Start(ctx, startReq(t)); err != nil {
		t.Fatalf("a full limit refused a manual start: %v", err)
	}
	held.Release()
	if slot, err := f.app.ReserveSlot(ctx, other); !errors.Is(err, ErrNoSlot) {
		if slot != nil {
			slot.Release()
		}
		t.Fatalf("the manual start was not counted: %v", err)
	}
}
