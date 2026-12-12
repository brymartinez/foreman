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

func TestConfirmationSavesIssueBriefAndStartsSeparatePlannerOnce(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	f.app.MaxReviewRounds = 3
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	database, err := db.Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	f.app.Store = store.SQLite{DB: database}
	key := task.Key{Repo: "testorg/example", Number: 825}
	fingerprint := task.DescriptionFingerprint(f.gh.issue.Body)
	const branch = "fix/825-custom-retry-branch"
	plan := task.ConfirmedPlan{
		IssueBrief: "Failed requests need retries. Retry 5xx only. This replaces the request to retry every failure.",
		Text:       "Change the retry client.",
		Acceptance: "Retry only 5xx.",
		Decisions:  "Leave 4xx alone.",
	}
	want := plan
	want.Fingerprint, want.BranchName, want.SeparatePlanning = fingerprint, branch, true
	f.runners.onSpawn = func() {
		saved, err := f.app.Store.Get(ctx, key)
		if err != nil || saved == nil || saved.ConfirmedPlan == nil || *saved.ConfirmedPlan != want {
			t.Fatalf("runner launched without the saved confirmation: %+v, %v", saved, err)
		}
	}
	rec, err := f.app.ConfirmPlan(ctx, key, fingerprint, plan, branch)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != task.Planning || rec.ConfirmedPlan == nil || rec.Delegation.Planner.Agent != task.Claude {
		t.Fatalf("confirmation started the wrong stage: %+v", rec)
	}
	if rec.Delegation.Branch != branch {
		t.Fatalf("confirmation started on %q, want %q", rec.Delegation.Branch, branch)
	}
	if _, err := f.app.ConfirmPlan(ctx, key, fingerprint, plan, branch); !errors.Is(err, ErrDelegated) {
		t.Fatalf("repeated confirmation: %v", err)
	}
	if len(f.runners.spawned) != 1 {
		t.Fatalf("runners launched = %d, want 1", len(f.runners.spawned))
	}
	f.claude.turns = []agent.Turn{preparedPlanTurn(), reviewReadyTurn("implementation", "Closes #825")}
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.claude.stages) < 2 || f.claude.stages[0] != task.StagePlan || f.claude.stages[1] != task.StageImplement {
		t.Fatalf("turn stages = %v", f.claude.stages)
	}
	if !strings.Contains(f.claude.prompts[0], plan.IssueBrief) || !strings.Contains(f.claude.prompts[1], "AC-1") ||
		!strings.Contains(f.claude.prompts[1], "go test -run TestRetry") || !strings.Contains(f.claude.prompts[1], plan.IssueBrief) ||
		!strings.Contains(f.claude.prompts[1], "## Confirmed outline\n\n"+plan.Text) {
		t.Fatalf("wrong plan or implementation prompt: %v", f.claude.prompts)
	}
	saved, err := f.app.Store.Get(ctx, key)
	if err != nil || saved.ConfirmedPlan.Prepared == nil || saved.ConfirmedPlan.Prepared.Criteria[0].ID != "AC-1" {
		t.Fatalf("prepared plan was not persisted: %+v, %v", saved, err)
	}
}

func TestSavedPlanWithoutIssueBriefStillStartsImplementation(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	f.app.MaxReviewRounds = 3
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	database, err := db.Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	f.app.Store = store.SQLite{DB: database}
	key := task.Key{Repo: "testorg/example", Number: 825}
	plan := &task.ConfirmedPlan{
		Fingerprint: task.DescriptionFingerprint(f.gh.issue.Body),
		Text:        "Change the retry client.",
		Acceptance:  "Retry only 5xx.",
	}
	if err := f.app.Store.Save(ctx, &task.Record{Key: key, Kind: task.Issue, State: task.Discovered, ConfirmedPlan: plan}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo, Issue: key.Number}); err != nil {
		t.Fatal(err)
	}
	if len(f.runners.tokens) != 1 {
		t.Fatalf("runners launched = %d, want 1", len(f.runners.tokens))
	}
	f.claude.turn = reviewReadyTurn("implementation", "Closes #825")
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.claude.prompts) == 0 || !strings.Contains(f.claude.prompts[0], plan.Text) || !strings.Contains(f.claude.prompts[0], plan.Acceptance) {
		t.Fatalf("first turn did not use the saved plan: %v", f.claude.prompts)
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

func preparedPlanTurn() agent.Turn {
	return agent.Turn{
		Session: task.Session{Agent: task.Claude, ID: "planner-session"},
		Outcome: agent.Outcome{
			Status: agent.Planned, Summary: "Plan prepared",
			PreparedPlan: &task.PreparedPlan{
				Steps:    []string{"Change the retry client and test 4xx and 5xx."},
				Criteria: []task.Criterion{{SourceID: "R1", Requirement: "Retry only 5xx.", Verification: "go test -run TestRetry"}},
			},
		},
	}
}

func TestPlannerRetryUsesSavedTriageAndSession(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	key := task.Key{Repo: "testorg/example", Number: 825}
	plan := task.ConfirmedPlan{IssueBrief: "Only retry server errors.", Text: "Change retry logic.", Acceptance: "Retry only 5xx."}
	if _, err := f.app.ConfirmPlan(ctx, key, task.DescriptionFingerprint(f.gh.issue.Body), plan, ""); err != nil {
		t.Fatal(err)
	}
	bad := preparedPlanTurn()
	bad.Outcome.PreparedPlan.Criteria[0].Verification = ""
	f.claude.turns = []agent.Turn{bad}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || rec.ConfirmedPlan.Prepared != nil || rec.Delegation.Implementer.ID != "" {
		t.Fatalf("invalid plan advanced the task: %+v", rec)
	}
	started, err := f.app.Start(ctx, StartRequest{Key: key, Repo: key.Repo, Issue: key.Number})
	if err != nil || started.State != task.Planning {
		t.Fatalf("planner retry did not start: %+v, %v", started, err)
	}
	f.claude.turns = []agent.Turn{preparedPlanTurn(), reviewReadyTurn("implementation", "Closes #825")}
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[len(f.runners.tokens)-1], io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.claude.resumed) != 1 || !strings.HasPrefix(f.claude.resumed[0], "planner-session: ") ||
		!strings.Contains(f.claude.resumed[0], plan.IssueBrief) || f.store.recs[key].ConfirmedPlan.Prepared == nil {
		t.Fatalf("retry lost the confirmed triage or planner session: %v", f.claude.prompts)
	}
}

