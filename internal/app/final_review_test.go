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

func TestInterruptedPublishRepairsConflictOnNewBaseBeforeOpening(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	database, err := db.Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	f.app.Store = store.SQLite{DB: database}
	f.app.MaxReviewRounds = 4
	key := startPreparedTask(t, &f)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	evidence := passedCriterion("AC-1", "TestRetry passed")
	f.claude.turns = []agent.Turn{preparedPlanTurn(), readyWithCriteria("commit1", evidence), {}}
	f.claude.turnErrs = []error{nil, nil, errors.New("publication interrupted before PR creation")}
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	rec, err := f.app.Store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	branch := rec.Delegation.Branch
	intent := rec.Delegation.Publication
	if rec.State != task.Failed || rec.Delegation.PR != 0 || f.wt.remoteHeads[branch] != "commit1" ||
		intent == nil || intent.Head != "commit1" || intent.BaseHead != "basehead" || len(f.gh.prs) != 0 {
		t.Fatalf("interrupted publication lost its intent or opened a PR: %+v", rec)
	}

	f.wt.remoteHeads["main"] = "new-base"
	f.wt.reviewBase = "new-base"
	f.wt.conflicts = [][]string{{"retry.go"}}
	f.wt.changed = map[string][]string{"commit1..commit2": {"retry.go"}}
	f.wt.checkpointHeads = []string{"commit2"}
	f.claude.turns = []agent.Turn{readyWithCriteria("commit2", evidence), prTurn("implementer")}
	opensPR(t, f, "commit2", proposedTitle, proposedBody, 4)
	open := f.claude.onResume
	f.claude.onResume = func() {
		if len(f.codex.reviewed) == 2 {
			if f.wt.remoteHeads[branch] != "commit1" || len(f.gh.prs) != 0 {
				t.Fatal("remote branch changed before the replacement was reviewed")
			}
			f.wt.head = "commit2"
			return
		}
		if f.wt.remoteHeads[branch] != "commit2" {
			t.Fatal("PR creation started before the approved replacement was pushed")
		}
		open()
	}
	if _, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.RunTask(ctx, key, 5242, f.runners.tokens[1], io.Discard); err != nil {
		t.Fatal(err)
	}
	rec, err = f.app.Store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != task.WaitingForCI || rec.Delegation.PR != 912 || rec.Delegation.PRHead != "commit2" ||
		rec.Delegation.Publication != nil || len(f.gh.prs) != 1 || openTurns(f) != 2 || len(rec.Reviews) != 4 ||
		rec.Reviews[2].Kind != task.CompetingReview || rec.Reviews[2].Head != "commit2" || rec.Reviews[2].BaseHead != "new-base" ||
		rec.Reviews[3].Kind != task.FinalReview || rec.Reviews[3].Head != "commit2" || rec.Reviews[3].BaseHead != "new-base" {
		t.Fatalf("recovery did not publish the replacement after both new reviews: %+v", rec)
	}
}

func TestInterruptedPublishRejectsAnUnrelatedRemoteWrite(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := confirmedReviewTask(t, &f, 4)
	f.wt.head = "commit1"
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("implementer", proposedBody), {}}
	f.claude.turnErrs = []error{nil, errors.New("publication interrupted")}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	branch := f.store.recs[key].Delegation.Branch
	f.wt.remoteHeads[branch] = "someone-elses-commit"
	if _, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo}); err != nil {
		t.Fatal(err)
	}
	if err := f.run(ctx, key, 5242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || !strings.Contains(rec.LastOutcome.Summary, "unexpected remote branch") ||
		f.wt.remoteHeads[branch] != "someone-elses-commit" || len(f.gh.prs) != 0 || openTurns(f) != 1 {
		t.Fatalf("publication did not reject an unrelated remote write: %+v", rec)
	}
}

