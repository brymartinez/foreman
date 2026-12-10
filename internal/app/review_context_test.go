package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func TestReviewStopsWhenTheBaseCannotBeResolved(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	postedPlan(f, f.store.recs[key])
	f.claude.turn = prTurn("sid")
	f.wt.reviewBaseErr = errors.New("missing local object")
	rec := run(t, f, key)
	if rec.State != task.Failed || !strings.Contains(rec.LastOutcome.Summary, "missing local object") || len(rec.Reviews) != 0 || len(f.claude.reviewed)+len(f.codex.reviewed) != 0 {
		t.Fatalf("state %s, outcome %+v, reviews %+v", rec.State, rec.LastOutcome, rec.Reviews)
	}
}

func TestAdversarialReviewFallsBackToFullDiffWhenAncestryCannotBeVerified(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	postedPlan(f, f.store.recs[key])
	f.wt.reviewBase = strings.Repeat("a", 40)
	f.claude.turns = []agent.Turn{prTurn("first"), prTurn("fix")}
	f.codex.reviews = []agent.ReviewOutcome{findings("blocking")}
	f.claude.during = func() {
		if f.claude.starts+len(f.claude.resumed) > 1 {
			pushHead(f, "c0ffee2")
		}
	}
	f.claude.onResume = f.claude.during
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if kinds(rec) != "self competing! competing" {
		t.Fatalf("reviews %s", kinds(rec))
	}
	for _, r := range rec.Reviews[2:] {
		if r.FromHead != "" || r.BaseHead != f.wt.reviewBase || r.Head != "c0ffee2" {
			t.Fatalf("context %+v", r)
		}
	}
	for _, reviews := range [][]string{f.codex.reviewed} {
		if len(reviews) != 2 || !strings.Contains(reviews[1], "Assigned diff command: `git diff --no-ext-diff --no-textconv --ignore-submodules=none "+f.wt.reviewBase+"...c0ffee2 --") || strings.Contains(reviews[1], "4xx retried") {
			t.Fatalf("follow-up review omitted the complete diff or included prior findings: %q", reviews)
		}
	}
}

func TestUnavailableAdversarialReviewerDoesNotFallBack(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	rec := f.store.recs[key]
	postedPlan(f, rec)
	rec.Delegation.PR = 912
	rec.Delegation.PRHead = "c0ffee2"
	f.codex.reviewErr = agent.ErrUnavailable
	_, err := f.app.codeReview(context.Background(), rec, task.CompetingReview, task.Codex, io.Discard)
	if !errors.Is(err, agent.ErrUnavailable) || len(f.claude.reviewed) != 0 {
		t.Fatalf("error %v fallback reviews %d", err, len(f.claude.reviewed))
	}
}

func TestAdversarialReviewUsesFullDiffAfterAnEmptyCommit(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	rec := f.store.recs[key]
	rec.Delegation.PR = 912
	rec.Delegation.PRHead = "c0ffee2"
	rec.Delegation.Action = &task.Action{
		Kind: task.AdversarialAction, BaseRef: rec.Delegation.BaseRef,
		BaseHead: "basehead", FromHead: "c0ffee1", Head: "c0ffee2",
	}
	f.wt.changed = map[string][]string{"c0ffee1..c0ffee2": {}}
	review, err := f.app.codeReview(context.Background(), rec, task.CompetingReview, task.Codex, io.Discard)
	if err != nil || review.FromHead != "" || len(f.codex.reviewed) != 1 ||
		!strings.Contains(f.codex.reviewed[0], "basehead...c0ffee2") {
		t.Fatalf("review %+v, prompts %q, err %v", review, f.codex.reviewed, err)
	}
}

func TestConfirmedReviewUsesApprovedScopeAndRechecksOpenBlockers(t *testing.T) {
	for _, tt := range []struct {
		name, previousBase, head, from, assigned string
		changed                                  map[string][]string
	}{
		{name: "unchanged candidate", previousBase: "basehead", head: "commit1", from: "commit1", assigned: "commit1..commit1"},
		{name: "empty correction commit", previousBase: "basehead", head: "commit2", from: "commit1", assigned: "commit1..commit2", changed: map[string][]string{"commit1..commit2": {}}},
		{name: "moved base", previousBase: "oldbase", head: "commit1", assigned: "basehead...commit1"},
		{name: "unverified ancestry", previousBase: "basehead", head: "commit2", assigned: "basehead...commit2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			key := confirmedReviewTask(t, &f, 3)
			rec := f.store.recs[key]
			rec.Delegation.LocalHead = tt.head
			f.wt.changed = tt.changed
			rec.Reviews = []task.Review{{
				Kind: task.CompetingReview, Round: 1, Head: "commit1", BaseHead: tt.previousBase,
				BaseRef: rec.Delegation.BaseRef, Findings: []task.Finding{{Severity: "P2", Summary: "Old retry requirement"}},
			}}
			rec.Decisions = []task.Decision{
				{Question: task.Question{Issue: "Which retries ship?"}, Answer: "Defer 503 retries to the follow-up."},
				{Question: task.Question{Issue: reviewBudgetQuestion}, Answer: "A. Continue one more round"},
				{Question: task.Question{Issue: "Should 504 retries ship?"}},
			}
			out, err := f.app.codeReview(context.Background(), rec, task.CompetingReview, task.Codex, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			prompt := f.codex.reviewed[0]
			for _, want := range []string{tt.assigned, "Retry only 5xx", "Defer 503 retries to the follow-up.", "Old retry requirement"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("review prompt missing %q", want)
				}
			}
			if out.FromHead != tt.from || out.Clean || strings.Contains(prompt, "Continue one more round") ||
				strings.Contains(prompt, "Should 504 retries ship?") {
				t.Fatalf("review range, gate or scope is wrong: from=%q clean=%t\n%s", out.FromHead, out.Clean, prompt)
			}
			if tt.from != "" && !strings.Contains(prompt, "Report new findings only for regressions caused by the assigned changes") {
				t.Fatal("follow-up prompt did not restrict new findings to the changes")
			}
		})
	}
}

func TestConfirmedImplementationResumeAsksForBlockingQuestionsOnPlanChanges(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	rec := f.store.recs[key]
	rec.Delegation.Implementer.ID = "implementer"
	rec.Decisions = []task.Decision{{Question: task.Question{Issue: "Which dependency?"}, Answer: "Use the new queue."}}
	f.claude.turn = reviewReadyTurn("implementer", proposedBody)
	if _, err := f.app.implement(context.Background(), rec, turnRequest{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.claude.resumed) != 1 || strings.Contains(f.claude.resumed[0], "return plan_revision") ||
		!strings.Contains(f.claude.resumed[0], "return blocked with questions") {
		t.Fatalf("confirmed plan resume gives the wrong outcome instructions: %q", f.claude.resumed)
	}
}
