package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

type StartRequest struct {
	// Slot is a borrowed automatic reservation. Its caller owns release.
	Slot        StartSlot
	Key         task.Key  // source-qualified inbox identity; legacy callers use Repo and Issue
	Repo        task.Repo // optional with Dir; required when starting from a managed checkout
	Issue       int
	Agent       task.Agent
	ContextFile string // absolute path, or ""
	BranchName  string // confirmed name for a new task; existing tasks keep their branch
	// BranchType overrides the type inferred from the issue title and labels. It only
	// applies to a task's first start; a stored branch is always reused.
	BranchType task.BranchType
	Dir        string // explicit source checkout; empty uses the managed repository checkout
	// NewOnly refuses an issue foreman has delegated before, in any state. The
	// dashboard's auto mode sets it, because its inbox can be a refresh old.
	NewOnly bool
	// Profile is the routed profile, with RouteReason saying why it was chosen. Agent
	// may be left empty; it then comes from the profile. A start without a profile
	// keeps the task's stored profile when the agent is the same.
	Profile     *task.Profile
	RouteReason string
}

// ErrDelegated is a NewOnly start for an issue that already has a delegation.
var ErrDelegated = errors.New("already delegated")

// Start prepares the worktree and task file, then launches the detached runner.
// Rerunning it for a FAILED task, or one whose runner died, resumes from durable state.
func (a App) Start(ctx context.Context, req StartRequest) (*task.Record, error) {
	slot := req.Slot
	if slot == nil {
		initial := req.Key
		if initial == (task.Key{}) {
			initial = task.Key{Repo: req.Repo, Number: req.Issue}
		}
		manual, err := a.acquireStart(ctx, initial, 0)
		if err != nil {
			return nil, err
		}
		slot = manual
		defer slot.Release()
	}
	if a.Triage != nil && req.Key.Source == task.Local {
		unlock, err := a.Triage.LockStart(req.Key)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	if req.Key.Source == task.Local {
		recs, err := a.Store.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, rec := range recs {
			if rec.Key.Source == task.Local && rec.Key.ExternalID == req.Key.ExternalID && rec.Key.Repo != req.Repo && (rec.Delegation != nil || rec.Reset != nil) {
				return nil, fmt.Errorf("local issue already belongs to a task in %s; resume that task", rec.Key.Repo)
			}
		}
	}
	info, err := a.sourceRepo(ctx, &req)
	if err != nil {
		return nil, err
	}
	key := req.Key
	if key == (task.Key{}) {
		key = task.Key{Repo: info.Repo, Number: req.Issue}
	}
	if key.Repo != info.Repo {
		return nil, fmt.Errorf("issue belongs to %s, not %s", key.Repo, info.Repo)
	}
	if err := slot.Rekey(ctx, key); err != nil {
		return nil, fmt.Errorf("update the start reservation: %w", err)
	}
	req.Repo, req.Key = info.Repo, key
	if a.Triage != nil && key.Source != task.Local {
		unlock, err := a.Triage.LockStart(key)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	existing, err := a.Store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	models := a.Models
	if existing != nil && existing.Delegation != nil {
		if existing.Delegation.Models != nil {
			models = *existing.Delegation.Models
			req.Agent = models.Implementation.Agent
			req.Profile, req.RouteReason = existing.Delegation.Profile, existing.Delegation.RouteReason
		} else {
			models = a.migrateModelPolicy(existing.Delegation)
			if existing.Delegation.Implementer.Agent != "" {
				req.Agent = existing.Delegation.Implementer.Agent
			}
		}
	}
	if models.Implementation.Agent == "" {
		models = legacyModelPolicy(req.Agent, req.Profile)
	}
	if req.Agent == "" {
		req.Agent = models.Implementation.Agent
	}
	if req.Agent != models.Implementation.Agent {
		return nil, fmt.Errorf("implementation is configured for %s, not %s", models.Implementation.Agent, req.Agent)
	}
	if err := a.startable(existing); err != nil {
		return nil, err
	}
	if err := newOnly(req, existing); err != nil {
		return nil, err
	}
	if p := req.Profile; p != nil {
		if req.Agent != p.Agent {
			return nil, fmt.Errorf("profile %s runs %s, not %s", p.Name, p.Agent, req.Agent)
		}
	}
	if _, ok := a.Agents[req.Agent]; !ok {
		return nil, fmt.Errorf("agent %s is not configured", req.Agent)
	}
	if existing != nil && existing.Delegation != nil {
		if existing.Delegation.Implementer.Agent != "" && existing.Delegation.Implementer.Agent != req.Agent {
			return nil, fmt.Errorf("this task retains its %s implementer", existing.Delegation.Implementer.Agent)
		}
	}
	if req.ContextFile != "" {
		if _, err := os.Stat(req.ContextFile); err != nil {
			return nil, fmt.Errorf("context file: %w", err)
		}
	}
	issue, err := a.issue(ctx, key)
	if err != nil {
		return nil, err
	}
	if issue.State != "open" {
		return nil, fmt.Errorf("%s is %s", issueLabel(key, issue.Identifier), issue.State)
	}
	localDocuments, trackerTriage := a.Triage != nil, true
	confirmed := existing != nil && existing.ConfirmedPlan != nil && !existing.ConfirmedPlan.Stale
	if a.MaxReviewRounds > 0 || confirmed {
		if !confirmed {
			return nil, ErrAwaitingTriage
		}
		plan := existing.ConfirmedPlan
		if (existing.Delegation == nil || firstConfirmedTurn(existing)) && plan.Fingerprint != task.DescriptionFingerprint(issue.Body) {
			if err := a.expireConfirmedPlan(ctx, key, plan.Fingerprint); err != nil {
				return nil, err
			}
			return nil, ErrAwaitingTriage
		}
		localDocuments, trackerTriage = true, false
	} else {
		if existing != nil && existing.Delegation != nil {
			d := existing.Delegation
			localDocuments, trackerTriage = d.LocalDocuments, !d.LocalDocuments || d.TrackerTriage
			if !trackerTriage {
				if _, err := a.localTriage(key); err != nil {
					return nil, err
				}
			}
		} else if localDocuments {
			_, err := a.localTriage(key)
			if err != nil && !errors.Is(err, ErrAwaitingTriage) {
				return nil, err
			}
			trackerTriage = errors.Is(err, ErrAwaitingTriage)
		}
		if trackerTriage && key.Source == task.Local {
			// Only confirmed local triage counts for a local issue; no label can stand in.
			return nil, ErrAwaitingTriage
		}
		if trackerTriage && !slices.Contains(issue.Labels, "triaged") {
			if localDocuments {
				return nil, ErrAwaitingTriage
			}
			return nil, fmt.Errorf("%s no longer has the triaged label", issueLabel(key, issue.Identifier))
		}
	}

	prior, continuePR, err := a.priorPR(ctx, existing)
	if err != nil {
		return nil, err
	}
	branch := ""
	if existing != nil && existing.Delegation != nil && existing.Delegation.Branch != "" {
		branch = existing.Delegation.Branch
	} else if continuePR {
		branch = prior.HeadRefName
	} else {
		branch = req.BranchName
		if branch == "" && confirmed {
			branch = existing.ConfirmedPlan.BranchName
		}
		if branch == "" {
			proposal := proposeBranch(req.BranchType, key, issue)
			if proposal.Uncertain {
				return nil, fmt.Errorf("branch needs a choice: %s", proposal.Reason)
			}
			branch = proposal.Name
		}
		if !task.ValidBranchName(branch) {
			return nil, fmt.Errorf("invalid branch name %q", branch)
		}
		if err := priorBranch(prior, branch); err != nil {
			return nil, err
		}
	}
	path := task.WorktreePath(a.WorktreesDir, key.Repo, branch)
	if existing != nil && existing.Delegation != nil && existing.Delegation.Worktree != "" {
		path = existing.Delegation.Worktree
	}
	wt := WorktreeRequest{
		RepoDir: req.Dir,
		Path:    path,
		Branch:  branch,
		BaseRef: "origin/" + info.DefaultBranch,
	}
	base := wt.BaseRef
	if continuePR {
		// The worktree starts at the PR's head; the PR keeps the base it targets.
		wt.BaseRef, base = "origin/"+branch, "origin/"+prior.BaseRefName
	}
	// owner is this start's claim on a reset issue; it holds other starts off until
	// the run is saved, or is released when this start gives up first.
	owner, saved := "", false
	if existing != nil && existing.Delegation == nil && existing.Reset != nil {
		claimed, token, err := a.claimReset(ctx, existing)
		if err != nil {
			return nil, err
		}
		owner, existing = token, claimed
		defer func() {
			if !saved {
				a.releaseReset(ctx, key, owner)
			}
		}()
	}
	if err := a.finishReset(ctx, existing, wt, continuePR, owner); err != nil {
		return nil, err
	}
	if err := a.Worktrees.Ensure(ctx, wt); err != nil {
		return nil, err
	}
	head, err := a.Worktrees.Head(ctx, wt.Path)
	if err != nil {
		return nil, fmt.Errorf("read worktree head: %w", err)
	}

	now := a.Now()
	// Held from the claim to the spawn, so a quitting dashboard finishes this start.
	release, err := a.Launches.hold()
	if err != nil {
		return nil, err
	}
	defer release()
	var token string
	_, err = a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil {
			cur = &task.Record{Key: key, State: task.Discovered, Body: fmt.Sprintf("# %s %s\n\n## Notes\n\n", issueLabel(key, issue.Identifier), issue.Title)}
		}
		if err := a.startableBy(cur, owner); err != nil {
			return nil, err
		}
		// A reset since the record was read removes the worktree this start prepared,
		// and only the start that claimed a reset issue may save its run.
		if cur.Reset != nil && (owner == "" || cur.Reset.Cleanup == nil || cur.Reset.Cleanup.Owner != owner) {
			return nil, fmt.Errorf("%s was reset while it started; start it again", taskRef(cur))
		}
		// Checked again under the task lock: another command may have started the
		// issue while this one prepared the worktree.
		if err := newOnly(req, cur); err != nil {
			return nil, err
		}
		was := cur.State
		cur.Kind, cur.Title, cur.URL = task.Issue, issue.Title, issue.URL
		cur.Identifier = issue.Identifier
		if cur.GitHub == nil {
			cur.GitHub = &task.Snapshot{UpdatedAt: issue.UpdatedAt, State: issue.State}
			cur.LastGitHubSync = now
		}
		prev := cur.Delegation
		cur.Delegation = &task.Delegation{
			Planner:        task.Session{Agent: models.Planning.Agent},
			Implementer:    task.Session{Agent: models.Implementation.Agent},
			StartedAt:      now,
			Reviewer:       models.AdversarialReview.Agent,
			Branch:         wt.Branch,
			BaseRef:        base,
			RepoDir:        wt.RepoDir,
			Worktree:       wt.Path,
			ContextFile:    req.ContextFile,
			Profile:        req.Profile,
			Models:         &models,
			RouteReason:    req.RouteReason,
			CheckpointHead: head,
			LocalDocuments: localDocuments,
			TrackerTriage:  localDocuments && trackerTriage,
			ReviewBeforePR: a.ReviewBeforePR,
			SkipSelfReview: a.SkipSelfReview,
		}
		// A restart is the same task, so it keeps the review settings it started with,
		// and unreviewed local commits are never pushed by a PR-workflow turn. A reset
		// discarded the run, so it starts with the current settings.
		if prev != nil {
			if prev.Planner.Agent != "" {
				cur.Delegation.Planner = prev.Planner
			}
			cur.Delegation.Action = prev.Action
			cur.Delegation.ReviewBudget = prev.ReviewBudget
			cur.Delegation.HandoffPath = prev.HandoffPath
			cur.Delegation.StartedAt = prev.StartedAt
			cur.Delegation.Implementer.ID = prev.Implementer.ID
			if !prev.LocalDocuments && !cur.PlanPosted() && prev.Planner.ID == "" && prev.Action == nil && prev.PR == 0 && prev.LocalHead == "" {
				cur.Delegation.Planner = prev.Implementer
				cur.Delegation.Implementer.ID = ""
			}
			cur.Delegation.LocalPlan, cur.Delegation.PlanRevision = prev.LocalPlan, prev.PlanRevision
			cur.Delegation.ReviewBeforePR = prev.ReviewBeforePR
			cur.Delegation.SkipSelfReview = prev.SkipSelfReview
			cur.Delegation.ClaimVerification = prev.ClaimVerification
			cur.Delegation.Claims, cur.Delegation.PRDDigest = prev.Claims, prev.PRDDigest
			cur.Delegation.FullSuiteGate = prev.FullSuiteGate
			cur.Delegation.ScopeDigest = prev.ScopeDigest
			cur.Delegation.PlanScopeDigest = prev.PlanScopeDigest
			cur.Delegation.PlanDigest = prev.PlanDigest
			cur.Delegation.PlanDraft = clonePlanDraft(prev.PlanDraft)
			cur.Delegation.PlanImplementationPending = prev.PlanImplementationPending
		}
		if confirmed {
			plan := cur.ConfirmedPlan
			if plan == nil || plan.Stale || plan.Fingerprint != existing.ConfirmedPlan.Fingerprint {
				return nil, ErrAwaitingTriage
			}
			d := cur.Delegation
			if !plan.SeparatePlanning {
				d.Planner = task.Session{}
			}
			d.ReviewBeforePR, d.SkipSelfReview = true, true
			if d.ReviewBudget.Limit == 0 {
				d.ReviewBudget.Limit = a.MaxReviewRounds
				if d.ReviewBudget.Limit == 0 {
					d.ReviewBudget.Limit = 3
				}
			}
			d.ScopeDigest = task.Digest(plan.Brief())
			if plan.SeparatePlanning {
				d.ScopeDigest = task.Digest(plan.IssueBrief + "\n" + plan.Outline())
			}
			d.PlanScopeDigest, d.PlanDigest = "", ""
			if !plan.NeedsPlanning() {
				d.PlanScopeDigest = d.ScopeDigest
				d.PlanDigest = task.Digest(plan.Fingerprint + "\n" + plan.Brief())
			}
		}
		// The pin belongs to the task, not the agent, so every restart keeps it.
		if prev != nil {
			cur.Delegation.Account, cur.Delegation.AccountEmail = prev.Account, prev.AccountEmail
			cur.Delegation.PriorPR = prev.PriorPR
			// A restart reuses the branch, which stays in the checkout it was made in.
			if prev.Branch == wt.Branch && prev.RepoDir != "" {
				cur.Delegation.RepoDir = prev.RepoDir
			}
		}
		reset := cur.Reset != nil
		if reset {
			cur.Delegation.PriorPR = cur.Reset.PR
			if continuePR {
				cur.Delegation.PR, cur.Delegation.PRURL = prior.Key.Number, prior.URL
			}
			cur.Reset = nil
		}
		if prev == nil {
			cur.Delegation.FullSuiteGate = a.FullSuiteGate
			// Documents a portable import restored are the saved plan. A start whose
			// issue has changed since finds the fingerprint stale and plans again.
			if imp := cur.Imported; localDocuments && imp != nil && imp.Fingerprint != "" && len(imp.Documents) == len(task.PlanDocs) {
				docs := map[task.PlanDoc]string{}
				for doc, text := range imp.Documents {
					docs[doc] = text
				}
				cur.Delegation.LocalPlan = &task.LocalPlan{Fingerprint: imp.Fingerprint, Documents: docs}
			}
		}
		// The same branch has the same PR, so a restart can pick up at its review.
		// A provider handoff keeps the same committed work and PR. A
		// PR_CLOSED task's PR cannot be picked up, and keeping its number would have
		// the readiness gate end this run on its next refresh. When feedback replies
		// are enabled, waiting comments keep the PR for any agent.
		sameAgent := prev != nil && prev.Implementer.Agent == req.Agent
		if sameAgent && prev.Reviewer == req.Agent {
			cur.Delegation.Reviewer = prev.Reviewer
		}
		if prev != nil && prev.Branch == wt.Branch && prev.CheckpointHead == head {
			cur.Delegation.CheckpointNext = prev.CheckpointNext
			cur.Delegation.Checkpoints = prev.Checkpoints
		}
		// A restart at the commit the last run returned for review keeps it with its
		// proposal, so the review or the PR opening picks up where the run stopped.
		if prev != nil && prev.Branch == wt.Branch && prev.ReviewBeforePR && prev.PR == 0 {
			cur.Delegation.Publication = prev.Publication
			recoveringChange := prev.Action != nil && prev.Action.Role() == task.ImplementerRole
			if prev.LocalHead == head || recoveringChange {
				cur.Delegation.LocalHead, cur.Delegation.ProposedTitle, cur.Delegation.ProposedBody = prev.LocalHead, prev.ProposedTitle, prev.ProposedBody
				cur.Delegation.ScreenshotsRequested = prev.ScreenshotsRequested
			} else if prev.LocalHead != "" {
				cur.Delegation.Action = nil
			}
		}
		if sameAgent && prev.Profile != nil {
			if req.Profile == nil {
				cur.Delegation.Profile, cur.Delegation.RouteReason = prev.Profile, prev.RouteReason
			}
			if *cur.Delegation.Profile == *prev.Profile && cur.Delegation.RouteReason == prev.RouteReason {
				cur.Delegation.RouteLogged = prev.RouteLogged
			}
		}
		if prev != nil && prev.Models != nil && prev.Implementer.Agent == req.Agent {
			cur.Delegation.Models = prev.Models
			if !confirmed {
				cur.Delegation.Planner.Agent = prev.Models.Planning.Agent
			}
			cur.Delegation.Reviewer = prev.Models.AdversarialReview.Agent
		}
		if was != task.PRClosed && prev != nil && prev.Branch == wt.Branch {
			cur.Delegation.PR, cur.Delegation.PRURL, cur.Delegation.PRHead = prev.PR, prev.PRURL, prev.PRHead
			// The description digest goes with the head: without it, a review of an
			// earlier description would cover the kept PR.
			cur.Delegation.PRDigest = prev.PRDigest
			// The same PR keeps its conflict repair: a spent one is not repeated, and one a
			// dead runner left pending is finished by this run.
			cur.Delegation.ConflictAttempts, cur.Delegation.ConflictPending = prev.ConflictAttempts, prev.ConflictPending
			// A kept PR keeps the base it targets, which a retarget may have changed.
			if prev.BaseRef != "" {
				cur.Delegation.BaseRef = prev.BaseRef
			}
		}
		// A kept PR continues its attempt, or stays with the older record when it
		// predates attempts. So does an attempt that has no PR yet: the earlier runs
		// were work toward the PR this one opens. Anything else is a new attempt.
		// A reset discarded the attempts and the log, so the run starts the first one,
		// even when it continues a PR.
		switch at := cur.CurrentAttempt(); {
		case reset:
			cur.Attempts = []task.Attempt{{Agent: req.Agent}}
		case cur.Delegation.PR != 0:
		case at != nil && at.PR == 0:
			at.Agent = req.Agent
		default:
			cur.Attempts = append(cur.Attempts, task.Attempt{Agent: req.Agent, LogStart: logSize(prev)})
		}
		summary := fmt.Sprintf("dispatched to %s", req.Agent)
		if p := cur.Delegation.Profile; p != nil {
			summary = fmt.Sprintf("dispatched to %s with profile %s", req.Agent, p.Name)
		}
		cur.LastOutcome = &task.Outcome{Status: "started", Summary: summary, At: now}
		// The run's first stage follows the delegation this write keeps: a kept PR or
		// reviewed local commit picks up at its review or its opening.
		cur.State = cur.NextStage()
		// Claimed in the same write that makes the task a stage, so no other start
		// sees it running without a launch.
		if token, err = a.claimLaunch(cur); err != nil {
			return nil, err
		}
		return cur, nil
	})
	if err != nil {
		return nil, err
	}
	saved = true

	return a.launch(ctx, key, token)
}

