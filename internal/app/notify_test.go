package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

type fakeNotifier struct {
	sent   []string
	alerts []Alert
}

func (f *fakeNotifier) Notify(a Alert) error {
	f.sent = append(f.sent, fmt.Sprintf("Foreman %s#%d: %s", a.Key.Repo, a.Key.Number, a.Label()))
	f.alerts = append(f.alerts, a)
	return nil
}

func TestNotifiesEveryTransitionThatNeedsTheDeveloper(t *testing.T) {
	const title = "Foreman testorg/example#825"
	cases := []struct {
		name string
		run  func(t *testing.T, f fixture)
		want []string
	}{
		{"review round cap escalates", func(t *testing.T, f fixture) {
			key := started(t, f, startReq(t))
			f.claude.turn = prTurn("sid-1")
			f.codex.reviews = []agent.ReviewOutcome{findings("blocking"), findings("blocking"), findings("blocking"), findings("blocking")}
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
		}, []string{title + ": Needs your decision"}},
		{"provider quota pauses the task", func(t *testing.T, f fixture) {
			key := started(t, f, startReq(t))
			f.claude.err = &agent.QuotaError{Agent: task.Claude}
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.app.Status(context.Background()); err != nil {
				t.Fatal(err)
			}
		}, []string{title + ": Paused for provider quota"}},
		{"the gate flags a PR with failed CI once", func(t *testing.T, f fixture) {
			reviewed(t, f)
			setCI(f, failingCI)
			for range 2 {
				if _, _, err := f.app.Status(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}, []string{title + ": PR checks failed"}},
		{"a dead runner is reaped", func(t *testing.T, f fixture) {
			key := started(t, f, startReq(t))
			rec := f.store.recs[key]
			rec.State = task.Implementing
			rec.Delegation.Launch = nil
			for range 2 {
				if _, _, err := f.app.Status(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			assertFailureAlert(t, f, task.Implementing, task.FailureRunnerExit)
		}, []string{title + ": Run failed"}},
		{"the gate hands over a green PR once", func(t *testing.T, f fixture) {
			reviewed(t, f)
			setCI(f, task.CIStatus{State: task.CIPassing})
			for range 2 {
				if _, _, err := f.app.Status(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}, []string{title + ": Ready for human review"}},
		{"checks turn red on a PR already handed over", func(t *testing.T, f fixture) {
			ready(t, f)
			setCI(f, failingCI)
			for range 2 {
				if _, _, err := f.app.Status(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}, []string{title + ": Ready for human review", title + ": PR checks failed"}},
		{"a clean review and a merge stay quiet", func(t *testing.T, f fixture) {
			reviewed(t, f)
			setPR(f, "merged")
			if _, _, err := f.app.Status(context.Background()); err != nil {
				t.Fatal(err)
			}
		}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture()
			c.run(t, f)
			if !slices.Equal(f.notes.sent, c.want) {
				t.Errorf("notifications = %q, want %q", f.notes.sent, c.want)
			}
		})
	}
}

func TestNotifyLinksThePRWhenOneExistsElseTheIssue(t *testing.T) {
	t.Run("a task without a PR links its issue", func(t *testing.T) {
		f := newFixture()
		started(t, f, startReq(t))
		if _, _, err := f.app.Status(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(f.notes.alerts) != 1 || f.notes.alerts[0].URL != "https://x/825" {
			t.Errorf("alerts = %+v, want one linking https://x/825", f.notes.alerts)
		}
	})
	t.Run("a task with a PR links the PR", func(t *testing.T) {
		f := newFixture()
		ready(t, f)
		if len(f.notes.alerts) != 1 || f.notes.alerts[0].URL != "https://github.com/testorg/example/pull/912" {
			t.Errorf("alerts = %+v, want one linking PR 912", f.notes.alerts)
		}
	})
}

func TestNotifyCarriesTheStateAndMarksCancelledRuns(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	ctx, cancel := context.WithCancelCause(context.Background())
	f.claude.err = errors.New("claude printed no result (signal: terminated)")
	f.claude.during = func() { cancel(errors.New("terminated signal received")) }
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.notes.alerts) != 1 {
		t.Fatalf("alerts = %+v, want one", f.notes.alerts)
	}
	got := f.notes.alerts[0]
	if got.State != task.Failed || !got.Cancelled || got.Key != key || got.Label() != "Run cancelled" || got.PreviousState != task.Planning {
		t.Errorf("alert = %+v label %q, want a cancelled FAILED alert for %v", got, got.Label(), key)
	}
}

func TestAgentReportedFailureKeepsTheSummaryLocal(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	const summary = "synthetic-secret found in /private/run/agent.log"
	f.claude.turn = agent.Turn{Outcome: agent.Outcome{Status: agent.FailedRun, Summary: summary}}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	assertFailureAlert(t, f, task.Planning, task.FailureAgentReported)
	if got := f.store.recs[key].LastOutcome.Summary; got != summary {
		t.Errorf("local summary = %q, want %q", got, summary)
	}
}

func TestNotifyExplainsFailedTurns(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want task.FailureReason
	}{
		{"call timed out", fmt.Errorf("private provider output: %w", context.DeadlineExceeded), task.FailureTimeout},
		{"provider not set up", agent.ErrUnavailable, task.FailureProviderSetup},
		{"failed validation", nil, task.FailureValidation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			key := started(t, f, startReq(t))
			f.claude.err = tt.err
			if tt.err == nil {
				f.claude.turn = agent.Turn{Outcome: agent.Outcome{
					Status: agent.FailedRun, Summary: "A private command failed",
					Validation: []agent.Check{{Command: "private command", Passed: false}},
				}}
			}
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			assertFailureAlert(t, f, task.Planning, tt.want)
		})
	}
}

func TestNotifyExplainsRejectedImplementationOutcomes(t *testing.T) {
	tests := []struct {
		name   string
		status agent.Status
		want   task.FailureReason
	}{
		{"review without validation", agent.ReviewReady, task.FailureNoValidation},
		{"plan change without approval", agent.PlanRevision, task.FailurePlanChange},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			key := confirmedReviewTask(t, &f, 3)
			f.wt.head = "commit1"
			f.wt.checkpointHeads = []string{"commit1"}
			f.claude.turn = reviewReadyTurn("implementer", proposedBody)
			f.claude.turn.Outcome.Status = tt.status
			f.claude.turn.Outcome.Validation = nil
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			assertFailureAlert(t, f, task.Implementing, tt.want)
		})
	}
}

func assertFailureAlert(t *testing.T, f fixture, before task.State, reason task.FailureReason) {
	t.Helper()
	if len(f.notes.alerts) != 1 {
		t.Fatalf("alerts = %+v, want one", f.notes.alerts)
	}
	got := f.notes.alerts[0]
	if got.State != task.Failed || got.Cancelled || got.PreviousState != before || got.FailureReason != reason {
		t.Errorf("alert = %+v, want a failure during %s with reason %s", got, before, reason)
	}
}
