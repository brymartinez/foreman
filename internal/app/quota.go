package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

const quotaRetryDelay = 30 * time.Minute

func pauseForQuota(rec *task.Record, err error, now time.Time) bool {
	var quota *agent.QuotaError
	if !errors.As(err, &quota) {
		return false
	}
	retry := quota.ResetAt
	if !retry.After(now) {
		retry = now.Add(quotaRetryDelay)
	}
	if action := rec.Delegation.Action; action != nil {
		if session := rec.Delegation.RoleSession(action.Role()); session != nil && session.ID == "" {
			action.Started = false
		}
	}
	rec.LastOutcome = &task.Outcome{
		Status: "quota_paused", At: now,
		Summary:    fmt.Sprintf("%s quota exhausted. Retry after %s", quota.Agent, retry.Local().Format(time.RFC1123)),
		QuotaPause: &task.QuotaPause{Stage: rec.State, RetryAt: retry},
	}
	rec.State = task.Paused
	return true
}

func quotaRetryReady(rec *task.Record, now time.Time, manual bool) bool {
	if rec == nil || rec.State != task.Paused || rec.LastOutcome == nil || rec.Delegation == nil {
		return false
	}
	p := rec.LastOutcome.QuotaPause
	return p != nil && p.Stage.Runnable() && !p.RetryAt.IsZero() && (manual || !now.Before(p.RetryAt))
}

func (a App) resumeQuota(ctx context.Context, rec *task.Record) (*task.Record, error) {
	return a.retryQuota(ctx, rec, false)
}

func (a App) retryQuota(ctx context.Context, rec *task.Record, manual bool) (*task.Record, error) {
	if !quotaRetryReady(rec, a.Now(), manual) || a.liveRunner(rec) {
		if manual {
			return rec, fmt.Errorf("%s is not available for a quota retry", taskRef(rec))
		}
		return rec, nil
	}
	if rec.Delegation.PR == 0 {
		issue, err := a.issue(ctx, rec.Key)
		if err != nil {
			return rec, err
		}
		if issue.State != "open" {
			if manual {
				return rec, fmt.Errorf("%s is no longer open", taskRef(rec))
			}
			return rec, nil
		}
	} else if manual {
		pr, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: rec.Repo, Number: rec.Delegation.PR})
		if err != nil {
			return rec, err
		}
		if pr.State != "open" {
			return rec, fmt.Errorf("PR #%d is no longer open", rec.Delegation.PR)
		}
	}
	slot, err := a.ReserveSlot(ctx, rec.Key)
	if !manual && errors.Is(err, ErrNoSlot) {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	defer slot.Release()
	release, err := a.Launches.hold()
	if err != nil {
		return rec, nil // the dashboard is quitting
	}
	defer release()
	var token string
	updated, err := a.update(ctx, rec.Key, func(cur *task.Record) (*task.Record, error) {
		if !quotaRetryReady(cur, a.Now(), manual) || a.liveRunner(cur) || launching(cur) {
			if manual {
				return cur, fmt.Errorf("%s is no longer available for a quota retry", taskRef(rec))
			}
			return cur, nil
		}
		cur.State = cur.LastOutcome.QuotaPause.Stage
		cur.LastOutcome = &task.Outcome{Status: "quota_retry", At: a.Now(), Summary: "Retrying the paused agent action"}
		token, err = a.claimLaunch(cur)
		return cur, err
	})
	if err != nil || token == "" {
		return updated, err
	}
	return a.launch(ctx, rec.Key, token)
}
