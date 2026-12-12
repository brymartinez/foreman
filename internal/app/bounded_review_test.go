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
	if _, err := f.app.ConfirmPlan(context.Background(), key, task.DescriptionFingerprint(f.gh.issue.Body), plan, ""); err != nil {
		t.Fatal(err)
	}
	f.wt.remoteHeads = map[string]string{"main": "basehead"}
	return key
}

func TestBoundedReviewCountsCompletedPassesAndRepeatsDecision(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	ctx := context.Background()
	f.wt.changed = map[string][]string{
		"commit1..commit2": {"retry.go"},
		"commit2..commit3": {"retry.go"},
		"commit3..commit4": {"retry.go"},
	}
	for i := 1; i <= 4; i++ {
		f.wt.checkpointHeads = append(f.wt.checkpointHeads, fmt.Sprintf("commit%d", i))
		turn := reviewReadyTurn(fmt.Sprintf("sid-%d", i), proposedBody)
		if i >= 3 {
			turn.Outcome.BlockerEvidence = []task.BlockerEvidence{{ID: "R1-B2", Original: "404 check passed", Recurrence: "Timeout check passed"}}
		}
		f.claude.turns = append(f.claude.turns, turn)
		var blockerID string
		if i > 1 {
			blockerID = "R1-B2"
		}
		f.codex.reviews = append(f.codex.reviews, agent.ReviewOutcome{Summary: "retry concern", Findings: []task.Finding{
			{Severity: "P4", Summary: "Comment is stale"},
			{BlockerID: blockerID, Severity: "P2", Summary: "4xx retried", File: "retry.go", Line: 40},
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
	if rec.Reviews[0].Findings[0].Severity != "P2" || !strings.Contains(f.codex.reviewed[0], "basehead...commit1") ||
		rec.Reviews[1].FromHead != "commit1" || !strings.Contains(f.codex.reviewed[1], "commit1..commit2") ||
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
	if rec.Reviews[3].FromHead != "commit3" || !strings.Contains(f.codex.reviewed[3], "commit3..commit4") {
		t.Fatalf("approved extra round reviewed the wrong range: %s", f.codex.reviewed[3])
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
	opensPR(t, f, "commit1", proposedTitle, proposedBody+"\n\n## Advisory review findings\n\n- [P3] Small paper cut", 2)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.WaitingForCI || rec.Delegation.PR != 912 || rec.Delegation.ReviewBudget.Used != 2 ||
		len(rec.Reviews[0].Findings) != 1 || f.wt.pushedHead != "commit1" || !strings.Contains(f.claude.resumed[0], "Do not push.") {
		t.Fatalf("publication: state=%s outcome=%+v delegation=%+v turns=%v", rec.State, rec.LastOutcome, rec.Delegation, f.claude.resumed)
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
	out.Outcome.Validation = []task.Check{{Command: "go test ./...", Scope: task.FocusedCheck, Passed: false,
		BaselineEvidence: "The same config is missing in branch.log and base.log."}}
	out.Outcome.FullSuite = &agent.FullSuite{Status: agent.FullSuiteBaselineFailure, Revision: "commit1",
		BaseRevision: "basehead", Explanation: "go test ./... fails on both revisions with the same missing config error"}
	f.claude.turns = []agent.Turn{out, prTurn("implementer")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody+"\n\n## Local validation exception\n\nLocal validation failed at commit1. The same failure was reproduced on unchanged base basehead.\n\nFailed checks: go test ./...", 2)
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

func TestMovedHeadRequiresCandidateValidationBeforeAnotherReview(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	ctx := context.Background()
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1", "commit2", "commit2"}
	first := reviewReadyTurn("implementer", proposedBody)
	moved := reviewReadyTurn("implementer", proposedBody)
	moved.Outcome.Validation[0].Passed = false
	f.claude.turns = []agent.Turn{first, moved}
	f.codex.onReview = func() {
		if len(f.codex.reviewed) == 1 {
			f.wt.head = "commit2"
			return
		}
		rec := f.store.recs[key]
		if len(rec.Validation) != 1 || rec.Validation[0].Command != "go test ./retry" || !rec.Validation[0].Passed {
			t.Errorf("second review started before the moved head had a new passing check: %v", rec.Validation)
		}
	}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || rec.Delegation.LocalHead != "commit2" || rec.Delegation.Action == nil || rec.Delegation.Action.Kind != task.FinalCheckAction ||
		len(rec.Validation) != 0 || rec.Delegation.ReviewBudget.Used != 1 || openTurns(f) != 0 {
		t.Fatalf("moved head reused validation or spent a round: state=%s delegation=%+v checks=%v", rec.State, rec.Delegation, rec.Validation)
	}
	if len(f.claude.resumed) != 1 || !strings.Contains(f.claude.resumed[0], "candidate commit2 against base basehead") ||
		strings.Contains(f.claude.resumed[0], "Run the repository's full supported suite") {
		t.Fatalf("candidate validation prompt = %v", f.claude.resumed)
	}
	f.wt.head = "commit3"
	if _, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo}); err != nil {
		t.Fatal(err)
	}
	f.wt.checkpointHeads = []string{"commit3", "commit3"}
	moved.Outcome.Validation = []task.Check{{Command: "go test ./retry", Passed: true}}
	f.claude.turns = []agent.Turn{moved, prTurn("implementer")}
	opensPR(t, f, "commit3", proposedTitle, proposedBody, 3)
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	if rec.State != task.WaitingForCI || rec.Delegation.PRHead != "commit3" || openTurns(f) != 1 {
		t.Fatalf("verified moved revision was not published: state=%s delegation=%+v", rec.State, rec.Delegation)
	}
}

func TestBaseMoveRechecksAnApplicableBaselineException(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1", "commit1"}
	first := reviewReadyTurn("implementer", proposedBody)
	first.Outcome.Validation[0].Passed = false
	first.Outcome.Validation[0].BaselineEvidence = "The same config is missing in branch.log and base.log."
	first.Outcome.FullSuite = &agent.FullSuite{Status: agent.FullSuiteBaselineFailure, Revision: "commit1", BaseRevision: "basehead", Explanation: "go test ./... fails on both revisions"}
	f.claude.turns = []agent.Turn{first, reviewReadyTurn("implementer", proposedBody), prTurn("implementer")}
	f.codex.onReview = func() {
		if len(f.codex.reviewed) == 1 {
			f.wt.remoteHeads["main"] = "new-base"
			f.wt.reviewBase = "new-base"
		}
	}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 3)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.WaitingForCI || rec.FullResult != nil || len(f.claude.resumed) < 2 ||
		!strings.Contains(f.claude.resumed[0], "candidate commit1 against base new-base") ||
		rec.Delegation.ReviewBudget != (task.ReviewBudget{Limit: 3, Used: 3}) {
		t.Fatalf("baseline refresh: state=%s reviews=%+v turns=%v", rec.State, rec.Delegation.ReviewBudget, f.claude.resumed)
	}
}

func TestClaimedLegacyLaunchHandsOffWithoutStartingAPlanner(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	f.app.MaxReviewRounds = 3
	f.store.recs[key].Delegation.RunnerLog = filepath.Join(t.TempDir(), "issue.log")
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.HandedOff || rec.Delegation.HandoffPath == "" || f.claude.starts != 0 || len(f.codex.reviewed) != 0 {
		t.Fatalf("legacy launch entered an agent turn: state=%s delegation=%+v", rec.State, rec.Delegation)
	}
}
