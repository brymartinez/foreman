package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

// turnRequest is the work an implementer turn resumes with when no answered decision
// or conflict repair comes first. At most one of findings, feedback, and merge is set.
type turnRequest struct {
	planSources map[task.PlanDoc]string
	forcePlan   bool              // an open PR needs a planning turn before work resumes
	findings    *task.Review      // open findings from the latest review
	feedback    []PRComment       // PR comments to answer
	merge       *agent.MergeBrief // a base branch to merge before the next review
	// openBodyFile is set for the turn that pushes a reviewed local commit and opens
	// its PR. It holds the reviewed description.
	openBodyFile string
	// finalCheck is set for the turn that supplies the full-suite result a cleanly
	// reviewed change needs before handoff.
	finalCheck      *agent.FinalCheck
	pinnedBase      string
	baselineMessage string
}

// turnResult is a finished implementer turn. pr is the verified PR when the turn
// reported pr_opened and the check passed; err is the turn's or the check's error.
type turnResult struct {
	blockerCorrection *task.BlockerCorrection
	criterionReport   *task.CriterionReport
	criterionGap      string
	turn              agent.Turn
	pr                *PullRequest
	checkpointHead    string
	localHead         string           // the verified commit of a review_ready turn
	full              *task.FullResult // the turn's verified full-suite report, if it sent one
	repairBaseline    bool
	err               error
}

const maxCheckpointValidationRepairs = 2

// prCheck verifies a turn's pr_opened claim and logs what it found.
type prCheck func(ctx context.Context, rec *task.Record, o agent.Outcome) (*PullRequest, error)

// verifiedPR is the check every turn but a conflict repair uses.
func (a App) verifiedPR(log io.Writer) prCheck {
	return func(ctx context.Context, rec *task.Record, o agent.Outcome) (*PullRequest, error) {
		pr, err := a.verifyPR(ctx, rec, o)
		if err == nil {
			fmt.Fprintf(log, "foreman: verified PR #%d %s at %s\n", pr.Key.Number, pr.URL, short(pr.HeadSHA))
		}
		return pr, err
	}
}