func (a App) sourceRepo(ctx context.Context, req *StartRequest) (RepoInfo, error) {
	if req.Dir != "" {
		info, err := a.GitHub.RepoAt(ctx, req.Dir)
		if err != nil {
			return RepoInfo{}, fmt.Errorf("read the repository of the checkout at %s: %w", req.Dir, err)
		}
		if req.Repo != "" && req.Repo != info.Repo {
			return RepoInfo{}, fmt.Errorf("this checkout is %s, not %s", info.Repo, req.Repo)
		}
		return info, nil
	}
	if req.Repo == "" {
		return RepoInfo{}, fmt.Errorf("repository is required when no checkout directory is provided")
	}
	if a.Repositories == nil {
		return RepoInfo{}, fmt.Errorf("managed repository checkout is not configured")
	}
	path := task.RepositoryPath(a.RepositoriesDir, req.Repo)
	info, err := a.Repositories.Ensure(ctx, req.Repo, path)
	if err != nil {
		return RepoInfo{}, fmt.Errorf("prepare checkout for %s: %w", req.Repo, err)
	}
	req.Dir = path
	return info, nil
}

// launch spawns the runner for the launch claim token, taken with the update that
// moved the task into a runnable stage, and records its log. If it can't, it marks
// the task FAILED and releases the claim. A caller cancelled by a signal still gets
// that outcome recorded: the claim is saved, and abandoning it would leave an active
// task with no runner.
func (a App) launch(ctx context.Context, key task.Key, token string) (*task.Record, error) {
	prepare, done := a.preparation(ctx)
	defer done()
	ctx = context.WithoutCancel(ctx)
	var pid int
	var logPath string
	spawnErr := a.restoreWorktree(prepare, key)
	if spawnErr == nil {
		spawnErr = a.launchAccount(prepare, key)
	}
	if spawnErr != nil && prepare.Err() != nil && !errors.Is(spawnErr, errTaskRemoved) {
		spawnErr = fmt.Errorf("%w: %w", context.Cause(prepare), spawnErr)
	}
	if errors.Is(spawnErr, errTaskRemoved) {
		return nil, spawnErr
	}
	if spawnErr == nil {
		pid, logPath, spawnErr = a.Runners.Spawn(key, token)
	}
	rec, err := a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil || cur.Delegation == nil {
			return nil, errTaskRemoved
		}
		// Every launch of a task writes the same log, so it is recorded even when the
		// runner already took the task over.
		if spawnErr == nil {
			cur.Delegation.RunnerLog = logPath
		}
		// The runner took the claim over, or a later launch replaced it.
		if !ownsLaunch(cur, token) {
			return cur, nil
		}
		if spawnErr != nil {
			cur.Delegation.Launch = nil
		}
		if spawnErr != nil && cur.Delegation.ConflictPending {
			failRepair(cur, "could not launch runner: "+spawnErr.Error(), a.Now())
			return cur, nil
		}
		if spawnErr != nil {
			failTask(cur, task.FailureRunnerLaunch, "could not launch runner: "+spawnErr.Error(), a.Now())
			return cur, nil
		}
		if cur.State.Runnable() {
			cur.Delegation.RunnerPID = pid
		}
		// The launch is over, though its runner still needs the token. A dashboard
		// launcher keeps running, and its PID would hold off a restart after the
		// runner died.
		cur.Delegation.Launch = &task.Launch{Token: token, Since: cur.Delegation.Launch.Since}
		return cur, nil
	})
	if errors.Is(err, errTaskRemoved) && spawnErr == nil {
		stopped, stopErr := a.Runners.Stop(key, pid)
		if stopErr != nil {
			return nil, fmt.Errorf("task was removed after runner %d started; stop runner: %w", pid, stopErr)
		}
		if !stopped {
			return nil, fmt.Errorf("task was removed after runner %d started; runner is still running", pid)
		}
	}
	return rec, err
}

