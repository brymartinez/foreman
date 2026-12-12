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
	"github.com/brymartinez/foreman/internal/task"
)

// openPR pushes a cleanly reviewed local commit and opens its PR. A matching open PR
// for the branch, left by a run that stopped after creating it, is adopted without a
// turn. For a confirmed task, Foreman pushes and the implementer opens the PR.
// Foreman checks the PR against the review. Either way the run ends there and the gate takes over.
func (r *taskRun) openPR() (step, error) {
	a := r.a
	if r.rec.ConfirmedPlan != nil {
		next, err := r.publicationRevision()
		if err != nil {
			rec, saveErr := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
				failTask(cur, task.FailurePRVerification, err.Error(), a.Now())
			}))
			r.rec = rec
			return stepDone, saveErr
		}
		if next != stepOpenPR {
			return next, nil
		}
		if gap := r.rec.CriterionGap(r.rec.Delegation.LocalHead); gap != "" {
			return r.repairCriteria(stepImplement, gap)
		}
	}
	if f := r.rec.FullResult; f.BaselineFor(r.rec.Delegation.LocalHead) && f.Baseline.Approved {
		base, err := a.baselineBase(r.ctx, r.rec)
		if err != nil {
			return stepDone, fmt.Errorf("verify the base for the validation exception: %w", err)
		}
		if base != f.Baseline.BaseRevision {
			rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
				if cur.ConfirmedPlan != nil {
					requireCandidateValidation(cur, cur.Delegation.LocalHead, base)
					return
				}
				cur.FullResult.Baseline = nil
				cur.FullResult.Reason = "the base moved after baseline validation was approved"
				cur.Delegation.FinalChecks = 0
			}))
			if err != nil {
				return stepDone, err
			}
			r.rec = rec
			if r.rec.ConfirmedPlan != nil {
				return stepFinalCheck, nil
			}
		}
	}
	if r.rec.FinalCheckPending() {
		return stepFinalCheck, nil
	}
	if err := r.enter(task.OpeningPR); err != nil {
		return stepDone, err
	}
	if _, _, textErr := a.reviewDescription(r.ctx, r.rec); textErr != nil {
		rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePRDescription, textErr.Error(), a.Now())
		}))
		r.rec = rec
		return stepDone, err
	}
	d := r.rec.Delegation
	found, err := a.GitHub.OpenPullRequestForBranch(r.ctx, r.rec.Repo, d.Branch)
	if err == nil && found != nil {
		pr, checkErr := a.checkOpenedPR(r.ctx, r.rec, agent.Outcome{PRNumber: found.Key.Number})
		r.rec, err = a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			if checkErr != nil {
				failTask(cur, task.FailurePRVerification, checkErr.Error(), a.Now())
				return
			}
			fmt.Fprintf(r.log, "foreman: PR #%d already has the reviewed commit and description; adopting it\n", pr.Key.Number)
			adoptOpenedPR(cur, pr, a.Now())
			cur.Delegation.Action = nil
		}))
		return stepDone, err
	}
	if err != nil {
		r.rec, err = a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePRLookup, fmt.Sprintf("look up an open PR for %s: %v", d.Branch, err), a.Now())
		}))
		return stepDone, err
	}
	bodyFile, err := writeBodyFile(publicationBody(r.rec))
	if err != nil {
		return stepDone, err
	}
	defer os.Remove(bodyFile)
	fmt.Fprintf(r.log, "foreman: the review of %s is clean; opening the PR\n", short(d.LocalHead))
	if r.rec.ConfirmedPlan == nil && d.ScreenshotsRequested != nil && !*d.ScreenshotsRequested && len(r.rec.Undelivered()) == 0 {
		pr, publishErr := r.publishReviewedPR(bodyFile)
		r.rec, err = a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			if publishErr != nil {
				failTask(cur, task.FailurePRPublication, publishErr.Error(), a.Now())
				return
			}
			adoptOpenedPR(cur, pr, a.Now())
			cur.LastOutcome.Summary = fmt.Sprintf("opened PR #%d for the reviewed commit", pr.Key.Number)
			cur.Delegation.Action = nil
		}))
		return stepDone, err
	}
	if r.rec.ConfirmedPlan != nil {
		if pushErr := r.pushApprovedCandidate(); pushErr != nil {
			r.rec, err = a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
				failTask(cur, task.FailurePRPublication, pushErr.Error(), a.Now())
			}))
			return stepDone, err
		}
		if next, err := r.publicationRevision(); err != nil || next != stepOpenPR {
			if err != nil {
				return r.failCandidateValidation("verify the reviewed revisions after the push", err)
			}
			return next, nil
		}
	}
	res := a.runTurn(r.ctx, r.rec, turnRequest{openBodyFile: bodyFile}, a.openedPR(r.log), r.log)
	r.rec, err = a.finishTurn(r.ctx, r.final, r.rec.Key, "opening the pull request", res, func(cur *task.Record) {
		applyTurnResult(cur, res, a.Now())
		if res.err == nil && res.turn.Outcome.Status == agent.PROpened {
			coverOpenedPR(cur)
			cur.State = task.WaitingForCI
		}
	}, r.log)
	return stepDone, err
}

