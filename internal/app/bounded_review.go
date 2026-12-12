package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

const reviewBudgetQuestion = "Continue one more review round or create a handoff for another agent?"

var continueReview = task.Option{Label: "A", Description: "Continue one more round"}
var createHandoff = task.Option{Label: "B", Description: "Create handoff"}

func askReviewBudget(rec *task.Record, reason string, now time.Time) {
	var context strings.Builder
	budget := rec.Delegation.ReviewBudget
	fmt.Fprintf(&context, "%s Foreman completed %d reviews.", reason, budget.Used)
	if review := rec.LatestCompeting(); review != nil && !review.Accepted() {
		for _, finding := range review.Findings {
			fmt.Fprintf(&context, "\n- [%s] %s", finding.Severity, finding.Summary)
		}
	}
	rec.State = task.NeedsDecision
	rec.LastOutcome = &task.Outcome{Status: "review_budget", Summary: reason, At: now}
	rec.Decisions = append(rec.Decisions, task.Decision{AskedAt: now, Question: task.Question{
		Issue: reviewBudgetQuestion, Context: context.String(),
		Options: []task.Option{continueReview, createHandoff}, Recommendation: "B",
		ImpactIfWrong: "Continuing spends one more review. Handoff leaves the worktree and findings for another agent.",
	}})
}

func (r *taskRun) boundedReview() (step, error) {
	a := r.a
	budget := r.rec.Delegation.ReviewBudget
	if budget.Used >= budget.Limit {
		rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			askReviewBudget(cur, "No review rounds remain.", a.Now())
		}))
		r.rec = rec
		return stepDone, err
	}
	rec, ready, err := a.resolveConflicts(r.ctx, r.final, r.rec, r.log)
	if err != nil || !ready {
		r.rec = rec
		return stepDone, err
	}
	r.rec = rec
	if gap := rec.CriterionGap(rec.Delegation.LocalHead); gap != "" {
		return r.repairCriteria(stepImplement, gap)
	}
	latest := rec.LatestCompeting()
	if head, _ := rec.CurrentChange(); len(rec.RecurringBlockers(latest)) > 0 &&
		(latest.BlockerCorrection == nil || latest.BlockerCorrection.Head != head) {
		rec, err := a.update(r.final, rec.Key, existing(func(cur *task.Record) {
			cur.Delegation.Action = &task.Action{Kind: task.FixAdverseAction, Head: head, ReviewRound: latest.Round}
			cur.State = task.Implementing
		}))
		r.rec, r.findings = rec, latest
		return stepImplement, err
	}
	if err := r.enter(task.AdversarialReviewing); err != nil {
		return stepDone, err
	}
	rec = r.rec
	reviewer := a.modelPolicy(rec.Delegation).AdversarialReview.Agent
	if reviewer == "" {
		reviewer = rec.Delegation.Implementer.Agent.Reviewer()
	}
	review, reviewErr := a.codeReview(r.ctx, rec, task.CompetingReview, reviewer, r.log)
	var reused *task.FullResult
	if reviewErr == nil {
		reused = a.reuseReviewedFull(r.ctx, rec, review, r.log)
	}
	rec, err = a.update(r.final, rec.Key, existing(func(cur *task.Record) {
		d := cur.Delegation
		d.Reviewer = reviewer
		if !a.metered {
			addUsage(&cur.Usage, review.Usage)
		}
		if r.ctx.Err() == nil && pauseForQuota(cur, reviewErr, a.Now()) {
			return
		}
		if reviewErr != nil {
			applyReview(cur, task.CompetingReview, reviewer, review, reviewErr, a.Now())
			applyStop(r.ctx, cur, "review", r.log, a.Now())
			return
		}
		d.ReviewBudget.Used++
		applyReview(cur, task.CompetingReview, reviewer, review, nil, a.Now())
		if !review.Clean {
			latest := cur.LatestCompeting()
			d.Action = &task.Action{Kind: task.FixAdverseAction, Head: latest.Head, ReviewRound: latest.Round}
			if d.ReviewBudget.Used == d.ReviewBudget.Limit {
				askReviewBudget(cur, "Blocking findings remain at the review limit.", a.Now())
			}
			return
		}
		d.Action = nil
		if head, _ := cur.CurrentChange(); reused != nil && reused.Covers(head) {
			cur.FullResult = reused
		}
		holdForFinalCheck(cur)
	}))
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	switch {
	case rec.State == task.Implementing && rec.FinalCheckPending():
		return stepFinalCheck, nil
	case rec.State == task.OpeningPR && rec.OpenPending():
		return stepOpenPR, nil
	case rec.State == task.Implementing:
		r.findings = rec.LatestCompeting()
		return stepImplement, nil
	}
	return stepDone, nil
}

