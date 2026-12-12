package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/task"
)

// DefaultFixRounds caps the fix and re-review cycles per developer decision.
const DefaultFixRounds = 3

// DefaultReviewRounds is how many passes the reviewer makes over a PR.
const DefaultReviewRounds = 1

// RunTask is the body of the detached runner. It drives implement → verify PR →
// review → fix until the review is clean, the task needs the developer, or it fails.
// Every step's result is written to the task file before the next one starts.
func (a App) RunTask(ctx context.Context, key task.Key, pid int, token string, log io.Writer) error {
	rec, err := a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil || cur.Delegation == nil || !cur.State.Runnable() {
			return nil, errors.New("task is not in a stage a runner drives; nothing to run")
		}
		// Only the runner the task's launch spawned may work it. Any other would share
		// the worktree and the task file with that one.
		if !ownsLaunch(cur, token) {
			return nil, errors.New("this runner does not hold the task's launch; another launch owns the task")
		}
		cur.Delegation.Launch = nil
		d := cur.Delegation
		d.RunnerPID = pid
		// Older runners saved the approved push only in the active action.
		if action := d.Action; cur.ConfirmedPlan != nil && d.BeforePR() && d.Publication == nil &&
			action != nil && action.Kind == task.PublishAction && action.Started &&
			action.Head != "" && action.BaseHead != "" && action.BaseRef == d.BaseRef {
			d.Publication = &task.PublicationIntent{Head: action.Head, BaseHead: action.BaseHead, BaseRef: action.BaseRef}
		}
		return cur, nil
	})
	if err != nil {
		return err
	}
	final := context.WithoutCancel(ctx)
	a = a.meterAgents(key)
	defer func() {
		last, err := a.update(final, key, existing(func(cur *task.Record) {
			if cur.Delegation.RunnerPID == pid {
				cur.Delegation.RunnerPID = 0
			}
		}))
		if err != nil {
			fmt.Fprintf(log, "foreman: runner %d could not record its final state: %v\n", pid, err)
			return
		}
		summary := ""
		if last.LastOutcome != nil {
			summary = ": " + last.LastOutcome.Summary
		}
		fmt.Fprintf(log, "foreman: runner %d finished: %s%s\n", pid, last.State, summary)
	}()
	if a.MaxReviewRounds > 0 && rec.ConfirmedPlan == nil {
		_, err := a.update(final, key, existing(func(cur *task.Record) {
			stamp := cur.Delegation.StartedAt
			if stamp.IsZero() {
				stamp = a.Now()
			}
			if err := a.saveManualHandoff(cur, stamp, a.Now()); err != nil {
				failTask(cur, task.FailurePlanSources, err.Error(), a.Now())
			}
		}))
		return err
	}
	if stop := pendingStopDecision(rec); stop != nil {
		path, err := a.writeStopHandoff(rec, *stop)
		if err != nil {
			fmt.Fprintf(log, "foreman: could not write manual handoff: %v\n", err)
		} else {
			fmt.Fprintf(log, "foreman: manual handoff written to %s\n", path)
		}
		_, err = a.update(final, rec.Key, existing(func(cur *task.Record) {
			now := a.Now()
			failTask(cur, task.FailureMaintainerStop, stopSummary(cur), now)
			markDelivered(cur, now)
		}))
		return err
	}
	if rec, err = a.logRoute(ctx, rec, log); err != nil {
		return err
	}
	if _, err := a.readRunScope(ctx, rec); err != nil {
		_, saveErr := a.update(final, rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePlanSources, err.Error(), a.Now())
		}))
		return saveErr
	}

	if rec.Delegation.ConflictPending {
		// The gate found the handed-over PR conflicting with its base. A repair
		// that worked leaves a new head to review; anything else is the developer's.
		if rec, err = a.repairConflict(ctx, final, rec, log); err != nil || !rec.State.Reviewing() {
			return err
		}
	}
	var feedback []PRComment
	if a.ReplyToPRFeedback {
		// A resumed task answers the comments on its PR first.
		var done bool
		feedback, rec, done, err = a.unanswered(ctx, final, rec, log)
		if err != nil || done {
			return err
		}
	} else if len(rec.UnhandledFeedback()) > 0 && rec.Delegation.PR != 0 && reviewCovers(rec, rec.Delegation.PRHead) {
		var current bool
		if rec, current, err = a.currentPR(ctx, final, rec); err != nil {
			return err
		}
		if current && reviewCovers(rec, rec.Delegation.PRHead) && !rec.FinalCheckPending() {
			// A task left by the old feedback flow already passed review. Hand it
			// back without resuming the implementer on the same comments.
			_, _, planErr := a.reviewRequirements(ctx, rec)
			_, err = a.update(final, rec.Key, existing(func(cur *task.Record) {
				cur.State = task.WaitingForCI
				if planErr == nil && handsOverNow(cur, cur.CI) {
					cur.State = task.ReadyForHuman
				}
				cur.Feedback = nil
			}))
			return err
		}
	}
	r := &taskRun{a: a, ctx: ctx, final: final, log: log, rec: rec, feedback: feedback,
		forcePlan: rec.Delegation.PR != 0 && !rec.PlanPosted()}
	if err := r.loop(firstStep(rec, len(feedback))); err != nil {
		return err
	}
	if r.rec.State == task.Paused {
		return nil
	}
	a.recordOutcome(r.rec, log)
	a.learnAfterRun(r.rec, log)
	return nil
}

// logRoute writes the route line once per routing decision, ahead of the run's
// agent:model:step lines, so the log says which profile ran and why.
func (a App) logRoute(ctx context.Context, rec *task.Record, log io.Writer) (*task.Record, error) {
	d := rec.Delegation
	if d.Profile == nil || d.RouteLogged {
		return rec, nil
	}
	fmt.Fprintf(log, "route:%s:%s:%s\n", d.Profile.Name, d.Profile.Agent, strings.Join(strings.Fields(d.RouteReason), " "))
	return a.update(ctx, rec.Key, existing(func(cur *task.Record) { cur.Delegation.RouteLogged = true }))
}

// step is one phase of a run. Each step's method returns the step that follows it.
type step int

const (
	stepImplement    step = iota // an implementer turn that plans, implements, or fixes findings
	stepAnswer                   // an implementer turn that answers waiting PR comments
	stepPickUpReview             // verify a PR head the last run left unreviewed
	stepReview                   // resolve merge conflicts, then review the PR head or local commit
	stepOpenPR                   // push a cleanly reviewed local commit and open its PR
	stepHandover                 // read comments that arrived during the run
	stepFinalCheck               // supply the full-suite result a cleanly reviewed change needs
	stepDone
)

// firstStep is where a run starts once any conflict repair is done: waiting comments
// first, then a reviewed local commit that has no PR, then a verified PR head or a
// local commit that has no review, and otherwise an implementer turn.
func firstStep(rec *task.Record, waiting int) step {
	if action := rec.Delegation.Action; action != nil {
		switch action.Kind {
		case task.PublishAction:
			return stepOpenPR
		case task.MergeAction:
			if len(rec.Undelivered()) != 0 {
				return stepImplement
			}
			return stepReview
		case task.FinalCheckAction:
			return stepFinalCheck
		case task.SelfReviewAction, task.AdversarialAction, task.FinalReviewAction:
			if rec.Delegation.PR != 0 {
				return stepPickUpReview
			}
			return stepReview
		case task.FeedbackAction:
			if waiting > 0 {
				return stepAnswer
			}
		default:
			return stepImplement
		}
	}
	switch {
	case waiting > 0:
		return stepAnswer
	case rec.Delegation.PlanImplementationPending:
		return stepImplement
	case rec.OpenPending():
		return stepOpenPR
	case rec.ReviewPending() && rec.LocalReview():
		return stepReview
	case rec.ReviewPending():
		return stepPickUpReview
	case rec.FinalCheckPending():
		return stepFinalCheck
	case rec.FinalReviewPending():
		return stepReview
	}
	return stepImplement
}

// taskRun is the state one RunTask carries between steps. ctx stops the agents;
// final writes results to the task file even after ctx is cancelled.
type taskRun struct {
	a          App
	ctx, final context.Context
	log        io.Writer
	rec        *task.Record
	findings   *task.Review // the latest review's findings, for the next fix turn
	feedback   []PRComment  // the comments the next stepAnswer answers
	rounds     int          // how many times this run has answered comments
	plan       issuePlan    // the plan on the issue, read before a planning turn
	scope      confirmedScope
	forcePlan  bool // an open PR entered this run without planning documents
	// selfPassed is set when this run's self-review just passed the change, so the
	// competing review of the same change follows without a second conflict check.
	selfPassed bool
}