// runTurn checks the task's account, runs one implementer turn, and checks the PR it
// reports. Apart from pinning an unpinned account, nothing is written to the task file
// here; finishTurn records the result.
func (a App) runTurn(ctx context.Context, rec *task.Record, req turnRequest, check prCheck, log io.Writer) turnResult {
	if err := a.checkAccount(ctx, rec); err != nil {
		return turnResult{err: err}
	}
	d := rec.Delegation
	if d.BeforePR() && !a.needsPlan(rec) && !req.forcePlan && req.openBodyFile == "" &&
		(rec.ConfirmedPlan != nil || d.FullSuiteGate) {
		if req.finalCheck != nil && req.finalCheck.BaseHead != "" {
			req.pinnedBase = req.finalCheck.BaseHead
		} else {
			base, err := a.baselineBase(ctx, rec)
			if err == nil {
				req.pinnedBase = base
			} else {
				fmt.Fprintf(log, "foreman: could not pin %s for baseline validation: %v\n", d.BaseRef, err)
			}
		}
		req.baselineMessage = agent.BaselineValidationMessage(d.BaseRef, req.pinnedBase)
	}
	turn, err := a.implement(ctx, rec, req, log)
	turn, err = a.repairFailedCheckpoint(ctx, rec, req, turn, err, log)
	if err != nil && !recoverReviewValidation(rec, req, err) {
		return turnResult{turn: turn, err: err}
	}
	if rec.ConfirmedPlan != nil && (turn.Outcome.Status == agent.PlanRevision || turn.Outcome.Status == agent.Planned || turn.Outcome.Status == agent.ConfirmedPlan) {
		return turnResult{turn: turn, err: errPlanChangeNeedsDecision}
	}
	if turn.Outcome.Status == agent.Checkpoint {
		if a.needsPlan(rec) || rec.Delegation.PR != 0 || req.findings != nil || len(req.feedback) > 0 || req.merge != nil || req.openBodyFile != "" || req.finalCheck != nil || rec.Delegation.ConflictPending {
			return turnResult{turn: turn, err: fmt.Errorf("checkpoint is only allowed during initial implementation")}
		}
		head, err := a.Worktrees.Checkpoint(ctx, rec.Delegation.Worktree, rec.Delegation.Branch, rec.Delegation.CheckpointHead)
		if err != nil {
			return turnResult{turn: turn, err: fmt.Errorf("verify implementation checkpoint: %w", err)}
		}
		fmt.Fprintf(log, "foreman: verified implementation checkpoint %s\n", short(head))
		return turnResult{turn: turn, checkpointHead: head}
	}
	res := a.checkChange(ctx, rec, req, turn, check, log)
	if turn.Outcome.FullSuite == nil || turn.Outcome.FullSuite.Status != agent.FullSuiteBaselineFailure {
		if checked := checkCriterionEvidence(rec, res); checked.criterionGap != "" {
			return checked
		}
	}
	res = a.requireFullCheck(ctx, rec, req, res, check, log)
	if res.repairBaseline {
		res = a.repairBaselineReport(ctx, rec, req, res, check, log)
		if res.err == nil && d.FullSuiteGate && needsFullResult(rec, req) && res.fullCheckGap() != "" {
			res.err = fmt.Errorf("baseline report for %s has no full-suite check", short(res.head()))
		}
	}
	res = checkCriterionEvidence(rec, res)
	if res.criterionGap != "" {
		return res
	}
	if res.err == nil {
		res.err = validateReviewAssessment(rec, res)
	}
	if res.err == nil && finishesChange(res.turn.Outcome.Status) && req.findings != nil && req.findings.Kind == task.SelfReview {
		assessment := res.turn.Outcome.ReviewAssessment
		if assessment == nil || assessment.Round != req.findings.Round {
			res.err = errors.New("self-review correction must account for the findings in reviewAssessment")
		} else if len(assessment.Rejected) < len(req.findings.Findings) {
			head, _ := rec.CurrentChange()
			if res.head() == head {
				res.err = errors.New("self-review correction reported fixes but did not change the reviewed commit")
			}
		}
	}
	if res.err == nil && finishesChange(res.turn.Outcome.Status) && req.findings != nil && req.findings.Kind == task.SelfReview && rec.ChangeRequestsSinceDecision() > a.fixRounds() {
		head, _ := rec.CurrentChange()
		if res.head() != head || res.turn.Outcome.ReviewAssessment == nil || len(res.turn.Outcome.ReviewAssessment.Rejected) != len(req.findings.Findings) {
			res.err = errors.New("self-review fix limit reached: ask the developer before another correction")
		}
	}
	return checkBlockerEvidence(rec, req.findings, res)
}

// checkChange verifies the change a review_ready or pr_opened turn reports.
func (a App) checkChange(ctx context.Context, rec *task.Record, req turnRequest, turn agent.Turn, check prCheck, log io.Writer) turnResult {
	if turn.Outcome.Status == agent.ReviewReady {
		return a.checkReviewReady(ctx, rec, req, turn, log)
	}
	if turn.Outcome.Status != agent.PROpened {
		return turnResult{turn: turn}
	}
	if rec.Delegation.BeforePR() && req.openBodyFile == "" {
		// The agent pushed and opened a PR that no review has passed. The task stops so
		// the developer sees it; nothing records the PR as reviewed.
		return turnResult{turn: turn, err: errors.New("the implementer opened a pull request before a clean review; review_before_pr requires review_ready")}
	}
	if a.needsPlan(rec) {
		fmt.Fprintf(log, "foreman: %s opened a PR without posting a plan\n", rec.Delegation.Implementer.Agent)
	}
	pr, err := check(ctx, rec, turn.Outcome)
	return turnResult{turn: turn, pr: pr, err: err}
}

