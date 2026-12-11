package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/task"
)

func TestIssueForPlanningIncludesEarlierGitHubDecisions(t *testing.T) {
	f := newFixture()
	f.gh.issue.Labels = []string{"triaged"}
	f.gh.issueComments = []IssueComment{
		{URL: "https://example.test/decisions", Body: "## Triage decisions\nKeep the existing email schedule."},
		{URL: "https://example.test/discussion", Body: "Replace the schedule."},
		{URL: "https://example.test/correction", Body: "## Triage correction\nMake the first email immediate."},
	}
	key := task.Key{Repo: f.gh.repo.Repo, Number: 825}
	_, decisions, err := f.app.IssueForPlanning(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	first := strings.Index(decisions, "Keep the existing email schedule.")
	correction := strings.Index(decisions, "Make the first email immediate.")
	if first < 0 || correction <= first || strings.Contains(decisions, "Replace the schedule.") {
		t.Fatalf("planning decisions = %q; want decisions and correction in order", decisions)
	}
}

func TestConfirmationStartsOnceWithoutPlanner(t *testing.T) {
	f := newFixture()
	f.app.MaxReviewRounds = 3
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	key := task.Key{Repo: "testorg/example", Number: 825}
	fingerprint := task.DescriptionFingerprint(f.gh.issue.Body)
	plan := task.ConfirmedPlan{Text: "Change the retry client.", Acceptance: "Retry only 5xx."}
	const branch = "fix/825-custom-retry-branch"
	rec, err := f.app.ConfirmPlan(context.Background(), key, fingerprint, plan, branch)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != task.Implementing || rec.ConfirmedPlan == nil || rec.Delegation.Planner.Agent != "" {
		t.Fatalf("confirmation started the wrong stage: %+v", rec)
	}
	if rec.Delegation.Branch != branch {
		t.Fatalf("confirmation started on %q, want %q", rec.Delegation.Branch, branch)
	}
	if _, err := f.app.ConfirmPlan(context.Background(), key, fingerprint, plan, branch); !errors.Is(err, ErrDelegated) {
		t.Fatalf("repeated confirmation: %v", err)
	}
	f.claude.turn = reviewReadyTurn("implementation", "Closes #825")
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.claude.prompts) == 0 || !strings.Contains(f.claude.prompts[0], plan.Text) || strings.Contains(f.claude.prompts[0], "## Plan first") {
		t.Fatalf("first turn did not use the confirmed plan: %v", f.claude.prompts)
	}
}

func TestIssueChangeBeforeImplementationReturnsToTriage(t *testing.T) {
	f := newFixture()
	f.app.MaxReviewRounds = 3
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	key := task.Key{Repo: "testorg/example", Number: 825}
	plan := task.ConfirmedPlan{Text: "Change the retry client.", Acceptance: "Retry only 5xx."}
	if _, err := f.app.ConfirmPlan(context.Background(), key, task.DescriptionFingerprint(f.gh.issue.Body), plan, ""); err != nil {
		t.Fatal(err)
	}
	f.gh.issue.Body = "Retry denied requests."
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || !rec.ConfirmedPlan.Stale || f.claude.starts != 0 {
		t.Fatalf("changed issue started implementation: state=%s plan=%+v starts=%d", rec.State, rec.ConfirmedPlan, f.claude.starts)
	}
}

func TestStartRetriesWithBranchSavedDuringTriage(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	f.app.MaxReviewRounds = 3
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	key := task.Key{Repo: "testorg/example", Number: 825}
	plan := task.ConfirmedPlan{Text: "Change the retry client.", Acceptance: "Retry only 5xx."}
	const branch = "fix/825-custom-retry-branch"
	f.wt.ensureErr = errors.New("disk full")
	if _, err := f.app.ConfirmPlan(ctx, key, task.DescriptionFingerprint(f.gh.issue.Body), plan, branch); !errors.Is(err, f.wt.ensureErr) {
		t.Fatalf("confirmation error = %v, want the worktree error", err)
	}
	f.wt.ensureErr = nil
	req := StartRequest{Key: key, Repo: key.Repo, Issue: key.Number}
	proposal, err := f.app.ProposeBranch(ctx, req)
	if err != nil || proposal.Name != branch {
		t.Fatalf("retry proposal = %+v, %v; want %q", proposal, err, branch)
	}
	rec, err := f.app.Start(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Delegation.Branch != branch {
		t.Fatalf("retry started on %q, want %q", rec.Delegation.Branch, branch)
	}
}
