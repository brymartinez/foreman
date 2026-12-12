package app

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

// evaluateFull checks a turn's full-suite report against head and returns the result
// to store, or nil when the turn sent no report. The implementer judges whether each
// changed path is documentation-only from repository-specific evidence. Foreman checks
// only what Git can show: the run's revision is head or its ancestor, at least one full
// check ran and all passed, and every path changed since the revision is named exactly
// with nonempty evidence.
func (a App) evaluateFull(ctx context.Context, rec *task.Record, o agent.Outcome, head string) *task.FullResult {
	report := o.FullSuite
	if report == nil {
		return nil
	}
	res := &task.FullResult{Head: head, At: a.Now()}
	for _, c := range o.Validation {
		if c.Scope == task.FullCheck {
			res.Checks = append(res.Checks, c)
		}
	}
	if report.Status == agent.FullSuiteUnavailable {
		res.Unverified = report.Explanation
		return res
	}
	res.Revision, res.DocOnly = report.Revision, report.DocOnly
	if len(res.Checks) == 0 {
		res.Checks = recordedChecks(rec.FullResult, report.Revision)
	}
	res.Reason = a.uncovered(ctx, rec, res)
	res.Covered = res.Reason == ""
	return res
}

func (a App) evaluateBaseline(ctx context.Context, rec *task.Record, o agent.Outcome, head, pinnedBase string) (*task.FullResult, bool) {
	report := o.FullSuite
	res := &task.FullResult{Head: head, Revision: report.Revision, At: a.Now()}
	d := rec.Delegation
	switch {
	case o.Status != agent.ReviewReady || !d.BeforePR():
		res.Reason = "baseline exceptions require review_ready before opening the pull request"
	case report.Revision != head:
		res.Reason = fmt.Sprintf("tested candidate %s, expected %s", report.Revision, head)
	case pinnedBase == "":
		res.Reason = fmt.Sprintf("Foreman could not pin the remote target %s before validation", d.BaseRef)
	case report.BaseRevision != pinnedBase:
		res.Reason = fmt.Sprintf("baseline tested %s, expected %s at %s", report.BaseRevision, d.BaseRef, pinnedBase)
	case pinnedBase == head:
		res.Reason = fmt.Sprintf("baseline %s is the candidate commit", pinnedBase)
	case len(report.DocOnly) != 0:
		res.Reason = "baseline evidence requires checks on the exact candidate and base commits"
	case strings.TrimSpace(report.Explanation) == "":
		res.Reason = "baseline report is missing its explanation"
	}
	if res.Reason != "" {
		return res, false
	}
	base, err := a.baselineBase(ctx, rec)
	if err != nil || base == "" {
		res.Reason = fmt.Sprintf("cannot verify the current remote target %s", d.BaseRef)
		return res, false
	}
	if base != pinnedBase {
		res.Reason = fmt.Sprintf("remote target %s moved from %s to %s during validation", d.BaseRef, pinnedBase, base)
		return res, false
	}
	reason, repairable := baselineCheckGap(o.Validation, rec.ConfirmedPlan != nil)
	if reason != "" {
		res.Reason = reason
		return res, repairable
	}
	for _, check := range o.Validation {
		if check.Scope == task.FullCheck || rec.ConfirmedPlan != nil {
			res.Checks = append(res.Checks, check)
		}
	}
	res.Baseline = &task.BaselineFailure{BaseRevision: base, Evidence: report.Explanation, Approved: rec.ConfirmedPlan != nil}
	res.Reason = "required checks also failed on the unchanged base"
	return res, false
}

func baselineCheckGap(checks []task.Check, confirmed bool) (reason string, repairable bool) {
	var focused, failed bool
	var missing []string
	for _, c := range checks {
		if c.Passed {
			focused = focused || c.Scope != task.FullCheck
			continue
		}
		if strings.TrimSpace(c.Command) == "" {
			return "a failing check has no command", false
		}
		if !confirmed && c.Scope != task.FullCheck {
			return fmt.Sprintf("focused check failed: %s", c.Command), false
		}
		if strings.TrimSpace(c.BaselineEvidence) == "" {
			missing = append(missing, c.Command)
		}
		failed = true
	}
	switch {
	case !focused && !confirmed:
		return "the report has no passing focused check", false
	case !failed:
		return "the report has no failed check", false
	case len(missing) > 0:
		return "missing baseline reproduction evidence for " + strings.Join(missing, ", "), true
	default:
		return "", false
	}
}

// recordedChecks are the full checks Foreman recorded for a run on revision, for a turn
// that reuses that run and lists only the checks it ran itself. A revision Foreman has
// no run for has none.
func recordedChecks(stored *task.FullResult, revision string) []task.Check {
	if stored == nil || stored.Revision == "" || !sameCommit(stored.Revision, revision) {
		return nil
	}
	return stored.Checks
}

// sameCommit reports whether two names of a commit agree, one possibly abbreviated.
func sameCommit(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	return len(a) >= 7 && strings.HasPrefix(b, a)
}

