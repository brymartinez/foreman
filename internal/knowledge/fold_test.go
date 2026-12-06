package knowledge

import (
	"math/rand"
	"reflect"
	"testing"
	"time"
)

var t0 = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

// day is n days after t0.
func day(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }

func observed(kind Kind, text string, supports ...string) Proposal {
	return Proposal{Kind: kind, Text: text, Scope: Reusable, Source: Observed, Supports: supports}
}

func cites(kind Kind, text string) Proposal {
	return Proposal{Kind: kind, Text: text, Scope: Reusable, Source: Maintainer, Cites: []string{"D1"}}
}

// evaluated is task's evaluation, started on day started and run a day later.
func evaluated(task string, started int, ps ...Proposal) Event {
	return NewEvaluated(Evaluation{Task: task, TaskAt: day(started), At: day(started + 1), Fingerprint: "fp", MaintainerRefs: []string{"D1"}, Proposals: ps})
}

func revised(task string, started int, rs ...Revision) Event {
	return NewEvaluated(Evaluation{Task: task, TaskAt: day(started), At: day(started + 1), Fingerprint: "fp", MaintainerRefs: []string{"D1"}, Revisions: rs})
}

func decided(id, action string, at int) Event {
	return NewDecided(Action{Learning: id, Action: action, Reason: "maintainer call"}, day(at))
}

func byText(t *testing.T, ls []Learning, text string) Learning {
	t.Helper()
	for _, l := range ls {
		if l.Text == text {
			return l
		}
	}
	t.Fatalf("no learning %q in %+v", text, ls)
	return Learning{}
}

func texts(ls []Learning) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.Text)
	}
	return out
}

const (
	wrap   = "Wrap returned errors with the operation name."
	config = "Config lives in config.yaml."
	tests  = "Run the focused tests before the full suite."
)

func TestRankingOrdersBySupport(t *testing.T) {
	now := day(10)
	t.Run("two observed tasks outrank one", func(t *testing.T) {
		ls := Fold([]Event{evaluated("1", 0, observed(Fact, config), observed(Practice, tests)), evaluated("2", 1, observed(Fact, config))}, now)
		if got := texts(ls); !reflect.DeepEqual(got, []string{config, tests}) {
			t.Fatalf("order = %v", got)
		}
		if byText(t, ls, config).Status != Active || byText(t, ls, tests).Status != Candidate {
			t.Fatalf("statuses = %+v", ls)
		}
	})
	t.Run("one maintainer citation outranks several observations", func(t *testing.T) {
		ls := Fold([]Event{
			evaluated("1", 0, cites(Convention, wrap), observed(Fact, config)),
			evaluated("2", 1, observed(Fact, config)),
			evaluated("3", 2, observed(Fact, config)),
		}, now)
		if got := texts(ls); !reflect.DeepEqual(got, []string{wrap, config}) {
			t.Fatalf("order = %v", got)
		}
	})
	t.Run("older support ranks lower", func(t *testing.T) {
		ls := Fold([]Event{
			evaluated("1", 0, observed(Fact, config)), evaluated("2", 1, observed(Fact, config)),
			evaluated("3", 400, observed(Practice, tests)), evaluated("4", 401, observed(Practice, tests)),
		}, day(410))
		if got := texts(ls); !reflect.DeepEqual(got, []string{tests, config}) {
			t.Fatalf("order = %v", got)
		}
		if byText(t, ls, config).Status != Candidate {
			t.Fatalf("support more than a year old still reaches prompts: %+v", byText(t, ls, config))
		}
	})
	t.Run("a maintainer retire removes a learning until it is restored", func(t *testing.T) {
		log := []Event{evaluated("1", 0, cites(Convention, wrap)), decided(LearningID(wrap), ActRetire, 2)}
		if l := byText(t, Fold(log, now), wrap); l.Status != Retired {
			t.Fatalf("after retire = %+v", l)
		}
		log = append(log, decided(LearningID(wrap), ActRestore, 3))
		if l := byText(t, Fold(log, now), wrap); l.Status != Active {
			t.Fatalf("after restore = %+v", l)
		}
	})
	t.Run("a pinned learning ranks first", func(t *testing.T) {
		ls := Fold([]Event{
			evaluated("1", 0, cites(Convention, wrap), observed(Practice, tests)),
			decided(LearningID(tests), ActPin, 2),
		}, now)
		if got := texts(ls); !reflect.DeepEqual(got, []string{tests, wrap}) || ls[0].Status != Active {
			t.Fatalf("order = %v, %+v", got, ls)
		}
		ls = Fold([]Event{
			evaluated("1", 0, cites(Convention, wrap), observed(Practice, tests)),
			decided(LearningID(tests), ActPin, 2), decided(LearningID(tests), ActUnpin, 3),
		}, now)
		if got := texts(ls); !reflect.DeepEqual(got, []string{wrap, tests}) {
			t.Fatalf("after unpin = %v", got)
		}
	})
	t.Run("observed calls to retire lower the score", func(t *testing.T) {
		base := []Event{evaluated("1", 0, observed(Fact, config)), evaluated("2", 1, observed(Fact, config))}
		before := byText(t, Fold(base, now), config).Score
		after := byText(t, Fold(append(base, revised("3", 2, Revision{ID: LearningID(config), Action: Retire, Source: Observed, Reason: "moved"})), now), config)
		if after.Score >= before || after.Status != Candidate {
			t.Fatalf("score %v -> %+v", before, after)
		}
	})
	t.Run("how tasks that used a learning ended moves it", func(t *testing.T) {
		base := []Event{evaluated("1", 0, observed(Fact, config)), evaluated("2", 1, observed(Fact, config))}
		plain := byText(t, Fold(base, now), config).Score
		id := LearningID(config)
		clean := byText(t, Fold(append(base, NewUsed("9", []string{id}, day(3)), NewOutcome("9", Clean, day(4))), now), config).Score
		failed := byText(t, Fold(append(base, NewUsed("9", []string{id}, day(3)), NewOutcome("9", Stopped, day(4))), now), config).Score
		unused := byText(t, Fold(append(base, NewOutcome("9", Clean, day(4))), now), config).Score
		if !(clean > plain && failed < plain && unused == plain) {
			t.Fatalf("plain %v, clean %v, failed %v, outcome without use %v", plain, clean, failed, unused)
		}
		// Only the task's newest outcome counts.
		later := byText(t, Fold(append(base, NewUsed("9", []string{id}, day(3)), NewOutcome("9", Stopped, day(4)), NewOutcome("9", Clean, day(5))), now), config).Score
		if later <= plain {
			t.Fatalf("a later clean outcome did not replace the stop: %v", later)
		}
	})
}