// publicationRevision pins both Git revisions before allowing the implementer to
// publish. When either moves, retain the review count and review the new candidate.
func (r *taskRun) publicationRevision() (step, error) {
	a := r.a
	d := r.rec.Delegation
	review := r.rec.LatestCompeting()
	if review == nil || !review.Accepted() || review.Head != d.LocalHead || review.BaseRef != d.BaseRef {
		return stepDone, fmt.Errorf("publication needs an accepted review of the current commit and base")
	}
	head, err := a.Worktrees.Head(r.ctx, d.Worktree)
	if err != nil {
		return stepDone, err
	}
	base, err := a.baselineBase(r.ctx, r.rec)
	if err != nil {
		return stepDone, err
	}
	if base == "" || head == "" {
		return stepDone, fmt.Errorf("publication needs a verified head and remote base")
	}
	if head == review.Head && base == review.BaseHead {
		return stepOpenPR, nil
	}
	if head != review.Head {
		if err := r.verifyCandidateHead(head); err != nil {
			return stepDone, err
		}
	}

	needsValidation := head != review.Head || staleBaseline(r.rec, head, base)
	rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		d := cur.Delegation
		d.LocalHead = head
		d.Action = &task.Action{Kind: task.AdversarialAction, Head: head}
		cur.State = task.AdversarialReviewing
		if needsValidation {
			requireCandidateValidation(cur, head, base)
		}
		if d.ReviewBudget.Used >= d.ReviewBudget.Limit {
			askReviewBudget(cur, "The reviewed commit or its base moved before publication.", a.Now())
		}
	}))
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	if rec.State == task.NeedsDecision {
		return stepDone, nil
	}
	if needsValidation {
		return stepFinalCheck, nil
	}
	return stepReview, nil
}

// verifyCandidateHead checks that a manually changed revision still belongs to
// this task's clean branch and has not moved again while being checked.
func (r *taskRun) verifyCandidateHead(head string) error {
	d := r.rec.Delegation
	candidate, err := r.a.Worktrees.ReviewHead(r.ctx, d.Worktree, d.Branch, d.CheckpointHead)
	if err != nil {
		return fmt.Errorf("verify the changed candidate: %w", err)
	}
	if candidate != head {
		return fmt.Errorf("the worktree head changed while verifying the candidate")
	}
	return nil
}

func staleBaseline(rec *task.Record, head, base string) bool {
	return rec.FullResult.BaselineFor(head) && rec.FullResult.Baseline.BaseRevision != base
}

func requireCandidateValidation(rec *task.Record, head, base string) {
	rec.Delegation.Action = &task.Action{Kind: task.FinalCheckAction, Head: head, BaseHead: base}
	rec.FullResult = nil
	rec.Validation = nil
	rec.State = task.Implementing
}

// priorityNotes keeps lower-priority findings visible on the PR opened after a
// clean gate. The approved change need not add a commit to address them.
func priorityNotes(rec *task.Record) string {
	review := rec.LatestCompeting()
	if rec.ConfirmedPlan == nil || review == nil || len(review.Findings) == 0 || !review.Accepted() {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Advisory review findings\n")
	for _, f := range review.Findings {
		fmt.Fprintf(&b, "\n- [%s] %s", f.Severity, strings.Join(strings.Fields(f.Summary), " "))
	}
	return b.String()
}
