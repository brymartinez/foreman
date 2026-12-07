// Package cli parses argv into a Command. It knows nothing about GitHub, storage, or agents.
package cli

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/brymartinez/foreman/internal/config"
	"github.com/brymartinez/foreman/internal/task"
)

var localIssueID = regexp.MustCompile(`^L-[0-9A-F]{8}$`)

type Name string

const (
	Help    Name = "help"
	Version Name = "version"
	// TUI is the dashboard, and the command a bare `foreman` runs.
	TUI Name = "tui"
	// Edit opens the config file in the developer's editor.
	Edit Name = "edit"
	// Run is the hidden verb the detached runner process executes (see internal/runner).
	Run Name = "__run"
	// Learn is the hidden verb the detached learner process executes. It takes the
	// same task key as Run.
	Learn  Name = "__learn"
	LinkPR Name = "link-pr"
	// KnowledgeExport and KnowledgeIngest move a repository's knowledge between
	// machines.
	KnowledgeExport Name = "knowledge export"
	KnowledgeIngest Name = "knowledge ingest"
	// KnowledgeList prints a repository's ranked learnings with their ids.
	KnowledgeList Name = "knowledge list"
	// KnowledgeDecide records a maintainer's retire, restore, pin, unpin, or
	// rewrite of one learning; Decision names which.
	KnowledgeDecide Name = "knowledge decide"
	// StorageCheck tests the configured workspace store. StorageMove copies a SQLite
	// workspace into it.
	StorageCheck Name = "storage check"
	StorageMove  Name = "storage move"
)

// AutoMode is a launch override for the dashboard's auto mode. AutoSaved keeps the
// saved choice.
type AutoMode string

const (
	AutoSaved AutoMode = ""
	AutoOn    AutoMode = "on"
	AutoOff   AutoMode = "off"
)

// MentionsMode is a launch override for the mentions setting. MentionsConfig keeps
// the config's value.
type MentionsMode string

const (
	MentionsConfig MentionsMode = ""
	MentionsOn     MentionsMode = "on"
	MentionsOff    MentionsMode = "off"
)

type Command struct {
	Name       Name
	Repo       task.Repo // set for __run and __learn, given as owner/repo#825
	Issue      int
	PR         int
	ExternalID string
	Auto       AutoMode
	Mentions   MentionsMode
	// Source is the task's tracker for __run and __learn. For the dashboard it is the
	// -s override: github, local, or config.SourceAll, and empty to use default_source.
	Source task.Source
	// File is the export's output path (empty for stdout) or the ingest's input.
	File   string
	Rebind bool
	DryRun bool
	// Decision, Learning, Text, and Reason are a knowledge decision's inputs.
	Decision string
	Learning string
	Text     string
	Reason   string
	// Local holds the local issue commands' inputs.
	Local *IssueInput
}

