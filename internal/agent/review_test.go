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