// restoreWorktree recreates a worktree that cleanup removed. Cleanup removes a
// PR_CLOSED task's worktree, and reopening the PR can hand the task back to a runner.
// The local branch was kept, so the worktree comes back on the same commits. It is
// looked up in the managed checkout without a base ref: a task started from another
// checkout has its branch there, and creating a fresh one would drop its commits.
func (a App) restoreWorktree(ctx context.Context, key task.Key) error {
	rec, err := a.Store.Get(ctx, key)
	if err != nil {
		return err
	}
	if rec == nil || rec.Delegation == nil {
		return errTaskRemoved
	}
	if rec.Delegation.WorktreeRemovedAt.IsZero() || pendingStopDecision(rec) != nil {
		return nil
	}
	d := rec.Delegation
	req := StartRequest{Repo: key.Repo}
	if _, err := a.sourceRepo(ctx, &req); err != nil {
		return fmt.Errorf("restore worktree: %w", err)
	}
	if err := a.Worktrees.Ensure(ctx, WorktreeRequest{RepoDir: req.Dir, Path: d.Worktree, Branch: d.Branch}); err != nil {
		return fmt.Errorf("restore worktree: %w", err)
	}
	_, err = a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil || cur.Delegation == nil {
			return nil, errTaskRemoved
		}
		if cur.Delegation.Worktree == d.Worktree {
			cur.Delegation.WorktreeRemovedAt = time.Time{}
		}
		return cur, nil
	})
	return err
}