const Usage = `foreman: delegate GitHub issues and local issues to Claude Code or Codex

Usage:
  foreman [launch overrides]  Open the dashboard: inbox, delegated work, and logs
  foreman -c                  Edit the configuration file
  foreman link-pr owner/repo#N PULL_REQUEST_URL
                              Link a manual handoff to an open or merged PR
  foreman knowledge export owner/repo [-o FILE]
                              Write the repository's learned knowledge to FILE or stdout
  foreman knowledge ingest FILE [--repo owner/repo [--rebind]] [--dry-run]
                              Add an export's events to this machine's knowledge log
  foreman knowledge list owner/repo
                              Show the repository's learnings, ranked, with their ids
  foreman knowledge retire|restore|pin|unpin owner/repo ID --reason TEXT
  foreman knowledge rewrite owner/repo ID --text TEXT --reason TEXT
                              Record a maintainer's decision about one learning
  foreman storage check       Test the configured workspace store (notion or obsidian) step by
                              step; exits non-zero on the first failure. Changes no real task
  foreman storage move        Copy this SQLite workspace into the configured store, verify the
                              copy, and only then switch to it. Run it on the execution host
  foreman issue add --title TITLE [--url URL] [--repo owner/repo] [--description-file FILE|-]
                    [--triage-file FILE] [--notes-file FILE] [--tag TAG]...
                              Save a local issue and print its stable ID. With --triage-file the
                              scope is confirmed and the issue is ready to delegate
  foreman issue triage ID --file FILE
                              Confirm the triage decisions of a local issue awaiting triage
  foreman issue list          List local issues
  foreman issue show ID       Show a local issue and its confirmed triage
  foreman issue export [ID] [--learnings] [-o FILE]
                              Write one local issue, or all local work, to a portable file.
                              --learnings adds curated repository learnings (all work only)
  foreman issue import FILE [--dry-run] [--on-conflict fail|skip|replace]
                              Restore work from an export, atomically. Conflicts are listed
                              first; the default stops before changing anything. No agent
                              starts and no tracker is touched
  foreman export markdown DIR Write every task as Markdown for Obsidian (one way)
  foreman -h, --help          Show this help
  foreman --version           Show the version

Dashboard launch overrides (this launch only; nothing is saved):
  -s, --source github|local|all
                      Show only this tracker's issues in INBOX and its tasks in
                      DELEGATED WORK, and auto mode starts only from them; all
                      shows both. Overrides default_source.
  -a, --auto          Turn auto mode on. Overrides the choice saved with the a key.
  --no-auto           Turn auto mode off. Overrides the choice saved with the a key.
  --mentions          Show items found only because they mention you.
                      Overrides mentions.
  --no-mentions       Hide those items. Overrides mentions.

Operation inputs:
  knowledge export:
    -o, --output FILE     Write to FILE instead of stdout
  knowledge ingest:
    --repo owner/repo     Store under this repository; it must match the
                          export unless --rebind is given
    --rebind              Store the export under a different --repo
    --dry-run             Print the resulting knowledge without saving it
  knowledge retire, restore, pin, unpin, rewrite:
    --reason TEXT         Why; required, short, with no links, paths, or secrets
    --text TEXT           The learning's new text (rewrite only)

Precedence:
  Source and mentions: launch flag, then config.yaml (default_source, mentions),
  then the built-in default (github; mention-only items shown).
  Auto mode: launch flag, then the choice saved with the a key in the dashboard.
  With no saved choice it is off. config.yaml has no auto on/off setting.
  The built-in defaults apply to keys missing from config.yaml. The shipped
  defaults/config.yaml that make setup installs sets some different values,
  such as mentions: false, models, and budgets.

Settings without launch flags:
  config.yaml: storage (notion, obsidian, or sqlite), refresh, repository filters, database and directories,
  agent commands and models, budgets, review policy, learning, notifications,
  cleanup, auto.agent, and auto.max_concurrent. Unknown keys are an error.
  routing.yaml: selector, profiles, and rules.

Press ? in the dashboard for its keys.
`

type UsageError struct{ msg string }

func (e UsageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return UsageError{fmt.Sprintf(format, args...)} }

func Parse(argv []string) (Command, error) {
	if len(argv) == 0 {
		return parseFlags(nil)
	}
	name, rest := argv[0], argv[1:]
	switch name {
	case "help", "-h", "--help":
		return Command{Name: Help}, nil
	case "version", "--version":
		if len(rest) > 0 {
			return Command{}, usagef("%s takes no arguments", name)
		}
		return Command{Name: Version}, nil
	case string(Run), string(Learn):
		return parseTaskCommand(Name(name), rest)
	case string(LinkPR):
		if len(rest) != 2 {
			return Command{}, usagef("link-pr needs one task and a GitHub pull request URL")
		}
		cmd, err := parseTaskCommand(LinkPR, rest[:1])
		if err != nil {
			return Command{}, err
		}
		id, ok := strings.CutPrefix(rest[1], "https://github.com/"+string(cmd.Repo)+"/pull/")
		if !ok {
			return Command{}, usagef("link-pr needs a pull request URL from %s", cmd.Repo)
		}
		cmd.PR, err = strconv.Atoi(id)
		if err != nil || cmd.PR <= 0 {
			return Command{}, usagef("link-pr needs a valid pull request number")
		}
		return cmd, nil
	case "knowledge":
		return parseKnowledge(rest)
	case "storage":
		if len(rest) != 1 || (rest[0] != "check" && rest[0] != "move") {
			return Command{}, usagef("storage needs check or move, and no other argument")
		}
		return Command{Name: Name("storage " + rest[0])}, nil
	case "issue":
		return parseIssue(rest)
	case "export":
		return parseExport(rest)
	}
	return parseFlags(argv)
}

