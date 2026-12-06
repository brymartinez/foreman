package knowledge

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

// Ranking. A learning's score is the support of the tasks behind it, each weighted
// by who backs it and faded by its age, plus or minus how tasks that used it
// ended, less the observed calls to retire it. Prompts take learnings at or above
// Floor. The orderings these give are pinned in fold_test.go.
const (
	// MaintainerWeight is one task's maintainer-backed support. It outweighs
	// several observations.
	MaintainerWeight = 4.0
	// ObservedWeight is one task's support from the agent's observation alone.
	ObservedWeight = 1.0
	// OutcomeWeight is added when a task that used the learning ended clean, and
	// taken away when it ended any other way.
	OutcomeWeight = 0.25
	// RetireVoteWeight is taken away for each task whose evaluation observed that
	// the learning should be retired.
	RetireVoteWeight = 1.0
	// HalfLife is how long support takes to fade to half its weight.
	HalfLife = 180 * 24 * time.Hour
	// Floor is the score a learning needs to reach prompts and knowledge.md: one
	// task's maintainer support, or two recent observed tasks.
	Floor = 1.5
)

// decay is the share of its weight support of age keeps.
func decay(age time.Duration) float64 {
	if age <= 0 {
		return 1
	}
	return math.Pow(0.5, float64(age)/float64(HalfLife))
}

// fold is a learning as the fold builds it.
type fold struct {
	Learning
	evidence map[string]Evidence
	votes    map[string]time.Time
	retired  bool
}

// Fold derives the repository's learnings from its log and ranks them at now. It
// gives the same result for the same set of events in any order or with
// duplicates. Only each task's newest evaluation counts, so re-evaluating a task
// replaces what its earlier evaluation said. The result is ranked: pinned
// learnings first, then by score; retired learnings come last.
func Fold(events []Event, now time.Time) []Learning {
	events = sorted(events)
	newest := map[string]string{} // task -> id of its newest evaluation
	ended := map[string]Event{}   // task -> its newest outcome
	used := map[string]map[string]bool{}
	for _, e := range events {
		switch {
		case e.Evaluation != nil:
			newest[e.Evaluation.Task] = e.ID
		case e.Outcome != nil:
			ended[e.Outcome.Task] = e
		case e.Use != nil:
			if used[e.Use.Task] == nil {
				used[e.Use.Task] = map[string]bool{}
			}
			for _, id := range e.Use.Learnings {
				used[e.Use.Task][id] = true
			}
		}
	}

	var order []*fold
	byID := map[string]*fold{}
	find := func(p Proposal) *fold {
		for _, id := range p.Supports {
			if l := byID[id]; l != nil {
				return l
			}
		}
		if l := byID[LearningID(p.Text)]; l != nil {
			return l
		}
		want := normalize(p.Text)
		for _, l := range order {
			if normalize(l.Text) == want {
				return l
			}
		}
		return nil
	}
	for _, e := range events {
		switch {
		case e.Evaluation != nil && newest[e.Evaluation.Task] == e.ID:
			ev := *e.Evaluation
			for _, p := range ev.Proposals {
				if p.Scope != Reusable {
					continue
				}
				l := find(p)
				if l == nil {
					l = &fold{Learning: Learning{ID: LearningID(p.Text), Kind: p.Kind, Text: p.Text}, evidence: map[string]Evidence{}, votes: map[string]time.Time{}}
					order = append(order, l)
					byID[l.ID] = l
				}
				if l.retired {
					if p.Source != Maintainer {
						continue // observed work cannot revive a retired learning
					}
					l.retired = false
				}
				l.support(Evidence{Task: ev.Task, At: ev.TaskAt, Source: p.Source, Note: p.Why, Cites: p.Cites})
			}
			for _, r := range ev.Revisions {
				l := byID[r.ID]
				if l == nil {
					continue
				}
				switch {
				case r.Action == Retire && r.Source == Maintainer:
					l.retired = true
				case r.Action == Retire:
					l.votes[ev.Task] = ev.TaskAt
				case l.retired:
				case r.Source == Observed && !ev.TaskAt.After(l.latestOther(ev.Task)):
					// An observation rewrites only from a task that started after every
					// other task behind the learning.
				default:
					l.Text = r.Text
					l.support(Evidence{Task: ev.Task, At: ev.TaskAt, Source: r.Source, Note: r.Reason, Cites: r.Cites})
				}
			}
		case e.Action != nil:
			l := byID[e.Action.Learning]
			if l == nil {
				continue
			}
			switch e.Action.Action {
			case ActRetire:
				l.retired = true
			case ActRestore:
				l.retired = false
			case ActPin:
				l.Pinned = true
			case ActUnpin:
				l.Pinned = false
			case ActRewrite:
				l.Text = e.Action.Text
			}
		}
	}

	out := make([]Learning, 0, len(order))
	for _, l := range order {
		for _, ev := range l.evidence {
			l.Evidence = append(l.Evidence, ev)
		}
		slices.SortFunc(l.Evidence, func(a, b Evidence) int {
			return cmp.Or(a.At.Compare(b.At), strings.Compare(a.Task, b.Task))
		})
		for _, ev := range l.Evidence {
			w := ObservedWeight
			if ev.Source == Maintainer {
				w = MaintainerWeight
			}
			l.Score += w * decay(now.Sub(ev.At))
		}
		// Sum in a fixed order, so the score is the same to the last bit however the
		// log was ordered.
		for _, task := range slices.Sorted(maps.Keys(l.votes)) {
			l.Score -= RetireVoteWeight * decay(now.Sub(l.votes[task]))
		}
		for _, task := range slices.Sorted(maps.Keys(used)) {
			o, ok := ended[task]
			if !ok || !used[task][l.ID] {
				continue
			}
			w := OutcomeWeight * decay(now.Sub(o.At))
			if o.Outcome.Result == Clean {
				l.Score += w
			} else {
				l.Score -= w
			}
		}
		switch {
		case l.retired:
			l.Status = Retired
		case l.Pinned || l.Score >= Floor:
			l.Status = Active
		default:
			l.Status = Candidate
		}
		out = append(out, l.Learning)
	}
	slices.SortStableFunc(out, rankOrder)
	return out
}

// rankOrder puts retired learnings last, pinned ones first, and the rest by score,
// then by the number of tasks behind them, then by id so the order is total.
func rankOrder(a, b Learning) int {
	ra, rb := a.Status == Retired, b.Status == Retired
	switch {
	case ra != rb:
		if ra {
			return 1
		}
		return -1
	case a.Pinned != b.Pinned:
		if a.Pinned {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(b.Tasks(), a.Tasks()), strings.Compare(a.ID, b.ID))
}

// support records a task's support, keeping the stronger source when one task
// supports the learning twice.
func (l *fold) support(e Evidence) {
	if prev, ok := l.evidence[e.Task]; ok && prev.Source == Maintainer && e.Source != Maintainer {
		return
	}
	l.evidence[e.Task] = e
}

// latestOther is when the newest other task behind l started.
func (l *fold) latestOther(task string) time.Time {
	var t time.Time
	for _, e := range l.evidence {
		if e.Task != task && e.At.After(t) {
			t = e.At
		}
	}
	return t
}

// sorted returns the events once each, in the order they happened, with the id
// breaking ties, so any order or repetition of a log folds the same way.
func sorted(events []Event) []Event {
	seen := map[string]bool{}
	out := make([]Event, 0, len(events))
	for _, e := range events {
		if !seen[e.ID] {
			seen[e.ID] = true
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b Event) int { return cmp.Or(a.At.Compare(b.At), strings.Compare(a.ID, b.ID)) })
	return out
}
