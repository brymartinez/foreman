package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

const baselineQuestion = "The review is clean, but a required check also failed on the unchanged base. How should Foreman proceed?"

var baselineRetry = task.Option{Label: "A", Description: "Rerun full validation"}
var baselinePublish = task.Option{Label: "B", Description: "Open the reviewed PR with the local failure disclosed"}

func askBaselineDecision(rec *task.Record, now time.Time) {
	rec.State = task.NeedsDecision
	rec.LastOutcome = &task.Outcome{Status: "blocked", Summary: baselineQuestion, At: now}
	rec.Decisions = append(rec.Decisions, task.Decision{AskedAt: now, BaselineValidation: true, Question: task.Question{
		Issue: baselineQuestion, Context: baselineDecisionContext(rec.FullResult),
		Options: []task.Option{baselineRetry, baselinePublish}, Recommendation: "A",
		ImpactIfWrong: "Opening the PR leaves local validation unresolved. CI still runs normally.",
	}})
}

func (a App) baselineBase(ctx context.Context, rec *task.Record) (string, error) {
	d := rec.Delegation
	return a.Worktrees.RemoteBranchHead(ctx, d.Worktree, strings.TrimPrefix(d.BaseRef, "origin/"))
}

func (a App) currentBaseline(ctx context.Context, rec *task.Record) bool {
	base, err := a.baselineBase(ctx, rec)
	return err == nil && base == rec.FullResult.Baseline.BaseRevision
}

func baselineDecisionContext(f *task.FullResult) string {
	var context strings.Builder
	context.WriteString(baselineDisclosure(f) + "\n\n" + f.Baseline.Evidence)
	for _, check := range f.Checks {
		if !check.Passed && check.BaselineEvidence != "" {
			fmt.Fprintf(&context, "\n\n%s\n%s", check.Command, check.BaselineEvidence)
		}
	}
	return context.String()
}

func baselineDisclosure(f *task.FullResult) string {
	var failed []string
	for _, c := range f.Checks {
		if !c.Passed {
			failed = append(failed, c.Command)
		}
	}
	return fmt.Sprintf("Local validation failed at %s. The same failure was reproduced on unchanged base %s.\n\nFailed checks: %s",
		f.Head, f.Baseline.BaseRevision, strings.Join(failed, ", "))
}

func publicationBody(rec *task.Record) string {
	d := rec.Delegation
	body := d.ProposedBody
	if rec.FullResult.BaselineFor(d.LocalHead) && rec.FullResult.Baseline.Approved {
		body = strings.TrimRight(body, "\n") + "\n\n## Local validation exception\n\n" + baselineDisclosure(rec.FullResult)
	}
	return body + priorityNotes(rec)
}
