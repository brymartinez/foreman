package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

// Reset discards a FAILED task's local run: its task file, runner log, worktree with
// any uncommitted work, and local branch. The issue goes back to the inbox for a
// manual start. Nothing on GitHub changes.
//
// The run's PR is resolved first, and any doubt about it stops the reset before
// anything is deleted. The record is then replaced by one that holds only that PR in
// Reset, so a failure while deleting files can never lose the PR link. That record
// also names the files still to remove and marks the removal as running, so a start
// waits instead of making a worktree the removal would delete.
func (a App) Reset(ctx context.Context, rec *task.Record) (*task.Record, error) {
	cur, err := a.Store.Get(ctx, rec.Key)
	if err != nil {
		return nil, err
	}
	if err := a.resettable(cur); err != nil {
		return nil, err
	}
	if !sameRun(rec.Delegation, cur.Delegation) {
		return nil, fmt.Errorf("%s has a new run, not the run you confirmed; nothing was deleted", taskRef(cur))
	}
	d := *cur.Delegation
	mark, err := a.resetPR(ctx, cur)
	if err != nil {
		return nil, fmt.Errorf("nothing was deleted: %w", err)
	}
	repoDir := d.RepoDir
	if repoDir == "" {
		if repoDir, err = a.branchCheckout(ctx, cur.Repo, d); err != nil {
			return nil, fmt.Errorf("nothing was deleted: %w", err)
		}
	}

	mark.At = a.Now()
	mark.Cleanup = &task.ResetCleanup{Worktree: d.Worktree, Branch: d.Branch, RepoDir: repoDir, RunnerLog: d.RunnerLog, Since: mark.At, Owner: resetOwner, PID: os.Getpid()}
	// Held from the saved record to the recorded cleanup, so a quitting dashboard does
	// not stop in the middle of the removal.
	release, err := a.Launches.hold()
	if err != nil {
		return nil, fmt.Errorf("nothing was deleted: %w", err)
	}
	defer release()
	stub, err := a.update(ctx, cur.Key, func(cur *task.Record) (*task.Record, error) {
		// The task can change while GitHub is read; a run started since owns it.
		if err := a.resettable(cur); err != nil {
			return nil, err
		}
		if !sameRun(&d, cur.Delegation) {
			return nil, fmt.Errorf("%s has a new run, not the run you confirmed", taskRef(cur))
		}
		return &task.Record{
			Key: cur.Key, Identifier: cur.Identifier, Kind: cur.Kind, Title: cur.Title, URL: cur.URL,
			State:  task.Discovered,
			GitHub: cur.GitHub, LastGitHubSync: cur.LastGitHubSync,
			Reset: &mark,
			Body:  fmt.Sprintf("# %s %s\n\n## Notes\n\n", issueLabel(cur.Key, cur.Identifier), cur.Title),
		}, nil
	})
	if err != nil {
		return nil, fmt.Errorf("nothing was deleted: %w", err)
	}

	removal, stop := a.preparation(ctx)
	left, problems := a.cleanUp(removal, *mark.Cleanup)
	stop()
	// Finishing the removal lets a start through. Only what could not be removed stays
	// listed, and the next start removes it; a path removed here is never removed again.
	done, err := a.update(context.WithoutCancel(ctx), cur.Key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil || cur.Reset == nil || cur.Reset.Cleanup == nil || !cur.Reset.At.Equal(mark.At) {
			return nil, nil
		}
		if len(problems) == 0 {
			cur.Reset.Cleanup = nil
		} else {
			cur.Reset.Cleanup = &left
		}
		return cur, nil
	})
	if err != nil {
		return stub, fmt.Errorf("%s was reset, but its cleanup could not be recorded: %w", taskRef(cur), err)
	}
	if done != nil {
		stub = done
	}
	if len(problems) > 0 {
		return stub, fmt.Errorf("%s was reset, but could not remove %s; remove them by hand before starting it again", taskRef(cur), strings.Join(problems, "; "))
	}
	return stub, nil
}

