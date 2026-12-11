package app

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func TestConfirmedPlanValidationPolicy(t *testing.T) {
	for _, tt := range []struct {
		name        string
		fullSuite   bool
		fullReport  bool
		wantFailure bool
		noTestEdits bool
	}{
		{name: "default checks changed tests only"},
		{name: "default accepts a test file inventory", noTestEdits: true},
		{name: "opt-in requires full result", fullSuite: true, wantFailure: true},
		{name: "full result permits review", fullSuite: true, fullReport: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			f.app.FullSuiteGate = tt.fullSuite
			key := confirmedReviewTask(t, &f, 3)
			f.wt.checkpointHeads = []string{"commit1"}
			f.claude.turn = reviewReadyTurn("implementer", proposedBody)
			f.claude.turn.Outcome.Validation[0].Command = "go test ./internal/retries -run TestRetry"
			if tt.noTestEdits {
				f.claude.turn.Outcome.Validation[0].Command = "git diff --name-only basehead...commit1"
			}
			if tt.fullReport {
				f.claude.turn.Outcome.Validation = append(f.claude.turn.Outcome.Validation,
					task.Check{Command: "scripts/e2e.sh", Passed: true, Scope: task.FullCheck})
				f.claude.turn.Outcome.FullSuite = &agent.FullSuite{Status: agent.FullSuiteRun, Revision: "commit1"}
			}
			rec := f.store.recs[key]
			if rec.Delegation.FullSuiteGate != tt.fullSuite {
				t.Fatal("configured validation policy was lost at start")
			}
			res := f.app.runTurn(context.Background(), rec, turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
			if (res.err != nil) != tt.wantFailure {
				t.Fatalf("validation error = %v", res.err)
			}
			prompt := f.claude.prompts[0]
			if got := strings.Contains(prompt, agent.ChangedTestsMessage); got == tt.fullSuite {
				t.Fatalf("changed-tests prompt present = %t, full suite = %t", got, tt.fullSuite)
			}
			if got := strings.Contains(prompt, "Run the full suite once"); got != tt.fullSuite {
				t.Fatalf("full-suite prompt present = %t, want %t", got, tt.fullSuite)
			}
		})
	}
}

func TestPinnedCandidateUsesTaskValidationPolicy(t *testing.T) {
	for _, fullSuite := range []bool{false, true} {
		f := newFixture()
		f.app.FullSuiteGate = fullSuite
		key := confirmedReviewTask(t, &f, 3)
		f.wt.checkpointHeads = []string{"commit1", "commit1"}
		f.claude.turn = reviewReadyTurn("implementer", proposedBody)
		if fullSuite {
			full := withFullRun(reviewReadyTurn("implementer", proposedBody), fullRun("commit1"))
			f.claude.turns = []agent.Turn{f.claude.turn, full}
		}
		rec := f.store.recs[key]
		req := turnRequest{finalCheck: &agent.FinalCheck{Head: "commit1", BaseHead: "basehead", Local: true}}
		res := f.app.runTurn(context.Background(), rec, req, f.app.verifiedPR(io.Discard), io.Discard)
		if res.err != nil {
			t.Fatalf("full suite %t: %v", fullSuite, res.err)
		}
		prompt := f.claude.prompts[0]
		if got := strings.Contains(prompt, "Run the full supported suite on the pinned candidate"); got != fullSuite {
			t.Fatalf("pinned full-suite instruction present = %t, want %t", got, fullSuite)
		}
		if got := strings.Contains(prompt, agent.ChangedTestsMessage); got == fullSuite {
			t.Fatalf("changed-tests prompt present = %t, full suite = %t", got, fullSuite)
		}
		if fullSuite {
			if len(f.claude.resumed) != 1 || !strings.Contains(f.claude.resumed[0], "Keep HEAD at that commit") ||
				strings.Contains(f.claude.resumed[0], "Commit any code fixes") {
				t.Fatalf("retry must retain pinned validation: %v", f.claude.resumed)
			}
		}
	}
}

func TestFocusedBaselineCannotSatisfyFullSuite(t *testing.T) {
	f := newFixture()
	f.app.FullSuiteGate = true
	key := confirmedReviewTask(t, &f, 3)
	f.wt.checkpointHeads = []string{"commit1", "commit1"}
	f.claude.turn = baselineTurn("commit1", "basehead")
	f.claude.turn.Outcome.Validation[1].Scope = task.FocusedCheck

	rec := f.store.recs[key]
	res := f.app.runTurn(context.Background(), rec, turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
	if res.err == nil || !strings.Contains(res.err.Error(), "the baseline report has no full-suite check") ||
		len(f.claude.resumed) != 1 || res.full.AllowsHandoff("commit1") {
		t.Fatalf("focused baseline was accepted: result=%+v retry=%v", res, f.claude.resumed)
	}
}