func (r *taskRun) loop(next step) error {
	for next != stepDone {
		var stopped bool
		var err error
		next, stopped, err = r.scopeBoundary(next)
		if err != nil || stopped {
			return err
		}
		switch next {
		case stepImplement:
			next, err = r.implement()
		case stepAnswer:
			next, err = r.answer()
		case stepPickUpReview:
			next, err = r.pickUpReview()
		case stepReview:
			next, err = r.review()
		case stepOpenPR:
			next, err = r.openPR()
		case stepHandover:
			next, err = r.handover()
		case stepFinalCheck:
			next, err = r.finalCheck()
		default:
			return fmt.Errorf("unknown run step %d", next)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// scopeBoundary re-reads triage before every stage. A changed scope invalidates
// prior plan and code reviews. A missing or unreadable scope stops the run.
func (r *taskRun) scopeBoundary(next step) (step, bool, error) {
	if plan := r.rec.ConfirmedPlan; plan != nil {
		if plan.NeedsPlanning() && r.rec.Delegation.BeforePR() {
			if plan.Prepared != nil || len(r.rec.Reviews) != 0 || r.rec.Delegation.Publication != nil {
				if stopped, err := r.recoverUnmappedPublication(); stopped || err != nil {
					return stepDone, true, err
				}
			}
			if plan.Prepared != nil || next != stepImplement {
				rec, err := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
					cur.ConfirmedPlan.Prepared = nil
					cur.CriterionReport = nil
					d := cur.Delegation
					d.Action = nil
					d.Planner.ID, d.Implementer.ID = "", ""
					d.PlanDigest, d.PlanScopeDigest = "", ""
					cur.State = task.Planning
				}))
				r.rec = rec
				return stepImplement, false, err
			}
		}
		if next != stepImplement || !firstConfirmedTurn(r.rec) {
			return next, false, nil
		}
		issue, err := r.a.TriageIssue(r.ctx, r.rec.Key)
		if err == nil && plan.Fingerprint == task.DescriptionFingerprint(issue.Body) {
			return next, false, nil
		}
		if err == nil {
			err = errors.New("issue changed before implementation; confirm an updated triage plan")
		}
		rec, saveErr := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			cur.ConfirmedPlan.Stale = issue.State == "open"
			failTask(cur, task.FailurePlanSources, err.Error(), r.a.Now())
		}))
		r.rec = rec
		return stepDone, true, saveErr
	}

	scope, err := r.a.readRunScope(r.ctx, r.rec)
	if err != nil {
		rec, saveErr := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePlanSources, err.Error(), r.a.Now())
		}))
		r.rec = rec
		return stepDone, true, saveErr
	}
	r.scope = scope
	if r.rec.Delegation.ScopeDigest != scope.digest {
		r.findings = nil
		invalidateAction := r.rec.Delegation.ScopeDigest != "" || r.rec.PlanPosted()
		rec, err := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			cur.Delegation.ScopeDigest = scope.digest
			cur.Delegation.PlanScopeDigest = ""
			cur.Delegation.PlanDigest = ""
			if invalidateAction {
				cur.Delegation.Action = nil
			}
		}))
		if err != nil {
			return stepDone, true, err
		}
		r.rec = rec
	}
	if r.rec.Delegation.PlanDigest != "" && (r.rec.Delegation.LocalDocuments || r.rec.PlanPosted()) {
		plan, err := r.a.readIssuePlan(r.ctx, r.rec)
		if err != nil {
			rec, saveErr := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
				failTask(cur, task.FailurePlanSources, fmt.Sprintf("reading checked planning documents failed: %v", err), r.a.Now())
			}))
			r.rec = rec
			return stepDone, true, saveErr
		}
		if plan.complete() && r.rec.Delegation.PlanScopeDigest == scope.digest && legacyPlanDigest(plan) == r.rec.Delegation.PlanDigest {
			// The old four-document check still covers the same triage and comments.
			// Save the two-document digest without starting a new planning turn.
			rec, err := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
				cur.Delegation.PlanDigest = planDigest(plan.texts())
				cur.Plan = slices.DeleteFunc(cur.Plan, func(c task.PlanComment) bool {
					return !slices.Contains(task.PlanDocs, c.Doc)
				})
			}))
			if err != nil {
				return stepDone, true, err
			}
			r.rec = rec
		} else if !plan.complete() || plan.staleLocal(r.rec) || plan.digest(r.rec) != r.rec.Delegation.PlanDigest {
			r.findings = nil
			rec, err := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
				cur.Delegation.PlanScopeDigest = ""
				cur.Delegation.PlanDigest = ""
				cur.Delegation.Action = nil
			}))
			if err != nil {
				return stepDone, true, err
			}
			r.rec = rec
		}
	}
	if next != stepImplement && (r.planNeeded() || r.rec.Delegation.PlanImplementationPending) {
		return stepImplement, false, nil
	}
	return next, false, nil
}

func (r *taskRun) planNeeded() bool {
	return r.a.needsPlan(r.rec) || (r.forcePlan && !r.rec.PlanPosted())
}

// implement runs an implementer turn with the open findings, if any. A posted plan
// goes straight on to an implementation turn; a PR goes to review.
func (r *taskRun) implement() (step, error) {
	a := r.a
	if r.findings == nil && r.rec.Delegation.Action != nil && !r.planNeeded() {
		round := r.rec.Delegation.Action.ReviewRound
		for i := range r.rec.Reviews {
			if r.rec.Reviews[i].Round == round {
				r.findings = &r.rec.Reviews[i]
				break
			}
		}
	}
	if r.findings == nil && r.rec.Delegation.Action == nil && !r.planNeeded() && !r.rec.Delegation.PlanImplementationPending {
		head, _ := r.rec.CurrentChange()
		if latest := r.rec.LatestReview(); latest != nil && (!r.rec.Delegation.LocalDocuments || r.rec.ScopeCovered(latest)) && !latest.Accepted() && !latest.Skipped &&
			!latest.AllFindingsRejected() && latest.Head != "" && latest.Head == head {
			r.findings = latest
		}
	}
	if plan := r.rec.ConfirmedPlan; plan != nil && plan.NeedsPlanning() {
		return r.prepareConfirmedPlan(plan)
	}
	if r.planNeeded() {
		if err := r.enter(task.Planning); err != nil {
			return stepDone, err
		}
		if restored, next, err := r.restorePlanDraft(); restored || err != nil {
			return next, err
		}
		if ok, err := r.reconcilePlan(); err != nil || !ok {
			return stepDone, err
		}
	}
	during, stage := "implementation", task.Implementing
	req := turnRequest{findings: r.findings, forcePlan: r.forcePlan && !r.rec.PlanPosted(), planSources: r.plan.texts()}
	if r.planNeeded() {
		during, stage = "planning", task.Planning
	}
	if err := r.enter(stage); err != nil {
		return stepDone, err
	}
	res := a.runTurn(r.ctx, r.rec, req, a.verifiedPR(r.log), r.log)
	if res.err == nil && res.turn.Outcome.Status == agent.PlanRevision && (!r.rec.Delegation.LocalDocuments || stage != task.Implementing) {
		res.err = errors.New("plan_revision requires a local implementation turn")
	}
	if stage == task.Planning && res.err == nil && res.turn.Outcome.Status != agent.Planned && res.turn.Outcome.Status != agent.Blocked && res.turn.Outcome.Status != agent.FailedRun {
		res.err = fmt.Errorf("planning turn returned %s instead of planned, blocked, or failed", res.turn.Outcome.Status)
	}
	rec, err := a.finishTurn(r.ctx, r.final, r.rec.Key, during, res, func(cur *task.Record) {
		applyTurnResult(cur, res, a.Now())
		if res.err == nil && res.criterionGap == "" && finishesChange(res.turn.Outcome.Status) {
			cur.Delegation.PlanImplementationPending = false
			if r.findings != nil && stage == task.Implementing {
				head, _ := cur.CurrentChange()
				kind := cur.Delegation.InitialReviewAction()
				if r.findings.Kind != task.SelfReview || cur.SelfReviewPassed() {
					kind = task.AdversarialAction
				}
				cur.Delegation.Action = &task.Action{
					Kind: kind, Head: head, FromHead: r.findings.Head,
					BaseRef: r.findings.BaseRef, BaseHead: r.findings.BaseHead,
				}
				if res.turn.Outcome.Status == agent.PROpened {
					cur.State = cur.ReviewStage()
				}
			}
		}
		if res.err == nil && res.turn.Outcome.Status == agent.PlanRevision {
			d := cur.Delegation
			d.PlanRevision = res.turn.Outcome.Summary
			d.PlanImplementationPending = true
			d.PlanDigest, d.PlanScopeDigest = "", ""
			d.Action = nil
			d.Planner.ID = ""
			cur.State = task.Planning
		}
		if res.err == nil && res.turn.Outcome.Status == agent.Planned {
			cur.Delegation.PlanDraft = &task.PlanDraft{Scope: r.scope.digest, Fingerprint: r.plan.fingerprint, Documents: mergePlanTexts(r.plan.texts(), res.turn.Outcome.Documents), Sources: r.plan.texts()}
		}
		if res.err == nil && res.turn.Outcome.Status == agent.Checkpoint {
			cur.Delegation.CheckpointHead = res.checkpointHead
			cur.Delegation.CheckpointNext = res.turn.Outcome.NextObjective
			cur.Delegation.Checkpoints++
			cur.Delegation.Implementer.ID = ""
			cur.Validation = res.turn.Outcome.Validation
		}
	}, r.log)
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	if res.criterionGap != "" {
		return r.repairCriteria(stepImplement, res.criterionGap)
	}
	if res.err == nil && res.turn.Outcome.Status == agent.PlanRevision {
		r.findings = nil
		return stepImplement, nil
	}
	if res.err == nil && res.turn.Outcome.Status == agent.Planned {
		_, next, err := r.restorePlanDraft()
		return next, err
	}
	if res.err == nil && res.turn.Outcome.Status == agent.Checkpoint {
		return stepImplement, nil
	}
	if res.err == nil && res.turn.Outcome.Status == agent.ReviewReady && rec.State == task.Implementing {
		return stepReview, nil
	}
	if !rec.State.Reviewing() {
		return stepDone, nil
	}
	return stepReview, nil
}