// branchCheckout finds the checkout that holds a task's branch when the task did not
// record it, as tasks from before RepoDir do not. A worktree on disk names its own
// repository, once its remote shows it is a checkout of the task's repository and not
// another one made at the same path. Without a worktree, nothing ties the branch to a
// checkout: a branch of that name in the managed checkout may be other work, since
// the task may have started from another checkout. The reset refuses rather than
// delete the wrong branch.
func (a App) branchCheckout(ctx context.Context, repo task.Repo, d task.Delegation) (string, error) {
	if _, statErr := os.Stat(d.Worktree); d.Worktree != "" && statErr == nil {
		info, err := a.GitHub.RepoAt(ctx, d.Worktree)
		if err != nil {
			return "", fmt.Errorf("read the repository of the worktree at %s: %w", d.Worktree, err)
		}
		if info.Repo != repo {
			return "", fmt.Errorf("%s is a checkout of %s, not %s, so it is not the run's worktree", d.Worktree, info.Repo, repo)
		}
		return a.Worktrees.CommonDir(ctx, d.Worktree)
	}
	if d.Branch == "" {
		return "", nil
	}
	return "", fmt.Errorf("the task did not record the checkout that holds branch %s, and its worktree is gone, so it cannot be reset; restart it instead", d.Branch)
}

// cleanUp removes a reset run's worktree with its uncommitted work, its local branch,
// and its runner log, right after the developer confirmed them. It returns the
// targets it could not remove, with no claim, and why. A worktree removed while its
// branch was kept leaves only the branch.
func (a App) cleanUp(ctx context.Context, c task.ResetCleanup) (task.ResetCleanup, []string) {
	left := task.ResetCleanup{RepoDir: c.RepoDir}
	var problems []string
	if c.Worktree != "" || c.Branch != "" {
		removal := WorktreeRemoval{Path: c.Worktree, Branch: c.Branch, DeleteBranch: c.Branch != "", Force: true, RepoDir: c.RepoDir}
		switch err := a.Worktrees.Remove(ctx, removal); {
		case err == nil:
		case errors.Is(err, ErrBranchNotDeleted):
			left.Branch = c.Branch
			problems = append(problems, fmt.Sprintf("branch %s (%v)", c.Branch, err))
		default:
			left.Worktree, left.Branch = c.Worktree, c.Branch
			problems = append(problems, fmt.Sprintf("worktree %s and branch %s (%v)", c.Worktree, c.Branch, err))
		}
	}
	if c.RunnerLog != "" {
		if err := os.Remove(c.RunnerLog); err != nil && !errors.Is(err, fs.ErrNotExist) {
			left.RunnerLog = c.RunnerLog
			problems = append(problems, fmt.Sprintf("runner log %s (%v)", c.RunnerLog, err))
		}
	}
	return left, problems
}

// leftovers checks what a reset could not remove, before a start. Nothing proves a
// worktree or branch found later is still the reset run's, so the start deletes
// neither: it lists the ones still there for the developer to remove by hand, and
// drops the ones already gone. Only the runner log, which nothing writes until a
// start succeeds, is removed again.
func (a App) leftovers(ctx context.Context, c task.ResetCleanup) (task.ResetCleanup, []string) {
	left := task.ResetCleanup{RepoDir: c.RepoDir}
	var problems []string
	if c.Worktree != "" {
		if _, err := os.Stat(c.Worktree); !errors.Is(err, fs.ErrNotExist) {
			left.Worktree = c.Worktree
			problems = append(problems, "worktree "+c.Worktree)
		}
	}
	if c.Branch != "" && c.RepoDir != "" {
		exists, err := a.Worktrees.BranchExists(ctx, c.RepoDir, c.Branch)
		if err != nil || exists {
			left.Branch = c.Branch
			problems = append(problems, "branch "+c.Branch)
		}
	}
	if c.RunnerLog != "" {
		if err := os.Remove(c.RunnerLog); err != nil && !errors.Is(err, fs.ErrNotExist) {
			left.RunnerLog = c.RunnerLog
			problems = append(problems, "runner log "+c.RunnerLog)
		}
	}
	return left, problems
}

