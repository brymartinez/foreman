package app

import (
	"errors"
	"fmt"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func (r *taskRun) prepareConfirmedPlan(plan *task.ConfirmedPlan) (step, error) {
	a := r.a
	if err := r.enter(task.Planning); err != nil {
		return stepDone, err
	}
	d := r.rec.Delegation
	target := a.modelPolicy(d).Planning
	res := turnResult{}
	var prepared *task.PreparedPlan
	adapter := a.Agents[target.Agent]
	if adapter == nil {
		res.err = fmt.Errorf("planning agent %s is not configured", target.Agent)
	} else if err := a.checkAccount(r.ctx, r.rec); err != nil {
		res.err = err
	} else {
		prompt := fmt.Sprintf(`Prepare the implementation plan for %s on branch %s, based on %s.
Read the repository and its instructions. Do not edit files, commit, push, or open a pull request.
Use the confirmed issue brief as the agreed scope and the outline as context. Keep all agreed requirements.
If a material scope decision is needed, return blocked with a question. If a hard blocker prevents planning, explain it.
Return planned with preparedPlan.steps in implementation order and preparedPlan.criteria.
For every confirmed requirement below, return exactly one criterion with its sourceId and verbatim requirement text.
Give each criterion a concrete verification method within the repository's validation policy.
If a later approved answer supersedes a requirement, keep its ID and original text and verify the updated behavior from the answer.
Use an empty sourceId for an extra criterion.
Foreman assigns the criterion IDs. Set documents to null.

## Confirmed scope

%s

## Confirmed outline

%s

## Confirmed requirements

%s`, r.rec.Repo, d.Branch, d.BaseRef, plan.ScopeText(), plan.Text, plan.RequirementsText())
		if answers := approvedScopeDecisions(r.rec); len(answers) > 0 {
			prompt += "\nApply the approved answers in order. A later answer supersedes an earlier requirement where they conflict.\n" + agent.ResumeMessage(answers, nil, true, true)
		}
		res.turn, res.err = a.callRole(r.ctx, r.rec, adapter, agent.StartInput{
			Worktree: d.Worktree, Log: r.log, MaxBudgetUSD: a.ImplementerBudgetUSD,
			Stage: task.StagePlan, Step: agent.StepPlan, Model: target.Model, ReasoningEffort: target.ReasoningEffort, Prompt: prompt,
		}, task.Action{Kind: task.PlanAction})
	}
	stale := false
	if res.err == nil {
		switch out := res.turn.Outcome; out.Status {
		case agent.Planned:
			prepared, res.err = out.PreparedPlan.Checked()
			if res.err == nil {
				res.err = plan.CheckCoverage(prepared)
			}
			if res.err == nil {
				issue, err := a.TriageIssue(r.ctx, r.rec.Key)
				stale = err == nil && task.DescriptionFingerprint(issue.Body) != plan.Fingerprint
				if stale {
					err = errors.New("issue changed during planning; confirm updated triage")
				}
				res.err = err
			}
		case agent.Blocked, agent.FailedRun:
		default:
			res.err = fmt.Errorf("planning turn returned %s instead of planned, blocked, or failed", out.Status)
		}
	}
	rec, err := a.finishTurn(r.ctx, r.final, r.rec.Key, "planning", res, func(cur *task.Record) {
		applyTurnResult(cur, res, a.Now())
		if stale {
			cur.ConfirmedPlan.Stale = true
			failTask(cur, task.FailurePlanSources, res.err.Error(), a.Now())
		}
		if res.err == nil && prepared != nil {
			cur.ConfirmedPlan.Prepared = prepared
			cur.Delegation.PlanScopeDigest = cur.Delegation.ScopeDigest
			cur.Delegation.PlanDigest = task.Digest(plan.Fingerprint + "\n" + cur.ConfirmedPlan.Brief())
			cur.State = task.Implementing
		}
	}, r.log)
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	if res.err != nil || prepared == nil {
		return stepDone, nil
	}
	return stepImplement, nil
}
