package knowledge

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/db"
)

const repo = "acme/web"

func newSQL(t *testing.T) SQLStore {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return SQLStore{DB: d, Now: func() time.Time { return day(10) }}
}

func TestAppendAddsOnlyWhatTheLogLacks(t *testing.T) {
	s := newSQL(t)
	a, b := evaluated("1", 0, observed(Fact, config)), evaluated("2", 1, observed(Fact, config))
	if n, err := s.Append(repo, a, b, a); err != nil || n != 2 {
		t.Fatalf("append = %d, %v", n, err)
	}
	if n, err := s.Append(repo, b); err != nil || n != 0 {
		t.Fatalf("second append = %d, %v", n, err)
	}
	events, err := s.Events(repo)
	if err != nil || len(events) != 2 || events[0].ID != a.ID {
		t.Fatalf("events = %v, %v", ids(events), err)
	}
	tampered := a
	tampered.Evaluation = &Evaluation{Task: "1", Fingerprint: "changed"}
	if _, err := s.Append(repo, tampered); err == nil {
		t.Fatal("an event whose id does not match its content was stored")
	}
	if repos, _ := s.Repos(); len(repos) != 1 || repos[0] != repo {
		t.Fatalf("repos = %v", repos)
	}
}

func TestApplyPreparesTheEvaluation(t *testing.T) {
	var log bytes.Buffer
	s := newSQL(t)
	s.Log = &log
	ev := Evaluation{Task: "1", TaskAt: day(0), At: day(1), Fingerprint: "fp", MaintainerRefs: []string{"D1"},
		Assessment: "See https://example.com/pr/1.",
		Proposals: []Proposal{
			{Kind: Convention, Text: wrap, Scope: Reusable, Source: Maintainer, Cites: []string{"D9"}},
			{Kind: Fact, Text: "Fixed in #12.", Scope: Reusable, Source: Observed},
		},
		Revisions: []Revision{{ID: "Lmissing", Action: Retire, Source: Observed, Reason: "gone"}},
	}
	if err := s.Apply(repo, ev); err != nil {
		t.Fatal(err)
	}
	got, err := s.Evaluation(repo, "1")
	if err != nil || got == nil {
		t.Fatalf("evaluation = %+v, %v", got, err)
	}
	if strings.Contains(got.Assessment, "example.com") || len(got.Proposals) != 1 || got.Proposals[0].Source != Observed || len(got.Revisions) != 0 || len(got.Dropped) != 2 {
		t.Fatalf("stored evaluation = %+v", got)
	}
	if strings.Contains(log.String(), "#12") {
		t.Fatalf("the log carries dropped text: %s", log.String())
	}
	// A re-evaluation is appended and replaces the earlier one.
	ev2 := Evaluation{Task: "1", TaskAt: day(0), At: day(2), Fingerprint: "fp2"}
	if err := s.Apply(repo, ev2); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Evaluation(repo, "1"); got.Fingerprint != "fp2" {
		t.Fatalf("newest evaluation = %+v", got)
	}
	if events, _ := s.Events(repo); len(events) != 2 {
		t.Fatalf("events = %d, want both evaluations kept", len(events))
	}
	if ls, _ := s.Learnings(repo); len(ls) != 0 {
		t.Fatalf("the replaced evaluation still supports %+v", ls)
	}
}

func TestDecideAndUseRecords(t *testing.T) {
	s := newSQL(t)
	if _, err := s.Append(repo, evaluated("1", 0, cites(Convention, wrap))); err != nil {
		t.Fatal(err)
	}
	id := LearningID(wrap)
	if err := s.Decide(repo, Action{Learning: "Lnone", Action: ActRetire, Reason: "x"}); err == nil {
		t.Fatal("a decision about an unknown learning was stored")
	}
	if err := s.Decide(repo, Action{Learning: id, Action: ActRetire, Reason: "see https://example.com/pull/4"}); err == nil {
		t.Fatal("a reason with a reference was stored")
	}
	if err := s.RecordOutcome(repo, "7", Clean); err != nil {
		t.Fatal(err)
	}
	if events, _ := s.Events(repo); len(events) != 1 {
		t.Fatalf("an outcome without a use was recorded: %d events", len(events))
	}
	if err := s.RecordUse(repo, "7", []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOutcome(repo, "7", Clean); err != nil {
		t.Fatal(err)
	}
	if err := s.Decide(repo, Action{Learning: id, Action: ActRetire, Reason: "the codebase moved on"}); err != nil {
		t.Fatal(err)
	}
	ls, _ := s.Learnings(repo)
	if len(ls) != 1 || ls[0].Status != Retired {
		t.Fatalf("learnings = %+v", ls)
	}
	if events, _ := s.Events(repo); len(events) != 4 {
		t.Fatalf("events = %d", len(events))
	}
}

func TestWriteGuidanceRendersInRankOrder(t *testing.T) {
	s := newSQL(t)
	s.Dir = t.TempDir()
	if _, err := s.Append(repo,
		evaluated("1", 0, observed(Fact, config), observed(Practice, tests)), evaluated("2", 1, observed(Fact, config), observed(Practice, tests)),
		evaluated("3", 2, cites(Convention, wrap), observed(Practice, tests))); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir, "acme", "web", "knowledge.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !(strings.Index(text, wrap) < strings.Index(text, tests) && strings.Index(text, tests) < strings.Index(text, config)) {
		t.Fatalf("knowledge.md is not in rank order:\n%s", text)
	}
	if strings.Contains(text, LearningID(wrap)) {
		t.Fatalf("knowledge.md carries ids:\n%s", text)
	}
}

func TestLockIsExclusive(t *testing.T) {
	s := newSQL(t)
	unlock, err := s.Lock(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(repo); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock = %v", err)
	}
	unlock()
	if s.Busy(repo) {
		t.Fatal("busy after unlock")
	}
}
