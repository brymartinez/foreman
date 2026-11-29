package agent

import (
	"strings"
	"testing"
)

func TestImplementerVerifiesTheCheckedAcceptanceCriteria(t *testing.T) {
	for _, correction := range []bool{false, true} {
		b := localBrief()
		b.PlanText = "## Requirements\n\nR1. Retry 5xx."
		b.Correction = correction
		p := ImplementationPrompt(b)
		wants := []string{"R1. Retry 5xx.", "Report the validation you ran"}
		if correction {
			wants = append(wants, "verify the behavior affected by the findings")
			if strings.Contains(p, "verify each criterion") {
				t.Error("correction prompt asks to verify unrelated criteria")
			}
		} else {
			wants = append(wants, "Implement every acceptance criterion", "verify each criterion")
		}
		for _, want := range wants {
			if !strings.Contains(p, want) {
				t.Errorf("correction %t: prompt lacks %q", correction, want)
			}
		}
	}
}
