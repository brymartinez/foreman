package task

import (
	"fmt"
	"strings"
)

type Criterion struct {
	SourceID     string `yaml:"source_id,omitempty" json:"sourceId"`
	ID           string `yaml:"id" json:"-"`
	Requirement  string `yaml:"requirement" json:"requirement"`
	Verification string `yaml:"verification" json:"verification"`
}

type PreparedPlan struct {
	Steps    []string    `yaml:"steps" json:"steps"`
	Criteria []Criterion `yaml:"criteria" json:"criteria"`
}

func (p ConfirmedPlan) NeedsPlanning() bool {
	return p.SeparatePlanning && (p.Prepared == nil || p.CheckCoverage(p.Prepared) != nil)
}

func (p ConfirmedPlan) requirements() []string {
	var requirements []string
	for line := range strings.SplitSeq(p.Acceptance, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			requirements = append(requirements, line)
		}
	}
	return requirements
}

func (p ConfirmedPlan) RequirementsText() string {
	var text strings.Builder
	seen := make(map[string]bool)
	for i, requirement := range p.requirements() {
		if !seen[requirement] {
			fmt.Fprintf(&text, "- R%d: %s\n", i+1, requirement)
			seen[requirement] = true
		}
	}
	return text.String()
}

// CheckCoverage requires a verbatim mapping for each distinct approved requirement.
func (p ConfirmedPlan) CheckCoverage(prepared *PreparedPlan) error {
	requirements := p.requirements()
	required := make(map[string]string, len(requirements))
	for i, requirement := range requirements {
		required[fmt.Sprintf("R%d", i+1)] = requirement
	}
	seen := make(map[string]bool)
	covered := make(map[string]bool)
	for _, criterion := range prepared.Criteria {
		if criterion.SourceID == "" {
			continue
		}
		requirement, ok := required[criterion.SourceID]
		if !ok || seen[criterion.SourceID] {
			return fmt.Errorf("criterion %s has an unknown or repeated source ID %q", criterion.ID, criterion.SourceID)
		}
		if criterion.Requirement != requirement {
			return fmt.Errorf("criterion %s must quote confirmed requirement %s verbatim", criterion.ID, criterion.SourceID)
		}
		seen[criterion.SourceID] = true
		covered[requirement] = true
	}
	for i, requirement := range requirements {
		if !covered[requirement] {
			return fmt.Errorf("the prepared plan omits confirmed requirement R%d: %s", i+1, requirement)
		}
	}
	return nil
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
	seen := make(map[string]string)
	sources := make(map[string]bool)
	for i, criterion := range p.Criteria {
		criterion.ID = fmt.Sprintf("AC-%d", i+1)
		criterion.Requirement = strings.TrimSpace(criterion.Requirement)
		criterion.Verification = strings.TrimSpace(criterion.Verification)
		if prior, exists := seen[criterion.Requirement]; criterion.Requirement == "" || criterion.Verification == "" ||
			(exists && (prior == "" || criterion.SourceID == "")) {
			return nil, fmt.Errorf("criterion %s needs a distinct requirement and a way to verify it", criterion.ID)
		}
		if id := criterion.SourceID; id != "" {
			if sources[id] {
				return nil, fmt.Errorf("criterion %s repeats source ID %q", criterion.ID, id)
			}
			sources[id] = true
		}
		seen[criterion.Requirement] = criterion.SourceID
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
		fmt.Fprintf(&text, "- %s", c.ID)
		if c.SourceID != "" {
			fmt.Fprintf(&text, " (%s)", c.SourceID)
		}
		fmt.Fprintf(&text, ": %s\n  Verify: %s\n", c.Requirement, c.Verification)
	}
	return text.String()
}
