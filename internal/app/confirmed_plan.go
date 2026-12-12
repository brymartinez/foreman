package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/brymartinez/foreman/internal/task"
)

// IssueForPlanning reads the selected issue and its existing GitHub triage decisions.
func (a App) IssueForPlanning(ctx context.Context, key task.Key) (Issue, string, error) {
	issue, err := a.TriageIssue(ctx, key)
	if err != nil || key.Source == task.Local || !slices.Contains(issue.Labels, "triaged") {
		return issue, "", err
	}
	decisions, err := a.trackerTriageDecisions(ctx, key)
	return issue, decisions, err
}

// TriageIssue reads the selected issue and checks that it is open.
func (a App) TriageIssue(ctx context.Context, key task.Key) (Issue, error) {
	issue, err := a.issue(ctx, key)
	if err == nil && issue.State != "open" {
		return Issue{}, fmt.Errorf("cannot triage an issue that is %s", issue.State)
	}
	return issue, err
}

// ConfirmPlan saves the confirmed plan before starting the task. If starting
// fails, the dashboard can retry it with the saved plan.
func (a App) ConfirmPlan(ctx context.Context, key task.Key, fingerprint string, plan task.ConfirmedPlan, branch string) (*task.Record, error) {
	if key.Repo == "" || strings.TrimSpace(plan.Text) == "" || strings.TrimSpace(plan.Acceptance) == "" {
		return nil, errors.New("confirmation needs a repository, an implementation plan, and acceptance criteria")
	}
	if branch != "" && !task.ValidBranchName(branch) {
		return nil, fmt.Errorf("invalid branch name %q", branch)
	}
	issue, err := a.TriageIssue(ctx, key)
	if err != nil {
		return nil, err
	}
	if fingerprint != task.DescriptionFingerprint(issue.Body) {
		return nil, errors.New("the issue description changed during triage; confirm the plan against the new description")
	}
	plan.Fingerprint = fingerprint
	plan.BranchName = branch
	plan.SeparatePlanning = strings.TrimSpace(plan.IssueBrief) != ""
	plan.Prepared = nil
	var retry bool
	rec, err := a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil {
			cur = &task.Record{Key: key, State: task.Discovered}
		}
		if cur.Delegation != nil {
			if cur.State != task.Failed || cur.ConfirmedPlan == nil || !cur.ConfirmedPlan.Stale {
				return nil, ErrDelegated
			}
			retry = true
			cur.Delegation.Action = nil
			cur.Delegation.Planner.ID = ""
		}
		cur.Kind, cur.Title, cur.URL, cur.Identifier = task.Issue, issue.Title, issue.URL, issue.Identifier
		cur.ConfirmedPlan = &plan
		return cur, nil
	})
	if err != nil {
		return nil, err
	}
	started, err := a.Start(ctx, StartRequest{Key: key, Repo: key.Repo, Issue: key.Number, NewOnly: !retry})
	if errors.Is(err, ErrDelegated) {
		// An automatic start may have consumed the same confirmation.
		return a.Store.Get(ctx, key)
	}
	if err != nil {
		return rec, fmt.Errorf("plan saved, start failed: %w", err)
	}
	return started, nil
}

func (a App) expireConfirmedPlan(ctx context.Context, key task.Key, fingerprint string) error {
	_, err := a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur != nil && cur.ConfirmedPlan != nil && cur.ConfirmedPlan.Fingerprint == fingerprint {
			cur.ConfirmedPlan.Stale = true
		}
		return cur, nil
	})
	return err
}

func firstConfirmedTurn(rec *task.Record) bool {
	d := rec.Delegation
	return (d.Action == nil || d.Action.Kind == task.PlanAction) && d.Implementer.ID == "" && d.CheckpointNext == "" && d.LocalHead == "" && len(rec.Reviews) == 0
}
