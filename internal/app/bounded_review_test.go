package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func confirmedReviewTask(t *testing.T, f *fixture, rounds int) task.Key {
	t.Helper()
	f.app.MaxReviewRounds = rounds
	f.app.ReplyToPRFeedback = false
	delete(f.gh.prs, 912)
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	key := task.Key{Repo: "testorg/example", Number: 825}
	plan := task.ConfirmedPlan{Text: "Change the retry client.", Acceptance: "Retry only 5xx."}
	if _, err := f.app.ConfirmPlan(context.Background(), key, task.DescriptionFingerprint(f.gh.issue.Body), plan); err != nil {
		t.Fatal(err)
	}
	f.wt.remoteHeads = map[string]string{"main": "basehead"}
	return key
}

func TestBoundedReviewCountsCompletedPassesAndRepeatsDecision(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	ctx := context.Background()
	for i := 1; i <= 4; i++ {
		f.wt.checkpointHeads = append(f.wt.checkpointHeads, fmt.Sprintf("commit%d", i))
		f.claude.turns = append(f.claude.turns, reviewReadyTurn(fmt.Sprintf("sid-%d", i), proposedBody))
		f.codex.reviews = append(f.codex.reviews, agent.ReviewOutcome{Summary: "retry concern", Findings: []task.Finding{
			{Severity: "P4", Summary: "Comment is stale"},
			{Severity: "P2", Summary: "4xx retried", File: "retry.go", Line: 40},
		}})
	}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.NeedsDecision || len(rec.Reviews) != 3 || rec.Delegation.ReviewBudget != (task.ReviewBudget{Limit: 3, Used: 3}) ||
		len(f.claude.reviewed) != 0 || openTurns(f) != 0 || rec.Delegation.PR != 0 {
		t.Fatalf("review cap: state=%s reviews=%d budget=%+v pr=%d", rec.State, len(rec.Reviews), rec.Delegation.ReviewBudget, rec.Delegation.PR)
	}
	if rec.Reviews[0].Findings[0].Severity != "P2" || !strings.Contains(f.codex.reviewed[1], "basehead...commit2") ||
		!strings.Contains(f.codex.reviewed[1], "4xx retried") {
		t.Fatalf("wrong finding order or correction review prompt: %s", f.codex.reviewed[1])
	}
	if _, err := f.app.Respond(ctx, key, "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Respond(ctx, key, "A"); err == nil {
		t.Fatal("duplicate response granted another review")
	}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	if rec.State != task.NeedsDecision || rec.Delegation.ReviewBudget != (task.ReviewBudget{Limit: 4, Used: 4}) {
		t.Fatalf("extension: state=%s budget=%+v", rec.State, rec.Delegation.ReviewBudget)
	}
	rec.Delegation.RunnerLog = filepath.Join(t.TempDir(), "issue.log")
	if _, err := f.app.Respond(ctx, key, "B"); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	data, err := os.ReadFile(rec.Delegation.HandoffPath)
	if err != nil || rec.State != task.HandedOff || rec.Delegation.Action != nil || openTurns(f) != 0 {
		t.Fatalf("handoff: state=%s path=%q err=%v", rec.State, rec.Delegation.HandoffPath, err)
	}
	for _, want := range []string{"commit4", "basehead", "Retry only 5xx.", "retry.go:40", "go test ./..."} {
		if !strings.Contains(string(data), want) {
			t.Errorf("handoff lacks %q", want)
		}
	}
}

func TestBoundedReviewOpensWithOnlyAdvisoryFindings(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("implementer", proposedBody), prTurn("implementer")}
	f.codex.reviews = []agent.ReviewOutcome{{Summary: "only minor", Findings: []task.Finding{{Severity: "P3", Summary: "Small paper cut"}}}}
	opensPR(t, f, "commit1", proposedTitle, proposedBody+"\n\n## Advisory review findings\n\n- [P3] Small paper cut", 1)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.WaitingForCI || rec.Delegation.PR != 912 || rec.Delegation.ReviewBudget.Used != 1 ||
		len(rec.Reviews[0].Findings) != 1 || !strings.Contains(f.claude.resumed[0], "git push -- origin commit1:refs/heads/") {
		t.Fatalf("publication: state=%s delegation=%+v turns=%v", rec.State, rec.Delegation, f.claude.resumed)
	}
}

func TestBoundedReviewInvalidatesApprovalWhenBaseMovesAtLimit(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 1)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turn = reviewReadyTurn("implementer", proposedBody)
	f.codex.onReview = func() { f.wt.remoteHeads["main"] = "new-base" }
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.NeedsDecision || rec.Delegation.ReviewBudget.Used != 1 || openTurns(f) != 0 {
		t.Fatalf("moved base: state=%s delegation=%+v", rec.State, rec.Delegation)
	}
}

func TestConfirmedValidationAcceptsAReproducedFocusedFailure(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	out := reviewReadyTurn("implementer", proposedBody)
	out.Outcome.Validation = []task.Check{{Command: "go test ./...", Scope: task.FocusedCheck, Passed: false}}
	out.Outcome.FullSuite = &agent.FullSuite{Status: agent.FullSuiteBaselineFailure, Revision: "commit1",
		BaseRevision: "basehead", Explanation: "go test ./... fails on both revisions with the same missing config error"}
	f.claude.turns = []agent.Turn{out, prTurn("implementer")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody+"\n\n## Local validation exception\n\nLocal validation failed at commit1. The same failure was reproduced on unchanged base basehead.\n\nFailed checks: go test ./...", 1)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.WaitingForCI || !rec.FullResult.Baseline.Approved || rec.Delegation.PR != 912 {
		t.Fatalf("baseline: state=%s result=%+v", rec.State, rec.FullResult)
	}
}

func TestInvalidReviewAndUnprovenValidationDoNotSpendRoundsOrPublish(t *testing.T) {
	for _, outcome := range []string{"invalid review", "new failure", "wrong baseline"} {
		t.Run(outcome, func(t *testing.T) {
			f := newFixture()
			key := confirmedReviewTask(t, &f, 3)
			f.wt.head = "commit1"
			f.wt.checkpointHeads = []string{"commit1"}
			f.claude.turn = reviewReadyTurn("implementer", proposedBody)
			if outcome == "invalid review" {
				f.codex.reviewErr = errors.New("invalid reviewer response")
			} else {
				f.claude.turn.Outcome.Validation[0].Passed = false
				if outcome == "wrong baseline" {
					f.claude.turn.Outcome.FullSuite = &agent.FullSuite{Status: agent.FullSuiteBaselineFailure,
						Revision: "commit1", BaseRevision: "oldbase", Explanation: "go test ./... matched"}
				}
			}
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			rec := f.store.recs[key]
			if rec.State != task.Failed || rec.Delegation.ReviewBudget.Used != 0 || openTurns(f) != 0 || len(rec.Reviews) != 0 {
				t.Fatalf("unverified result spent a round or opened a PR: state=%s delegation=%+v", rec.State, rec.Delegation)
			}
		})
	}
}