// Folding the same events in any order, with duplicates, gives the same learnings
// and ranks.
func TestFoldIsTheSameForAnyOrderOfTheLog(t *testing.T) {
	log := []Event{
		evaluated("1", 0, cites(Convention, wrap), observed(Fact, config)),
		evaluated("2", 1, observed(Fact, config), observed(Practice, tests)),
		revised("3", 2, Revision{ID: LearningID(config), Action: Revise, Text: "Configuration lives in config.yaml.", Source: Observed, Reason: "renamed"}),
		evaluated("4", 3, observed(Practice, tests)),
		NewUsed("4", []string{LearningID(tests)}, day(4)),
		NewOutcome("4", Clean, day(5)),
		decided(LearningID(wrap), ActPin, 6),
		decided(LearningID(tests), ActRetire, 7),
		evaluated("1", 0, cites(Convention, wrap)), // a re-evaluation, run later
	}
	want := Fold(log, day(20))
	rng := rand.New(rand.NewSource(1))
	for range 50 {
		shuffled := append([]Event{}, log...)
		shuffled = append(shuffled, log[rng.Intn(len(log))], log[rng.Intn(len(log))])
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if got := Fold(shuffled, day(20)); !reflect.DeepEqual(got, want) {
			t.Fatalf("fold of %v\ngot  %+v\nwant %+v", ids(shuffled), got, want)
		}
	}
}

func ids(events []Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.ID)
	}
	return out
}

// After a task is re-evaluated, only its newest evaluation contributes.
func TestReEvaluationReplacesTheTasksEarlierEvaluation(t *testing.T) {
	first := evaluated("1", 0, observed(Fact, config), observed(Practice, tests))
	again := NewEvaluated(Evaluation{Task: "1", TaskAt: day(0), At: day(5), Fingerprint: "fp2", Proposals: []Proposal{observed(Practice, tests)}})
	ls := Fold([]Event{first, again, evaluated("2", 1, observed(Fact, config))}, day(10))
	if l := byText(t, ls, config); l.Tasks() != 1 || l.Evidence[0].Task != "2" {
		t.Fatalf("config kept the replaced evaluation's support: %+v", l)
	}
	if l := byText(t, ls, tests); l.Tasks() != 1 {
		t.Fatalf("tests = %+v", l)
	}
	// A re-evaluation also withdraws the task's earlier rewrite.
	rewrite := revised("3", 2, Revision{ID: LearningID(config), Action: Revise, Text: "Settings live in config.yaml.", Source: Maintainer, Cites: []string{"D1"}, Reason: "renamed"})
	undo := NewEvaluated(Evaluation{Task: "3", TaskAt: day(2), At: day(6), Fingerprint: "fp2"})
	ls = Fold([]Event{evaluated("2", 1, observed(Fact, config)), rewrite, undo}, day(10))
	byText(t, ls, config)
}