func TestUnmappedPlanRecoversInterruptedPublication(t *testing.T) {
	for _, name := range []string{"adopt", "wrong base", "moved base", "wrong head", "missing evidence", "no PR", "unrelated remote", "rewritten local branch", "lost action", "lost plan and action", "lost plan with saved intent", "saved intent after action replacement"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture()
			key := startPreparedTask(t, &f)
			f.wt.head = "commit1"
			f.wt.checkpointHeads = []string{"commit1"}
			f.claude.turns = []agent.Turn{preparedPlanTurn(), readyWithCriteria("commit1", passedCriterion("AC-1", "TestRetry passed")), {}}
			f.claude.turnErrs = []error{nil, nil, errors.New("publication interrupted")}
			if err := f.run(ctx, key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			rec := f.store.recs[key]
			d := rec.Delegation
			// Restore the on-disk shape used before source mappings or durable push intent.
			rec.ConfirmedPlan.Prepared.Criteria[0].SourceID = ""
			d.PlanDigest = task.Digest(rec.ConfirmedPlan.Fingerprint + "\n" + rec.ConfirmedPlan.Prepared.Brief())
			for i := range rec.Reviews {
				rec.Reviews[i].Plan = d.PlanDigest
			}
			rec.CriterionReport.Plan = d.PlanDigest
			if name != "saved intent after action replacement" && name != "lost plan with saved intent" {
				d.Publication = nil
			}
			f.wt.pushedHead = ""
			pr := fixturePR()
			pr.HeadSHA, pr.Title, pr.Body = "commit1", proposedTitle, proposedBody
			switch name {
			case "wrong base":
				pr.BaseRefName = "elsewhere"
			case "moved base":
				f.wt.remoteHeads["main"] = "new-base"
			case "wrong head":
				pr.HeadSHA = "different-commit"
			case "missing evidence":
				rec.CriterionReport = nil
			case "unrelated remote":
				f.wt.remoteHeads[d.Branch] = "unrelated-commit"
			case "rewritten local branch":
				f.wt.head = "unrelated-local"
			case "lost action", "lost plan and action", "lost plan with saved intent", "saved intent after action replacement":
				d.Action = &task.Action{Kind: task.AdversarialAction, Head: "commit1"}
			}
			if name == "lost plan and action" || name == "lost plan with saved intent" {
				rec.ConfirmedPlan.Prepared = nil
			}
			switch name {
			case "adopt", "wrong base", "moved base", "wrong head", "missing evidence", "saved intent after action replacement":
				f.gh.prs[pr.Key.Number] = pr
			case "no PR", "lost plan with saved intent":
				f.claude.turns = []agent.Turn{preparedPlanTurn(), {Outcome: agent.Outcome{Status: agent.FailedRun, Summary: "stop after replanning"}}}
			}
			if _, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo}); err != nil {
				t.Fatal(err)
			}
			if err := f.run(ctx, key, 5242, io.Discard); err != nil {
				t.Fatal(err)
			}
			rec = f.store.recs[key]
			if f.wt.pushedHead != "" || openTurns(f) != 1 || len(f.codex.reviewed) != 2 {
				t.Fatal("legacy recovery pushed, started PR creation, or started a review")
			}
			switch name {
			case "adopt", "saved intent after action replacement":
				if rec.State != task.WaitingForCI || rec.Delegation.PR != pr.Key.Number ||
					rec.LatestFinal().PR != pr.Key.Number || !reviewCovers(rec, "commit1") || len(f.claude.steps) != 3 {
					t.Fatalf("retry failed to adopt the matching PR: %v, %v", rec.State, rec.LastOutcome)
				}
			case "no PR", "lost plan with saved intent":
				if rec.Delegation.PR != 0 || rec.Delegation.Publication == nil ||
					rec.ConfirmedPlan.NeedsPlanning() || len(f.claude.steps) != 5 || f.claude.steps[3] != agent.StepPlan {
					t.Fatalf("retry failed to replan safely: %v, %v, %v", rec.State, rec.LastOutcome, f.claude.steps)
				}
			default:
				if rec.State != task.Failed || rec.Delegation.PR != 0 || len(f.claude.steps) != 3 {
					t.Fatalf("retry did not stop at the blocker: %v, %v, %v", rec.State, rec.LastOutcome, f.claude.steps)
				}
				want := map[string]string{
					"wrong base": "targets elsewhere", "moved base": "approved base moved",
					"wrong head": "its head is ", "missing evidence": "no criterion evidence",
					"unrelated remote": "unrelated-commit", "rewritten local branch": "must extend the previously published commit",
					"lost action": "no saved publish action or intent", "lost plan and action": "no saved publish action or intent",
				}
				if !strings.Contains(rec.LastOutcome.Summary, want[name]) {
					t.Fatalf("retry did not explain the blocker: %v", rec.LastOutcome)
				}
			}
		})
	}
}