// recoverUnmappedPublication can adopt an already open PR before replanning.
// Only a saved publish action or intent establishes ownership of a remote revision.
func (r *taskRun) recoverUnmappedPublication() (bool, error) {
	a, d := r.a, r.rec.Delegation
	block := func(reason task.FailureReason, err error) (bool, error) {
		rec, saveErr := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			failTask(cur, reason, err.Error(), a.Now())
		}))
		r.rec = rec
		return true, saveErr
	}
	pr, err := a.GitHub.OpenPullRequestForBranch(r.ctx, r.rec.Repo, d.Branch)
	if err != nil {
		return block(task.FailurePRLookup, fmt.Errorf("look up an open PR for %s: %w", d.Branch, err))
	}
	intent := d.Publication
	if pr == nil {
		var head string
		if intent != nil {
			head, err = a.Worktrees.Head(r.ctx, d.Worktree)
			if err != nil {
				return block(task.FailurePRVerification, fmt.Errorf("read local head for %s: %w", d.Branch, err))
			}
		}
		if _, err := a.publicationBranch(r.ctx, r.rec, head); err != nil {
			return block(task.FailurePRVerification, err)
		}
		return false, nil
	}
	if intent == nil {
		return block(task.FailurePRVerification, fmt.Errorf("PR #%d has branch %s at %s, but this task has no saved publish action or intent for it", pr.Key.Number, d.Branch, pr.HeadSHA))
	}

	// Recreate the plan digest the older runner reviewed. Keep this copy local
	// to adoption so an unmapped plan cannot authorize a new publish attempt.
	plan := *r.rec.ConfirmedPlan
	if plan.Prepared == nil || slices.ContainsFunc(plan.Prepared.Criteria, func(c task.Criterion) bool { return c.SourceID != "" }) {
		return block(task.FailurePRVerification, fmt.Errorf("cannot adopt PR #%d without the original unmapped plan", pr.Key.Number))
	}
	plan.SeparatePlanning = false
	checked := *r.rec
	delegation := *d
	checked.ConfirmedPlan, checked.Delegation = &plan, &delegation
	delegation.PlanDigest = task.Digest(plan.Fingerprint + "\n" + plan.Prepared.Brief())
	approval := checked.FinalApproval()
	if d.ScopeDigest == "" || approval == nil || intent.Head != approval.Head ||
		intent.BaseHead != approval.BaseHead || intent.BaseRef != approval.BaseRef {
		return block(task.FailurePRVerification, fmt.Errorf("cannot adopt PR #%d without matching saved reviews and publish revisions", pr.Key.Number))
	}
	if gap := checked.CriterionGap(approval.Head); gap != "" {
		return block(task.FailurePRVerification, fmt.Errorf("cannot adopt PR #%d: %s", pr.Key.Number, gap))
	}
	if checked.FinalCheckPending() || staleBaseline(&checked, approval.Head, approval.BaseHead) {
		return block(task.FailurePRVerification, fmt.Errorf("cannot adopt PR #%d without validation for the approved commit and base", pr.Key.Number))
	}
	if _, _, err := a.reviewDescription(r.ctx, &checked); err != nil {
		return block(task.FailurePRDescription, err)
	}
	pr, err = a.checkOpenedPR(r.ctx, &checked, agent.Outcome{PRNumber: pr.Key.Number})
	if err != nil {
		return block(task.FailurePRVerification, err)
	}
	if pr.Key.Repo != r.rec.Repo {
		return block(task.FailurePRVerification, fmt.Errorf("PR #%d belongs to %s, expected %s", pr.Key.Number, pr.Key.Repo, r.rec.Repo))
	}
	rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		cur.Delegation.PlanDigest = delegation.PlanDigest
		cur.Delegation.PlanScopeDigest = delegation.ScopeDigest
		adoptOpenedPR(cur, pr, a.Now())
		cur.Delegation.Action = nil
	}))
	r.rec = rec
	return true, err
}

