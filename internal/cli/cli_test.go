package cli

import (
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/task"
)

func TestSourceFlagIsAOneLaunchOverride(t *testing.T) {
	for name, tc := range map[string]struct {
		args   []string
		source task.Source
	}{
		"no flag leaves the source to config":    {nil, ""},
		"an auto flag leaves the source alone":   {[]string{"-a"}, ""},
		"-s github selects GitHub":               {[]string{"-s", "github"}, task.GitHub},
		"-s local selects local issues":          {[]string{"-s", "local"}, task.Local},
		"-s all selects both trackers":           {[]string{"-s", "all"}, "all"},
		"--source works with other flags":        {[]string{"--source", "local", "-a"}, task.Local},
		"a repeated identical source is allowed": {[]string{"-s", "all", "--source", "all"}, "all"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Parse(tc.args)
			if err != nil || got.Name != TUI || got.Source != tc.source {
				t.Fatalf("Parse(%q) = %+v, %v; want source %q", tc.args, got, err, tc.source)
			}
		})
	}
}

func TestSourceFlagRejectsMissingUnknownAndConflictingValues(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"missing value":      {[]string{"-s"}, "github, local, or all"},
		"unknown value":      {[]string{"-s", "other"}, "github, local, or all"},
		"conflicting values": {[]string{"-s", "github", "-s", "all"}, "conflicting"},
		"with the editor":    {[]string{"-c", "-s", "local"}, "-c"},
		"retired linear":     {[]string{"-s", "linear"}, "Linear support was removed"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse(%q) err = %v; want a usage error containing %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestMentionsFlagsOverrideConfigForOneLaunch(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want MentionsMode
	}{
		"no flag keeps the config":            {nil, MentionsConfig},
		"--mentions shows mention-only items": {[]string{"--mentions"}, MentionsOn},
		"--no-mentions hides them":            {[]string{"--no-mentions"}, MentionsOff},
		"a repeated flag is allowed":          {[]string{"--no-mentions", "-s", "all", "--no-mentions"}, MentionsOff},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Parse(tc.args)
			if err != nil || got.Name != TUI || got.Mentions != tc.want {
				t.Fatalf("Parse(%q) = %+v, %v; want mentions %q", tc.args, got, err, tc.want)
			}
		})
	}
	for _, args := range [][]string{
		{"--mentions", "--no-mentions"},
		{"--no-mentions", "--mentions"},
		{"-c", "--mentions"},
		{"--no-mentions", "-c"},
	} {
		if _, err := Parse(args); err == nil {
			t.Errorf("Parse(%q) succeeded; want usage error", args)
		}
	}
}

func TestParseOpensTheDashboardWithTheGivenAutoMode(t *testing.T) {
	for name, tc := range map[string]struct {
		argv []string
		want Command
	}{
		"no arguments keep the saved choice": {nil, Command{Name: TUI}},
		"-a turns auto mode on":              {[]string{"-a"}, Command{Name: TUI, Auto: AutoOn}},
		"--auto turns auto mode on":          {[]string{"--auto"}, Command{Name: TUI, Auto: AutoOn}},
		"--no-auto turns auto mode off":      {[]string{"--no-auto"}, Command{Name: TUI, Auto: AutoOff}},
		"a repeated auto flag is accepted":   {[]string{"-a", "--auto"}, Command{Name: TUI, Auto: AutoOn}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := Parse(tc.argv); err != nil || got != tc.want {
				t.Fatalf("Parse(%q) = %+v, %v; want %+v", tc.argv, got, err, tc.want)
			}
		})
	}
}

func TestParseCOpensTheConfigEditor(t *testing.T) {
	if got, err := Parse([]string{"-c"}); err != nil || got != (Command{Name: Edit}) {
		t.Fatalf("Parse(-c) = %+v, %v; want the config editor", got, err)
	}
}

func TestParseHelpAndVersionFlags(t *testing.T) {
	for argv, want := range map[string]Name{
		"help": Help, "-h": Help, "--help": Help,
		"version": Version, "--version": Version,
	} {
		if got, err := Parse([]string{argv}); err != nil || got != (Command{Name: want}) {
			t.Errorf("Parse(%q) = %+v, %v; want %s", argv, got, err, want)
		}
	}
}

