package app

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/db"
	"github.com/brymartinez/foreman/internal/store"
	"github.com/brymartinez/foreman/internal/task"
)

func TestFinalReviewFailureRetriesOnlyTheFinalReview(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	database, err := db.Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	f.app.Store = store.SQLite{DB: database}
	key := confirmedReviewTask(t, &f, 3)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("implementer", proposedBody)}
	f.codex.reviewErrs = []error{nil, errors.New("review interrupted")}
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	rec, err := f.app.Store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != task.Failed || rec.OpenPending() || rec.StandardApproval() == nil || rec.FinalApproval() != nil ||
		rec.Delegation.Action == nil || rec.Delegation.Action.Kind != task.FinalReviewAction ||
		rec.Delegation.ReviewBudget.Used != 1 || openTurns(f) != 0 {
		t.Fatalf("standard approval advanced past an incomplete final review: %+v", rec)
	}
	if len(f.codex.reviewed) != 2 || !strings.Contains(f.codex.reviewed[0], "Retry only 5xx.") ||
		!strings.Contains(f.codex.reviewed[1], "basehead...commit1") ||
		!strings.Contains(f.codex.reviewed[1], "final adversarial review") ||
		!strings.Contains(f.codex.reviewed[1], "Retry only 5xx.") {
		t.Fatalf("review prompts = %v", f.codex.reviewed)
	}
	if _, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo}); err != nil {
		t.Fatal(err)
	}
	f.claude.turns = []agent.Turn{prTurn("implementer")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 3)
	if err := f.app.RunTask(ctx, key, 5242, f.runners.tokens[1], io.Discard); err != nil {
		t.Fatal(err)
	}
	rec, err = f.app.Store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != task.WaitingForCI || rec.Delegation.PRHead != "commit1" || len(rec.Reviews) != 2 ||
		rec.Reviews[1].Kind != task.FinalReview || rec.Reviews[1].BaseHead != "basehead" || openTurns(f) != 1 ||
		len(f.codex.reviewed) != 3 || !strings.Contains(f.codex.reviewed[2], "final adversarial review") {
		t.Fatalf("restart did not publish the exact commit after a fresh final review: %+v", rec)
	}
}

func TestFinalBlockerNeedsCorrectionAndBothReviewsOfTheNewCommit(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	f.app.MaxReviewRounds = 4
	key := startPreparedTask(t, &f)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1", "commit2"}
	f.wt.changed = map[string][]string{"commit1..commit2": {"retry.go"}}
	evidence := passedCriterion("AC-1", "TestRetry passed")
	f.claude.turns = []agent.Turn{preparedPlanTurn(), readyWithCriteria("commit1", evidence), readyWithCriteria("commit2", evidence), prTurn("implementer")}
	f.claude.during = func() {
		if len(f.codex.reviewed) == 2 {
			f.wt.head = "commit2"
		}
	}
	f.codex.reviews = []agent.ReviewOutcome{
		{Clean: true, Summary: "standard passed"},
		{Summary: "retry overflow", Findings: []task.Finding{{Severity: "P2", Summary: "Retry count can overflow", File: "retry.go", Line: 40}}},
		{Clean: true, Summary: "correction checked"},
		{Clean: true, Summary: "final passed", ResolvedBlockers: []task.BlockerResolution{
			{ID: "R2-B1", Status: "fixed", Evidence: "Retry count is capped before addition."},
		}},
	}
	opensPR(t, f, "commit2", proposedTitle, proposedBody, 4)
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.WaitingForCI || rec.Delegation.PRHead != "commit2" || len(rec.Reviews) != 4 ||
		rec.Reviews[1].Kind != task.FinalReview || rec.Reviews[1].Accepted() || rec.Reviews[1].Findings[0].BlockerID != "R2-B1" ||
		rec.Reviews[2].Kind != task.CompetingReview || rec.Reviews[2].FromHead != "commit1" ||
		rec.Reviews[3].Kind != task.FinalReview || !rec.Reviews[3].Accepted() {
		t.Fatalf("final finding did not require correction and both new reviews: %+v", rec)
	}
	if !strings.Contains(f.codex.reviewed[2], "commit1..commit2") ||
		!strings.Contains(f.codex.reviewed[3], "basehead...commit2") || rec.Reviews[3].FromHead != "" ||
		!strings.Contains(f.codex.reviewed[3], "R2-B1") || openTurns(f) != 1 {
		t.Fatalf("review did not check the expected diff and blocker: %v", f.codex.reviewed)
	}
}