// answer runs an implementer turn on the waiting comments. A turn that pushed a
// change goes to the reviewer like any other change.
func (r *taskRun) answer() (step, error) {
	r.rounds++
	comments := r.feedback
	r.feedback = nil
	if err := r.enter(task.Implementing); err != nil {
		return stepDone, err
	}
	rec, err := r.a.answerFeedback(r.ctx, r.final, r.rec, comments, r.log)
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	switch {
	case !rec.State.Reviewing() && rec.State != task.WaitingForCI && rec.State != task.ReadyForHuman:
		// Blocked, failed, or stopped. The comments stay unanswered, so the next run
		// asks for them again.
		return stepDone, nil
	case rec.FinalCheckPending():
		return stepFinalCheck, nil
	case !rec.ReviewPending():
		// A turn that pushed nothing leaves the code its review already covers, so
		// there is nothing to review and the task goes back to the developer.
		return stepHandover, nil
	}
	return stepReview, nil
}

// pickUpReview takes up a verified PR whose head has no review. A PR that is no longer
// open can't be reviewed, so the implementer takes over.
func (r *taskRun) pickUpReview() (step, error) {
	a := r.a
	pr, err := a.verifyPR(r.ctx, r.rec, agent.Outcome{PRNumber: r.rec.Delegation.PR})
	if err != nil {
		fmt.Fprintf(r.log, "foreman: can't review PR #%d (%v); implementing instead\n", r.rec.Delegation.PR, err)
		return stepImplement, nil
	}
	rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		d := cur.Delegation
		if pr.HeadSHA != d.PRHead || (pr.BaseRefName != "" && "origin/"+pr.BaseRefName != d.BaseRef) {
			d.Action = &task.Action{Kind: d.InitialReviewAction(), Head: pr.HeadSHA}
		}
		applyPRHead(cur, pr)
	}))
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	fmt.Fprintf(r.log, "foreman: PR #%d head %s has no review yet; reviewing\n", pr.Key.Number, short(pr.HeadSHA))
	return stepReview, nil
}

// review checks the current change. A task starts with its configured review.
// Findings go back to the implementer. A clean competing review advances the task.
func (r *taskRun) review() (step, error) {
	if r.rec.ConfirmedPlan != nil {
		return r.boundedReview()
	}
	a := r.a
	// Every change, including the first and one after a fix, is reviewed as a PR that
	// merges cleanly into its latest base. Check before the first review of the change.
	rec := r.rec
	if !r.selfPassed {
		var ready bool
		var err error
		if rec, ready, err = a.resolveConflicts(r.ctx, r.final, r.rec, r.log); err != nil || !ready {
			return stepDone, err
		}
		r.rec = rec
	}
	r.selfPassed = false
	var err error
	title, body, reviewErr := a.reviewDescription(r.ctx, rec)
	if reviewErr == nil && !rec.LocalReview() {
		digest := task.ProposalDigest(title, body)
		if rec.Delegation.PRDigest != digest {
			if rec, err = a.update(r.final, rec.Key, existing(func(cur *task.Record) {
				cur.Delegation.PRDigest = digest
			})); err != nil {
				return stepDone, err
			}
			r.rec = rec
		}
	}
	if pending := rec.Delegation.Action; reviewErr == nil && pending != nil &&
		pending.Kind == task.AdversarialAction && pending.BaseHead != "" {
		base, baseErr := a.Worktrees.ReviewBase(r.ctx, rec.Delegation.Worktree, rec.Delegation.BaseRef)
		if baseErr != nil {
			reviewErr = baseErr
		} else if base != pending.BaseHead || pending.BaseRef != rec.Delegation.BaseRef {
			rec, err = a.update(r.final, rec.Key, existing(func(cur *task.Record) {
				cur.Delegation.Action = &task.Action{Kind: cur.Delegation.InitialReviewAction()}
			}))
			if err != nil {
				return stepDone, err
			}
			r.rec = rec
		}
	}
	kind := rec.NextReview()
	reviewer := rec.Delegation.Implementer.Agent
	if kind == task.CompetingReview {
		reviewer = a.modelPolicy(rec.Delegation).AdversarialReview.Agent
		if reviewer == "" {
			reviewer = rec.Delegation.Reviewer
		}
		if reviewer == "" {
			reviewer = rec.Delegation.Implementer.Agent.Reviewer()
		}
	}
	if reviewErr == nil {
		_, _, reviewErr = a.reviewRequirements(r.ctx, rec)
	}
	if err := r.enter(rec.ReviewStage()); err != nil {
		return stepDone, err
	}
	rec = r.rec
	var review agent.ReviewOutcome
	if reviewErr == nil {
		review, reviewErr = a.codeReview(r.ctx, rec, kind, reviewer, r.log)
	}
	if reviewErr == nil {
		_, _, reviewErr = a.reviewRequirements(r.ctx, rec)
	}
	// Findings return to the implementer. At the self-review limit it must reject
	// them with evidence or ask the developer before making another correction.
	atLimit := reviewErr == nil && !review.Clean && rec.ChangeRequestsSinceDecision()+1 > a.fixRounds()
	var reused *task.FullResult
	if reviewErr == nil && kind == task.CompetingReview {
		reused = a.reuseReviewedFull(r.ctx, rec, review, r.log)
	}
	if rec, err = a.update(r.final, rec.Key, existing(func(cur *task.Record) {
		if kind == task.CompetingReview {
			cur.Delegation.Reviewer = reviewer
		}
		if r.ctx.Err() == nil && pauseForQuota(cur, reviewErr, a.Now()) {
			if !a.metered {
				addUsage(&cur.Usage, review.Usage)
			}
			return
		}
		applyReview(cur, kind, reviewer, review, reviewErr, a.Now())
		if reviewErr == nil {
			cur.Delegation.Action = nil
			if kind == task.SelfReview && review.Clean {
				head, _ := cur.CurrentChange()
				cur.Delegation.Action = &task.Action{Kind: task.AdversarialAction, Head: head, BaseRef: review.BaseRef, BaseHead: review.BaseHead}
			}
			if !review.Clean {
				fix := task.FixSelfAction
				if kind == task.CompetingReview {
					fix = task.FixAdverseAction
				}
				latest := cur.LatestReview()
				cur.Delegation.Action = &task.Action{Kind: fix, Head: latest.Head, ReviewRound: latest.Round}
			}
		}
		if reviewErr != nil {
			applyStop(r.ctx, cur, "review", r.log, a.Now())
		}
		if !a.metered {
			addUsage(&cur.Usage, review.Usage)
		}
		// Findings put the task back to IMPLEMENTING; only they can reach the limit.
		if atLimit && kind == task.CompetingReview && cur.State == task.Implementing {
			escalateReview(cur, a.fixRounds(), a.Now())
		}
		if head, _ := cur.CurrentChange(); reused != nil && reused.Covers(head) {
			cur.FullResult = reused
		}
		holdForFinalCheck(cur)
	})); err != nil {
		return stepDone, err
	}
	r.rec = rec
	switch {
	case kind == task.SelfReview && rec.SelfReviewPassed() && rec.State == task.SelfReviewing:
		r.selfPassed = true
		return stepReview, nil
	case rec.State == task.Implementing && rec.FinalCheckPending():
		return stepFinalCheck, nil
	case rec.State == task.OpeningPR && rec.OpenPending():
		return stepOpenPR, nil
	case rec.State == task.Implementing:
		r.findings = rec.LatestReview()
		return stepImplement, nil
	case reviewErr == nil && review.Clean && rec.State == task.WaitingForCI && a.ReplyToPRFeedback:
		return stepHandover, nil
	}
	return stepDone, nil
}

