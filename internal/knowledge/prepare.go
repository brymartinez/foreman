package knowledge

import (
	"fmt"
	"io"
	"slices"
)

// prepare readies an evaluator's evaluation for the log: free text is redacted, a
// maintainer source without a valid citation becomes observed, and a proposal or
// revision the store cannot accept is replaced by a reason in Dropped. learnings
// are the repository's current learnings, which revisions must name. log receives
// the reasons, never the dropped text.
func prepare(ev Evaluation, learnings []Learning, log io.Writer) Evaluation {
	ev.Assessment = Redact(ev.Assessment)
	signals := make([]string, len(ev.Signals))
	for i, s := range ev.Signals {
		signals[i] = Redact(s)
	}
	ev.Signals = signals
	demote(&ev, log)

	var kept []Proposal
	for i, p := range ev.Proposals {
		text, err := check(p.Kind, p.Text, p.Source, p.Scope)
		if err != nil {
			ev.Dropped = append(ev.Dropped, drop(log, "proposal", i+1, err))
			continue
		}
		p.Text, p.Why = text, Redact(p.Why)
		kept = append(kept, p)
	}
	ev.Proposals = kept

	known := map[string]bool{}
	for _, l := range learnings {
		known[l.ID] = true
	}
	var revisions []Revision
	for i, r := range ev.Revisions {
		r.Reason = Redact(r.Reason)
		if !known[r.ID] || (r.Action != Revise && r.Action != Retire) || !validSource(r.Source) {
			ev.Dropped = append(ev.Dropped, drop(log, "revision", i+1, fmt.Errorf("unknown learning or action")))
			continue
		}
		if r.Action == Revise {
			text, err := Sanitize(r.Text)
			if err != nil {
				ev.Dropped = append(ev.Dropped, drop(log, "revision", i+1, err))
				continue
			}
			r.Text = text
		} else {
			r.Text = ""
		}
		revisions = append(revisions, r)
	}
	ev.Revisions = revisions
	return ev
}

// demote turns each maintainer source without a valid citation into an observed one
// and logs it by position. The evaluator still judges whether the cited decision or
// comment says what it claims; the citation keeps that judgment auditable.
func demote(ev *Evaluation, log io.Writer) {
	proposals := slices.Clone(ev.Proposals)
	for i := range proposals {
		p := &proposals[i]
		if p.Source == Maintainer && !cited(p.Cites, ev.MaintainerRefs) {
			p.Source, p.Cites = Observed, nil
			note(log, "proposal", i+1)
		}
	}
	ev.Proposals = proposals
	revisions := slices.Clone(ev.Revisions)
	for i := range revisions {
		r := &revisions[i]
		if r.Source == Maintainer && !cited(r.Cites, ev.MaintainerRefs) {
			r.Source, r.Cites = Observed, nil
			note(log, "revision", i+1)
		}
	}
	ev.Revisions = revisions
}

func cited(cites, refs []string) bool {
	for _, c := range cites {
		if !slices.Contains(refs, c) {
			return false
		}
	}
	return len(cites) > 0
}

func note(log io.Writer, what string, n int) {
	if log != nil {
		fmt.Fprintf(log, "knowledge: %s %d claims a maintainer source but cites no maintainer evidence of this task; treated as observed\n", what, n)
	}
}

func check(kind Kind, text string, source Source, scope Scope) (string, error) {
	switch {
	case !validKind(kind):
		return "", fmt.Errorf("unknown kind")
	case !validSource(source):
		return "", fmt.Errorf("unknown source")
	case scope != Reusable && scope != OneOff:
		return "", fmt.Errorf("unknown scope")
	}
	return Sanitize(text)
}

// drop logs why an item was rejected and returns the same note for the evaluation
// record. Neither carries the item's text.
func drop(log io.Writer, what string, n int, err error) string {
	note := fmt.Sprintf("%s %d: %v", what, n, err)
	if log != nil {
		fmt.Fprintf(log, "knowledge: dropped %s\n", note)
	}
	return note
}