// checkReviewReady verifies a clean committed change on the task branch. A retry
// may hand in existing work without another commit; an untouched base branch may not.
func (a App) checkReviewReady(ctx context.Context, rec *task.Record, req turnRequest, turn agent.Turn, log io.Writer) turnResult {
	d := rec.Delegation
	if req.openBodyFile != "" {
		return turnResult{turn: turn, err: errors.New("the implementer returned review_ready when asked to open the reviewed pull request")}
	}
	if !d.BeforePR() || a.needsPlan(rec) {
		return turnResult{turn: turn, err: errors.New("review_ready is only allowed for a task reviewed before its pull request, once the plan is posted")}
	}
	prior := d.CheckpointHead
	if req.finalCheck != nil && d.LocalHead != "" {
		prior = d.LocalHead
	}
	head, err := a.Worktrees.ReviewHead(ctx, d.Worktree, d.Branch, prior)
	if err != nil {
		return turnResult{turn: turn, err: fmt.Errorf("verify the change for review: %w", err)}
	}
	if req.finalCheck != nil && req.finalCheck.BaseHead != "" && head != req.finalCheck.Head {
		return turnResult{turn: turn, err: fmt.Errorf("validation covered %s, expected candidate %s", short(head), short(req.finalCheck.Head))}
	}
	if head == d.CheckpointHead && d.LocalHead == "" && d.Checkpoints == 0 {
		base, err := a.Worktrees.ReviewBase(ctx, d.Worktree, d.BaseRef)
		if err != nil {
			return turnResult{turn: turn, err: fmt.Errorf("read the review base: %w", err)}
		}
		if base == "" {
			return turnResult{turn: turn, err: errors.New("read the review base: no base commit")}
		}
		contained, err := a.Worktrees.Contains(ctx, d.Worktree, head, base)
		if err != nil {
			return turnResult{turn: turn, err: fmt.Errorf("verify existing branch work: %w", err)}
		}
		if contained {
			return turnResult{turn: turn, err: fmt.Errorf("review_ready has no commits beyond %s", d.BaseRef)}
		}
	}
	if err := a.checkUnpublished(ctx, rec, head); err != nil {
		return turnResult{turn: turn, err: err}
	}
	fmt.Fprintf(log, "foreman: verified local commit %s for review\n", short(head))
	return turnResult{turn: turn, localHead: head}
}

// checkUnpublished fails a review_ready turn that pushed the branch or opened a PR,
// because automated reviews on GitHub may already be running on unreviewed code.
func (a App) checkUnpublished(ctx context.Context, rec *task.Record, head string) error {
	d := rec.Delegation
	pr, err := a.GitHub.OpenPullRequestForBranch(ctx, rec.Repo, d.Branch)
	if err != nil {
		return fmt.Errorf("check that no PR is open for %s: %w", d.Branch, err)
	}
	if pr != nil {
		return fmt.Errorf("the implementer opened PR #%d before a clean review; review_before_pr keeps the change local until then", pr.Key.Number)
	}
	if rec.ConfirmedPlan != nil && d.Publication != nil {
		_, err := a.publicationBranch(ctx, rec, head)
		return err
	}
	remote, err := a.Worktrees.RemoteBranchHead(ctx, d.Worktree, d.Branch)
	if err != nil {
		return fmt.Errorf("check that %s is not pushed: %w", d.Branch, err)
	}
	if remote != "" {
		return fmt.Errorf("the implementer pushed %s at %s before a clean review; review_before_pr keeps the change local until then", d.Branch, short(remote))
	}
	return nil
}

// repairFailedCheckpoint gives the same implementation session a bounded chance
// to fix checks it reported as failing before Foreman accepts its checkpoint.
func (a App) repairFailedCheckpoint(ctx context.Context, rec *task.Record, req turnRequest, turn agent.Turn, err error, log io.Writer) (agent.Turn, error) {
	if a.needsPlan(rec) || rec.Delegation.PR != 0 || rec.Delegation.ConflictPending || req.findings != nil || len(req.feedback) > 0 || req.merge != nil {
		return turn, err
	}
	for attempt := 0; attempt < maxCheckpointValidationRepairs; attempt++ {
		var failed *agent.CheckpointValidationError
		if !errors.As(err, &failed) || turn.Outcome.Status != agent.Checkpoint || turn.Session.ID == "" {
			return turn, err
		}
		adapter := a.Agents[rec.Delegation.Implementer.Agent]
		if adapter == nil {
			return turn, fmt.Errorf("agent %s is not configured", rec.Delegation.Implementer.Agent)
		}
		// A repair is another implementer turn, and the account may have changed
		// during the one before it.
		if err := a.checkAccount(ctx, rec); err != nil {
			return turn, err
		}
		fmt.Fprintf(log, "foreman: checkpoint validation failed; resuming %s session %s for repair (%d/%d)\n", adapter.Name(), turn.Session.ID, attempt+1, maxCheckpointValidationRepairs)
		in := agent.StartInput{
			Worktree: rec.Delegation.Worktree,
			Prompt:   "Your checkpoint reported failed validation: " + strings.Join(failed.Failed, ", ") + ". Fix the underlying problem, rerun the failed checks, and continue the implementation. Report a checkpoint only when every validation check passes. If you cannot repair it, report why with status failed." + req.baselineMessage,
			Stage:    task.StageImplement, Step: agent.StepImplement,
			Log: log, MaxBudgetUSD: a.ImplementerBudgetUSD, Profile: rec.Delegation.Profile,
		}
		if !rec.Delegation.FullSuiteGate {
			in.Prompt += agent.ChangedTestsMessage
		}
		model := a.modelPolicy(rec.Delegation).Implementation
		in.Model, in.ReasoningEffort = model.Model, model.ReasoningEffort
		next, resumeErr := adapter.Resume(ctx, turn.Session, in)
		addUsage(&turn.Usage, next.Usage)
		if next.Session.ID != "" {
			turn.Session = next.Session
		}
		turn.Outcome = next.Outcome
		err = resumeErr
	}
	return turn, err
}