// handover is the run's last chance to answer comments that arrived while it
// worked, before the gate hands the task to the developer.
func (r *taskRun) handover() (step, error) {
	feedback, rec, err := r.a.beforeHandover(r.ctx, r.final, r.rec, r.rounds, r.log)
	if err != nil || len(feedback) == 0 {
		return stepDone, err
	}
	r.rec, r.feedback = rec, feedback
	return stepAnswer, nil
}

// enter records the stage the run is about to take its next turn in, before the turn
// starts, so the task file and the dashboard show it while it runs and after a restart.
func (r *taskRun) enter(stage task.State) error {
	if r.rec.State == stage {
		return nil
	}
	rec, err := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) { cur.State = stage }))
	if err != nil {
		return err
	}
	r.rec = rec
	return nil
}

// errTaskRemoved stops a runner whose task file was deleted while it ran.
var errTaskRemoved = errors.New("the task file was removed; stopping")

// errPRClosed stops a runner whose PR was closed while it ran. The gate records
// PR_CLOSED before it stops the runner, so the stop that follows is foreman's doing,
// not a failure of the agent's, and recording it would tell the developer their run
// failed when they closed the PR themselves.
var errPRClosed = errors.New("the task's PR was closed; stopping")

// existing adapts a change to a task the runner owns. A task without a file or a
// delegation can't be advanced, so the run stops instead of recreating it, and
// neither can one foreman has already ended.
func existing(change func(cur *task.Record)) func(cur *task.Record) (*task.Record, error) {
	return func(cur *task.Record) (*task.Record, error) {
		if cur == nil || cur.Delegation == nil {
			return nil, errTaskRemoved
		}
		if cur.State == task.PRClosed {
			return nil, errPRClosed
		}
		change(cur)
		return cur, nil
	}
}

func (a App) fixRounds() int {
	if a.FixRounds > 0 {
		return a.FixRounds
	}
	return DefaultFixRounds
}

func (a App) reviewRounds() int {
	if a.ReviewRounds > 0 {
		return a.ReviewRounds
	}
	return DefaultReviewRounds
}

// needsPlan is true until every planning document is on the issue. A task that
// already has a PR is handled by taskRun.forcePlan at the start of its next run.
func (a App) needsPlan(rec *task.Record) bool {
	if plan := rec.ConfirmedPlan; plan != nil {
		return plan.NeedsPlanning()
	}
	if d := rec.Delegation; d.LocalDocuments {
		return !rec.PlanPosted() || d.PlanDigest == "" || d.PlanScopeDigest != d.ScopeDigest
	}
	return (!rec.PlanPosted() && rec.Delegation.PR == 0) ||
		(rec.PlanPosted() && rec.Delegation.ScopeDigest != "" && rec.Delegation.PlanScopeDigest != rec.Delegation.ScopeDigest)
}

// implement prepares the pending planning or implementation turn.
func (a App) implement(ctx context.Context, rec *task.Record, req turnRequest, log io.Writer) (agent.Turn, error) {
	d := rec.Delegation
	findings, feedback, merge := req.findings, req.feedback, req.merge
	models := a.modelPolicy(d)
	planning := a.needsPlan(rec) || req.forcePlan
	target := models.Implementation
	if planning {
		target = models.Planning
	}
	adapter, ok := a.Agents[target.Agent]
	if !ok {
		return agent.Turn{}, fmt.Errorf("agent %s is not configured", target.Agent)
	}
	action := task.Action{Kind: task.ImplementAction}
	action.Head, _ = rec.CurrentChange()
	if action.Head == "" {
		action.Head = d.CheckpointHead
	}
	local := d.BeforePR() && !planning
	stage, step := task.StageImplement, agent.StepImplement
	switch {
	case planning:
		action.Kind = task.PlanAction
		stage, step = task.StagePlan, agent.StepPlan
	case merge != nil || d.ConflictPending:
		action.Kind = task.MergeAction
		step = agent.StepMerge
	case len(feedback) > 0:
		action.Kind = task.FeedbackAction
		step = agent.StepFeedback
	}
	in := agent.StartInput{Worktree: d.Worktree, Log: log, MaxBudgetUSD: a.ImplementerBudgetUSD,
		Stage: stage, Step: step, Model: target.Model, ReasoningEffort: target.ReasoningEffort, Profile: d.Profile}
	if req.finalCheck != nil {
		action.Kind = task.FinalCheckAction
		in.Purpose = "final_check"
		if check := req.finalCheck; rec.ConfirmedPlan != nil && check.BaseHead != "" {
			action.Head, action.BaseHead = check.Head, check.BaseHead
			in.Prompt = agent.CandidateValidationMessage(*check, rec.ConfirmedPlan.Brief()) + req.baselineMessage
			if decs := rec.Undelivered(); len(decs) > 0 {
				in.Prompt += "\n" + agent.ResumeMessage(decs, nil, false, true)
			}
			return a.callRole(ctx, rec, adapter, in, action)
		}
	} else if !planning && findings != nil && merge == nil && !d.ConflictPending {
		action.Kind, action.ReviewRound = task.FixSelfAction, findings.Round
		if findings.Kind != task.SelfReview {
			action.Kind = task.FixAdverseAction
		}
		in.Purpose = "correction"
	}
	if req.openBodyFile != "" {
		in.Purpose = "open_pr"
		return a.openTurn(ctx, rec, adapter, in, req.openBodyFile, log)
	}
	resume := ""
	var conflict *agent.Conflict
	if d.ConflictPending {
		conflict = &agent.Conflict{PR: d.PR, Base: strings.TrimPrefix(d.BaseRef, "origin/"), BaseHead: d.LastConflict().Base}
		resume = agent.ConflictMessage(*conflict)
		if decs := rec.Undelivered(); len(decs) > 0 {
			resume += "\n" + agent.ResumeMessage(decs, nil, false, local)
		}
	} else if decs := rec.Undelivered(); len(decs) > 0 {
		var open *task.Review
		if latest := rec.LatestReview(); latest != nil && !latest.Accepted() {
			open = latest
		}
		resume = agent.ResumeMessage(decs, open, planning, local)
	} else if req.finalCheck != nil {
		resume = agent.FinalCheckMessage(*req.finalCheck)
	} else if merge != nil && local {
		resume = agent.LocalMergeMessage(d.Branch, merge.Base, merge.Files)
	} else if merge != nil {
		resume = agent.MergeMessage(d.Branch, merge.Base, merge.Files)
	} else if len(feedback) > 0 {
		resume = agent.FeedbackMessage(rec.Repo, d.PR, feedbackItems(feedback))
	} else if findings != nil && local {
		resume = agent.LocalFindingsMessage(*findings)
	} else if findings != nil {
		resume = agent.FindingsMessage(*findings)
	}
	atSelfReviewLimit := findings != nil && findings.Kind == task.SelfReview && rec.ChangeRequestsSinceDecision() > a.fixRounds()
	if atSelfReviewLimit {
		resume += agent.SelfReviewLimitInstruction
	}
	if resume != "" && rec.ConfirmedPlan != nil && findings != nil && findings.Kind != task.SelfReview {
		resume += agent.BlockerEvidenceInstructions(rec.RecurringBlockers(findings))
	}
	if resume != "" && !planning {
		if rec.ConfirmedPlan != nil {
			resume += "\nKeep working documents local. Follow the confirmed implementation plan and the developer's decisions. If another material plan change is needed, return blocked with questions that name the affected step and explain why it must change.\n"
		} else if d.LocalDocuments {
			resume += "\nKeep working documents local. Follow the checked Implementation plan and verify its requirements. If it must change, return plan_revision with the affected step and reason.\n"
		} else {
			resume += agent.RequirementsValidationInstruction
		}
		resume = fullSuiteResume(rec, req, resume)
	}
	if resume != "" && !planning && d.Implementer.ID != "" && (!action.IsCorrection() || sameAction(d.Action, action)) {
		if d.PlanImplementationPending {
			_, plan, err := a.reviewRequirements(ctx, rec)
			if err != nil {
				return agent.Turn{}, err
			}
			resume += "\nUse this newly checked plan for the task.\n\n" + plan
		}
		if atSelfReviewLimit && action.Kind == task.FixSelfAction {
			if guidance := a.repoKnowledge(rec, Issue{Title: rec.Title, Body: resume}, log); guidance != "" {
				resume += "\n" + agent.KnowledgeIntro + guidance
			}
		}
		in.Prompt = resume + req.baselineMessage
		return a.callRole(ctx, rec, adapter, in, action)
	}
	brief, err := a.brief(ctx, rec, log)
	if err != nil {
		return agent.Turn{}, err
	}
	review := findings
	if review == nil {
		// Legacy tasks can have findings but no saved correction action.
		if latest := rec.LatestReview(); latest != nil && !latest.Accepted() && (!d.LocalDocuments || rec.ScopeCovered(latest)) {
			review = latest
		}
	}
	// The turn that pushed before a merge already fixed the latest findings.
	if review != nil && merge == nil {
		brief.OpenFindings = review.Findings
	}
	brief.Correction = !planning && merge == nil && !d.ConflictPending && len(feedback) == 0 && req.finalCheck == nil && len(brief.OpenFindings) > 0
	if brief.Correction {
		brief.CorrectionAnswers = rec.Decisions
		brief.FindingsReview = review
		brief.ProposedPRTitle, brief.ProposedPRBody = d.ProposedTitle, d.ProposedBody
		brief.ScreenshotsRequested = d.ScreenshotsRequested
		brief.ReviewLimitReached = review.Kind == task.SelfReview && rec.ChangeRequestsSinceDecision() > a.fixRounds()
	}
	brief.Merge = merge
	brief.LocalReview = d.BeforePR()
	brief.ConfirmedPlan = rec.ConfirmedPlan != nil
	if brief.ConfirmedPlan && brief.Correction && review.Kind != task.SelfReview {
		brief.OpenFindings = review.OpenBlockers()
		brief.RecurringBlockers = rec.RecurringBlockers(review)
	}
	brief.FullSuite, brief.FinalCheck = d.FullSuiteGate, req.finalCheck
	brief.FocusedOnly = d.FullSuiteGate && !needsFullResult(rec, req)
	brief.PR, brief.Feedback, brief.Conflict = d.PR, feedbackItems(feedback), conflict
	if d.PR == 0 && d.CheckpointNext != "" {
		brief.CheckpointHead, brief.NextObjective = d.CheckpointHead, d.CheckpointNext
	}
	if !planning && rec.PlanPosted() {
		_, brief.PlanText, err = a.reviewRequirements(ctx, rec)
		if err != nil {
			return agent.Turn{}, err
		}
	}
	if planning {
		brief.Planning = true
		fmt.Fprintf(log, "foreman: starting %s in %s to write the plan\n", adapter.Name(), d.Worktree)
	} else {
		if a.PRTemplate != nil && (rec.ConfirmedPlan == nil || !brief.Correction) {
			brief.PRTemplate, err = a.PRTemplate(d.Worktree)
			if err != nil {
				return agent.Turn{}, err
			}
		}
		fmt.Fprintf(log, "foreman: starting %s in %s\n", adapter.Name(), d.Worktree)
	}
	if brief.ReviewLimitReached {
		brief.Knowledge = a.repoKnowledge(rec, Issue{Title: brief.Title, Body: brief.PlanText}, log)
	}
	in.Prompt = agent.ImplementationPrompt(brief) + req.baselineMessage
	if planning {
		if d.LocalDocuments && d.PlanRevision != "" {
			in.Prompt += "\n## Implementation plan revision requested\n\n" + d.PlanRevision + "\n"
		}
		for _, doc := range task.PlanDocs {
			if text := req.planSources[doc]; text != "" {
				title := doc.Title()
				if d.LocalDocuments {
					title = localPlanTitle(doc)
				}
				in.Prompt += "\n## Existing " + title + "\n\n" + text + "\n"
			}
		}
		if resume != "" {
			in.Prompt += "\n" + resume
		}
	}
	return a.callRole(ctx, rec, adapter, in, action)
}

