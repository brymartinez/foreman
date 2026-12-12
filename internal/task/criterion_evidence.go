package task

import (
	"fmt"
	"strings"
)

type CriterionResult struct {
	ID       string `yaml:"id" json:"id"`
	Passed   bool   `yaml:"passed" json:"passed"`
	Evidence string `yaml:"evidence" json:"evidence"`
}

type CandidateEvidence struct {
	Revision string            `yaml:"revision" json:"revision"`
	Results  []CriterionResult `yaml:"results" json:"results"`
}

type CriterionReport struct {
	Plan         string            `yaml:"plan"`
	Evidence     CandidateEvidence `yaml:"evidence"`
	Candidate    string            `yaml:"candidate,omitempty"`
	Decisions    string            `yaml:"decisions,omitempty"`
	FailedChecks []string          `yaml:"failed_checks,omitempty"`
	Stalled      int               `yaml:"stalled,omitempty"`
}

func (r *Record) CriterionGap(head string) string {
	p := r.ConfirmedPlan
	if p == nil || p.Prepared == nil {
		return ""
	}
	report := r.CriterionReport
	gap := report.Gap(p.Prepared, r.Delegation.PlanDigest, head)
	if report != nil && report.Plan == r.Delegation.PlanDigest && len(report.FailedChecks) != 0 {
		failed := "required validation must pass: " + strings.Join(report.FailedChecks, ", ")
		if gap != "" {
			return failed + "; " + gap
		}
		return failed
	}
	return gap
}

func (r *CriterionReport) Gap(p *PreparedPlan, plan, head string) string {
	if r == nil || r.Evidence.Revision == "" {
		return "the candidate has no criterion evidence"
	}
	if head == "" || r.Evidence.Revision != head {
		return fmt.Sprintf("the criterion evidence names %s, expected %s", r.Evidence.Revision, head)
	}
	if plan == "" || r.Plan != plan {
		return "the criterion evidence belongs to a different plan"
	}
	results := make(map[string]CriterionResult, len(r.Evidence.Results))
	for _, result := range r.Evidence.Results {
		if _, exists := results[result.ID]; exists {
			return fmt.Sprintf("criterion %q was reported more than once", result.ID)
		}
		results[result.ID] = result
	}
	var gaps []string
	for _, criterion := range p.Criteria {
		result, found := results[criterion.ID]
		switch {
		case !found:
			gaps = append(gaps, criterion.ID+" is missing")
		case !result.Passed:
			gaps = append(gaps, criterion.ID+" did not pass")
		case strings.TrimSpace(result.Evidence) == "":
			gaps = append(gaps, criterion.ID+" has no evidence")
		}
		delete(results, criterion.ID)
	}
	if len(results) != 0 {
		gaps = append(gaps, "the report includes unknown criterion IDs")
	}
	return strings.Join(gaps, ", ")
}