// sameRun reports whether the run the developer confirmed resetting is still the
// task's run. A new start writes a new start time; the paths name what is deleted.
func sameRun(shown, cur *task.Delegation) bool {
	return shown != nil && cur != nil && shown.StartedAt.Equal(cur.StartedAt) &&
		shown.Worktree == cur.Worktree && shown.Branch == cur.Branch && shown.RunnerLog == cur.RunnerLog
}

// resetOwner owns the removal App.Reset runs. A start owns it under a random token.
const resetOwner = "reset"

// resetting reports a reset issue whose old run is being removed, by the reset or by
// a start that claimed it.
func (a App) resetting(rec *task.Record) bool {
	if rec == nil || rec.Reset == nil || rec.Reset.Cleanup == nil || rec.Reset.Cleanup.Since.IsZero() {
		return false
	}
	return processAlive(rec.Reset.Cleanup.PID)
}

// processAlive reports whether the process that holds a reset claim still runs. A
// claim from a process that died, such as a closed dashboard, holds nothing.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// resettable allows a reset only for a FAILED run whose runner has exited, because a
// live runner still owns the worktree and the task file.
func (a App) resettable(rec *task.Record) error {
	if rec == nil || rec.Delegation == nil {
		return errors.New("the task has no run to reset")
	}
	if rec.State != task.Failed {
		return fmt.Errorf("%s is %s; only a FAILED task can be reset", taskRef(rec), rec.State)
	}
	if a.liveRunner(rec) {
		return fmt.Errorf("%s is still running (pid %d); reset it once the runner exits", taskRef(rec), rec.Delegation.RunnerPID)
	}
	return nil
}

// resetPR finds the run's PR on GitHub. A stored PR must be on the task's branch in
// the same repository. Without one, the branch may still have a PR the runner opened
// before it died, so every PR on the branch is listed and more than one is ambiguous.
func (a App) resetPR(ctx context.Context, rec *task.Record) (task.ResetMark, error) {
	d := rec.Delegation
	if d.PR != 0 {
		pr, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: rec.Repo, Number: d.PR})
		if err != nil {
			return task.ResetMark{}, fmt.Errorf("could not read PR #%d from GitHub: %w", d.PR, err)
		}
		if pr.IsCrossRepository || pr.HeadRefName != d.Branch {
			return task.ResetMark{}, fmt.Errorf("PR #%d is on branch %s, not the task's branch %s", d.PR, pr.HeadRefName, d.Branch)
		}
		return markFor(pr), nil
	}
	if d.Branch == "" {
		return task.ResetMark{}, nil
	}
	prs, err := a.GitHub.PullRequestsForBranch(ctx, rec.Repo, d.Branch)
	if err != nil {
		return task.ResetMark{}, fmt.Errorf("could not list the PRs on %s from GitHub: %w", d.Branch, err)
	}
	switch len(prs) {
	case 0:
		return task.ResetMark{}, nil
	case 1:
		return markFor(prs[0]), nil
	}
	nums := make([]string, len(prs))
	for i, pr := range prs {
		nums[i] = fmt.Sprintf("#%d", pr.Key.Number)
	}
	return task.ResetMark{}, fmt.Errorf("PRs %s share branch %s, so the run's PR is unclear", strings.Join(nums, ", "), d.Branch)
}

