package agent

import (
	"strings"
	"testing"
)

func TestReviewPromptProvidesPinnedDiffAndPassData(t *testing.T) {
	p := ReviewPrompt(ReviewBrief{BaseHead: "abc1234", Head: "def5678", Passes: 2})
	for _, want := range []string{"Assigned diff command: `git diff --no-ext-diff --no-textconv --ignore-submodules=none abc1234...def5678 --`", "Review passes: 2", "Full suite revision: none"} {
		if !strings.Contains(p, want) {
			t.Errorf("review prompt missing %q", want)
		}
	}
}

func TestPriorityFindingCannotBeDiscardedAsWritingAdvice(t *testing.T) {
	const raw = `{"verdict":"changes_requested","summary":"fix","findings":[{"category":"writing_advice","severity":"P2","summary":"failure","detail":"breaks retries"}]}`
	if _, err := ParseReview([]byte(raw)); err == nil {
		t.Fatal("review accepted P2 as writing advice")
	}
}

func TestReviewAndCorrectionDecodeBlockerFields(t *testing.T) {
	review, err := ParseReview([]byte(`{
		"verdict": "changes_requested", "summary": "retry issue",
		"findings": [{"category": "defect", "severity": "P2", "summary": "timeout retried", "blockerId": "R1-B1"}],
		"resolvedBlockers": [{"id": "R1-B2", "status": "invalid", "evidence": "Reproduces on base"}]
	}`))
	if err != nil || len(review.Findings) != 1 || review.Findings[0].BlockerID != "R1-B1" ||
		len(review.ResolvedBlockers) != 1 || review.ResolvedBlockers[0].ID != "R1-B2" {
		t.Fatalf("review = %+v, %v", review, err)
	}

	correction, err := ParseOutcome([]byte(`{
		"status": "review_ready", "summary": "fixed retries",
		"prTitle": "fix: retry 5xx", "prBody": "Retry server responses only.",
		"validation": [{"command": "go test ./retry", "passed": true}],
		"blockerEvidence": [{"id": "R1-B1", "original": "404 test passed", "recurrence": "Timeout test passed"}]
	}`))
	if err != nil || len(correction.BlockerEvidence) != 1 || correction.BlockerEvidence[0].Recurrence != "Timeout test passed" {
		t.Fatalf("correction = %+v, %v", correction, err)
	}
}