// requireFullCheck evaluates the full-suite report of a verified change. The first
// change sent to review and a final-check turn must hand in a result that covers their
// head, and get one resume of the same session to supply it. A second miss fails the
// turn. Fixes, answers, and merges need none; their report is recorded if they send one.
func (a App) requireFullCheck(ctx context.Context, rec *task.Record, req turnRequest, res turnResult, check prCheck, log io.Writer) turnResult {
	status := res.turn.Outcome.Status
	if res.err != nil || !finishesChange(status) || req.openBodyFile != "" {
		return res
	}
	if rec.ConfirmedPlan != nil && !rec.Delegation.FullSuiteGate {
		return a.checkConfirmedValidation(ctx, rec, req, res)
	}
	if !rec.Delegation.FullSuiteGate {
		for _, c := range res.turn.Outcome.Validation {
			if status == agent.ReviewReady && !c.Passed {
				res.err = fmt.Errorf("review_ready validation must pass: %s failed", c.Command)
				break
			}
		}
		return res
	}
	res = a.checkFullReport(ctx, rec, req, res)
	if res.err != nil || !needsFullResult(rec, req) || res.fullCheckGap() == "" {
		return res
	}
	reason := res.fullCheckGap()
	d := rec.Delegation
	adapter := a.Agents[d.Implementer.Agent]
	if adapter == nil || res.turn.Session.ID == "" {
		res.err = fmt.Errorf("the implementer returned %s for %s without a full-suite result that covers it: %s", status, short(res.head()), reason)
		return res
	}
	if err := a.checkAccount(ctx, rec); err != nil {
		res.err = err
		return res
	}
	fmt.Fprintf(log, "foreman: %s returned %s without a covering full-suite result (%s); resuming session %s for it\n", adapter.Name(), status, reason, res.turn.Session.ID)
	prompt := agent.MissingFullCheckMessage(status, res.head(), reason)
	if req.finalCheck != nil && req.finalCheck.BaseHead != "" {
		prompt = fmt.Sprintf("Your outcome for pinned candidate %s is missing full-suite coverage: %s. Keep HEAD at that commit. Do not edit tracked files, commit, push, or open a PR. Return the same outcome with the full-suite result.", res.head(), reason) + agent.FullCandidateChecksMessage
	}
	in := agent.StartInput{
		Worktree: d.Worktree, Prompt: criterionPrompt(rec, prompt+req.baselineMessage),
		Stage: task.StageImplement, Step: agent.StepImplement,
		Log: log, MaxBudgetUSD: a.ImplementerBudgetUSD, Profile: d.Profile,
	}
	model := a.modelPolicy(d).Implementation
	in.Model, in.ReasoningEffort = model.Model, model.ReasoningEffort
	turn := res.turn
	next, err := adapter.Resume(ctx, turn.Session, in)
	addUsage(&turn.Usage, next.Usage)
	if next.Session.ID != "" {
		turn.Session = next.Session
	}
	if err != nil && !recoverReviewValidation(rec, req, err) {
		return turnResult{turn: turn, err: err}
	}
	turn.Outcome = next.Outcome
	if turn.Outcome.Status == agent.FailedRun || turn.Outcome.Status == agent.Blocked {
		return turnResult{turn: turn}
	}
	if turn.Outcome.Status != status {
		return turnResult{turn: turn, err: fmt.Errorf("the implementer answered the request for a full-suite result with %s, not %s", turn.Outcome.Status, status)}
	}
	res = a.checkChange(ctx, rec, req, turn, check, log)
	if res.err != nil {
		return res
	}
	if turn.Outcome.FullSuite == nil || turn.Outcome.FullSuite.Status != agent.FullSuiteBaselineFailure {
		if checked := checkCriterionEvidence(rec, res); checked.criterionGap != "" {
			return checked
		}
	}
	res = a.checkFullReport(ctx, rec, req, res)
	if res.err != nil {
		return res
	}
	if gap := res.fullCheckGap(); gap != "" {
		res.err = fmt.Errorf("the implementer returned %s for %s without a full-suite result that covers it, after one request for it: %s", status, short(res.head()), gap)
	}
	return res
}

