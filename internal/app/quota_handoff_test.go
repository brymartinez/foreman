package app

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func TestImplementationPausesAndResumesSameSessionAfterReset(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	clock := now
	f.app.Now = func() time.Time { return clock }
	reset := clock.Add(time.Hour)
	key := started(t, f, startReq(t))
	postedPlan(f, f.store.recs[key])
	f.claude.turn = prTurn("s1")
	f.claude.err = &agent.QuotaError{Agent: task.Claude, ResetAt: reset}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Paused || rec.LastOutcome.QuotaPause == nil ||
		!rec.LastOutcome.QuotaPause.RetryAt.Equal(reset) || rec.LastOutcome.QuotaPause.Stage != task.Implementing ||
		rec.Delegation.Implementer.ID != "s1" || f.codex.starts != 0 {
		t.Fatalf("state=%s outcome=%+v implementer=%+v", rec.State, rec.LastOutcome, rec.Delegation.Implementer)
	}
	spawned := len(f.runners.spawned)
	if active, warnings, err := f.app.Status(ctx); err != nil || len(warnings) != 0 || len(active) != 1 ||
		active[0].State != task.Paused || len(f.runners.spawned) != spawned {
		t.Fatalf("status before reset: tasks=%v warnings=%v err=%v launches=%d", active, warnings, err, len(f.runners.spawned))
	}
	if len(f.notes.alerts) != 1 || f.notes.alerts[0].PreviousState != task.Implementing || !f.notes.alerts[0].RetryAt.Equal(reset) {
		t.Fatalf("expected one quota alert with the implementation phase and retry time, got %+v", f.notes.alerts)
	}

	clock = reset
	if _, warnings, err := f.app.Status(ctx); err != nil || len(warnings) != 0 || len(f.runners.spawned) != spawned+1 {
		t.Fatalf("status after reset: warnings=%v err=%v launches=%d", warnings, err, len(f.runners.spawned))
	}
	f.claude.err = nil
	f.claude.turn = prTurn("s1")
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := f.store.recs[key]; got.State != task.WaitingForCI || f.claude.starts != 1 ||
		len(f.claude.resumed) != 1 || !strings.HasPrefix(f.claude.resumed[0], "s1: ") {
		t.Fatalf("state=%s Claude starts=%d resumes=%d", got.State, f.claude.starts, len(f.claude.resumed))
	}
}

func TestAdversarialQuotaPausesReviewWithoutWaivingIt(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	clock := now
	f.app.Now = func() time.Time { return clock }
	key := started(t, f, startReq(t))
	f.claude.turn = prTurn("s1")
	f.codex.reviewErr = &agent.QuotaError{Agent: task.Codex}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Paused || rec.LastOutcome.QuotaPause == nil ||
		!rec.LastOutcome.QuotaPause.RetryAt.Equal(clock.Add(quotaRetryDelay)) ||
		rec.Delegation.Action.Kind != task.AdversarialAction || rec.LatestCompeting() != nil {
		t.Fatalf("state=%s outcome=%+v action=%+v reviews=%+v", rec.State, rec.LastOutcome, rec.Delegation.Action, rec.Reviews)
	}
	clock = clock.Add(quotaRetryDelay)
	refresh(t, f)
	f.codex.reviewErr = nil
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := f.store.recs[key]; got.State != task.WaitingForCI || got.LatestCompeting() == nil ||
		got.LatestCompeting().Reviewer != task.Codex || len(f.codex.reviewed) != 2 || len(f.claude.reviewed) != 1 {
		t.Fatalf("state=%s reviews=%+v Claude reviewed=%d Codex reviewed=%d", got.State, got.Reviews, len(f.claude.reviewed), len(f.codex.reviewed))
	}
}

func TestManualQuotaRetryBeforeResetKeepsPendingAction(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := started(t, f, startReq(t))
	postedPlan(f, f.store.recs[key])
	f.claude.turn = prTurn("s1")
	f.claude.err = &agent.QuotaError{Agent: task.Claude, ResetAt: now.Add(time.Hour)}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	paused := f.store.recs[key]
	actionID := paused.Delegation.Action.ID
	spawned := len(f.runners.spawned)

	f.app.ReplyToPRFeedback = false
	rec, err := f.app.Resume(ctx, key)
	if err != nil {
		t.Fatalf("manual quota retry before reset: %v", err)
	}
	if rec.State != task.Implementing || len(f.runners.spawned) != spawned+1 ||
		rec.Delegation.Action.ID != actionID || rec.Delegation.Implementer.ID != "s1" {
		t.Fatalf("state=%s launches=%d action=%+v implementer=%+v", rec.State, len(f.runners.spawned), rec.Delegation.Action, rec.Delegation.Implementer)
	}
}

func TestConflictRepairPausesWithItsAttemptStillPending(t *testing.T) {
	f := newFixture()
	key := repairing(t, f)
	f.claude.err = &agent.QuotaError{Agent: task.Claude}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.Paused || !got.Delegation.ConflictPending || len(got.Delegation.ConflictAttempts) != 1 {
		t.Fatalf("state=%s pending=%v attempts=%d", got.State, got.Delegation.ConflictPending, len(got.Delegation.ConflictAttempts))
	}
}

func TestQuotaRetryWaitsForAnOpenIssueAndAnAvailableSlot(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	clock := now
	f.app.Now = func() time.Time { return clock }
	f.app.MaxConcurrent = 1
	key := started(t, f, startReq(t))
	f.claude.err = &agent.QuotaError{Agent: task.Claude}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Paused || rec.LastOutcome.QuotaPause == nil || rec.Delegation.Action.Started {
		t.Fatalf("new planning call without a session did not pause for retry: %+v", rec)
	}
	clock = rec.LastOutcome.QuotaPause.RetryAt
	spawned := len(f.runners.spawned)

	f.gh.issue.State = "closed"
	refresh(t, f)
	if len(f.runners.spawned) != spawned {
		t.Fatal("relaunched work for a closed issue")
	}

	f.gh.issue.State = "open"
	other := task.Key{Repo: rec.Repo, Number: 1}
	slot, err := f.app.ReserveSlot(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Release()
	_, warnings, err := f.app.Status(ctx)
	if err != nil || len(warnings) != 0 || len(f.runners.spawned) != spawned {
		t.Fatalf("status without a slot: warnings=%v err=%v launches=%d", warnings, err, len(f.runners.spawned))
	}
	slot.Release()
	_, warnings, err = f.app.Status(ctx)
	if err != nil || len(warnings) != 0 || len(f.runners.spawned) != spawned+1 {
		t.Fatalf("status with a slot: warnings=%v err=%v launches=%d", warnings, err, len(f.runners.spawned))
	}
}
