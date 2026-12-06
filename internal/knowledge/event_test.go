package knowledge

import (
	"strings"
	"testing"
	"time"
)

func TestEventIDsFollowTheContent(t *testing.T) {
	a := NewUsed("1", []string{"La"}, day(1))
	if b := NewUsed("1", []string{"La"}, day(1).In(fixedZone())); a.ID != b.ID {
		t.Fatalf("the same event in another time zone has id %s, want %s", b.ID, a.ID)
	}
	if c := NewUsed("1", []string{"Lb"}, day(1)); c.ID == a.ID {
		t.Fatal("different events share an id")
	}
	if LearningID("Config lives in config.yaml.") != LearningID("config  lives in CONFIG.yaml") {
		t.Fatal("the learning id depends on case, spacing, or the final period")
	}
}

func TestParseEventRejectsWhatTheLearnerCouldNotWrite(t *testing.T) {
	good := evaluated("1", 0, observed(Fact, config))
	line, err := good.Line()
	if err != nil {
		t.Fatal(err)
	}
	if e, err := ParseEvent(line); err != nil || e.ID != good.ID {
		t.Fatalf("round trip = %+v, %v", e, err)
	}
	bad := map[string]string{
		"edited content":   strings.Replace(line, "config.yaml", "settings.yaml", 1),
		"unknown field":    strings.Replace(line, `"type":`, `"extra":1,"type":`, 1),
		"not json":         "{",
		"unfit text":       mustLine(t, seal(Event{Type: Evaluated, At: day(1), Evaluation: &Evaluation{Task: "1", Proposals: []Proposal{observed(Fact, "See https://example.com for config.")}}})),
		"two payloads":     mustLine(t, seal(Event{Type: Used, At: day(1), Use: &Use{Task: "1"}, Outcome: &Outcome{Task: "1", Result: Clean}})),
		"unknown outcome":  mustLine(t, seal(Event{Type: Ended, At: day(1), Outcome: &Outcome{Task: "1", Result: "merged"}})),
		"reason with link": mustLine(t, NewDecided(Action{Learning: "La", Action: ActRetire, Reason: "see https://example.com/x"}, day(1))),
		"invalid task":     mustLine(t, NewUsed("../x", nil, day(1))),
	}
	for name, l := range bad {
		if _, err := ParseEvent(l); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func mustLine(t *testing.T, e Event) string {
	t.Helper()
	line, err := e.Line()
	if err != nil {
		t.Fatal(err)
	}
	return line
}

// A log read from a shared store skips what does not parse: a batch cut short, or
// someone's edit, costs only its own lines.
func TestReadLogSkipsLinesThatDoNotParse(t *testing.T) {
	a, b, c := NewUsed("1", []string{"La"}, day(1)), NewUsed("2", []string{"La"}, day(2)), NewOutcome("2", Clean, day(3))
	first, _ := EncodeLog([]Event{a, b})
	second, _ := EncodeLog([]Event{c})
	cut := first[:len(first)-20] // the second line lost its end
	events, bad := ReadLog(cut + second + "someone typed here\n")
	if bad != 2 || len(events) != 2 || events[0].ID != a.ID || events[1].ID != c.ID {
		t.Fatalf("events = %v, bad = %d", ids(events), bad)
	}
}

func fixedZone() *time.Location { return time.FixedZone("x", 5*3600) }
