package knowledge

import (
	"reflect"
	"strings"
	"testing"
)

func TestExportRoundTrip(t *testing.T) {
	log := Log{Repo: repo, ExportedAt: day(10), Events: []Event{
		evaluated("1", 0, cites(Convention, wrap)),
		NewUsed("2", []string{LearningID(wrap)}, day(3)),
		NewDecided(Action{Learning: LearningID(wrap), Action: ActPin, Reason: "core rule"}, day(4)),
	}}
	raw, err := Format(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "- "+wrap) || !strings.Contains(string(raw), FormatVersion) {
		t.Fatalf("export:\n%s", raw)
	}
	got, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo != repo || !reflect.DeepEqual(ids(got.Events), ids(sorted(log.Events))) {
		t.Fatalf("parsed = %+v", got)
	}
}

func TestParseRejectsOtherFormatsAndEditedEvents(t *testing.T) {
	raw, err := Format(Log{Repo: repo, ExportedAt: day(10), Events: []Event{evaluated("1", 0, cites(Convention, wrap))}})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"old format":    strings.Replace(string(raw), FormatVersion, "foreman-knowledge/1", 1),
		"edited event":  strings.Replace(string(raw), "operation name", "function name", -1),
		"bad repo":      strings.Replace(string(raw), `"repo":"acme/web"`, `"repo":"../web"`, 1),
		"no payload":    "# Foreman knowledge export\n",
		"unclosed data": strings.TrimSuffix(string(raw), "```\n"),
	}
	for name, text := range cases {
		if _, err := Parse([]byte(text)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}