// startAttempt stamps the attempt's first agent turn just before the agent starts, so
// routing, conflict checks, and turn preparation before it do not count as work. The
// agent does not start unless the stamp is saved: a PR whose first turn went
// unrecorded would show no timing at all.
func (a App) startAttempt(ctx context.Context, rec *task.Record) error {
	if at := rec.CurrentAttempt(); at == nil || !at.StartedAt.IsZero() {
		return nil
	}
	now := a.Now()
	if _, err := a.update(ctx, rec.Key, existing(func(cur *task.Record) {
		if at := cur.CurrentAttempt(); at != nil && at.StartedAt.IsZero() {
			at.StartedAt = now
		}
	})); err != nil {
		return fmt.Errorf("record the attempt's first turn: %w", err)
	}
	rec.CurrentAttempt().StartedAt = now
	return nil
}

// answerFeedback runs one turn that answers the comments it is given. The PR head
// before the turn is what tells a reply-only turn from one that changed code.
func (a App) answerFeedback(ctx, final context.Context, rec *task.Record, comments []PRComment, log io.Writer) (*task.Record, error) {
	d := rec.Delegation
	headBefore := d.PRHead
	fmt.Fprintf(log, "foreman: %s\n", feedbackNote(len(comments), d.PR))
	res := a.runTurn(ctx, rec, turnRequest{feedback: comments}, a.verifiedPR(log), log)
	planCurrent := false
	if res.err == nil && res.turn.Outcome.Status == agent.PROpened && res.pr.HeadSHA == headBefore {
		_, _, err := a.reviewRequirements(ctx, rec)
		planCurrent = err == nil
	}
	return a.finishTurn(ctx, final, rec.Key, "answering PR feedback", res, func(cur *task.Record) {
		// The result is stored first, so the handover below judges coverage by it.
		recordFull(cur, res)
		applyFeedbackTurn(cur, res.turn, res.pr, res.err, comments, headBefore, planCurrent, a.Now())
	}, log)
}

// applyFeedbackTurn records a turn that answered comments on the pull request. The
// comments it was given count as answered only once the turn finished, so a run that
// failed or asked a question leaves them for the next one. A turn that pushed nothing
// leaves the code its review already covers, so the task goes straight back to the
// developer with its CI result; a turn that pushed goes through the review and CI flow
// like any other change.
func applyFeedbackTurn(rec *task.Record, turn agent.Turn, pr *PullRequest, runErr error, comments []PRComment, headBefore string, planCurrent bool, now time.Time) {
	ci := rec.CI
	applyTurn(rec, turn, pr, runErr, now)
	if runErr != nil || turn.Outcome.Status != agent.PROpened {
		return
	}
	rec.MarkFeedbackHandled(answered(comments), now)
	if pr.HeadSHA != headBefore {
		return
	}
	rec.CI = ci
	if strings.TrimSpace(pr.Body) == "" {
		failTask(rec, task.FailurePRDescription, "the pull request description is empty; restore it before handoff", now)
		return
	}
	d := rec.Delegation
	// The turn's PR is the newest read of the description. Storing it makes an edit
	// made while the agent answered need its reviews before the run hands over.
	d.PRDigest = task.ProposalDigest(pr.Title, pr.Body)
	rec.State = rec.ReviewStage()
	// The same bar the gate applies: a clean review of this head and CI that finished.
	// A clean review alone waits for CI, and the gate hands the task over.
	if !reviewCovers(rec, pr.HeadSHA) {
		return
	}
	rec.State = task.WaitingForCI
	if planCurrent && handsOverNow(rec, ci) {
		rec.State = task.ReadyForHuman
		rec.LastOutcome = &task.Outcome{Status: "feedback_answered",
			Summary: fmt.Sprintf("answered %d %s on PR #%d; no change was needed", len(comments), plural(len(comments), "comment", "comments"), d.PR), At: now}
	}
}

// reviewDescription checks that the PR has text and reads it for audit.
func (a App) reviewDescription(ctx context.Context, rec *task.Record) (title, body string, err error) {
	d, target := rec.Delegation, reviewTarget(rec)
	if rec.LocalReview() {
		title, body = d.ProposedTitle, d.ProposedBody
	} else {
		pr, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: rec.Repo, Number: d.PR})
		if err != nil {
			return "", "", fmt.Errorf("review %s: %w", target, err)
		}
		title, body = pr.Title, pr.Body
	}
	if strings.TrimSpace(body) == "" {
		return "", "", fmt.Errorf("review %s: the pull request description is empty", target)
	}
	return title, body, nil
}

// reviewTarget names the change under review for the log.
func reviewTarget(rec *task.Record) string {
	if rec.LocalReview() {
		return "the local branch " + rec.Delegation.Branch
	}
	return fmt.Sprintf("PR #%d", rec.Delegation.PR)
}

