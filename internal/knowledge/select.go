package knowledge

import (
	"slices"
	"strings"
	"unicode"
)

// selectActive returns up to limit of ls's active learnings that total at most
// maxChars as Markdown bullets, each text plus "- " and a newline. ls is ranked, and
// the rank decides: pinned learnings first, then by score. Words shared with query
// only break a tie. Learnings that share no words still qualify, because a
// convention applies whatever the issue is about.
func selectActive(ls []Learning, query string, limit, maxChars int) []Learning {
	want := words(query)
	type ranked struct {
		l       Learning
		overlap int
	}
	var rs []ranked
	for _, l := range ls {
		if l.Status != Active {
			continue
		}
		r := ranked{l: l}
		for w := range words(l.Text) {
			if want[w] {
				r.overlap++
			}
		}
		rs = append(rs, r)
	}
	slices.SortStableFunc(rs, func(a, b ranked) int {
		if c := rankOrder(a.l, b.l); c != 0 && (a.l.Pinned != b.l.Pinned || a.l.Score != b.l.Score) {
			return c
		}
		return b.overlap - a.overlap
	})
	var out []Learning
	total := 0
	for _, r := range rs {
		if len(out) == limit {
			break
		}
		n := len(r.l.Text) + len("- \n")
		if total+n > maxChars {
			continue
		}
		total += n
		out = append(out, r.l)
	}
	return out
}

var stopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "into": true, "are": true, "not": true, "use": true, "when": true,
	"before": true, "after": true, "should": true, "must": true, "add": true, "fix": true,
}

func words(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(w) >= 3 && !stopWords[w] {
			out[w] = true
		}
	}
	return out
}
