package app

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func baselineTurn(head, base string) agent.Turn {
	turn := withFullRun(readyTurn(), &agent.FullSuite{
		Status: agent.FullSuiteBaselineFailure, Revision: head, BaseRevision: base,
		Explanation: "The database was unavailable on both revisions.",
	})
	turn.Outcome.Validation[1].Passed = false
	turn.Outcome.Validation[1].BaselineEvidence = "Both revisions timed out connecting to the database (branch.log and base.log)."
	return turn
}

func TestBaselineFailurePausesAfterReviewAndRequiresApprovalToPublish(t *testing.T) {
	for _, answer := range []string{"A", "B"} {
		t.Run(answer, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture()
			key := gatedLocalTask(t, f)
			f.wt.checkpointHeads = []string{"commit1", "commit1"}
			f.wt.remoteHeads = map[string]string{"main": "basehead"}
			f.claude.turns = []agent.Turn{baselineTurn("commit1", "basehead")}
			if err := f.run(ctx, key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			rec := f.store.recs[key]
			if rec.State != task.NeedsDecision || rec.Pending() == nil || !rec.Pending().BaselineValidation ||
				len(f.codex.reviewed) != 1 || rec.FullResult.Covers("commit1") || openTurns(f) != 0 {
				t.Fatalf("state %s, outcome %+v, full result %+v, reviews %d, open turns %d",
					rec.State, rec.LastOutcome, rec.FullResult, len(f.codex.reviewed), openTurns(f))
			}
			if !strings.Contains(f.claude.prompt, "remote PR target origin/main at basehead") ||
				!strings.Contains(rec.Pending().Question.Context, "branch.log and base.log") {
				t.Fatalf("missing pinned base or check evidence: %q, %q", f.claude.prompt, rec.Pending().Question.Context)
			}
			if len(f.notes.alerts) != 1 || !strings.Contains(f.notes.alerts[0].Decision, "rerun validation or open the reviewed PR") {
				t.Fatalf("expected one alert with the baseline decision, got %+v", f.notes.alerts)
			}
			body := proposedBody
			if answer == "A" {
				f.claude.turns = []agent.Turn{withFullRun(readyTurn(), fullRun("commit1")), prTurn("sid-1")}
			} else {
				f.claude.turns = []agent.Turn{prTurn("sid-1")}
				body += "\n\n## Local validation exception\n\n" + baselineDisclosure(rec.FullResult)
			}
			opensPR(t, f, "commit1", proposedTitle, body, 1)
			if _, err := f.app.Respond(ctx, key, answer); err != nil {
				t.Fatal(err)
			}
			if err := f.run(ctx, key, 4243, io.Discard); err != nil {
				t.Fatal(err)
			}
			rec = f.store.recs[key]
			if rec.State != task.WaitingForCI || rec.Delegation.PR != 912 || openTurns(f) != 1 {
				t.Fatalf("state %s, outcome %+v, open turns %d", rec.State, rec.LastOutcome, openTurns(f))
			}
			if rec.FullResult.Covers("commit1") != (answer == "A") {
				t.Fatalf("validation result %+v", rec.FullResult)
			}
		})
	}
}

func TestBaselineFailureMustMatchTheCurrentBase(t *testing.T) {
	f := newFixture()
	key := gatedLocalTask(t, f)
	f.wt.remoteHeads = map[string]string{"main": "basehead"}
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{baselineTurn("commit1", "oldbase")}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || !strings.Contains(rec.LastOutcome.Summary, "baseline tested oldbase, expected origin/main at basehead") ||
		len(f.codex.reviewed) != 0 || countResumed(f, "fill the missing baselineEvidence fields") != 0 {
		t.Fatalf("state %s, outcome %+v, reviews %d", rec.State, rec.LastOutcome, len(f.codex.reviewed))
	}
}

func TestBaselineReportGetsOneEvidenceOnlyCorrection(t *testing.T) {
	for _, change := range []string{"evidence only", "no evidence", "changed checks", "changed head"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture()
			key := gatedLocalTask(t, f)
			f.wt.remoteHeads = map[string]string{"main": "basehead"}
			f.wt.checkpointHeads = []string{"commit1", "commit1"}
			first, correction := baselineTurn("commit1", "basehead"), baselineTurn("commit1", "basehead")
			first.Outcome.Validation[1].BaselineEvidence = ""
			switch change {
			case "no evidence":
				correction.Outcome.Validation[1].BaselineEvidence = ""
			case "changed checks":
				correction.Outcome.Validation[1].Command = "other-command"
			case "changed head":
				f.wt.checkpointHeads[1] = "commit2"
			}
			f.claude.turns = []agent.Turn{first, correction}
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			rec := f.store.recs[key]
			want := task.Failed
			if change == "evidence only" {
				want = task.NeedsDecision
			}
			if rec.State != want || countResumed(f, "fill the missing baselineEvidence fields") != 1 {
				t.Fatalf("state = %s want %s, outcome = %+v, resumes = %v", rec.State, want, rec.LastOutcome, f.claude.resumed)
			}
		})
	}
}

func TestBaselineReportRejectsBaseMovedDuringValidation(t *testing.T) {
	f := newFixture()
	key := gatedLocalTask(t, f)
	f.wt.remoteHeads = map[string]string{"main": "basehead"}
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{baselineTurn("commit1", "basehead")}
	f.claude.during = func() { f.wt.remoteHeads["main"] = "newbase" }
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || !strings.Contains(rec.LastOutcome.Summary, "remote target origin/main moved from basehead to newbase") ||
		countResumed(f, "fill the missing baselineEvidence fields") != 0 {
		t.Fatalf("state = %s, outcome = %+v, resumes = %v", rec.State, rec.LastOutcome, f.claude.resumed)
	}
}

func TestBaselineApprovalExpiresWhenRemoteBaseMoves(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	key := gatedLocalTask(t, f)
	f.wt.remoteHeads = map[string]string{"main": "basehead"}
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{baselineTurn("commit1", "basehead")}
	if err := f.run(ctx, key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Respond(ctx, key, "B"); err != nil {
		t.Fatal(err)
	}
	f.wt.remoteHeads = map[string]string{"main": "newbase"}
	f.claude.turns = []agent.Turn{{Outcome: agent.Outcome{Status: agent.FailedRun, Summary: "fresh validation failed"}}}
	if err := f.run(ctx, key, 4243, io.Discard); err != nil {
		t.Fatal(err)
	}
	rec := f.store.recs[key]
	if rec.State != task.Failed || rec.FullResult.Baseline != nil ||
		openTurns(f) != 0 || countResumed(f, "## Final full check") != 1 ||
		countResumed(f, "remote PR target origin/main at newbase") != 1 {
		t.Fatalf("state %s, outcome %+v, full result %+v, open turns %d",
			rec.State, rec.LastOutcome, rec.FullResult, openTurns(f))
	}
}
