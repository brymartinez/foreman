package task

import (
	"fmt"
	"strings"
)

type Criterion struct {
	ID           string `yaml:"id" json:"-"`
	Requirement  string `yaml:"requirement" json:"requirement"`
	Verification string `yaml:"verification" json:"verification"`
}

type PreparedPlan struct {
	Steps    []string    `yaml:"steps" json:"steps"`
	Criteria []Criterion `yaml:"criteria" json:"criteria"`
}

func (p ConfirmedPlan) NeedsPlanning() bool {
	return p.SeparatePlanning && p.Prepared == nil
}

// Checked assigns IDs once, in plan order, before the plan is saved.
func (p *PreparedPlan) Checked() (*PreparedPlan, error) {
	if p == nil || len(p.Steps) == 0 || len(p.Criteria) == 0 {
		return nil, fmt.Errorf("planning needs ordered steps and acceptance criteria")
	}
	out := &PreparedPlan{Steps: make([]string, len(p.Steps)), Criteria: make([]Criterion, len(p.Criteria))}
	for i, step := range p.Steps {
		out.Steps[i] = strings.TrimSpace(step)
		if out.Steps[i] == "" {
			return nil, fmt.Errorf("implementation step %d is empty", i+1)
		}
	}
	seen := map[string]bool{}
	for i, criterion := range p.Criteria {
		criterion.ID = fmt.Sprintf("AC-%d", i+1)
		criterion.Requirement = strings.TrimSpace(criterion.Requirement)
		criterion.Verification = strings.TrimSpace(criterion.Verification)
		if criterion.Requirement == "" || criterion.Verification == "" || seen[criterion.Requirement] {
			return nil, fmt.Errorf("criterion %s needs a distinct requirement and a way to verify it", criterion.ID)
		}
		seen[criterion.Requirement] = true
		out.Criteria[i] = criterion
	}
	return out, nil
}

func (p PreparedPlan) Brief() string {
	var text strings.Builder
	text.WriteString("## Implementation plan\n\n")
	for i, step := range p.Steps {
		fmt.Fprintf(&text, "%d. %s\n", i+1, step)
	}
	text.WriteString("\n" + p.CriteriaText())
	return text.String()
}

func (p PreparedPlan) CriteriaText() string {
	var text strings.Builder
	text.WriteString("## Acceptance criteria\n\n")
	for _, c := range p.Criteria {
		fmt.Fprintf(&text, "- %s: %s\n  Verify: %s\n", c.ID, c.Requirement, c.Verification)
	}
	return text.String()
}