func parseTaskCommand(verb Name, rest []string) (Command, error) {
	if len(rest) == 1 {
		repoPart, id, found := strings.Cut(rest[0], "#local:")
		if found {
			repo, err := task.ParseRepo(repoPart)
			if err != nil || !localIssueID.MatchString(id) {
				return Command{}, usagef("%s needs owner/repo#local:ID", verb)
			}
			return Command{Name: verb, Repo: repo, Source: task.Local, ExternalID: id}, nil
		}
	}
	repo, n, err := issueArg(string(verb), rest)
	if err == nil && repo == "" {
		err = usagef("%s needs owner/repo#N", verb)
	}
	return Command{Name: verb, Repo: repo, Issue: n}, err
}

// parseKnowledge reads `knowledge export REPO [-o FILE]` and `knowledge ingest FILE`
// with its flags. Flags may come before or after the positional argument.
func parseKnowledge(argv []string) (Command, error) {
	const verbs = "knowledge needs export, ingest, list, retire, restore, pin, unpin, or rewrite"
	if len(argv) == 0 {
		return Command{}, usagef(verbs)
	}
	switch argv[0] {
	case "list":
		if len(argv) != 2 {
			return Command{}, usagef("knowledge list needs one owner/repo")
		}
		repo, err := task.ParseRepo(argv[1])
		if err != nil {
			return Command{}, usagef("knowledge list: %v", err)
		}
		return Command{Name: KnowledgeList, Repo: repo}, nil
	case "retire", "restore", "pin", "unpin", "rewrite":
		return parseKnowledgeDecide(argv[0], argv[1:])
	case "export", "ingest":
	default:
		return Command{}, usagef(verbs)
	}
	verb, rest := argv[0], argv[1:]
	cmd := Command{Name: KnowledgeExport}
	if verb == "ingest" {
		cmd.Name = KnowledgeIngest
	}
	var positional []string
	value := func(i *int, flag string) (string, error) {
		*i++
		if *i >= len(rest) {
			return "", usagef("%s needs a value", flag)
		}
		return rest[*i], nil
	}
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		var err error
		switch {
		case verb == "export" && (arg == "-o" || arg == "--output"):
			cmd.File, err = value(&i, arg)
		case verb == "ingest" && arg == "--repo":
			var v string
			if v, err = value(&i, arg); err == nil {
				cmd.Repo, err = task.ParseRepo(v)
			}
		case verb == "ingest" && arg == "--rebind":
			cmd.Rebind = true
		case verb == "ingest" && arg == "--dry-run":
			cmd.DryRun = true
		case strings.HasPrefix(arg, "-") && arg != "-":
			err = usagef("knowledge %s: unknown flag %s", verb, arg)
		default:
			positional = append(positional, arg)
		}
		if err != nil {
			if _, ok := err.(UsageError); !ok {
				err = usagef("knowledge %s: %v", verb, err)
			}
			return Command{}, err
		}
	}
	if len(positional) != 1 {
		if verb == "export" {
			return Command{}, usagef("knowledge export needs one owner/repo")
		}
		return Command{}, usagef("knowledge ingest needs one file")
	}
	if verb == "export" {
		repo, err := task.ParseRepo(positional[0])
		if err != nil {
			return Command{}, usagef("knowledge export: %v", err)
		}
		cmd.Repo = repo
		return cmd, nil
	}
	if cmd.Rebind && cmd.Repo == "" {
		return Command{}, usagef("--rebind needs --repo")
	}
	cmd.File = positional[0]
	return cmd, nil
}

