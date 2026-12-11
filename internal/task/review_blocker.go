package task

import "fmt"

type BlockerResolution struct {
	ID       string `json:"id" yaml:"id"`
	Status   string `json:"status" yaml:"status"`
	Evidence string `json:"evidence" yaml:"evidence"`
}

type BlockerEvidence struct {
	ID         string `json:"id" yaml:"id"`
	Original   string `json:"original" yaml:"original"`
	Recurrence string `json:"recurrence" yaml:"recurrence"`
}

type BlockerCorrection struct {
	Head     string            `yaml:"head"`
	Evidence []BlockerEvidence `yaml:"evidence"`
}

// OpenBlockers also assigns stable IDs to unresolved findings saved before tracking.
func (r *Review) OpenBlockers() []Finding {
	if r == nil || r.Accepted() || r.Skipped {
		return nil
	}
	var open []Finding
	for i, finding := range r.Findings {
		if rank, ok := FindingPriority(finding.Severity); !ok || rank > 2 {
			continue
		}
		if finding.BlockerID == "" {
			finding.BlockerID = fmt.Sprintf("R%d-B%d", r.Round, i+1)
		}
		open = append(open, finding)
	}
	return open
}

// RecurringBlockers returns the original case for each blocker still open in review.
func (r *Record) RecurringBlockers(review *Review) []Finding {
	if review == nil || review.Round <= 1 {
		return nil
	}
	open := make(map[string]bool)
	for _, finding := range review.OpenBlockers() {
		open[finding.BlockerID] = true
	}
	var originals []Finding
	for _, prior := range r.Reviews {
		if prior.Round >= review.Round || len(open) == 0 {
			break
		}
		if prior.Kind != CompetingReview {
			continue
		}
		for _, finding := range prior.OpenBlockers() {
			if open[finding.BlockerID] {
				originals = append(originals, finding)
				delete(open, finding.BlockerID)
			}
		}
	}
	return originals
}
