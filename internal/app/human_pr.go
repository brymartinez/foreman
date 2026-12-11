package app

import (
	"context"
	"fmt"

	"github.com/brymartinez/foreman/internal/task"
)

// handoffLegacy preserves an unfinished old run for manual continuation. Let
// detached runners from the previous binary finish their current work first.
func (a App) handoffLegacy(ctx context.Context, rec *task.Record) (*task.Record, error) {
	if rec.Delegation.HandoffPath != "" || rec.State == task.ReadyForHuman || rec.State == task.PRClosed ||
		a.liveRunner(rec) || launching(rec) {
		return rec, nil
	}
	return a.update(ctx, rec.Key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil {
			return nil, errTaskRemoved
		}
		if cur.Delegation == nil || cur.ConfirmedPlan != nil || cur.State != rec.State ||
			cur.Delegation.HandoffPath != "" || a.liveRunner(cur) || launching(cur) {
			return cur, nil
		}
		stamp := cur.Delegation.StartedAt
		if stamp.IsZero() {
			stamp = a.Now()
		}
		if err := a.saveManualHandoff(cur, stamp, a.Now()); err != nil {
			return nil, fmt.Errorf("handoff legacy task %s: %w", taskRef(cur), err)
		}
		return cur, nil
	})
}

// refreshHumanPR monitors the open PR without restarting agent work.
func (a App) refreshHumanPR(ctx context.Context, rec *task.Record) (*task.Record, error) {
	d := rec.Delegation
	pr, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: rec.Repo, Number: d.PR})
	if err != nil {
		return rec, err
	}
	var feedback string
	if pr.State == "merged" && rec.MergeLesson == nil {
		if pr.MergedAt.IsZero() {
			return rec, fmt.Errorf("PR #%d has no confirmed merge time", pr.Key.Number)
		}
		comments, err := a.feedbackBodies(ctx, rec)
		switch {
		case err != nil:
			feedback = "Human PR feedback could not be read."
		case len(comments) > 0:
			feedback = comments[0]
		}
	}
	var ci task.CIStatus
	if pr.State == "open" {
		ci, err = a.GitHub.CIStatus(ctx, pr.Key)
		if err != nil {
			return rec, err
		}
		ci.CheckedAt = a.Now()
	}
	return a.update(ctx, rec.Key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil {
			return nil, errTaskRemoved
		}
		if cur.Delegation == nil || cur.Delegation.PR != d.PR || a.liveRunner(cur) || launching(cur) {
			return cur, nil
		}
		switch pr.State {
		case "merged":
			if cur.Delegation.RunnerPID == 0 {
				if cur.MergeLesson == nil {
					cur.MergeLesson = summarizeMerge(cur, pr, feedback)
				}
				advance(cur, pr, ci, a.Now())
			}
		case "closed":
			if cur.State != task.PRClosed {
				closePR(cur, a.Now())
			}
		case "open":
			cur.Delegation.PRHead = pr.HeadSHA
			cur.CI = &ci
			switch {
			case cur.Delegation.HandoffPath != "":
				cur.State = task.HandedOff
			case ci.State != task.CIPending:
				cur.State = task.ReadyForHuman
			case cur.State == task.PRClosed:
				cur.State = task.WaitingForCI
			}
		}
		return cur, nil
	})
}