func TestParseRejectsRemovedCommandsAndConflictingFlags(t *testing.T) {
	for _, argv := range [][]string{
		{"inbox"}, {"status"}, {"show", "1"}, {"start", "1", "--agent", "claude"},
		{"respond", "1"}, {"resume", "1"}, {"cancel", "1"}, {"clean"},
		{"config", "--edit"}, {"logs", "1"}, {"tui"}, {"deploy"}, {"--bogus"},
		{"-a", "--no-auto"},
		{"--no-auto", "--auto"},
		{"-c", "-a"},
		{"--no-auto", "-c"},
		{"-a", "extra"},
		{"-c", "extra"},
		{"--version", "extra"},
		{"__run", "825"},
		{"__run"},
		{"__run", "a/b#1", "a/b#2"},
		{"__run", "not a repo#1"},
		{"__learn", "825"},
		{"__learn"},
		{"__learn", "not a repo#1"},
	} {
		if _, err := Parse(argv); err == nil {
			t.Errorf("Parse(%q) succeeded; want usage error", argv)
		}
	}
}

func TestParseRunNeedsAQualifiedIssue(t *testing.T) {
	got, err := Parse([]string{"__run", "a/b#3"})
	if want := (Command{Name: Run, Repo: "a/b", Issue: 3}); err != nil || got != want {
		t.Fatalf("Parse(__run a/b#3) = %+v, %v; want %+v", got, err, want)
	}
}

func TestParseRunKeepsLocalIssueIdentity(t *testing.T) {
	got, err := Parse([]string{"__run", "a/b#local:L-0000002A"})
	want := Command{Name: Run, Repo: "a/b", Source: task.Local, ExternalID: "L-0000002A"}
	if err != nil || got != want {
		t.Fatalf("Parse local runner key = %+v, %v; want %+v", got, err, want)
	}
}

func TestParseLearnTakesTheSameTaskKeyAsRun(t *testing.T) {
	got, err := Parse([]string{"__learn", "a/b#3"})
	if want := (Command{Name: Learn, Repo: "a/b", Issue: 3}); err != nil || got != want {
		t.Fatalf("Parse(__learn a/b#3) = %+v, %v; want %+v", got, err, want)
	}
	got, err = Parse([]string{"__learn", "a/b#local:L-0000002A"})
	if want := (Command{Name: Learn, Repo: "a/b", Source: task.Local, ExternalID: "L-0000002A"}); err != nil || got != want {
		t.Fatalf("Parse local learn key = %+v, %v; want %+v", got, err, want)
	}
}

func TestUsageListsOnlyTheLaunchFlags(t *testing.T) {
	for _, flag := range []string{"-a, --auto", "--no-auto", "-c", "-h, --help", "--version"} {
		if !strings.Contains(Usage, flag) {
			t.Errorf("usage is missing %s:\n%s", flag, Usage)
		}
	}
	for _, removed := range []string{"inbox", "status", "show", "start", "respond", "resume", "cancel", "clean", "config --", "logs", "__run", "__learn"} {
		if strings.Contains(Usage, "foreman "+removed) {
			t.Errorf("usage still lists foreman %s:\n%s", removed, Usage)
		}
	}
}

func TestParseKnowledgeExport(t *testing.T) {
	for name, tc := range map[string]struct {
		argv []string
		want Command
	}{
		"to stdout": {[]string{"knowledge", "export", "a/b"}, Command{Name: KnowledgeExport, Repo: "a/b"}},
		"to a file": {[]string{"knowledge", "export", "a/b", "-o", "k.md"}, Command{Name: KnowledgeExport, Repo: "a/b", File: "k.md"}},
		"long flag": {[]string{"knowledge", "export", "--output", "k.md", "a/b"}, Command{Name: KnowledgeExport, Repo: "a/b", File: "k.md"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := Parse(tc.argv); err != nil || got != tc.want {
				t.Fatalf("Parse(%q) = %+v, %v; want %+v", tc.argv, got, err, tc.want)
			}
		})
	}
}

func TestParseKnowledgeIngest(t *testing.T) {
	for name, tc := range map[string]struct {
		argv []string
		want Command
	}{
		"export's repository": {[]string{"knowledge", "ingest", "k.md"}, Command{Name: KnowledgeIngest, File: "k.md"}},
		"every flag": {[]string{"knowledge", "ingest", "--repo", "c/d", "--rebind", "--dry-run", "k.md"},
			Command{Name: KnowledgeIngest, File: "k.md", Repo: "c/d", Rebind: true, DryRun: true}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := Parse(tc.argv); err != nil || got != tc.want {
				t.Fatalf("Parse(%q) = %+v, %v; want %+v", tc.argv, got, err, tc.want)
			}
		})
	}
}

