package task

import "testing"

func TestRepeatedRequirementsKeepOriginalSourceIDs(t *testing.T) {
	plan := ConfirmedPlan{SeparatePlanning: true, Acceptance: "Retry only 5xx.\nRetry only 5xx.\nKeep the retry limit."}
	first := Criterion{SourceID: "R1", Requirement: "Retry only 5xx.", Verification: "TestRetry"}
	repeat := Criterion{SourceID: "R2", Requirement: "Retry only 5xx.", Verification: "TestRetry"}
	limit := Criterion{SourceID: "R3", Requirement: "Keep the retry limit.", Verification: "TestRetryLimit"}
	for _, criteria := range [][]Criterion{{repeat, limit}, {first, repeat, limit}} {
		prepared := &PreparedPlan{Steps: []string{"Change retry logic."}, Criteria: criteria}
		checked, err := prepared.Checked()
		if err != nil {
			t.Fatal(err)
		}
		if err := plan.CheckCoverage(checked); err != nil {
			t.Fatal(err)
		}
		for i, criterion := range checked.Criteria {
			if criterion.SourceID != criteria[i].SourceID {
				t.Fatalf("criterion %s changed source ID from %s to %s", criterion.ID, criteria[i].SourceID, criterion.SourceID)
			}
		}
	}
}