func (r turnResult) fullCheckGap() string {
	if r.full.BaselineFor(r.head()) {
		if r.full.HasFullCheck() {
			return ""
		}
		return "the baseline report has no full-suite check"
	}
	return r.full.Gap(r.head())
}

var (
	errMissingValidation       = errors.New("review_ready needs the validation that was run")
	errPlanChangeNeedsDecision = errors.New("use a blocking question when the confirmed plan needs a material change")
)

// checkConfirmedValidation lets the implementer choose relevant repository checks.
func (a App) checkConfirmedValidation(ctx context.Context, rec *task.Record, req turnRequest, res turnResult) turnResult {
	out := res.turn.Outcome
	if len(out.Validation) == 0 {
		res.err = errMissingValidation
		return res
	}
	res = a.checkFullReport(ctx, rec, req, res)
	if res.err != nil || res.full.BaselineFor(res.head()) {
		return res
	}
	for _, c := range out.Validation {
		if !c.Passed {
			res.err = fmt.Errorf("required validation did not pass: %s", c.Command)
			break
		}
	}
	return res
}

func (a App) checkFullReport(ctx context.Context, rec *task.Record, req turnRequest, res turnResult) turnResult {
	out := res.turn.Outcome
	if out.FullSuite == nil || out.FullSuite.Status != agent.FullSuiteBaselineFailure {
		res.full = a.evaluateFull(ctx, rec, out, res.head())
		return res
	}
	res.full, res.repairBaseline = a.evaluateBaseline(ctx, rec, out, res.head(), req.pinnedBase)
	if !res.full.BaselineFor(res.head()) {
		res.err = fmt.Errorf("cannot accept the baseline failure for %s: %s", short(res.head()), res.full.Gap(res.head()))
	}
	return res
}

func (a App) repairBaselineReport(ctx context.Context, rec *task.Record, req turnRequest, res turnResult, check prCheck, log io.Writer) turnResult {
	res.repairBaseline = false
	d := rec.Delegation
	adapter := a.Agents[d.Implementer.Agent]
	if adapter == nil || res.turn.Session.ID == "" {
		return res
	}
	if err := a.checkAccount(ctx, rec); err != nil {
		res.err = err
		return res
	}
	fmt.Fprintf(log, "foreman: %s; requesting one baseline evidence correction\n", res.full.Reason)
	in := agent.StartInput{
		Worktree: d.Worktree,
		Prompt:   fmt.Sprintf("Foreman rejected the baseline report for candidate %s. %s. Return the same review_ready outcome and fill the missing baselineEvidence fields with the matching failures and log locations from runs already performed at candidate %s and base %s. Keep both revisions, commands and check results unchanged. Do not edit files, commit, push, open a PR, or rerun checks. If existing runs cannot supply the evidence, report failed.", res.head(), res.full.Reason, res.head(), req.pinnedBase),
		Stage:    task.StageImplement, Step: agent.StepImplement,
		Log: log, MaxBudgetUSD: a.ImplementerBudgetUSD, Profile: d.Profile,
	}
	model := a.modelPolicy(d).Implementation
	in.Model, in.ReasoningEffort = model.Model, model.ReasoningEffort
	next, err := adapter.Resume(ctx, res.turn.Session, in)
	addUsage(&res.turn.Usage, next.Usage)
	if next.Session.ID != "" {
		res.turn.Session = next.Session
	}
	if err != nil {
		res.err = fmt.Errorf("correct baseline report: %w", err)
		return res
	}
	prior := res.turn.Outcome
	report := next.Outcome.FullSuite
	if next.Outcome.Status != agent.ReviewReady || report == nil || report.Status != agent.FullSuiteBaselineFailure ||
		report.Revision != prior.FullSuite.Revision || report.BaseRevision != prior.FullSuite.BaseRevision ||
		len(next.Outcome.Validation) != len(prior.Validation) {
		return res
	}
	checks := append([]task.Check(nil), prior.Validation...)
	for i, c := range next.Outcome.Validation {
		old := &checks[i]
		if c.Command != old.Command || c.Passed != old.Passed || c.Scope != old.Scope {
			return res
		}
		if strings.TrimSpace(old.BaselineEvidence) == "" && !old.Passed {
			old.BaselineEvidence = c.BaselineEvidence
		}
	}
	res.turn.Outcome.Validation = checks
	verified := a.checkChange(ctx, rec, req, res.turn, check, log)
	if verified.err != nil {
		return verified
	}
	if verified.head() != res.head() {
		verified.err = fmt.Errorf("baseline report correction changed candidate from %s to %s", res.head(), verified.head())
		return verified
	}
	return a.checkFullReport(ctx, rec, req, verified)
}

