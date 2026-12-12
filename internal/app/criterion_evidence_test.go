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

func startPreparedTask(t *testing.T, f *fixture) task.Key {
	t.Helper()
	ctx := context.Background()
	if f.app.MaxReviewRounds == 0 {
		f.app.MaxReviewRounds = 3
	}
	f.app.ReplyToPRFeedback = false
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	delete(f.gh.prs, 912)
	f.wt.remoteHeads = map[string]string{"main": "basehead"}
	key := task.Key{Repo: "testorg/example", Number: 825}
	plan := task.ConfirmedPlan{IssueBrief: "Only retry server errors.", Text: "Change retry logic.", Acceptance: "Retry only 5xx."}
	if _, err := f.app.ConfirmPlan(ctx, key, task.DescriptionFingerprint(f.gh.issue.Body), plan, ""); err != nil {
		t.Fatal(err)
	}
	return key
}

func readyWithCriteria(revision string, results ...task.CriterionResult) agent.Turn {
	turn := reviewReadyTurn("implementer-session", proposedBody)
	turn.Outcome.CriterionEvidence = &task.CandidateEvidence{Revision: revision, Results: results}
	return turn
}

func passedCriterion(id, evidence string) task.CriterionResult {
	return task.CriterionResult{ID: id, Passed: true, Evidence: evidence}
}

func TestCriterionEvidenceRepairsMissingAndOldCandidateReportsBeforeReview(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	database, err := db.Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	f.app.Store = store.SQLite{DB: database}
	key := startPreparedTask(t, &f)
	plan := preparedPlanTurn()
	plan.Outcome.PreparedPlan.Criteria = append(plan.Outcome.PreparedPlan.Criteria,
		task.Criterion{Requirement: "Keep retry limits.", Verification: "Run TestRetryLimit."})
	onlyFirst := readyWithCriteria("commit1", passedCriterion("AC-1", "TestRetry passed"))
	old := readyWithCriteria("commit1", passedCriterion("AC-1", "TestRetry passed"), passedCriterion("AC-2", "TestRetryLimit passed"))
	current := readyWithCriteria("commit2", passedCriterion("AC-1", "TestRetry passed"), passedCriterion("AC-2", "TestRetryLimit passed"))
	f.wt.checkpointHeads = []string{"commit1", "commit2", "commit2"}
	f.wt.head = "commit2"
	f.claude.turns = []agent.Turn{plan, onlyFirst, old, current}
	f.claude.onResume = func() {
		if len(f.codex.reviewed) != 0 {
			t.Fatal("review ran before evidence was complete")
		}
	}
	f.codex.reviewErr = errors.New("stop at review")
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	rec, err := f.app.Store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.codex.reviewed) != 1 || rec.CriterionGap("commit2") != "" || rec.CriterionReport.Evidence.Revision != "commit2" ||
		len(rec.CriterionReport.Evidence.Results) != 2 || len(rec.Decisions) != 0 {
		t.Fatalf("complete evidence did not reach review without a decision: %+v", rec)
	}
	if len(f.claude.resumed) != 2 || !strings.Contains(f.claude.resumed[0], "AC-2 is missing") ||
		!strings.Contains(f.claude.resumed[1], "the criterion evidence names commit1, expected commit2") {
		t.Fatalf("corrections did not name the evidence gaps: %v", f.claude.resumed)
	}
	if !strings.Contains(f.claude.resumed[0], "Full-suite validation is disabled") {
		t.Fatal("evidence repair ignored repository validation policy")
	}
}

func TestCriterionEvidenceResumesAfterAProductDecision(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := startPreparedTask(t, &f)
	block := agent.Turn{Outcome: agent.Outcome{Status: agent.Blocked, Summary: "Need product input", Questions: []task.Question{{
		Issue: "Which error types should retry?", Context: "The service has two server error classes.",
		Options: []task.Option{{Label: "A", Description: "Retry both"}, {Label: "B", Description: "Retry one"}}, Recommendation: "A", ImpactIfWrong: "Some errors may not be retried.",
	}}}}
	f.wt.checkpointHeads = []string{"commit1", "commit1"}
	f.wt.head = "commit1"
	f.claude.turns = []agent.Turn{preparedPlanTurn(), readyWithCriteria("commit1"), block}
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[0], io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.NeedsDecision || rec.Pending() == nil || rec.Pending().Question.Issue != "Which error types should retry?" ||
		rec.CriterionGap("commit1") != "AC-1 is missing" || len(f.codex.reviewed) != 0 {
		t.Fatalf("product decision was lost or incomplete evidence advanced: %+v", rec)
	}
	if _, err := f.app.Respond(ctx, key, "A"); err != nil {
		t.Fatal(err)
	}
	f.claude.turns = []agent.Turn{readyWithCriteria("commit1", passedCriterion("AC-1", "Both server error cases passed"))}
	f.codex.reviewErr = errors.New("stop at review")
	if err := f.app.RunTask(ctx, key, 4242, f.runners.tokens[1], io.Discard); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	if rec.CriterionGap("commit1") != "" || len(f.codex.reviewed) != 1 || rec.Pending() != nil {
		t.Fatalf("run did not recover after the answer: %+v", rec)
	}
}
