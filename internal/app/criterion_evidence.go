package app

import (
	"fmt"
	"strings"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

const maxCriterionRepairs = 2

func checkCriterionEvidence(rec *task.Record, res turnResult) turnResult {
	plan := rec.ConfirmedPlan
	if plan == nil || plan.Prepared == nil || res.err != nil || res.turn.Outcome.Status != agent.ReviewReady {
		return res
	}
	report := &task.CriterionReport{Plan: rec.Delegation.PlanDigest}
	if evidence := res.turn.Outcome.CriterionEvidence; evidence != nil {
		report.Evidence = *evidence
	}
	res.criterionReport = report
	res.criterionGap = report.Gap(plan.Prepared, report.Plan, res.localHead)
	return res
}

func criterionPrompt(rec *task.Record, prompt string) string {
	plan := rec.ConfirmedPlan
	if plan == nil || plan.Prepared == nil {
		return prompt
	}
	prompt += "\n\nFor review_ready, set criterionEvidence.revision to the full commit SHA you verified. Report one result in criterionEvidence.results per criterion ID, with passed and concrete evidence from that commit. Use the accepted verification methods within the repository's check policy. Include the command, observed result, or code path that verifies each criterion. Follow any approved decisions that update a requirement. Use blocked for a material product decision or a hard blocker that needs the maintainer. Otherwise fix any gaps and report again.\n"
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

// repairCriteria uses the runner's existing implementer actions. The saved
// report and action let a restart pick up where it left off.
func (r *taskRun) repairCriteria(next step, gap string) (step, error) {
	if r.criterionRepairs < maxCriterionRepairs {
		r.criterionRepairs++
		fmt.Fprintf(r.log, "foreman: acceptance criterion evidence needs correction: %s\n", gap)
		return next, nil
	}
	rec, err := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		failTask(cur, task.FailureValidation, "acceptance criterion evidence still incomplete: "+gap, r.a.Now())
	}))
	r.rec = rec
	return stepDone, err
}
