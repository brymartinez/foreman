package task

import (
	"strings"
	"testing"
)

func TestCriterionReportMustMatchPlanAndPassEachCriterion(t *testing.T) {
	plan := &PreparedPlan{Criteria: []Criterion{{ID: "AC-1"}, {ID: "AC-2"}}}
	report := &CriterionReport{Plan: "accepted-plan", Evidence: CandidateEvidence{
		Revision: "candidate", Results: []CriterionResult{
			{ID: "AC-1", Passed: true, Evidence: "TestRetry passed"},
			{ID: "AC-2", Passed: false, Evidence: "TestRetryLimit failed"},
		},
	}}
	if gap := report.Gap(plan, "accepted-plan", "candidate"); !strings.Contains(gap, "AC-2 did not pass") {
		t.Fatalf("failed criterion gap = %q", gap)
	}
	report.Evidence.Results[1] = CriterionResult{ID: "AC-2", Passed: true, Evidence: "TestRetryLimit passed"}
	if gap := report.Gap(plan, "revised-plan", "candidate"); !strings.Contains(gap, "different plan") {
		t.Fatalf("old plan evidence gap = %q", gap)
	}
	if gap := report.Gap(plan, "accepted-plan", "candidate"); gap != "" {
		t.Fatalf("complete evidence gap = %q", gap)
	}
}
