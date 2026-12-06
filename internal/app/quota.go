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

func quotaRetryDue(rec *task.Record, now time.Time) bool {
	if rec == nil || rec.State != task.Paused || rec.LastOutcome == nil || rec.Delegation == nil {
		return false
	}
	p := rec.LastOutcome.QuotaPause
	return p != nil && p.Stage.Runnable() && !p.RetryAt.IsZero() && !now.Before(p.RetryAt)
}

func (a App) resumeQuota(ctx context.Context, rec *task.Record) (*task.Record, error) {
	if !quotaRetryDue(rec, a.Now()) || a.liveRunner(rec) {
		return rec, nil
	}
	if rec.Delegation.PR == 0 {
		issue, err := a.issue(ctx, rec.Key)
		if err != nil || issue.State != "open" {
			return rec, err
		}
	}
	slot, err := a.ReserveSlot(ctx, rec.Key)
	if errors.Is(err, ErrNoSlot) {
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
		if !quotaRetryDue(cur, a.Now()) || a.liveRunner(cur) || launching(cur) {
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
