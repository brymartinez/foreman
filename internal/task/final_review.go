package task

// StandardApproval covers the stored candidate. The runner still checks both
// live Git revisions before sending it to the final reviewer.
func (r *Record) StandardApproval() *Review {
	standard := r.LatestCompeting()
	if r.candidateApproved(standard) {
		return standard
	}
	return nil
}

// FinalApproval requires a second, full-diff review after the current standard
// approval. Both reviews must cover the same candidate and base.
func (r *Record) FinalApproval() *Review {
	standard, final := r.StandardApproval(), r.LatestFinal()
	if standard != nil && r.candidateApproved(final) && final.FromHead == "" &&
		final.BaseHead == standard.BaseHead && r.newer(final, standard) {
		return final
	}
	return nil
}

func (r *Record) FinalReviewPending() bool {
	return r.StandardApproval() != nil && r.FinalApproval() == nil
}

func (r *Record) candidateApproved(review *Review) bool {
	if r.ConfirmedPlan == nil || !r.PlanPosted() || !r.LocalReview() || !review.Accepted() || review.Skipped {
		return false
	}
	head, proposal := r.CurrentChange()
	return review.PR == 0 && review.Head == head && review.Proposal == proposal &&
		review.BaseRef == r.Delegation.BaseRef && review.BaseHead != "" && r.ScopeCovered(review)
}