func (a App) reviewRequirements(ctx context.Context, rec *task.Record) (confirmedScope, string, error) {
	if plan := rec.ConfirmedPlan; plan != nil {
		if plan.Stale {
			return confirmedScope{}, "", ErrAwaitingTriage
		}
		return confirmedScope{digest: rec.Delegation.ScopeDigest}, plan.Brief(), nil
	}

	scope, err := a.readRunScope(ctx, rec)
	if err != nil {
		return confirmedScope{}, "", err
	}
	if scope.digest != rec.Delegation.ScopeDigest {
		return confirmedScope{}, "", errors.New("confirmed triage changed before review; restart to recheck planning and implementation")
	}
	if !rec.PlanPosted() {
		if rec.Delegation.LocalDocuments {
			return confirmedScope{}, "", errors.New("checked local plan is missing")
		}
		return scope, "", nil
	}
	plan, err := a.readIssuePlan(ctx, rec)
	if err != nil {
		return confirmedScope{}, "", fmt.Errorf("reading planning documents for review: %w", err)
	}
	if !plan.complete() || plan.staleLocal(rec) || plan.digest(rec) != rec.Delegation.PlanDigest || rec.Delegation.PlanScopeDigest != scope.digest {
		return confirmedScope{}, "", errors.New("planning documents changed or have not been checked against current triage; restart to reconcile them")
	}
	title := task.ImplementationPlan.Title()
	if rec.Delegation.LocalDocuments {
		title = localPlanTitle(task.ImplementationPlan)
	}
	return scope, "## Requirements\n\n" + plan.found[task.PRD].text + "\n\n## " + title + "\n\n" + plan.found[task.ImplementationPlan].text, nil
}

func addUsage(total *task.Usage, turn task.Usage) {
	total.ClaudeInputTokens += turn.ClaudeInputTokens
	total.ClaudeCachedTokens += turn.ClaudeCachedTokens
	total.ClaudeOutputTokens += turn.ClaudeOutputTokens
	total.ClaudeCostUSD += turn.ClaudeCostUSD
	total.CodexInputTokens += turn.CodexInputTokens
	total.CodexCachedTokens += turn.CodexCachedTokens
	total.CodexOutputTokens += turn.CodexOutputTokens
	total.CodexReasoningTokens += turn.CodexReasoningTokens
	total.ClaudeTurns += turn.ClaudeTurns
	total.CodexTurns += turn.CodexTurns
	for name, n := range turn.ToolCalls {
		if total.ToolCalls == nil {
			total.ToolCalls = map[string]int{}
		}
		total.ToolCalls[name] += n
	}
}

// update records the attempt phase in the same write and announces interruptions
// and handoffs after the write succeeds.
func (a App) update(ctx context.Context, key task.Key, fn func(cur *task.Record) (*task.Record, error)) (*task.Record, error) {
	var before task.State
	var pendingBefore string
	var ciFailedBefore bool
	rec, err := a.Store.Update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur != nil {
			before = cur.State
			if before == task.NeedsDecision {
				pendingBefore = QuestionKey(cur)
			}
			ciFailedBefore = cur.CI != nil && cur.CI.State == task.CIFailing
		}
		next, err := fn(cur)
		if err == nil && next != nil {
			next.Track(a.Now())
		}
		return next, err
	})
	// A claim this process just took is followed by a runner spawn. Publishing to a
	// slow store first would leave a quit in that window with an active task and no
	// runner, so the spawn's own update and the runner publish instead.
	if err == nil && rec != nil && !(rec.Delegation != nil && rec.Delegation.Launch != nil && rec.Delegation.Launch.PID == os.Getpid()) {
		a.publish(ctx, rec.Key)
	}
	if err == nil && rec != nil {
		if rec.State != before ||
			rec.State == task.NeedsDecision && QuestionKey(rec) != pendingBefore ||
			rec.State == task.ReadyForHuman && !ciFailedBefore && rec.CI != nil && rec.CI.State == task.CIFailing {
			a.notify(key, before, rec)
		}
		// Finished work closes its local issue, which keeps it out of the inbox.
		if rec.State == task.Done && before != task.Done && key.Source == task.Local && a.LocalIssues != nil {
			_ = a.LocalIssues.Complete(ctx, key)
		}
	}
	return rec, err
}

func (a App) notify(key task.Key, before task.State, rec *task.Record) {
	if a.Notifier == nil {
		return
	}
	alert := Alert{State: rec.State, PreviousState: before, Key: key, URL: rec.URL}
	switch rec.State {
	case task.Failed:
		if o := rec.LastOutcome; o != nil {
			alert.Cancelled = o.Status == Cancelled
			alert.FailureReason = o.FailureReason
		}
	case task.Paused:
		if rec.LastOutcome == nil || rec.LastOutcome.QuotaPause == nil {
			return
		}
		pause := rec.LastOutcome.QuotaPause
		alert.PreviousState = pause.Stage
		alert.RetryAt = pause.RetryAt
		alert.FailureReason = task.FailureQuota
	case task.NeedsDecision:
		alert.Decision = decisionNotice(rec)
		alert.PendingCount = rec.PendingCount()
	case task.ReadyForHuman:
		alert.CIFailed = rec.CI != nil && rec.CI.State == task.CIFailing
	case task.Reviewed:
	default:
		return
	}
	if rec.Delegation != nil && rec.Delegation.PRURL != "" {
		alert.URL = rec.Delegation.PRURL
	}
	_ = a.Notifier.Notify(alert)
}

func decisionNotice(rec *task.Record) string {
	d := rec.Pending()
	if d == nil {
		return ""
	}
	switch {
	case d.BaselineValidation:
		return "A required check also failed on the unchanged base. Choose whether to rerun validation or open the reviewed PR with the failure disclosed."
	case d.Question.Issue == reviewBudgetQuestion:
		return "Choose whether to run one more review round or create a handoff for another agent."
	case d.Question.Issue == replaceSessionQuestion:
		return "The agent session is unavailable. Choose whether to replace it or pause the run."
	case d.Question.Issue == planConflictIssue:
		return "The issue changed after the plan was written. Choose whether to keep or revise the plan."
	case rec.LastOutcome != nil && rec.LastOutcome.Status == "conflict_unresolved":
		return "The agent could not repair the merge conflict. Choose whether to retry or have Foreman verify your resolution."
	case d.Diagnosis != nil && d.Diagnosis.Kind == task.DiagnosedConflict:
		return "Self-review found conflicting instructions. Choose which instruction to follow, continue fixing, or stop."
	case d.Diagnosis != nil:
		return "Self-review still has findings at the fix limit. Choose whether to continue fixing or stop."
	default:
		return "Open the task in Foreman to answer the pending question."
	}
}

// brief gathers the durable task context the implementation prompt is built from.
func (a App) brief(ctx context.Context, rec *task.Record, log io.Writer) (agent.TaskBrief, error) {
	d := rec.Delegation
	issue, err := a.issue(ctx, rec.Key)
	if err != nil {
		return agent.TaskBrief{}, err
	}
	b := agent.TaskBrief{
		LocalDocuments: d.LocalDocuments,
		Key:            rec.Key,
		Identifier:     issue.Identifier,
		Title:          issue.Title,
		URL:            issue.URL,
		Branch:         d.Branch,
		BaseBranch:     strings.TrimPrefix(d.BaseRef, "origin/"),
		Worktree:       d.Worktree,
		Decisions:      rec.Undelivered(),
	}
	if !a.needsPlan(rec) {
		return b, nil
	}
	scope, err := a.readRunScope(ctx, rec)
	if err != nil {
		return agent.TaskBrief{}, err
	}
	b.IssueBody, b.ConfirmedScope = issue.Body, scope.text
	return b, nil
}

// Prompts carry at most this much repository knowledge, section heading and notice
// included, so learnings never crowd out the issue and the developer's instructions.
const (
	promptLearnings = 8
	promptKnowledge = 2000
)

// repoKnowledge is the repository's highest-ranked active learnings, as Markdown
// bullets, and it records in the log that this task's prompt carried them, so how
// the task ends counts toward their rank. Knowledge is advisory, so a read error
// only drops it from the prompt, and a failed record only goes to the log.
func (a App) repoKnowledge(rec *task.Record, issue Issue, log io.Writer) string {
	if a.Knowledge == nil {
		return ""
	}
	repo := string(rec.Repo)
	query := strings.Join(append([]string{issue.Title, issue.Body}, issue.Labels...), "\n")
	// knowledgeSection adds the intro and one trailing newline to the bullets.
	ls, err := a.Knowledge.Select(repo, query, promptLearnings, promptKnowledge-len(agent.KnowledgeIntro)-1)
	if err != nil {
		fmt.Fprintf(log, "foreman: starting without repository knowledge: %v\n", err)
		return ""
	}
	var s strings.Builder
	ids := make([]string, 0, len(ls))
	for _, l := range ls {
		s.WriteString("- " + l.Text + "\n")
		ids = append(ids, l.ID)
	}
	if err := a.Knowledge.RecordUse(repo, learnTaskID(rec.Key), ids); err != nil {
		fmt.Fprintf(log, "foreman: record the learnings this prompt carried: %v\n", err)
	}
	return s.String()
}

