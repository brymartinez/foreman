package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/task"
)

func TestConfirmationStartsOnceWithoutPlanner(t *testing.T) {
	f := newFixture()
	f.app.RequireConfirmedPlan = true
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	key := task.Key{Repo: "testorg/example", Number: 825}
	fingerprint := task.DescriptionFingerprint(f.gh.issue.Body)
	plan := task.ConfirmedPlan{Text: "Change the retry client.", Acceptance: "Retry only 5xx."}
	rec, err := f.app.ConfirmPlan(context.Background(), key, fingerprint, plan)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != task.Implementing || rec.ConfirmedPlan == nil || rec.Delegation.Planner.Agent != "" {
		t.Fatalf("confirmation started the wrong stage: %+v", rec)
	}
	if _, err := f.app.ConfirmPlan(context.Background(), key, fingerprint, plan); !errors.Is(err, ErrDelegated) {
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
	f.app.RequireConfirmedPlan = true
	f.app.Models = legacyModelPolicy(task.Claude, nil)
	key := task.Key{Repo: "testorg/example", Number: 825}
	plan := task.ConfirmedPlan{Text: "Change the retry client.", Acceptance: "Retry only 5xx."}
	if _, err := f.app.ConfirmPlan(context.Background(), key, task.DescriptionFingerprint(f.gh.issue.Body), plan); err != nil {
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