func TestParseKnowledgeListAndDecisions(t *testing.T) {
	for name, tc := range map[string]struct {
		argv []string
		want Command
	}{
		"list":                     {[]string{"knowledge", "list", "a/b"}, Command{Name: KnowledgeList, Repo: "a/b"}},
		"retire":                   {[]string{"knowledge", "retire", "a/b", "L1a2b", "--reason", "outdated"}, Command{Name: KnowledgeDecide, Decision: "retire", Repo: "a/b", Learning: "L1a2b", Reason: "outdated"}},
		"reason before repository": {[]string{"knowledge", "pin", "--reason", "core rule", "a/b", "L1"}, Command{Name: KnowledgeDecide, Decision: "pin", Repo: "a/b", Learning: "L1", Reason: "core rule"}},
		"rewrite":                  {[]string{"knowledge", "rewrite", "a/b", "L1", "--text", "Use tabs.", "--reason", "style"}, Command{Name: KnowledgeDecide, Decision: "rewrite", Repo: "a/b", Learning: "L1", Text: "Use tabs.", Reason: "style"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Parse(tc.argv)
			if err != nil || got != tc.want {
				t.Fatalf("Parse(%q) = %+v, %v; want %+v", tc.argv, got, err, tc.want)
			}
		})
	}
}

func TestParseRejectsInvalidKnowledgeCommands(t *testing.T) {
	for _, argv := range [][]string{
		{"knowledge"},
		{"knowledge", "sync"},
		{"knowledge", "review", "a/b"},
		{"knowledge", "approve", "a/b"},
		{"knowledge", "list"},
		{"knowledge", "list", "not-a-repo"},
		{"knowledge", "retire", "a/b", "L1"},
		{"knowledge", "retire", "a/b", "--reason", "x"},
		{"knowledge", "retire", "a/b", "L1", "--reason", "x", "--text", "y"},
		{"knowledge", "retire", "a/b", "L1", "--reason", "x", "--reason", "y"},
		{"knowledge", "rewrite", "a/b", "L1", "--reason", "x"},
		{"knowledge", "pin", "a/b", "L1", "--reason"},
		{"knowledge", "export"},
		{"knowledge", "export", "not-a-repo"},
		{"knowledge", "export", "a/b", "c/d"},
		{"knowledge", "export", "a/b", "-o"},
		{"knowledge", "export", "a/b", "--dry-run"},
		{"knowledge", "ingest"},
		{"knowledge", "ingest", "a.md", "b.md"},
		{"knowledge", "ingest", "k.md", "--agent", "codex"},
		{"knowledge", "ingest", "k.md", "--repo", "bad"},
		{"knowledge", "ingest", "k.md", "--rebind"},
		{"knowledge", "ingest", "k.md", "-o", "x.md"},
	} {
		if _, err := Parse(argv); err == nil {
			t.Errorf("Parse(%q) succeeded; want usage error", argv)
		}
	}
}

func TestUsageListsTheKnowledgeCommands(t *testing.T) {
	for _, want := range []string{"foreman knowledge export owner/repo [-o FILE]", "foreman knowledge ingest FILE", "foreman knowledge list owner/repo", "foreman knowledge retire|restore|pin|unpin owner/repo ID --reason TEXT", "foreman knowledge rewrite owner/repo ID --text TEXT --reason TEXT", "--rebind", "--dry-run"} {
		if !strings.Contains(Usage, want) {
			t.Errorf("usage lacks %q:\n%s", want, Usage)
		}
	}
}

