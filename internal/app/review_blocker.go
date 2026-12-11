package app

import (
	"fmt"
	"strings"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func reconcileBlockers(out *agent.ReviewOutcome, previous *task.Review, round int) error {
	open := previous.OpenBlockers()
	unaccounted := make(map[string]bool, len(open))
	for _, finding := range open {
		unaccounted[finding.BlockerID] = true
	}

	out.Clean = true
	for i := range out.Findings {
		finding := &out.Findings[i]
		rank, ok := task.FindingPriority(finding.Severity)
		if !ok {
			return fmt.Errorf("review finding needs a P0-P4 priority: %q", finding.Severity)
		}
		if finding.BlockerID != "" {
			if rank > 2 || !unaccounted[finding.BlockerID] {
				return fmt.Errorf("review finding has an invalid or duplicate blocker ID %q", finding.BlockerID)
			}
			delete(unaccounted, finding.BlockerID)
		} else if rank <= 2 {
			finding.BlockerID = fmt.Sprintf("R%d-B%d", round, i+1)
		}
		out.Clean = out.Clean && rank > 2
	}
	for _, resolution := range out.ResolvedBlockers {
		if !unaccounted[resolution.ID] || (resolution.Status != "fixed" && resolution.Status != "invalid") ||
			strings.TrimSpace(resolution.Evidence) == "" {
			return fmt.Errorf("review needs a unique open blocker, fixed or invalid status, and evidence to resolve %q", resolution.ID)
		}
		delete(unaccounted, resolution.ID)
	}
	for _, finding := range open {
		if unaccounted[finding.BlockerID] {
			out.Findings = append(out.Findings, finding)
		}
	}
	if len(unaccounted) > 0 {
		out.Clean = false
		out.Summary = fmt.Sprintf("%d prior blocker(s) still open without a disposition. %s", len(unaccounted), out.Summary)
	}
	return nil
}

func checkBlockerEvidence(rec *task.Record, review *task.Review, res turnResult) turnResult {
	if rec.ConfirmedPlan == nil || res.err != nil || res.turn.Outcome.Status != agent.ReviewReady ||
		review == nil || review.Kind != task.CompetingReview {
		return res
	}
	required := rec.RecurringBlockers(review)
	missing := make(map[string]bool, len(required))
	for _, finding := range required {
		missing[finding.BlockerID] = true
	}
	for _, evidence := range res.turn.Outcome.BlockerEvidence {
		if !missing[evidence.ID] || strings.TrimSpace(evidence.Original) == "" || strings.TrimSpace(evidence.Recurrence) == "" {
			return blockForEvidence(res, fmt.Sprintf("Incomplete or unexpected evidence for blocker %q.", evidence.ID))
		}
		delete(missing, evidence.ID)
	}
	var ids []string
	for _, finding := range required {
		if missing[finding.BlockerID] {
			ids = append(ids, finding.BlockerID)
		}
	}
	if len(ids) > 0 {
		return blockForEvidence(res, "The correction did not verify both cases for "+strings.Join(ids, ", ")+".")
	}
	if len(required) > 0 {
		res.blockerCorrection = &task.BlockerCorrection{Head: res.localHead, Evidence: res.turn.Outcome.BlockerEvidence}
	}
	return res
}

func blockForEvidence(res turnResult, reason string) turnResult {
	res.turn.Outcome = agent.Outcome{
		Status:  agent.Blocked,
		Summary: reason,
		Questions: []task.Question{{
			Issue:   "How should the recurring review blocker be verified?",
			Context: reason,
			Options: []task.Option{
				{Label: "A", Description: "Verify both cases with a focused check or a reproducible trace"},
				{Label: "B", Description: "Ask for the specific product decision or test setup needed"},
			},
			Recommendation: "A",
			ImpactIfWrong:  "Another review could repeat the same finding without evidence that the underlying behavior changed.",
		}},
	}
	res.full = nil
	return res
}
