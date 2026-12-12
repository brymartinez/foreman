package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

const maxCriterionRepairs = 2

// A parser rejection stays a failure except on an implementation path with a
// prepared plan, where the runner can verify and save it for correction.
func recoverReviewValidation(rec *task.Record, req turnRequest, err error) error {
	if err == nil || req.openBodyFile != "" || !rec.Delegation.BeforePR() ||
		rec.ConfirmedPlan == nil || rec.ConfirmedPlan.Prepared == nil {
		return err
	}
	return withoutReviewValidation(err)
}

func withoutReviewValidation(err error) error {
	switch err := err.(type) {
	case *agent.ReviewValidationError:
		return nil
	case interface{ Unwrap() []error }:
		var remaining []error
		for _, cause := range err.Unwrap() {
			if cause = withoutReviewValidation(cause); cause != nil {
				remaining = append(remaining, cause)
			}
		}
		return errors.Join(remaining...)
	default:
		return err
	}
}

func checkCriterionEvidence(rec *task.Record, res turnResult) turnResult {
	plan := rec.ConfirmedPlan
	if plan == nil || plan.Prepared == nil || res.err != nil || res.turn.Outcome.Status != agent.ReviewReady {
		return res
	}
	report := &task.CriterionReport{Plan: rec.Delegation.PlanDigest, Candidate: res.localHead, Decisions: task.DecisionsDigest(rec.Decisions)}
	if evidence := res.turn.Outcome.CriterionEvidence; evidence != nil {
		report.Evidence = *evidence
	}
	prev := rec.CriterionReport
	report.FailedChecks = pendingValidation(prev, report.Plan, res.turn.Outcome.Validation, res.full.BaselineFor(res.localHead))
	withReport := *rec
	withReport.CriterionReport = report
	res.criterionReport = report
	res.criterionGap = withReport.CriterionGap(res.localHead)
	if res.criterionGap != "" && prev != nil && prev.Plan == report.Plan &&
		prev.Candidate == report.Candidate && prev.Decisions == report.Decisions &&
		rec.CriterionGap(prev.Candidate) != "" &&
		len(report.FailedChecks) >= len(prev.FailedChecks) &&
		passedCriteria(plan.Prepared, report) <= passedCriteria(plan.Prepared, prev) {
		report.Stalled = prev.Stalled + 1
	}
	return res
}

func pendingValidation(previous *task.CriterionReport, plan string, checks []task.Check, baselineVerified bool) []string {
	pending := make(map[string]bool)
	if previous != nil && previous.Plan == plan {
		for _, command := range previous.FailedChecks {
			pending[command] = true
		}
	}
	for _, check := range checks {
		if check.Passed || baselineVerified {
			delete(pending, check.Command)
		}
	}
	for _, check := range checks {
		if !check.Passed && !baselineVerified {
			pending[check.Command] = true
		}
	}
	var commands []string
	for command := range pending {
		commands = append(commands, command)
	}
	slices.Sort(commands)
	return commands
}

func passedCriteria(plan *task.PreparedPlan, report *task.CriterionReport) int {
	if report.Evidence.Revision != report.Candidate {
		return 0
	}
	count := 0
	for _, criterion := range plan.Criteria {
		matches, passed := 0, false
		for _, result := range report.Evidence.Results {
			if result.ID == criterion.ID {
				matches++
				passed = result.Passed && strings.TrimSpace(result.Evidence) != ""
			}
		}
		if matches == 1 && passed {
			count++
		}
	}
	return count
}

func criterionPrompt(rec *task.Record, prompt string) string {
	plan := rec.ConfirmedPlan
	if plan == nil || plan.Prepared == nil {
		return prompt
	}
	prompt += "\n\nFor review_ready, set criterionEvidence.revision to the full commit SHA you verified. Report one result in criterionEvidence.results per criterion ID, with passed and concrete evidence from that commit. Use the accepted verification methods within the repository's check policy. Include the command, observed result, or code path that verifies each criterion. Follow any approved decisions that update a requirement. Use blocked with a question for a material product decision. If a hard blocker prevents further work, report failed and explain the blocker. Otherwise fix any gaps and report again.\n"
	if scope := plan.ScopeText(); !strings.Contains(prompt, scope) {
		prompt += "\n" + scope + "\n"
	}
	if criteria := plan.Prepared.CriteriaText(); !strings.Contains(prompt, criteria) {
		prompt += "\n" + criteria
	}
	if answers := approvedScopeDecisions(rec); len(answers) > 0 {
		prompt += "\nApply all approved scope answers below in order. A later answer supersedes an earlier requirement where they conflict. Keep reporting evidence under the original criterion ID.\n"
		for _, answer := range answers {
			prompt += fmt.Sprintf("Question: %s\nDecision: %s\n", answer.Question.Issue, answer.Answer)
		}
	}
	if head, _ := rec.CurrentChange(); head != "" {
		if gap := rec.CriterionGap(head); gap != "" {
			prompt += fmt.Sprintf("\nForeman cannot advance the candidate %s because %s. Address this and report a complete set for the candidate you return.\n", head, gap)
		}
	}
	return prompt
}

func (r *taskRun) repairCriteria(next step, gap string) (step, error) {
	if r.rec.State == task.Failed {
		return stepDone, nil
	}
	fmt.Fprintf(r.log, "foreman: acceptance criterion evidence needs correction: %s\n", gap)
	return next, nil
}