func TestUsageSeparatesLaunchOverridesFromOperationInputs(t *testing.T) {
	overrides := strings.Index(Usage, "Dashboard launch overrides")
	inputs := strings.Index(Usage, "Operation inputs")
	precedence := strings.Index(Usage, "Precedence")
	if overrides < 0 || inputs < overrides || precedence < inputs {
		t.Fatalf("usage lacks the override, input, and precedence sections in order:\n%s", Usage)
	}
	section := func(start, end int) string { return Usage[start:end] }
	for _, flag := range []string{"-s, --source github|local|all", "-a, --auto", "--no-auto", "--mentions", "--no-mentions"} {
		if !strings.Contains(section(overrides, inputs), flag) {
			t.Errorf("launch overrides lack %q:\n%s", flag, Usage)
		}
	}
	for _, flag := range []string{"knowledge export", "-o, --output FILE", "knowledge ingest", "--repo owner/repo", "--rebind", "--dry-run", "knowledge retire, restore, pin, unpin, rewrite", "--reason TEXT", "--text TEXT"} {
		if !strings.Contains(section(inputs, precedence), flag) {
			t.Errorf("operation inputs lack %q:\n%s", flag, Usage)
		}
	}
}

func TestUsageExplainsPrecedenceAndWhereSettingsLive(t *testing.T) {
	for _, want := range []string{
		"DELEGATED WORK",
		"launch flag, then config.yaml",
		"then the built-in default",
		"saved with the a key",
		"no saved choice it is off",
		"routing.yaml: selector, profiles, and rules",
		"Unknown keys are an error",
		"defaults/config.yaml",
	} {
		if !strings.Contains(Usage, want) {
			t.Errorf("usage lacks %q:\n%s", want, Usage)
		}
	}
	if strings.Contains(Usage, "in the inbox (default github)") {
		t.Errorf("usage still says --source filters only the inbox:\n%s", Usage)
	}
}

func TestParseIssueAddReadsTheIntakeFlags(t *testing.T) {
	got, err := Parse([]string{"issue", "add", "--title", "Fix cache", "--url", "https://tracker.example/WEB-42", "--repo", "acme/web", "--description-file", "-", "--triage-file", "t.md", "--tag", "a", "--tag", "b"})
	if err != nil || got.Name != IssueAdd {
		t.Fatalf("Parse = %+v, %v", got, err)
	}
	in := *got.Local
	if in.Title != "Fix cache" || in.SourceURL != "https://tracker.example/WEB-42" || in.Repo != "acme/web" || in.DescriptionFile != "-" || in.TriageFile != "t.md" || len(in.Tags) != 2 {
		t.Fatalf("input = %+v", in)
	}
}

func TestParseIssueCommandsRejectBadInput(t *testing.T) {
	for _, argv := range [][]string{
		{"issue"}, {"issue", "frob"}, {"issue", "add"}, {"issue", "add", "--title"},
		{"issue", "show"}, {"issue", "show", "not-an-id"}, {"issue", "triage", "L-0000002A"},
		{"issue", "export", "L-0000002A", "--learnings"}, {"issue", "import"}, {"issue", "import", "f", "--on-conflict", "maybe"},
		{"export"}, {"export", "pdf", "x"},
	} {
		if _, err := Parse(argv); err == nil {
			t.Errorf("Parse(%q) succeeded; want usage error", argv)
		}
	}
}

func TestParseIssueImportAndExport(t *testing.T) {
	got, err := Parse([]string{"issue", "import", "work.yaml", "--dry-run", "--on-conflict", "skip"})
	if err != nil || got.Name != IssueImport || got.Local.File != "work.yaml" || !got.Local.DryRun || got.Local.OnConflict != "skip" {
		t.Fatalf("import = %+v, %v", got, err)
	}
	got, err = Parse([]string{"issue", "export", "--learnings", "-o", "out.yaml"})
	if err != nil || got.Name != IssueExport || !got.Local.Learnings || got.Local.Output != "out.yaml" || got.Local.ID != "" {
		t.Fatalf("export = %+v, %v", got, err)
	}
	got, err = Parse([]string{"export", "markdown", "vault"})
	if err != nil || got.Name != ExportNotes || got.Local.Dir != "vault" {
		t.Fatalf("export markdown = %+v, %v", got, err)
	}
}

func TestLinkPRRestrictsURLToTaskRepository(t *testing.T) {
	cmd, err := Parse([]string{"link-pr", "acme/web#local:L-0000002A", "https://github.com/acme/web/pull/42"})
	if err != nil || cmd.Name != LinkPR || cmd.Source != task.Local || cmd.PR != 42 || cmd.ExternalID != "L-0000002A" {
		t.Fatalf("link-pr = %+v, %v", cmd, err)
	}
	if _, err := Parse([]string{"link-pr", "acme/web#7", "https://github.com/acme/other/pull/42"}); err == nil {
		t.Fatal("link-pr accepted another repository's PR")
	}
}