// recordOutcome appends how the task's run ended, for the learnings its prompts
// carried: clean after a clean competing review, fix_limit while it waits on a
// fix-limit decision, stopped when it failed or its PR closed. A run that ends any
// other way, such as on an ordinary question, has no outcome yet.
func (a App) recordOutcome(rec *task.Record, log io.Writer) {
	if a.Knowledge == nil || rec == nil {
		return
	}
	var result knowledge.Result
	switch {
	case rec.State == task.Failed || rec.State == task.PRClosed:
		result = knowledge.Stopped
	case rec.State == task.NeedsDecision && rec.Pending() != nil &&
		(rec.Pending().Diagnosis != nil || rec.ChangeRequestsSinceDecision() > a.fixRounds()):
		result = knowledge.FixLimit
	case rec.LatestCompeting() != nil && rec.LatestCompeting().Clean:
		result = knowledge.Clean
	default:
		return
	}
	if err := a.Knowledge.RecordOutcome(string(rec.Repo), learnTaskID(rec.Key), result); err != nil {
		fmt.Fprintf(log, "foreman: record how the task ended for its learnings: %v\n", err)
	}
}

// verifyPR checks the agent's pr_opened claim against GitHub: the PR must be open,
// in this repo, from the task branch into the task's base. Without a number, the
// open PR for the branch is looked up. The task's own PR may target another base,
// because a maintainer can retarget it; the conflict check then follows it.
func (a App) verifyPR(ctx context.Context, rec *task.Record, o agent.Outcome) (*PullRequest, error) {
	d := rec.Delegation
	var pr PullRequest
	if o.PRNumber > 0 {
		got, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: rec.Repo, Number: o.PRNumber})
		if err != nil {
			return nil, fmt.Errorf("agent reported PR #%d, but it could not be loaded: %w", o.PRNumber, err)
		}
		pr = got
	} else {
		got, err := a.GitHub.OpenPullRequestForBranch(ctx, rec.Repo, d.Branch)
		if err != nil {
			return nil, err
		}
		if got == nil {
			return nil, fmt.Errorf("agent reported a PR, but no open PR has head %s", d.Branch)
		}
		pr = *got
	}
	base := strings.TrimPrefix(d.BaseRef, "origin/")
	switch {
	case pr.State != "open":
		return nil, fmt.Errorf("PR #%d is %s, not open", pr.Key.Number, pr.State)
	case pr.IsCrossRepository:
		return nil, fmt.Errorf("PR #%d comes from a fork, not %s", pr.Key.Number, rec.Repo)
	case pr.HeadRefName != d.Branch:
		return nil, fmt.Errorf("PR #%d is from %s, not the task branch %s", pr.Key.Number, pr.HeadRefName, d.Branch)
	case pr.BaseRefName != base && (d.PR == 0 || pr.Key.Number != d.PR):
		return nil, fmt.Errorf("PR #%d targets %s, not %s", pr.Key.Number, pr.BaseRefName, base)
	}
	return &pr, nil
}

// applyTurn maps a finished implementer turn onto the task. A completed turn has
// received every answered decision. pr is the verified PR for pr_opened.
func applyTurn(rec *task.Record, turn agent.Turn, pr *PullRequest, runErr error, now time.Time) {
	if turn.Session.ID != "" && rec.Delegation.Action != nil {
		session := rec.Delegation.RoleSession(rec.Delegation.Action.Role())
		if session != nil && session.ID == "" {
			*session = turn.Session
		}
	}
	if runErr != nil {
		failTask(rec, turnFailureReason(runErr), runErr.Error(), now)
		return
	}
	// The agent acted on the branch, so the gate's last CI result no longer applies.
	rec.CI = nil
	markDelivered(rec, now)
	o := turn.Outcome
	if o.Status == agent.FailedRun {
		reason := task.FailureAgentReported
		if slices.ContainsFunc(o.Validation, func(check task.Check) bool { return !check.Passed }) {
			reason = task.FailureValidation
		}
		failTask(rec, reason, o.Summary, now)
		return
	}
	rec.LastOutcome = &task.Outcome{Status: string(o.Status), Summary: o.Summary, At: now}
	switch o.Status {
	case agent.PROpened:
		if pr.BaseRefName != "" {
			rec.Delegation.BaseRef = "origin/" + pr.BaseRefName
		}
		rec.Delegation.PR, rec.Delegation.PRURL, rec.Delegation.PRHead = pr.Key.Number, pr.URL, pr.HeadSHA
		rec.Delegation.CheckpointNext = ""
		if rec.ConfirmedPlan == nil {
			rec.Validation = o.Validation
		}
		rec.State = rec.ReviewStage()
	case agent.Checkpoint, agent.ReviewReady:
		// The step that follows enters its own stage before its turn.
		rec.State = task.Implementing
	case agent.Blocked:
		rec.State = task.NeedsDecision
		for _, q := range o.Questions {
			rec.Decisions = append(rec.Decisions, task.Decision{AskedAt: now, Question: q})
		}
	}
}

// markDelivered records that every answered decision reached the implementer.
func markDelivered(rec *task.Record, now time.Time) {
	for i := range rec.Decisions {
		if d := &rec.Decisions[i]; d.Answer != "" && d.DeliveredAt.IsZero() {
			d.DeliveredAt = now
		}
	}
}

// applyTurnResult is applyTurn for a checked turn. A review_ready turn stores its
// verified commit with the proposed PR in the same write, so the reviewer always
// reads the description the commit came with.
func applyTurnResult(rec *task.Record, res turnResult, now time.Time) {
	if res.criterionGap == "" {
		applyReviewAssessment(rec, res)
	}
	applyTurn(rec, res.turn, res.pr, res.err, now)
	recordFull(rec, res)
	if res.err != nil || res.turn.Outcome.Status != agent.ReviewReady {
		return
	}
	if latest := rec.LatestReview(); res.blockerCorrection != nil && latest != nil {
		latest.BlockerCorrection = res.blockerCorrection
	}
	o, d := res.turn.Outcome, rec.Delegation
	d.LocalHead, d.ProposedTitle, d.ProposedBody = res.localHead, o.PRTitle, o.PRBody
	d.ScreenshotsRequested = o.ScreenshotsRequested
	d.CheckpointNext = ""
	rec.Validation = o.Validation
	if res.criterionReport != nil {
		rec.CriterionReport = res.criterionReport
	}
	if res.criterionGap != "" {
		if res.criterionReport.Stalled >= maxCriterionRepairs {
			failTask(rec, task.FailureValidation, "acceptance criterion evidence stopped improving: "+res.criterionGap, now)
			return
		}
		rec.LastOutcome.Summary = "Acceptance criterion evidence needs correction: " + res.criterionGap
		if action := d.Action; action != nil {
			retry := *action
			retry.Started = false
			d.Action = &retry
		}
	}
}

// Cancelled is the outcome status of a run stopped by a cancel or a signal.
const Cancelled = "cancelled"

// applyStop marks a step that failed because the runner was told to stop. Its error
// is only the agent being killed, so the outcome says the run was cancelled instead.
func applyStop(ctx context.Context, rec *task.Record, during string, log io.Writer, now time.Time) {
	if ctx.Err() == nil {
		return
	}
	fmt.Fprintf(log, "foreman: stopped during %s: %v\n", during, context.Cause(ctx))
	rec.State = task.Failed
	rec.LastOutcome = &task.Outcome{Status: Cancelled, Summary: fmt.Sprintf("run cancelled during %s (%v)", during, context.Cause(ctx)), At: now}
}