// uncovered is why res does not cover its head, or "" when it does.
func (a App) uncovered(ctx context.Context, rec *task.Record, res *task.FullResult) string {
	if len(res.Checks) == 0 {
		return "the report names no full check"
	}
	var failed []string
	for _, c := range res.Checks {
		if !c.Passed {
			failed = append(failed, c.Command)
		}
	}
	if len(failed) > 0 {
		return "full checks failed: " + strings.Join(failed, ", ")
	}
	paths, err := a.Worktrees.ChangedPaths(ctx, rec.Delegation.Worktree, res.Revision, res.Head)
	if err != nil {
		return fmt.Sprintf("the full run on %s cannot cover %s: %v", short(res.Revision), short(res.Head), err)
	}
	evidenced := map[string]bool{}
	for _, p := range res.DocOnly {
		if strings.TrimSpace(p.Evidence) != "" {
			evidenced[p.Path] = true
		}
	}
	var missing []string
	for _, p := range paths {
		if !evidenced[p] {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		return fmt.Sprintf("paths changed since the full run on %s have no documentation-only evidence: %s", short(res.Revision), strings.Join(missing, ", "))
	}
	return ""
}

// recordFull stores a verified turn's full result. A turn that sent no report keeps the
// earlier result, which no longer covers a head the turn moved.
func recordFull(rec *task.Record, res turnResult) {
	if res.err == nil && res.full != nil {
		rec.FullResult = res.full
	}
}

func (a App) reuseReviewedFull(ctx context.Context, rec *task.Record, review agent.ReviewOutcome, log io.Writer) *task.FullResult {
	head, _ := rec.CurrentChange()
	f := rec.FullResult
	if !rec.Delegation.FullSuiteGate || !review.Clean || len(review.DocOnly) == 0 ||
		f == nil || !f.Covered || f.Covers(head) {
		return nil
	}
	res := a.evaluateFull(ctx, rec, agent.Outcome{FullSuite: &agent.FullSuite{
		Status: agent.FullSuiteRun, Revision: f.Revision, DocOnly: review.DocOnly,
	}}, head)
	if !res.Covered {
		return nil
	}
	fmt.Fprintf(log, "foreman: reusing the full suite on %s for %s with documentation-only evidence from review\n", short(f.Revision), short(head))
	return res
}

// maxFinalChecks bounds the final-check turns toward one handoff.
const maxFinalChecks = 3

// holdForFinalCheck keeps a cleanly reviewed change that no full result covers from
// handoff, and sends it to the final check instead. A change that is covered starts the
// next handoff with a fresh final-check budget.
func holdForFinalCheck(rec *task.Record) {
	if rec.State != task.WaitingForCI && rec.State != task.OpeningPR {
		return
	}
	if rec.FinalCheckPending() {
		rec.State = task.Implementing
		return
	}
	rec.Delegation.FinalChecks = 0
}

// finalCheck runs the implementer turn that supplies the full-suite result a cleanly
// reviewed change needs before handoff. A turn that keeps the head and covers it hands
// the change off without another review. A turn that commits a fix sends the new head
// through review again.
func (r *taskRun) finalCheck() (step, error) {
	if r.rec.ConfirmedPlan != nil {
		return r.validateCandidate()
	}
	a, d := r.a, r.rec.Delegation
	head, _ := r.rec.CurrentChange()
	if r.rec.ConfirmedPlan == nil && r.rec.LocalReview() && r.rec.FullResult.BaselineFor(head) && a.currentBaseline(r.ctx, r.rec) {
		rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			askBaselineDecision(cur, a.Now())
		}))
		r.rec = rec
		return stepDone, err
	}
	if d.FinalChecks >= maxFinalChecks {
		rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailureFinalChecks, fmt.Sprintf("%d final checks left %s without a full-suite result that covers it: %s", maxFinalChecks, short(head), cur.FullResult.Gap(head)), a.Now())
		}))
		r.rec = rec
		return stepDone, err
	}
	if err := r.enter(task.Implementing); err != nil {
		return stepDone, err
	}
	check := agent.FinalCheck{Head: head, Reason: r.rec.FullResult.Gap(head), Local: r.rec.LocalReview(), PR: d.PR}
	if f := r.rec.FullResult; f != nil && f.Revision != "" {
		check.Revision = f.Revision
		// The list only helps the implementer; the turn's own report is what is checked.
		check.Changed, _ = a.Worktrees.ChangedPaths(r.ctx, d.Worktree, f.Revision, head)
	}
	fmt.Fprintf(r.log, "foreman: %s has no full-suite result that covers it (%s); running the final check (%d/%d)\n", short(head), check.Reason, d.FinalChecks+1, maxFinalChecks)
	res := a.runTurn(r.ctx, r.rec, turnRequest{finalCheck: &check}, a.verifiedPR(r.log), r.log)
	rec, err := a.finishTurn(r.ctx, r.final, r.rec.Key, "the final full check", res, func(cur *task.Record) {
		applyTurnResult(cur, res, a.Now())
		if res.err == nil && finishesChange(res.turn.Outcome.Status) && res.head() != head {
			latest := cur.LatestCompeting()
			if latest != nil {
				cur.Delegation.Action = &task.Action{Kind: task.AdversarialAction, Head: res.head(), FromHead: latest.Head, BaseRef: latest.BaseRef, BaseHead: latest.BaseHead}
				cur.State = cur.ReviewStage()
			}
		}
		cur.Delegation.FinalChecks++
		if res.err == nil && res.turn.Outcome.Status == agent.PROpened {
			handOffIfReviewed(cur)
		}
	}, r.log)
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	switch {
	case res.err != nil || rec.State == task.Failed || rec.State == task.NeedsDecision:
		return stepDone, nil
	case rec.State == task.WaitingForCI && a.ReplyToPRFeedback:
		return stepHandover, nil
	case rec.State == task.WaitingForCI:
		return stepDone, nil
	case rec.OpenPending():
		return stepOpenPR, nil
	case rec.State.Reviewing() || rec.State == task.Implementing && res.turn.Outcome.Status == agent.ReviewReady:
		return stepReview, nil
	}
	return stepDone, nil
}