// priorPR reads the PR a reset kept, or returns nil when the record has none. The
// next run continues it only while it is open on the branch the reset recorded.
func (a App) priorPR(ctx context.Context, rec *task.Record) (*PullRequest, bool, error) {
	if rec == nil || rec.Delegation != nil || rec.Reset == nil || rec.Reset.PR == 0 {
		return nil, false, nil
	}
	pr, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: rec.Repo, Number: rec.Reset.PR})
	if err != nil {
		return nil, false, fmt.Errorf("read PR #%d of the reset run: %w", rec.Reset.PR, err)
	}
	open := pr.State == "open" && !pr.IsCrossRepository && pr.HeadRefName == rec.Reset.Branch
	return &pr, open, nil
}

// priorBranch refuses a closed or merged prior PR's branch for the new run. The
// branch still holds the old commits on GitHub, so a fresh branch of that name could
// not be pushed, and pushing to it would reopen the old work.
func priorBranch(prior *PullRequest, branch string) error {
	if prior == nil || prior.HeadRefName != branch {
		return nil
	}
	return fmt.Errorf("%s is the branch of %s PR #%d from the reset run; choose another name", branch, prior.State, prior.Key.Number)
}

// priorBrief reads the reset run's PR and its comments as they are now, for a fresh
// session's prompt.
func (a App) priorBrief(ctx context.Context, rec *task.Record) (*agent.PriorPR, error) {
	d := rec.Delegation
	if d.PriorPR == 0 {
		return nil, nil
	}
	key := task.Key{Repo: rec.Repo, Number: d.PriorPR}
	pr, err := a.GitHub.GetPullRequest(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("read prior PR #%d: %w", d.PriorPR, err)
	}
	comments, err := a.GitHub.PullRequestComments(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("read comments on prior PR #%d: %w", d.PriorPR, err)
	}
	return &agent.PriorPR{
		Number: d.PriorPR, URL: pr.URL, Title: pr.Title, State: pr.State, Body: pr.Body,
		Comments: feedbackItems(comments), Continue: d.PR == d.PriorPR,
	}, nil
}

func markFor(pr PullRequest) task.ResetMark {
	return task.ResetMark{PR: pr.Key.Number, PRURL: pr.URL, Branch: pr.HeadRefName, PRState: pr.State}
}

func taskRef(rec *task.Record) string {
	if rec.Source == task.Local {
		return rec.Identifier
	}
	return fmt.Sprintf("%s#%d", rec.Repo, rec.Number)
}

// claimReset makes this start the only one working on a reset issue until it saves
// its run or gives up, because finishReset force-removes the path the new worktree
// takes. It returns the claimed record and its owner token.
func (a App) claimReset(ctx context.Context, read *task.Record) (*task.Record, string, error) {
	owner, err := newToken()
	if err != nil {
		return nil, "", err
	}
	claimed, err := a.update(ctx, read.Key, func(cur *task.Record) (*task.Record, error) {
		if err := a.startable(cur); err != nil {
			return nil, err
		}
		if cur == nil || cur.Delegation != nil || cur.Reset == nil || !cur.Reset.At.Equal(read.Reset.At) {
			return nil, fmt.Errorf("%s changed while it was starting; start it again", taskRef(read))
		}
		c := task.ResetCleanup{}
		if cur.Reset.Cleanup != nil {
			c = *cur.Reset.Cleanup
		}
		c.Since, c.Owner, c.PID = a.Now(), owner, os.Getpid()
		cur.Reset.Cleanup = &c
		return cur, nil
	})
	return claimed, owner, err
}

// releaseReset lets the next start through after this one gave up. What is left of
// the old run stays listed for it.
func (a App) releaseReset(ctx context.Context, key task.Key, owner string) {
	_, _ = a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil || cur.Reset == nil || cur.Reset.Cleanup == nil || cur.Reset.Cleanup.Owner != owner {
			return nil, nil
		}
		cur.Reset.Cleanup.Since, cur.Reset.Cleanup.Owner, cur.Reset.Cleanup.PID = time.Time{}, "", 0
		return cur, nil
	})
}