func (r *taskRun) pushApprovedCandidate() error {
	a, d := r.a, r.rec.Delegation
	if err := a.checkAccount(r.ctx, r.rec); err != nil {
		return err
	}
	approval := r.rec.FinalApproval()
	if approval == nil {
		return errors.New("publication needs final adversarial approval")
	}
	remote, err := a.publicationBranch(r.ctx, r.rec, approval.Head)
	if err != nil {
		return err
	}
	rec, err := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		cur.Delegation.Publication = &task.PublicationIntent{
			Head: approval.Head, BaseHead: approval.BaseHead, BaseRef: approval.BaseRef, PreviousHead: remote,
		}
	}))
	if err != nil {
		return err
	}
	r.rec = rec
	if err := a.Worktrees.PushReviewed(r.ctx, d.Worktree, d.Branch, approval.Head, &remote); err != nil {
		return fmt.Errorf("push the reviewed commit: %w", err)
	}
	return nil
}

// publicationBranch accepts only the remote revision recorded before or during
// the last approved push. A replacement candidate must extend that revision.
func (a App) publicationBranch(ctx context.Context, rec *task.Record, head string) (string, error) {
	d := rec.Delegation
	remote, err := a.Worktrees.RemoteBranchHead(ctx, d.Worktree, d.Branch)
	if err != nil {
		return "", fmt.Errorf("read remote head for %s: %w", d.Branch, err)
	}
	intent := d.Publication
	if intent == nil && remote != "" {
		return "", fmt.Errorf("remote branch %s is at %s, but this task has no saved publish action or intent for it", d.Branch, remote)
	}
	if intent != nil && remote != intent.Head && remote != intent.PreviousHead {
		return "", fmt.Errorf("unexpected remote branch %s at %q; keep the change local until a clean review", d.Branch, remote)
	}
	if remote != "" && remote != head {
		if _, err := a.Worktrees.ChangedPaths(ctx, d.Worktree, remote, head); err != nil {
			return "", fmt.Errorf("candidate %s must extend the previously published commit %s: %w", short(head), short(remote), err)
		}
	}
	return remote, nil
}

func (r *taskRun) publishReviewedPR(bodyFile string) (*PullRequest, error) {
	a, d := r.a, r.rec.Delegation
	if err := a.checkAccount(r.ctx, r.rec); err != nil {
		return nil, err
	}
	if err := a.Worktrees.PushReviewed(r.ctx, d.Worktree, d.Branch, d.LocalHead, nil); err != nil {
		return nil, fmt.Errorf("push the reviewed commit: %w", err)
	}
	base := strings.TrimPrefix(d.BaseRef, "origin/")
	if err := a.GitHub.CreatePullRequest(r.ctx, r.rec.Repo, d.Branch, base, d.ProposedTitle, bodyFile); err != nil {
		return nil, fmt.Errorf("open the reviewed pull request: %w", err)
	}
	return a.openedPR(r.log)(r.ctx, r.rec, agent.Outcome{})
}

// openTurn lets the implementer open the pull request and attach screenshots.
func (a App) openTurn(ctx context.Context, rec *task.Record, adapter AgentAdapter, in agent.StartInput, bodyFile string, log io.Writer) (agent.Turn, error) {
	d := rec.Delegation
	brief := agent.OpenPRBrief{
		Branch: d.Branch, BaseBranch: strings.TrimPrefix(d.BaseRef, "origin/"), Head: d.LocalHead,
		Title: d.ProposedTitle, IssueURL: rec.URL, BodyFile: bodyFile, Validation: rec.Validation, Decisions: rec.Undelivered(),
	}
	if f := rec.FullResult; f != nil {
		brief.Unverified = f.Unverified
	}
	if rec.ConfirmedPlan != nil {
		approval := rec.FinalApproval()
		if approval == nil {
			return agent.Turn{}, errors.New("publication needs final adversarial approval")
		}
		brief.BaseHead = approval.BaseHead
	}
	in.Prompt = agent.OpenPRPrompt(brief)
	return a.callRole(ctx, rec, adapter, in, task.Action{Kind: task.PublishAction, Head: d.LocalHead, BaseHead: brief.BaseHead, BaseRef: d.BaseRef})
}

// openedPR is the check of the open turn's pr_opened claim.
func (a App) openedPR(log io.Writer) prCheck {
	return func(ctx context.Context, rec *task.Record, o agent.Outcome) (*PullRequest, error) {
		pr, err := a.checkOpenedPR(ctx, rec, o)
		if err == nil {
			fmt.Fprintf(log, "foreman: verified PR #%d %s at the reviewed commit %s\n", pr.Key.Number, pr.URL, short(pr.HeadSHA))
		}
		return pr, err
	}
}