// applyPRHead records the PR head a resumed run is about to review.
func applyPRHead(rec *task.Record, pr *PullRequest) {
	rec.CI = nil
	rec.Delegation.PRHead = pr.HeadSHA
	if pr.BaseRefName != "" {
		rec.Delegation.BaseRef = "origin/" + pr.BaseRefName
	}
	rec.State = rec.ReviewStage()
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func applyReview(rec *task.Record, kind task.ReviewKind, reviewer task.Agent, r agent.ReviewOutcome, reviewErr error, now time.Time) {
	name := "review"
	switch kind {
	case task.SelfReview:
		name = "self-review"
	case task.FinalReview:
		name = "final adversarial review"
	}
	if reviewErr != nil {
		failTask(rec, turnFailureReason(reviewErr), fmt.Sprintf("%s %s failed: %v", reviewer, name, reviewErr), now)
		return
	}
	head, proposal := rec.CurrentChange()
	review := task.Review{
		BaseRef: r.BaseRef, BaseHead: r.BaseHead, FromHead: r.FromHead,
		Round:            len(rec.Reviews) + 1,
		Kind:             kind,
		Decisions:        task.DecisionsDigest(rec.Decisions),
		Reviewer:         reviewer,
		PR:               rec.Delegation.PR,
		Head:             head,
		Proposal:         proposal,
		Clean:            r.Clean,
		Skipped:          r.Skipped,
		Summary:          r.Summary,
		Limitations:      r.Limitations,
		ResolvedBlockers: r.ResolvedBlockers,
		Findings:         r.Findings,
		At:               now,
		Scope:            rec.Delegation.ScopeDigest,
		Plan:             rec.Delegation.PlanDigest,
	}
	rec.Reviews = append(rec.Reviews, review)
	if r.Clean {
		status := "review_clean"
		switch kind {
		case task.SelfReview:
			status = "self_review_clean"
		case task.FinalReview:
			status = "final_review_clean"
		}
		rec.LastOutcome = &task.Outcome{Status: status, Summary: r.Summary, At: now}
		switch {
		case kind == task.SelfReview:
		case rec.LocalReview():
			rec.State = task.OpeningPR
		default:
			rec.State = task.WaitingForCI
		}
		return
	}
	rec.State = task.Implementing
	rec.LastOutcome = &task.Outcome{Status: "changes_requested", Summary: fmt.Sprintf("%d findings: %s", len(r.Findings), r.Summary), At: now}
}

// escalateReview asks the developer how to proceed when the review budget is spent.
// The answer goes to the implementer like any decision, and resets the budget.
// A task reviewed before its PR has no PR to accept findings on, so its B stops the
// task instead, and the PR opens only after a clean review.
func escalateReview(rec *task.Record, rounds int, now time.Time) {
	latest := rec.LatestReview()
	local := rec.LocalReview()
	subject := fmt.Sprintf("PR #%d", rec.Delegation.PR)
	if local {
		subject = "the local change"
	}
	var ctx strings.Builder
	fmt.Fprintf(&ctx, "%s re-reviewed %s after %s of fixes without a clean result. Latest findings, not yet addressed:", rec.Delegation.Reviewer, subject, roundsText(rounds))
	recommend := "B"
	for _, f := range latest.Findings {
		fmt.Fprintf(&ctx, "\n- [%s] %s", f.Severity, f.Summary)
		if f.Severity == "blocking" {
			recommend = "A"
		}
	}
	pause := stopAtLimitOption
	if local {
		pause = stopBeforePROption
	}
	options := []task.Option{
		{Label: "A", Description: "Address the remaining findings in another round"},
		pause,
	}
	impact := "Another round spends more agent time. Stopping preserves the unresolved findings."
	rec.State = task.NeedsDecision
	rec.LastOutcome = &task.Outcome{Status: "blocked", Summary: "review not clean after " + roundsText(rounds), At: now}
	rec.Decisions = append(rec.Decisions, task.Decision{AskedAt: now, Question: task.Question{
		Issue:          fmt.Sprintf("The reviewer still requests changes after %s of fixes. How should %s proceed?", roundsText(rounds), rec.Delegation.Implementer.Agent),
		Context:        ctx.String(),
		Options:        options,
		Recommendation: recommend,
		ImpactIfWrong:  impact,
	}})
}

// escalateSelfReview asks the developer how to proceed when the implementer's own
// review still has findings at the fix limit. An unclean self-review is never accepted,
// so the choices are another round or a stop; a verified conflict in the implementer's
// context adds a choice of which statement governs.
func escalateSelfReview(rec *task.Record, rounds int, diag task.Diagnosis, now time.Time) {
	subject := fmt.Sprintf("PR #%d", rec.Delegation.PR)
	stop := stopAtLimitOption
	if rec.LocalReview() {
		subject, stop = "the local change", stopBeforePROption
	}
	implementer := rec.Delegation.Implementer.Agent
	var ctx strings.Builder
	fmt.Fprintf(&ctx, "%s self-reviewed %s after %s of fixes without a clean result. Latest findings, not yet addressed:", implementer, subject, roundsText(rounds))
	for _, f := range rec.LatestReview().Findings {
		fmt.Fprintf(&ctx, "\n- [%s] %s", f.Severity, f.Summary)
	}
	another := task.Option{Label: "A", Description: "Address the remaining findings in another round"}
	options := []task.Option{another}
	impact := "A spends more agent time on findings the implementer has not fixed; B ends the task with them unresolved."
	switch diag.Kind {
	case task.DiagnosedConflict:
		ctx.WriteString("\n\nThe context given to the implementer contradicts itself:")
		var first, second []string
		for i, c := range diag.Conflicts {
			fmt.Fprintf(&ctx, "\n%d. %s\n   - %s: %q\n   - %s: %q", i+1, c.Point, c.First.Source, c.First.Quote, c.Second.Source, c.Second.Quote)
			first = append(first, fmt.Sprintf("%s: %q", c.First.Source, c.First.Quote))
			second = append(second, fmt.Sprintf("%s: %q", c.Second.Source, c.Second.Quote))
		}
		options = []task.Option{
			{Label: "A", Description: "Follow the first statement (" + strings.Join(first, "; ") + ") and reconcile the code, plan, and description with it"},
			{Label: "B", Description: "Follow the second statement (" + strings.Join(second, "; ") + ") and reconcile the code, plan, and description with it"},
			{Label: "C", Description: "Address the remaining findings in another round without choosing between the statements"},
		}
		impact = "A or B settles the conflict the wrong way if the other statement governs; C may stall again on the same conflict; D ends the task with the findings unresolved."
	case task.DiagnosedPracticeGap:
		ctx.WriteString("\n\nThe findings look like a missed generic practice, not a conflict in the implementer's context. They go to learning.")
	default:
		ctx.WriteString("\n\nNo concrete conflict was found in the context given to the implementer.")
	}
	if diag.Summary != "" {
		ctx.WriteString(" " + diag.Summary)
	}
	if rec.LocalReview() {
		ctx.WriteString("\nNo pull request is open. It opens only after a clean review.")
	}
	stop.Label = string(rune('A' + len(options)))
	options = append(options, stop)
	rec.State = task.NeedsDecision
	rec.LastOutcome = &task.Outcome{Status: "blocked", Summary: "self-review not clean after " + roundsText(rounds), At: now}
	rec.Decisions = append(rec.Decisions, task.Decision{AskedAt: now, Diagnosis: &diag, Question: task.Question{
		Issue:          fmt.Sprintf("The implementer's own review still requests changes after %s of fixes. How should %s proceed?", roundsText(rounds), implementer),
		Context:        ctx.String(),
		Options:        options,
		Recommendation: "A",
		ImpactIfWrong:  impact,
	}})
}

// stopBeforePROption ends a task reviewed before its PR that the developer does not
// want fixed further. The next run fails the task, so no PR opens without a clean review.
var stopBeforePROption = task.Option{Label: "B", Description: "Stop the task without opening a pull request and save a manual handoff"}

// stopAtLimitOption ends a task with a PR whose own review is not clean. The PR and
// branch stay, and the task is never handed over, since only a clean competing review
// passes the gate.
var stopAtLimitOption = task.Option{Label: "B", Description: "Stop the task and save a manual handoff for the existing pull request"}

// pendingStopDecision finds the stop answer the runner has not acted on yet.
func pendingStopDecision(rec *task.Record) *task.Decision {
	for i := range rec.Decisions {
		d := &rec.Decisions[i]
		if d.DeliveredAt.IsZero() && d.Answer != "" && stopAnswer(*d) {
			return d
		}
	}
	return nil
}

// stopAnswer reports a decision answered with a stop at the fix limit.
func stopAnswer(d task.Decision) bool {
	for _, o := range d.Question.Options {
		if d.Answer != optionText(o) {
			continue
		}
		// Match the old wording too, since pending questions are persisted.
		switch o.Description {
		case stopBeforePROption.Description, stopAtLimitOption.Description,
			"Stop the task without opening a pull request",
			"Stop the task. The pull request and branch stay as they are, and the task is not handed over.":
			return true
		}
	}
	return false
}

// stopSummary is the failure a stop at the limit records, with the findings left open.
func stopSummary(rec *task.Record) string {
	summary := "stopped by the maintainer at the fix limit"
	if rec.Delegation.PR == 0 {
		summary = "stopped by the maintainer; no PR opened"
	}
	if latest := rec.LatestReview(); latest != nil && !latest.Accepted() {
		var open []string
		for _, f := range latest.Findings {
			open = append(open, f.Summary)
		}
		summary += "; unresolved findings: " + strings.Join(open, "; ")
	}
	return summary
}

func roundsText(n int) string {
	if n == 1 {
		return "1 round"
	}
	return fmt.Sprintf("%d rounds", n)
}