// needsFullResult reports a turn that must hand in a covering full result: the first
// change sent to review, or a final check.
func needsFullResult(rec *task.Record, req turnRequest) bool {
	if req.finalCheck != nil {
		return true
	}
	return len(rec.Reviews) == 0 && req.findings == nil && len(req.feedback) == 0 && req.merge == nil && !rec.Delegation.ConflictPending
}

// head is the change a verified turn hands in.
func (r turnResult) head() string {
	if r.pr != nil {
		return r.pr.HeadSHA
	}
	return r.localHead
}

// finishesChange reports a status that hands a change to review.
func finishesChange(s agent.Status) bool { return s == agent.PROpened || s == agent.ReviewReady }

// finishTurn writes a turn's result through final, so a cancelled run still records
// it. apply maps the result onto the task the way its caller needs. A failed turn
// that was cancelled is recorded as cancelled during the named activity, and the
// turn's usage always counts.
func (a App) finishTurn(ctx, final context.Context, key task.Key, during string, res turnResult, apply func(cur *task.Record), log io.Writer) (*task.Record, error) {
	return a.update(final, key, existing(func(cur *task.Record) {
		if ctx.Err() == nil && pauseForQuota(cur, res.err, a.Now()) {
			if !a.metered {
				addUsage(&cur.Usage, res.turn.Usage)
			}
			return
		}
		completed := cur.Delegation.Action
		apply(cur)
		var missing missingRoleSession
		if errors.As(res.err, &missing) && !errors.Is(ctx.Err(), context.Canceled) {
			askForSession(cur, missing.role, a.Now())
		}
		if res.err == nil && completed == cur.Delegation.Action {
			switch cur.State {
			case task.NeedsDecision:
				if completed != nil {
					completed.Started = false
				}
			case task.Failed:
			default:
				cur.Delegation.Action = nil
			}
		}
		if res.err != nil {
			applyStop(ctx, cur, during, log, a.Now())
		}
		if !a.metered {
			addUsage(&cur.Usage, res.turn.Usage)
		}
	}))
}

func turnFailureReason(err error) task.FailureReason {
	var validation *agent.CheckpointValidationError
	var reviewValidation *agent.ReviewValidationError
	switch {
	case errors.Is(err, agent.ErrUnavailable):
		return task.FailureProviderSetup
	case errors.Is(err, errTokenBudget):
		return task.FailureTokenBudget
	case errors.Is(err, context.DeadlineExceeded):
		return task.FailureTimeout
	case errors.Is(err, errMissingValidation):
		return task.FailureNoValidation
	case errors.Is(err, errPlanChangeNeedsDecision):
		return task.FailurePlanChange
	case errors.As(err, &validation), errors.As(err, &reviewValidation):
		return task.FailureValidation
	default:
		return task.FailureAgentTurn
	}
}

// failTask records a reason for Discord and a detailed summary for the local record.
func failTask(rec *task.Record, reason task.FailureReason, summary string, now time.Time) {
	rec.State = task.Failed
	rec.LastOutcome = &task.Outcome{Status: "failed", Summary: summary, At: now, FailureReason: reason}
}