// launchAccount checks the account before launching a runner that can act on the repository.
func (a App) launchAccount(ctx context.Context, key task.Key) error {
	rec, err := a.Store.Get(ctx, key)
	if err != nil {
		return err
	}
	if rec == nil || rec.Delegation == nil {
		return errTaskRemoved
	}
	if pendingStopDecision(rec) != nil {
		return nil
	}
	return a.checkAccount(ctx, rec)
}

// logSize is where the next attempt's lines start in the task log. The runner has not
// been spawned yet, so nothing else is writing it.
func logSize(prev *task.Delegation) int64 {
	if prev == nil || prev.RunnerLog == "" {
		return 0
	}
	info, err := os.Stat(prev.RunnerLog)
	if err != nil {
		return 0
	}
	return info.Size()
}

func newOnly(req StartRequest, rec *task.Record) error {
	if req.NewOnly && rec != nil && rec.Reset != nil {
		return fmt.Errorf("%s was reset and waits for a manual start: %w", taskRef(rec), ErrDelegated)
	}
	if req.NewOnly && rec != nil && rec.Delegation != nil {
		return fmt.Errorf("%s#%d is %s: %w", rec.Repo, rec.Number, rec.State, ErrDelegated)
	}
	return nil
}

func (a App) startable(rec *task.Record) error { return a.startableBy(rec, "") }