func TestMoveAfterFinalReviewInvalidatesApproval(t *testing.T) {
	for _, move := range []string{"head", "base"} {
		t.Run(move, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture()
			key := confirmedReviewTask(t, &f, 4)
			f.wt.head = "commit1"
			f.wt.checkpointHeads = []string{"commit1"}
			f.claude.turns = []agent.Turn{reviewReadyTurn("implementer", proposedBody)}
			head, base := "commit1", "basehead"
			if move == "head" {
				head = "commit2"
				f.wt.checkpointHeads = append(f.wt.checkpointHeads, head, head)
				f.claude.turns = append(f.claude.turns, reviewReadyTurn("implementer", proposedBody))
			} else {
				base = "new-base"
			}
			f.claude.turns = append(f.claude.turns, prTurn("implementer"))
			f.codex.onReview = func() {
				if len(f.codex.reviewed) == 2 {
					f.wt.head = head
					f.wt.reviewBase = base
					f.wt.remoteHeads["main"] = base
				}
			}
			opensPR(t, f, head, proposedTitle, proposedBody, 4)
			if err := f.run(ctx, key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			rec := f.store.recs[key]
			if rec.State != task.WaitingForCI || rec.Delegation.PRHead != head || len(rec.Reviews) != 4 ||
				rec.Reviews[1].Kind != task.FinalReview || rec.Reviews[1].BaseHead != "basehead" || rec.Reviews[1].Head != "commit1" ||
				rec.Reviews[3].Kind != task.FinalReview || rec.Reviews[3].BaseHead != base || rec.Reviews[3].Head != head ||
				openTurns(f) != 1 {
				t.Fatalf("publication reused approval after a %s move: %+v", move, rec)
			}
			if !strings.Contains(f.codex.reviewed[3], base+"..."+head) {
				t.Fatalf("final review did not use updated revisions: %s", f.codex.reviewed[3])
			}
		})
	}
}

func TestFinalReviewBudgetExtensionKeepsStandardApproval(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := confirmedReviewTask(t, &f, 1)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("implementer", proposedBody)}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.NeedsDecision || rec.StandardApproval() == nil || openTurns(f) != 0 {
		t.Fatalf("standard review advanced without a final review slot: %+v", rec)
	}
	if _, err := f.app.Respond(ctx, key, "A"); err != nil {
		t.Fatal(err)
	}
	f.claude.turns = []agent.Turn{prTurn("implementer")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 2)
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	if rec.State != task.WaitingForCI || len(rec.Reviews) != 2 || rec.Reviews[1].Kind != task.FinalReview {
		t.Fatalf("extension spent its single round on another standard review: %+v", rec)
	}
}

func TestPublishRetryAdoptsThePRForTheFinallyApprovedCommit(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("implementer", proposedBody), prTurn("implementer")}
	f.claude.turnErrs = []error{nil, errors.New("publication response interrupted")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 2)
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || rec.FinalApproval() == nil || rec.Delegation.PR != 0 ||
		rec.Delegation.Action == nil || rec.Delegation.Action.Kind != task.PublishAction {
		t.Fatalf("interrupted publication did not keep its approved candidate: %+v", rec)
	}
	if _, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo}); err != nil {
		t.Fatal(err)
	}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	if rec.State != task.WaitingForCI || rec.Delegation.PR != 912 || rec.Delegation.PRHead != "commit1" ||
		openTurns(f) != 1 || len(f.codex.reviewed) != 2 || rec.LatestFinal().PR != 912 {
		t.Fatalf("retry did not adopt the existing approved PR: %+v", rec)
	}
}