// handOffIfReviewed moves a PR whose final check kept the reviewed head, and covered
// it, on to the readiness gate without another review.
func handOffIfReviewed(rec *task.Record) {
	d := rec.Delegation
	if !reviewCovers(rec, d.PRHead) || !rec.FullResult.Covers(d.PRHead) {
		return
	}
	rec.State = task.WaitingForCI
	d.FinalChecks = 0
}

// fullSuiteResume adds the full-suite rules a resumed turn of a gated task works by. A
// turn that must hand in a covering result gets the rule to run the full suite, and a
// final check resumed with answers gets its own instructions back. Every other turn
// runs focused checks.
func fullSuiteResume(rec *task.Record, req turnRequest, resume string) string {
	switch {
	case !rec.Delegation.FullSuiteGate:
		return resume
	case req.finalCheck != nil:
		if msg := agent.FinalCheckMessage(*req.finalCheck); !strings.HasPrefix(resume, msg) {
			return resume + "\n\n" + msg
		}
		return resume
	case needsFullResult(rec, req):
		return resume + agent.FirstRunMessage
	}
	return resume + agent.FullSuiteMessage
}

// validateCandidate runs only the repository checks relevant to the pinned
// commit. It never lets a check carry old validation onto a replacement head.
func (r *taskRun) validateCandidate() (step, error) {
	a := r.a
	d := r.rec.Delegation
	head, err := a.Worktrees.Head(r.ctx, d.Worktree)
	if err != nil || head == "" {
		return r.failCandidateValidation("pin candidate validation head", err)
	}
	base, err := a.baselineBase(r.ctx, r.rec)
	if err != nil || base == "" {
		return r.failCandidateValidation("pin candidate validation base", err)
	}
	if head != d.LocalHead {
		if err := r.verifyCandidateHead(head); err != nil {
			return r.failCandidateValidation("pin updated candidate", err)
		}
		rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			cur.Delegation.LocalHead = head
			requireCandidateValidation(cur, head, base)
		}))
		if err != nil {
			return stepDone, err
		}
		r.rec = rec
	}
	if err := r.enter(task.Implementing); err != nil {
		return stepDone, err
	}
	check := agent.FinalCheck{Head: head, BaseHead: base, Local: true}
	res := a.runTurn(r.ctx, r.rec, turnRequest{finalCheck: &check}, a.verifiedPR(r.log), r.log)
	rec, err := a.finishTurn(r.ctx, r.final, r.rec.Key, "validating the candidate", res, func(cur *task.Record) {
		applyTurnResult(cur, res, a.Now())
		if res.criterionGap != "" {
			if cur.State == task.Failed {
				return
			}
			cur.Delegation.Action = &task.Action{Kind: task.ImplementAction, Head: res.localHead}
			return
		}
		if res.err != nil || res.turn.Outcome.Status != agent.ReviewReady {
			return
		}
		d := cur.Delegation
		d.Action = &task.Action{Kind: task.AdversarialAction, Head: head}
		if standard := cur.StandardApproval(); standard != nil && standard.BaseHead == base {
			d.Action.Kind = task.FinalReviewAction
			d.Action.BaseRef, d.Action.BaseHead = standard.BaseRef, standard.BaseHead
			if cur.OpenPending() {
				d.Action.Kind = task.PublishAction
			}
		}
		cur.State = d.Action.State()
	}, r.log)
	if err != nil {
		return stepDone, err
	}
	r.rec = rec
	if res.criterionGap != "" {
		return r.repairCriteria(stepImplement, res.criterionGap)
	}
	switch rec.State {
	case task.OpeningPR:
		return stepOpenPR, nil
	case task.AdversarialReviewing:
		return stepReview, nil
	}
	return stepDone, nil
}

func (r *taskRun) failCandidateValidation(summary string, err error) (step, error) {
	if err != nil {
		summary += ": " + err.Error()
	}
	rec, saveErr := r.a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		failTask(cur, task.FailureValidation, summary, r.a.Now())
	}))
	r.rec = rec
	return stepDone, saveErr
}
