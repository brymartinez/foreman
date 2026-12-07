package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

func (a App) writeStopHandoff(rec *task.Record, stop task.Decision) (string, error) {
	logPath := a.taskLog(rec)
	if logPath == "" {
		return "", errors.New("no task log path")
	}
	stamp := stop.AnsweredAt.UTC().Format("20060102T150405.000000000Z")
	path, err := filepath.Abs(strings.TrimSuffix(logPath, ".log") + "-handoff-" + stamp + ".md")
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".handoff-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(stopHandoff(rec))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	// Reprocessing the same stop after an interruption publishes to the same path.
	if err := os.Rename(f.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

func stopHandoff(rec *task.Record) string {
	d := rec.Delegation
	head, _ := rec.CurrentChange()
	if head == "" {
		head = d.CheckpointHead
	}
	identifier := rec.Identifier
	if identifier == "" {
		identifier = rec.ExternalID
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Manual handoff for %s %s\n\n", rec.Repo, issueLabel(rec.Key, identifier))
	if rec.Title != "" {
		fmt.Fprintf(&b, "%s\n\n", rec.Title)
	}
	b.WriteString("Continue this task outside Foreman. Review the saved work and any remaining findings.\n\n")
	if rec.URL != "" {
		fmt.Fprintf(&b, "- Issue %s\n", rec.URL)
	}
	fmt.Fprintf(&b, "- Worktree %q\n- Branch %q\n", d.Worktree, d.Branch)
	if d.BaseRef != "" {
		fmt.Fprintf(&b, "- Base ref %q\n", d.BaseRef)
	}
	if head != "" {
		fmt.Fprintf(&b, "- Recorded change revision %q\n", head)
	}
	if d.PR != 0 {
		fmt.Fprintf(&b, "- Pull request #%d %s\n", d.PR, d.PRURL)
	} else {
		b.WriteString("- No pull request was opened.\n")
	}

	b.WriteString("\n## What to do next\n\n")
	b.WriteString("1. Open the worktree and inspect its Git status and diff.\n" +
		"2. Read the plan and decisions, then address the remaining findings.\n" +
		"3. Check the repository's validation instructions and run the relevant checks.\n")
	key := fmt.Sprintf("%s#%d", rec.Repo, rec.Number)
	if rec.Source == task.Local {
		key = fmt.Sprintf("%s#local:%s", rec.Repo, rec.ExternalID)
	}
	fmt.Fprintf(&b, "4. Open or update the PR. Link the original issue in its description. If the PR uses another branch, run `foreman link-pr %q <PR URL>` to attach it to the task.\n", key)

	if rv := rec.LatestReview(); rv != nil && !rv.Accepted() {
		fmt.Fprintf(&b, "\n## Open review findings\n\nRound %d by %s", rv.Round, rv.Reviewer)
		if rv.Head != "" {
			fmt.Fprintf(&b, " on %q", rv.Head)
		}
		if rv.BaseHead != "" {
			fmt.Fprintf(&b, " against %q", rv.BaseHead)
		}
		b.WriteString(".\n\n")
		for _, finding := range rv.Findings {
			fmt.Fprintf(&b, "- [%s] %s", finding.Severity, finding.Summary)
			if finding.File != "" {
				fmt.Fprintf(&b, " (%s", finding.File)
				if finding.Line > 0 {
					fmt.Fprintf(&b, ":%d", finding.Line)
				}
				b.WriteString(")")
			}
			b.WriteString("\n")
			if finding.Detail != "" {
				fmt.Fprintf(&b, "\n%s\n\n", finding.Detail)
			}
		}
	}

	var decisions strings.Builder
	for _, decision := range rec.Decisions {
		if decision.Answer != "" && !stopAnswer(decision) {
			fmt.Fprintf(&decisions, "- %s\n\n  %s\n\n", decision.Question.Issue, decision.Answer)
		}
	}
	if decisions.Len() != 0 {
		b.WriteString("\n## Maintainer decisions\n\n")
		b.WriteString(decisions.String())
	}

	if p := rec.ConfirmedPlan; p != nil {
		fmt.Fprintf(&b, "\n%s\n", p.Brief())
		if p.Decisions != "" {
			fmt.Fprintf(&b, "\n## Confirmed triage decisions\n\n%s\n", p.Decisions)
		}
	}
	for _, doc := range task.PlanDocs {
		if d.LocalPlan != nil && strings.TrimSpace(d.LocalPlan.Documents[doc]) != "" {
			fmt.Fprintf(&b, "\n## %s\n\n%s\n", doc.Title(), d.LocalPlan.Documents[doc])
		} else if plan := rec.PlanComment(doc); plan != nil && plan.URL != "" {
			fmt.Fprintf(&b, "\n## %s\n\n%s\n", doc.Title(), plan.URL)
		}
	}

	b.WriteString("\n## Recorded validation\n\n")
	if len(rec.Validation) == 0 && rec.FullResult == nil {
		b.WriteString("Foreman has no validation result in the task record.\n")
	}
	if len(rec.Validation) > 0 {
		b.WriteString("The implementer last reported these checks. Verify their relevance to the current worktree.\n\n")
		writeHandoffChecks(&b, rec.Validation)
	}
	if result := rec.FullResult; result != nil {
		if result.Unverified != "" {
			fmt.Fprintf(&b, "\nThe implementer reported that the full suite was unavailable. %s\n", result.Unverified)
		} else {
			fmt.Fprintf(&b, "\nRecorded full-suite run on %q.\n\n", result.Revision)
			writeHandoffChecks(&b, result.Checks)
			if result.Reason != "" {
				fmt.Fprintf(&b, "\nCoverage issue reported by Foreman. %s\n", result.Reason)
			}
		}
	}
	return b.String()
}

func writeHandoffChecks(b *strings.Builder, checks []task.Check) {
	for _, check := range checks {
		status := "failed"
		if check.Passed {
			status = "passed"
		}
		fmt.Fprintf(b, "- %s %q\n", status, check.Command)
	}
}

// saveManualHandoff is called under the task update lock. A retry of the same
// decision replaces the same private file.
func (a App) saveManualHandoff(rec *task.Record, stamp, now time.Time) error {
	path, err := a.writeStopHandoff(rec, task.Decision{AnsweredAt: stamp})
	if err != nil {
		return fmt.Errorf("write handoff: %w", err)
	}
	d := rec.Delegation
	d.HandoffPath, d.Action = path, nil
	rec.State = task.HandedOff
	rec.LastOutcome = &task.Outcome{Status: "handed_off", Summary: "Handoff written to " + path, At: now}
	return nil
}