// startableBy is startable for the start that claimed a reset issue as owner.
func (a App) startableBy(rec *task.Record, owner string) error {
	if rec == nil {
		return nil
	}
	if rec.Delegation != nil && rec.Delegation.HandoffPath != "" {
		return errors.New("this task was handed off for work outside Foreman")
	}
	ref := fmt.Sprintf("%s#%d", rec.Repo, rec.Number)
	if a.resetting(rec) && (owner == "" || rec.Reset.Cleanup.Owner != owner) {
		if rec.Reset.Cleanup.Owner == resetOwner {
			return fmt.Errorf("%s is being reset; start it once the reset finishes", ref)
		}
		return fmt.Errorf("%s is being started by another command", ref)
	}
	switch rec.State {
	case task.Discovered, task.Failed, task.PRClosed,
		task.Planning, task.Implementing, task.SelfReviewing, task.AdversarialReviewing, task.OpeningPR, task.WaitingForCI:
		// A second runner would share the worktree and the task file with the first,
		// and the first stops being held off by its state the moment this start
		// changes it.
		if a.liveRunner(rec) {
			return fmt.Errorf("%s is already running (pid %d)", ref, rec.Delegation.RunnerPID)
		}
		if launching(rec) {
			return fmt.Errorf("%s is already starting", ref)
		}
		return nil
	case task.Paused:
		return fmt.Errorf("%s is paused for provider quota; press t on the task to retry now", ref)
	case task.NeedsDecision:
		return fmt.Errorf("%s is waiting for your decision; answer it from the dashboard's delegated work", ref)
	case task.Reviewed:
		// Starting would rebuild the delegation and lose the session that wrote the PR
		// the comments are on, so the task continues instead.
		return fmt.Errorf("%s has PR feedback to answer; select it in the inbox to resume it", ref)
	}
	return fmt.Errorf("%s is %s", ref, rec.State)
}

