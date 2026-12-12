package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func (a App) codeReview(ctx context.Context, rec *task.Record, kind task.ReviewKind, chosen task.Agent, log io.Writer) (agent.ReviewOutcome, error) {
	d := rec.Delegation
	reviewer, ok := a.Agents[chosen]
	if !ok {
		return agent.ReviewOutcome{}, fmt.Errorf("reviewer %s is not configured", chosen)
	}
	final := kind == task.FinalReview
	var base string
	if final {
		standard := rec.StandardApproval()
		if standard == nil {
			return agent.ReviewOutcome{}, errors.New("final review requires standard approval of the candidate")
		}
		base = standard.BaseHead
	} else {
		var err error
		base, err = a.Worktrees.ReviewBase(ctx, d.Worktree, d.BaseRef)
		if err != nil {
			return agent.ReviewOutcome{}, fmt.Errorf("read the review base: %w", err)
		}
	}
	head, _ := rec.CurrentChange()
	if base == "" || head == "" {
		return agent.ReviewOutcome{}, errors.New("code review requires a verified base and head")
	}
	self := kind == task.SelfReview
	purpose := "competing_review"
	switch {
	case final:
		purpose = "final_adversarial_review"
	case self:
		purpose = "self_review"
	}
	if err := a.startAttempt(ctx, rec); err != nil {
		return agent.ReviewOutcome{}, err
	}
	fmt.Fprintf(log, "foreman: %s reviewing %s (round %d, %s)\n", reviewer.Name(), reviewTarget(rec), len(rec.Reviews)+1, purpose)
	action := task.Action{Kind: task.SelfReviewAction, BaseRef: d.BaseRef, BaseHead: base, Head: head}
	switch {
	case final:
		action.Kind = task.FinalReviewAction
	case !self:
		action.Kind = task.AdversarialAction
	}
	models := a.modelPolicy(d)
	model := models.AdversarialReview
	if self {
		model = models.Implementation
	}
	previous := rec.LatestCompeting()
	if final {
		previous = rec.LatestFinal()
	} else if rec.ConfirmedPlan != nil && !self {
		if previous != nil && !previous.Skipped && previous.Head != "" &&
			previous.BaseRef == action.BaseRef && previous.BaseHead == base {
			if _, err := a.Worktrees.ChangedPaths(ctx, d.Worktree, previous.Head, head); err == nil {
				action.FromHead = previous.Head
			}
		}
	} else if rec.ConfirmedPlan == nil && d.Action != nil && d.Action.Kind == action.Kind &&
		d.Action.Head == head && d.Action.BaseHead == base && d.Action.BaseRef == d.BaseRef &&
		d.Action.FromHead != "" && d.Action.FromHead != head {
		if paths, err := a.Worktrees.ChangedPaths(ctx, d.Worktree, d.Action.FromHead, head); err == nil && len(paths) > 0 {
			action.FromHead = d.Action.FromHead
		}
	}
	fullRevision := ""
	if !self && !final && rec.Delegation.FullSuiteGate && !rec.FullResult.Covers(head) && rec.FullResult != nil && rec.FullResult.Covered {
		fullRevision = rec.FullResult.Revision
	}
	brief := agent.ReviewBrief{Final: final, BaseHead: base, FromHead: action.FromHead, Head: head, Passes: a.reviewRounds(), FullSuiteRevision: fullRevision}
	if p := rec.ConfirmedPlan; p != nil {
		brief.Acceptance = p.ScopeText()
		if p.Prepared != nil {
			brief.Acceptance += "\n\n" + p.Prepared.CriteriaText()
		}
		brief.ScopeDecisions = approvedScopeDecisions(rec)
	}
	if rec.ConfirmedPlan != nil {
		brief.PreviousBlockers = previous.OpenBlockers()
		if previous != nil && previous.BlockerCorrection != nil && previous.BlockerCorrection.Head == head {
			brief.CorrectionEvidence = previous.BlockerCorrection.Evidence
		}
	}
	in := agent.StartInput{
		Worktree: d.Worktree, Log: log, MaxBudgetUSD: a.ReviewerBudgetUSD,
		Model: model.Model, ReasoningEffort: model.ReasoningEffort,
		Prompt:  agent.ReviewPrompt(brief),
		Purpose: purpose, Step: agent.StepReview,
	}
	if _, err := a.beginAction(ctx, rec, action); err != nil {
		return agent.ReviewOutcome{}, err
	}
	out, err := reviewer.Review(ctx, in)
	if out.Skipped && err == nil {
		err = errors.New("review must complete before the task can advance")
	}
	for _, limitation := range out.Limitations {
		if limitation.Blocking && err == nil {
			err = fmt.Errorf("review incomplete for %s: %s", limitation.Behavior, limitation.Reason)
		}
	}
	if rec.ConfirmedPlan != nil && !self && err == nil {
		err = reconcileBlockers(&out, previous, len(rec.Reviews)+1)
		slices.SortStableFunc(out.Findings, func(a, b task.Finding) int {
			return strings.Compare(a.Severity, b.Severity)
		})
	}
	out.BaseRef, out.BaseHead, out.FromHead = d.BaseRef, base, action.FromHead
	return out, err
}

func approvedScopeDecisions(rec *task.Record) []task.Decision {
	var decisions []task.Decision
	for _, decision := range rec.Decisions {
		if decision.Answer == "" || decision.BaselineValidation {
			continue
		}
		switch decision.Question.Issue {
		case reviewBudgetQuestion, replaceSessionQuestion:
			continue
		}
		decisions = append(decisions, decision)
	}
	return decisions
}
