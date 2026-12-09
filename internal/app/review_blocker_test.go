package app

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func TestOmittedBlockerPausesBeforeAnotherReviewUntilBothCasesAreVerified(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	ctx := context.Background()
	f.wt.checkpointHeads = []string{"commit1", "commit2", "commit3", "commit3"}
	corrected := reviewReadyTurn("correction", proposedBody)
	corrected.Outcome.BlockerEvidence = []task.BlockerEvidence{{
		ID: "R1-B1", Original: "Test404 passed with zero retries", Recurrence: "Timeout trace showed zero retries",
	}}
	f.claude.turns = []agent.Turn{
		reviewReadyTurn("implementation", proposedBody),
		reviewReadyTurn("fix", proposedBody),
		reviewReadyTurn("correction", proposedBody), // Reports success without the required evidence.
		corrected,
		prTurn("correction"),
	}
	f.codex.reviews = []agent.ReviewOutcome{
		{Findings: []task.Finding{{Severity: "P2", Summary: "404 retried"}}},
		{Clean: true, Summary: "Looks clean"}, // Omits the blocker.
		{Clean: true, ResolvedBlockers: []task.BlockerResolution{{
			ID: "R1-B1", Status: "fixed", Evidence: "Verified both cases against the committed retry policy",
		}}},
	}
	f.wt.head = "commit3"
	opensPR(t, f, "commit3", proposedTitle, proposedBody, 3)
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.NeedsDecision || rec.Delegation.ReviewBudget.Used != 2 || len(f.codex.reviewed) != 2 ||
		rec.Reviews[1].Clean || rec.Reviews[1].Findings[0].BlockerID != "R1-B1" || rec.Delegation.PR != 0 {
		t.Fatalf("omitted blocker or missing evidence advanced the task: state=%s reviews=%+v", rec.State, rec.Reviews)
	}
	if err := rec.Pending().Question.Validate(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.claude.prompts[len(f.claude.prompts)-1], "Recurring blockers and their original cases") {
		t.Fatal("the correction lacked the original case")
	}

	if _, err := f.app.Respond(ctx, key, "A"); err != nil {
		t.Fatal(err)
	}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec = f.store.recs[key]
	if rec.State != task.WaitingForCI || rec.Delegation.ReviewBudget.Used != 3 || len(rec.Reviews[2].ResolvedBlockers) != 1 ||
		rec.Reviews[1].BlockerCorrection == nil || rec.Reviews[1].BlockerCorrection.Head != "commit3" {
		t.Fatalf("verified evidence did not reach publication: state=%s outcome=%+v reviews=%+v", rec.State, rec.LastOutcome, rec.Reviews)
	}
	if !strings.Contains(f.codex.reviewed[2], "Timeout trace showed zero retries") {
		t.Fatal("the reviewer lacked evidence from the verified correction")
	}
}

func TestBlockerResolutionRequiresEvidenceForAKnownOpenID(t *testing.T) {
	previous := &task.Review{Round: 2, Findings: []task.Finding{{Severity: "P2", Summary: "Legacy blocker"}}}
	for _, resolution := range []task.BlockerResolution{
		{ID: "unknown", Status: "fixed", Evidence: "Passing regression check"},
		{ID: "R2-B1", Status: "fixed", Evidence: "   "},
	} {
		out := agent.ReviewOutcome{ResolvedBlockers: []task.BlockerResolution{resolution}}
		if err := reconcileBlockers(&out, previous, 3); err == nil {
			t.Errorf("accepted an invalid resolution: %+v", resolution)
		}
	}
	out := agent.ReviewOutcome{ResolvedBlockers: []task.BlockerResolution{{
		ID: "R2-B1", Status: "invalid", Evidence: "The pinned base reproduces this independently of the change",
	}}}
	if err := reconcileBlockers(&out, previous, 3); err != nil || !out.Clean {
		t.Fatalf("could not resolve a blocker saved before tracking: %+v, %v", out, err)
	}
}