// parseKnowledgeDecide reads `knowledge VERB REPO ID --reason TEXT`, with --text
// for a rewrite.
func parseKnowledgeDecide(verb string, argv []string) (Command, error) {
	cmd := Command{Name: KnowledgeDecide, Decision: verb}
	var positional []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		var dst *string
		switch {
		case arg == "--reason":
			dst = &cmd.Reason
		case arg == "--text" && verb == "rewrite":
			dst = &cmd.Text
		case strings.HasPrefix(arg, "-") && arg != "-":
			return Command{}, usagef("knowledge %s: unknown flag %s", verb, arg)
		default:
			positional = append(positional, arg)
		}
		if dst == nil {
			continue
		}
		if *dst != "" {
			return Command{}, usagef("knowledge %s: %s may be set only once", verb, arg)
		}
		i++
		if i >= len(argv) {
			return Command{}, usagef("%s needs a value", arg)
		}
		*dst = argv[i]
	}
	if len(positional) != 2 {
		return Command{}, usagef("knowledge %s needs owner/repo and a learning id", verb)
	}
	repo, err := task.ParseRepo(positional[0])
	if err != nil {
		return Command{}, usagef("knowledge %s: %v", verb, err)
	}
	cmd.Repo, cmd.Learning = repo, positional[1]
	if strings.TrimSpace(cmd.Reason) == "" {
		return Command{}, usagef("knowledge %s needs --reason", verb)
	}
	if verb == "rewrite" && strings.TrimSpace(cmd.Text) == "" {
		return Command{}, usagef("knowledge rewrite needs --text")
	}
	return cmd, nil
}

// parseFlags reads the launch flags. -c opens the editor instead of the dashboard,
// so it takes no launch flag. Each flag records only what was typed; main resolves
// it against config.
func parseFlags(argv []string) (Command, error) {
	cmd := Command{Name: TUI}
	edit := false
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		var auto AutoMode
		var mentions MentionsMode
		switch arg {
		case "-s", "--source":
			i++
			if i >= len(argv) {
				return Command{}, usagef("%s needs github, local, or all", arg)
			}
			chosen := task.Source(argv[i])
			if err := config.ValidSource(chosen); err != nil {
				return Command{}, usagef("%v", err)
			}
			if cmd.Source != "" && cmd.Source != chosen {
				return Command{}, usagef("conflicting issue sources")
			}
			cmd.Source = chosen
			continue
		case "-a", "--auto":
			auto = AutoOn
		case "--no-auto":
			auto = AutoOff
		case "--mentions":
			mentions = MentionsOn
		case "--no-mentions":
			mentions = MentionsOff
		case "-c":
			edit = true
			continue
		default:
			if strings.HasPrefix(arg, "-") {
				return Command{}, usagef("unknown flag %s", arg)
			}
			return Command{}, usagef("unknown command %q", arg)
		}
		if auto != AutoSaved {
			if cmd.Auto != AutoSaved && cmd.Auto != auto {
				return Command{}, usagef("--auto and --no-auto cannot be used together")
			}
			cmd.Auto = auto
		}
		if mentions != MentionsConfig {
			if cmd.Mentions != MentionsConfig && cmd.Mentions != mentions {
				return Command{}, usagef("--mentions and --no-mentions cannot be used together")
			}
			cmd.Mentions = mentions
		}
	}
	if edit {
		if cmd.Auto != AutoSaved || cmd.Mentions != MentionsConfig || cmd.Source != "" {
			return Command{}, usagef("-c cannot be used with launch flags")
		}
		return Command{Name: Edit}, nil
	}
	return cmd, nil
}

func issueArg(name string, rest []string) (task.Repo, int, error) {
	if len(rest) != 1 {
		return "", 0, usagef("%s needs one issue number", name)
	}
	repoPart, numPart, qualified := strings.Cut(rest[0], "#")
	if !qualified {
		numPart = repoPart
	}
	var repo task.Repo
	if qualified && repoPart != "" {
		r, err := task.ParseRepo(repoPart)
		if err != nil {
			return "", 0, usagef("%s: %v", name, err)
		}
		repo = r
	}
	n, err := strconv.Atoi(numPart)
	if err != nil || n <= 0 {
		return "", 0, usagef("%s needs one issue number", name)
	}
	return repo, n, nil
}