func TestFoldRules(t *testing.T) {
	now := day(10)
	t.Run("one-off proposals make no learning", func(t *testing.T) {
		ls := Fold([]Event{evaluated("1", 0, Proposal{Kind: Practice, Text: tests, Scope: OneOff, Source: Observed})}, now)
		if len(ls) != 0 {
			t.Fatalf("learnings = %+v", ls)
		}
	})
	t.Run("support joins the learning it names or repeats", func(t *testing.T) {
		ls := Fold([]Event{
			evaluated("1", 0, observed(Fact, config)),
			evaluated("2", 1, observed(Fact, "Settings are in config.yaml.", LearningID(config))),
			evaluated("3", 2, observed(Fact, "config lives in CONFIG.yaml")),
		}, now)
		if len(ls) != 1 || ls[0].Tasks() != 3 || ls[0].Text != config {
			t.Fatalf("learnings = %+v", ls)
		}
	})
	t.Run("observed work cannot revive a retired learning but a maintainer can", func(t *testing.T) {
		log := []Event{evaluated("1", 0, observed(Fact, config)), decided(LearningID(config), ActRetire, 2), evaluated("2", 3, observed(Fact, config))}
		if l := byText(t, Fold(log, now), config); l.Status != Retired {
			t.Fatalf("observation revived it: %+v", l)
		}
		log = append(log, evaluated("3", 4, cites(Fact, config)))
		if l := byText(t, Fold(log, now), config); l.Status != Active {
			t.Fatalf("maintainer support did not restore it: %+v", l)
		}
	})
	t.Run("an observed rewrite applies only from a later task", func(t *testing.T) {
		// The rewriting task is evaluated after the others, whenever it started.
		rw := func(task string, started int) Event {
			r := Revision{ID: LearningID(config), Action: Revise, Text: "Settings live in config.yaml.", Source: Observed, Reason: "renamed"}
			return NewEvaluated(Evaluation{Task: task, TaskAt: day(started), At: day(8), Fingerprint: "fp", Revisions: []Revision{r}})
		}
		log := []Event{evaluated("1", 0, observed(Fact, config)), evaluated("2", 5, observed(Fact, config))}
		if l := byText(t, Fold(append(log, rw("3", 3)), now), config); l.Text != config {
			t.Fatalf("an earlier task rewrote it: %+v", l)
		}
		if l := Fold(append(log, rw("3", 6)), now); l[0].Text != "Settings live in config.yaml." {
			t.Fatalf("a later task did not rewrite it: %+v", l)
		}
	})
	t.Run("a maintainer rewrite keeps the id", func(t *testing.T) {
		log := []Event{evaluated("1", 0, cites(Fact, config)), NewDecided(Action{Learning: LearningID(config), Action: ActRewrite, Text: "Settings live in config.yaml.", Reason: "renamed"}, day(2))}
		ls := Fold(log, now)
		if len(ls) != 1 || ls[0].ID != LearningID(config) || ls[0].Text != "Settings live in config.yaml." {
			t.Fatalf("learnings = %+v", ls)
		}
	})
	t.Run("a maintainer retire in an evaluation is absolute", func(t *testing.T) {
		log := []Event{evaluated("1", 0, cites(Fact, config)), revised("2", 1, Revision{ID: LearningID(config), Action: Retire, Source: Maintainer, Cites: []string{"D1"}, Reason: "gone"})}
		if l := byText(t, Fold(log, now), config); l.Status != Retired {
			t.Fatalf("learning = %+v", l)
		}
	})
}

func TestSelectFollowsTheRankAndBreaksTiesByWords(t *testing.T) {
	ls := Fold([]Event{
		evaluated("1", 0, cites(Convention, wrap)),
		evaluated("2", 0, observed(Fact, config), observed(Practice, tests)),
		evaluated("3", 0, observed(Fact, config), observed(Practice, tests)),
	}, day(10))
	got := texts(selectActive(ls, "the tests are slow", 8, 2000))
	if !reflect.DeepEqual(got, []string{wrap, tests, config}) {
		t.Fatalf("selection = %v", got)
	}
	if got := texts(selectActive(ls, "where is the config", 2, 2000)); !reflect.DeepEqual(got, []string{wrap, config}) {
		t.Fatalf("limited selection = %v", got)
	}
}