// finishReset checks what a confirmed reset could not remove before a start makes
// its worktree, records what is still there, and refuses until the developer has
// removed it. Anything else at the continued PR's path was made after the reset,
// so the start refuses rather than delete it.
func (a App) finishReset(ctx context.Context, rec *task.Record, wt WorktreeRequest, continuePR bool, owner string) error {
	if rec == nil || rec.Delegation != nil || rec.Reset == nil {
		return nil
	}
	if c := rec.Reset.Cleanup; c != nil && (c.Worktree != "" || c.Branch != "" || c.RunnerLog != "") {
		todo := *c
		if todo.RepoDir == "" {
			// The worktree had the branch when the reset ran; without it, only a
			// checkout of the repository finds the branch.
			todo.RepoDir = wt.RepoDir
		}
		left, problems := a.leftovers(ctx, todo)
		if _, err := a.update(ctx, rec.Key, func(cur *task.Record) (*task.Record, error) {
			if cur == nil || cur.Reset == nil || cur.Reset.Cleanup == nil || cur.Reset.Cleanup.Owner != owner {
				return nil, nil
			}
			cur.Reset.Cleanup.Worktree, cur.Reset.Cleanup.Branch, cur.Reset.Cleanup.RunnerLog = left.Worktree, left.Branch, left.RunnerLog
			return cur, nil
		}); err != nil {
			return fmt.Errorf("finish the reset: %w", err)
		}
		if len(problems) > 0 {
			return fmt.Errorf("the reset left %s; remove them by hand, then start again", strings.Join(problems, ", "))
		}
	}
	if !continuePR {
		return nil
	}
	if _, err := os.Stat(wt.Path); err == nil {
		return fmt.Errorf("%s already exists; move or remove it, then start PR #%d again", wt.Path, rec.Reset.PR)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
