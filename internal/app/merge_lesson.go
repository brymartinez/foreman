package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/task"
)

var closesIssue = regexp.MustCompile(`(?im)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+((?:[\w.-]+/[\w.-]+)?#\d+)\b`)

func mentionsTask(rec *task.Record, pr PullRequest) bool {
	if rec.Source == task.Local {
		return rec.Identifier != "" && strings.Contains(strings.ToUpper(pr.Title), rec.Identifier)
	}
	number := "#" + strconv.Itoa(rec.Number)
	for _, match := range closesIssue.FindAllStringSubmatch(pr.Body, -1) {
		if match[1] == number || strings.EqualFold(match[1], string(rec.Repo)+number) {
			return true
		}
	}
	return false
}

// discoverHandoffPR can see a PR that opened and merged while Foreman was
// closed. A reused branch alone is insufficient to identify it.
func (a App) discoverHandoffPR(ctx context.Context, rec *task.Record) (*task.Record, error) {
	d := rec.Delegation
	if d.StartedAt.IsZero() {
		return rec, nil
	}
	prs, err := a.GitHub.PullRequestsForBranch(ctx, rec.Repo, d.Branch)
	if err != nil {
		return rec, err
	}
	ancestor, _ := rec.CurrentChange()
	if ancestor == "" && d.Checkpoints > 0 {
		ancestor = d.CheckpointHead
	}
	var match *PullRequest
	for _, pr := range prs {
		if pr.Key.Repo != rec.Repo || pr.Key.Number <= 0 || pr.IsCrossRepository || pr.HeadRefName != d.Branch ||
			"origin/"+pr.BaseRefName != d.BaseRef || pr.CreatedAt.IsZero() || pr.CreatedAt.Before(d.StartedAt) ||
			pr.State != "open" && pr.State != "merged" {
			continue
		}
		linked := mentionsTask(rec, pr)
		if !linked && ancestor != "" && pr.HeadSHA != "" {
			linked = ancestor == pr.HeadSHA
			if !linked {
				linked, _ = a.Worktrees.Contains(ctx, d.Worktree, ancestor, pr.HeadSHA)
			}
		}
		if !linked {
			continue
		}
		if match != nil {
			return rec, errors.New("more than one PR matches the handoff; use foreman link-pr")
		}
		match = &pr
	}
	if match == nil {
		return rec, nil
	}
	return a.attachHandoffPR(ctx, rec.Key, d.HandoffPath, 0, *match)
}

// LinkHandoffPR associates a PR the maintainer identified explicitly. It also
// supports a handoff continued on a different branch in the same repository.
func (a App) LinkHandoffPR(ctx context.Context, key task.Key, number int) (*task.Record, error) {
	rec, err := a.Store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.Delegation == nil || rec.Delegation.HandoffPath == "" {
		return nil, errors.New("the task has no manual handoff")
	}
	pr, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: key.Repo, Number: number})
	if err != nil {
		return nil, err
	}
	if pr.Key.Repo != key.Repo || pr.Key.Number != number || pr.State != "open" && pr.State != "merged" {
		return nil, errors.New("link an open or merged pull request from the task repository")
	}
	d := rec.Delegation
	if d.PR != 0 && d.PR != pr.Key.Number {
		old, err := a.GitHub.GetPullRequest(ctx, task.Key{Repo: key.Repo, Number: d.PR})
		if err != nil {
			return nil, err
		}
		if old.State != "closed" || !old.MergedAt.IsZero() {
			return nil, fmt.Errorf("handoff already tracks PR #%d, which is not closed unmerged", d.PR)
		}
	}
	return a.attachHandoffPR(ctx, key, d.HandoffPath, d.PR, pr)
}

func (a App) attachHandoffPR(ctx context.Context, key task.Key, path string, previousPR int, pr PullRequest) (*task.Record, error) {
	return a.update(ctx, key, func(cur *task.Record) (*task.Record, error) {
		if cur == nil || cur.Delegation == nil || cur.Delegation.HandoffPath == "" {
			return nil, errTaskRemoved
		}
		d := cur.Delegation
		if d.HandoffPath != path || (d.PR != previousPR && d.PR != pr.Key.Number) || cur.State == task.Done {
			return cur, errors.New("the recorded handoff changed; refresh and try again")
		}
		if d.PR != pr.Key.Number {
			cur.State = task.HandedOff
		}
		d.PR, d.PRURL, d.PRHead = pr.Key.Number, pr.URL, pr.HeadSHA
		return cur, nil
	})
}

func summarizeMerge(rec *task.Record, pr PullRequest, feedback string) *task.MergeLesson {
	d := rec.Delegation
	well, wrong := "GitHub confirmed the merge.", "Foreman recorded no blocking review finding."
	if len(rec.Validation) == 0 {
		well += " No local validation report was available."
	} else {
		passed := 0
		for _, c := range rec.Validation {
			if c.Passed {
				passed++
			}
		}
		well += fmt.Sprintf(" The latest report passed %d of %d local checks.", passed, len(rec.Validation))
	}
	if d.HandoffPath != "" {
		wrong = "The change needed continuation outside Foreman. Foreman could not see the external agent's validation."
	}
	for _, review := range rec.Reviews {
		if !review.Accepted() && len(review.Findings) > 0 {
			if d.HandoffPath == "" {
				wrong = "Review sent the candidate back for a correction."
			}
			wrong += " Example finding: " + review.Findings[0].Summary
			break
		}
	}
	if result := rec.FullResult; result != nil && result.Baseline != nil {
		wrong += " A required check failed on both the candidate and the unchanged base."
	}
	return &task.MergeLesson{
		PR: pr.Key.Number, MergedAt: pr.MergedAt, ManualHandoff: d.HandoffPath != "",
		WentWell: knowledge.Redact(well), WentWrong: knowledge.Redact(wrong), Feedback: knowledge.Redact(feedback),
	}
}

// recordMergeLesson retries the same persisted evidence after an interrupted
// append. The event uses the immutable PR identity, so local and shared stores
// reconcile to one logical lesson even if refreshes run concurrently.
func (a App) recordMergeLesson(ctx context.Context, rec *task.Record) error {
	lesson := rec.MergeLesson
	if lesson == nil || lesson.Recorded || a.Knowledge == nil {
		return nil
	}
	repo := string(rec.Repo)
	event := knowledge.NewMergeLesson(repo, lesson.PR, lesson.MergedAt, lesson.ManualHandoff, lesson.WentWell, lesson.WentWrong, lesson.Feedback)
	if _, err := a.Knowledge.Append(repo, event); err != nil {
		return err
	}
	if a.Workspace != nil {
		publishCtx, cancel := context.WithTimeout(ctx, workspaceTimeout)
		defer cancel()
		if err := a.Workspace.PublishKnowledge(publishCtx, repo); err != nil {
			return err
		}
	}
	_, err := a.update(ctx, rec.Key, func(cur *task.Record) (*task.Record, error) {
		if cur != nil && cur.MergeLesson != nil && cur.MergeLesson.PR == lesson.PR {
			cur.MergeLesson.Recorded = true
		}
		return cur, nil
	})
	return err
}