// checkOpenedPR verifies the PR like any reported PR, then checks that it holds what
// the reviewer passed: the reviewed commit, title, and description. A mismatch names
// the PR so the developer can look at it.
func (a App) checkOpenedPR(ctx context.Context, rec *task.Record, o agent.Outcome) (*PullRequest, error) {
	pr, err := a.verifyPR(ctx, rec, o)
	if err != nil {
		return nil, err
	}
	d := rec.Delegation
	if rec.ConfirmedPlan != nil {
		approval := rec.FinalApproval()
		if approval == nil {
			return nil, errors.New("publication needs final adversarial approval")
		}
		base, err := a.baselineBase(ctx, rec)
		if err != nil {
			return nil, fmt.Errorf("verify the approved base after publication: %w", err)
		}
		if base != approval.BaseHead {
			return nil, errors.New("the approved base moved during publication")
		}
		head, err := a.Worktrees.Head(ctx, d.Worktree)
		if err != nil {
			return nil, fmt.Errorf("read the reviewed worktree after publication: %w", err)
		}
		if head != d.LocalHead {
			return nil, errors.New("publication changed the reviewed worktree head")
		}
		remote, err := a.Worktrees.RemoteBranchHead(ctx, d.Worktree, d.Branch)
		if err != nil {
			return nil, fmt.Errorf("verify the published branch: %w", err)
		}
		if remote != approval.Head {
			return nil, fmt.Errorf("the published branch moved from %s to %s", short(approval.Head), short(remote))
		}
	}
	switch {
	case pr.HeadSHA != d.LocalHead:
		err = fmt.Errorf("its head is %s, not the reviewed commit %s", short(pr.HeadSHA), short(d.LocalHead))
	case strings.TrimSpace(pr.Title) != strings.TrimSpace(d.ProposedTitle):
		err = fmt.Errorf("its title %q is not the reviewed title %q", pr.Title, d.ProposedTitle)
	case !matchesReviewedBody(pr.Body, publicationBody(rec)):
		err = errors.New("its description is not the reviewed description")
	}
	if err != nil {
		return nil, fmt.Errorf("PR #%d does not match the clean review: %w", pr.Key.Number, err)
	}
	return pr, nil
}

func normalizeBody(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

// codesmith appends its own marked footer after GitHub creates a PR. The
// reviewed description must remain byte-for-byte the same after normalization.
func matchesReviewedBody(actual, reviewed string) bool {
	actual, reviewed = normalizeBody(actual), normalizeBody(reviewed)
	if actual == reviewed {
		return true
	}
	suffix, ok := strings.CutPrefix(actual, reviewed)
	return ok && strings.HasPrefix(suffix, "\n\n<!-- codesmith:footer -->\n") &&
		strings.HasSuffix(suffix, "\n<!-- /codesmith:footer -->") &&
		strings.Count(suffix, "<!-- codesmith:footer -->") == 1 &&
		strings.Count(suffix, "<!-- /codesmith:footer -->") == 1
}

// adoptOpenedPR records a PR that already holds the reviewed commit, as a pr_opened
// turn would.
func adoptOpenedPR(rec *task.Record, pr *PullRequest, now time.Time) {
	rec.State = task.WaitingForCI
	rec.CI = nil
	rec.Delegation.PR, rec.Delegation.PRURL, rec.Delegation.PRHead = pr.Key.Number, pr.URL, pr.HeadSHA
	rec.Delegation.PRDigest = task.ProposalDigest(pr.Title, pr.Body)
	rec.Delegation.CheckpointNext = ""
	rec.LastOutcome = &task.Outcome{Status: string(agent.PROpened), Summary: fmt.Sprintf("adopted PR #%d for the reviewed commit", pr.Key.Number), At: now}
	coverOpenedPR(rec)
}

// coverOpenedPR binds the accepted local competing review the review of the new PR's
// head, so the task goes on to CI without a second review, and clears the local proposal.
func coverOpenedPR(rec *task.Record) {
	d := rec.Delegation
	for _, latest := range []*task.Review{rec.LatestCompeting(), rec.LatestFinal()} {
		if latest.Accepted() && latest.PR == 0 && latest.Head == d.PRHead {
			latest.PR = d.PR
		}
	}
	d.LocalHead, d.ProposedTitle, d.ProposedBody = "", "", ""
	d.Publication = nil
	d.ScreenshotsRequested = nil
	d.FinalChecks = 0
}

// writeBodyFile puts the reviewed description in a file outside the worktree, so gh
// reads it unchanged and the worktree stays clean.
func writeBodyFile(body string) (string, error) {
	f, err := os.CreateTemp("", "foreman-pr-body-*.md")
	if err != nil {
		return "", fmt.Errorf("write the PR description file: %w", err)
	}
	_, err = f.WriteString(body + "\n")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("write the PR description file: %w", err)
	}
	return f.Name(), nil
}