func TestReplacementPlannerReceivesDeliveredScopeAnswers(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := startPreparedTask(t, &f)
	ask := func(issue, answer string) agent.Turn {
		return agent.Turn{Session: task.Session{Agent: task.Claude, ID: "planner-session"}, Outcome: agent.Outcome{
			Status: agent.Blocked, Summary: issue, Questions: []task.Question{{
				Issue: issue, Options: []task.Option{{Label: "A", Description: answer}, {Label: "B", Description: "Keep current behavior"}},
			}},
		}}
	}
	f.claude.turns = []agent.Turn{ask("Which server errors?", "Retry 503"), ask("How many attempts?", "Use three attempts"), ask("Which logs?", "Keep both log fields"), {}}
	f.claude.turnErrs = []error{nil, nil, nil, agent.ErrNoSession}
	for i := 0; i < 4; i++ {
		if err := f.run(ctx, key, 4242, io.Discard); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.Respond(ctx, key, "A"); err != nil {
			t.Fatal(err)
		}
	}
	rec := f.store.recs[key]
	if rec.Decisions[0].DeliveredAt.IsZero() || rec.Decisions[1].DeliveredAt.IsZero() || rec.Delegation.Planner.ID != "" {
		t.Fatalf("expected delivered answers and a replacement planner: %+v", rec)
	}
	f.claude.turns = []agent.Turn{preparedPlanTurn(), {Outcome: agent.Outcome{Status: agent.FailedRun, Summary: "stop after planning"}}}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	prompt := f.claude.prompts[1]
	first, second := strings.Index(prompt, "Retry 503"), strings.Index(prompt, "Use three attempts")
	if first < 0 || second <= first || strings.Contains(prompt, replaceSessionQuestion) || f.store.recs[key].ConfirmedPlan.Prepared == nil {
		t.Fatalf("replacement lost approved scope answers: %s", prompt)
	}
}

func TestPreparedPlanCannotOmitConfirmedRequirement(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := startPreparedTask(t, &f)
	f.store.recs[key].ConfirmedPlan.Acceptance += "\nKeep the current retry limit."
	f.claude.turns = []agent.Turn{preparedPlanTurn()}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || rec.ConfirmedPlan.Prepared != nil || len(f.claude.steps) != 1 ||
		len(f.codex.reviewed) != 0 || openTurns(f) != 0 ||
		!strings.Contains(rec.LastOutcome.Summary, "omits confirmed requirement R2: Keep the current retry limit.") {
		t.Fatalf("omitted requirement did not stop planning: %+v", rec)
	}
}

func TestOldPreparedPlanReplansBeforePendingReview(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := startPreparedTask(t, &f)
	rec := f.store.recs[key]
	rec.ConfirmedPlan.Prepared = &task.PreparedPlan{
		Steps: []string{"Change retry logic"}, Criteria: []task.Criterion{{ID: "AC-1", Requirement: "Retry only 5xx.", Verification: "Run tests"}},
	}
	rec.Delegation.LocalHead = "existing-work"
	rec.Delegation.Implementer.ID = "old-implementer"
	rec.Delegation.Action = &task.Action{Kind: task.AdversarialAction, Head: "existing-work"}
	rec.State = task.AdversarialReviewing
	f.claude.turns = []agent.Turn{preparedPlanTurn(), {Outcome: agent.Outcome{Status: agent.FailedRun, Summary: "stop after replanning"}}}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	if len(f.claude.steps) != 2 || f.claude.steps[0] != agent.StepPlan || len(f.codex.reviewed) != 0 ||
		rec.ConfirmedPlan.Prepared.Criteria[0].SourceID != "R1" || rec.Delegation.LocalHead != "existing-work" {
		t.Fatalf("replan lost existing work or let an old plan reach review: %+v", rec)
	}
}

func TestPreparedPlanAcceptsRepeatedConfirmedRequirementText(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := startPreparedTask(t, &f)
	f.store.recs[key].ConfirmedPlan.Acceptance += "\n Retry only 5xx. \nKeep the current retry limit."
	plan := preparedPlanTurn()
	plan.Outcome.PreparedPlan.Criteria = append(plan.Outcome.PreparedPlan.Criteria,
		task.Criterion{SourceID: "R3", Requirement: "Keep the current retry limit.", Verification: "Run TestRetryLimit."})
	f.claude.turns = []agent.Turn{plan, {Outcome: agent.Outcome{Status: agent.FailedRun, Summary: "stop after planning"}}}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.ConfirmedPlan.NeedsPlanning() || len(f.claude.steps) != 2 || f.claude.steps[1] != agent.StepImplement ||
		strings.Count(f.claude.prompts[0], ": Retry only 5xx.") != 1 {
		t.Fatalf("repeated requirement prevented implementation: %v, %v", f.claude.steps, rec.LastOutcome)
	}
}
