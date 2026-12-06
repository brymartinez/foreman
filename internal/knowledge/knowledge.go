// Package knowledge keeps what foreman learned about each repository as an
// append-only log of events: evaluations of finished tasks, the learnings a prompt
// carried, how those tasks ended, and maintainers' decisions. Learnings, their
// text, and their rank are derived by folding the log; nothing is edited in place.
// A rendered knowledge.md per repository is written for people and tools and is
// never read back.
package knowledge

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type Kind string

const (
	Convention Kind = "convention"
	Fact       Kind = "fact"
	Practice   Kind = "practice"
)

// Scope separates guidance worth reusing from a detail of one task.
type Scope string

const (
	Reusable Scope = "reusable"
	OneOff   Scope = "one_off"
)

// Source says who backs a learning: a maintainer's recorded decision or comment, or
// only the agent's observation of the work.
type Source string

const (
	Maintainer Source = "maintainer"
	Observed   Source = "observed"
)

// Status is where a learning's rank puts it. It is derived, never stored.
type Status string

const (
	// Active learnings rank at or above the floor, or are pinned; prompts use them.
	Active Status = "active"
	// Candidate learnings rank below the floor.
	Candidate Status = "candidate"
	// Retired learnings were retired by a maintainer and are not ranked.
	Retired Status = "retired"
)

// Revision actions an evaluation can ask for.
const (
	Revise = "revise"
	Retire = "retire"
)

// Proposal is one learning an evaluation suggests. Supports names existing learnings
// it reinforces.
type Proposal struct {
	Kind     Kind     `json:"kind"`
	Text     string   `json:"text"`
	Scope    Scope    `json:"scope"`
	Why      string   `json:"why,omitempty"`
	Source   Source   `json:"source"`
	Supports []string `json:"supports,omitempty"`
	// Cites names the decisions (D1) and PR comments (C1) behind a maintainer source.
	Cites []string `json:"cites,omitempty"`
}

// Revision asks to rewrite or retire an existing learning.
type Revision struct {
	ID     string   `json:"id"`
	Action string   `json:"action"`
	Text   string   `json:"text,omitempty"`
	Reason string   `json:"reason"`
	Source Source   `json:"source"`
	Cites  []string `json:"cites,omitempty"`
}

// Evaluation is one judgment of one task. TaskAt is when the task's work started;
// it orders observations from different tasks and dates their support.
type Evaluation struct {
	Task        string     `json:"task"`
	TaskAt      time.Time  `json:"task_at"`
	At          time.Time  `json:"at"`
	Agent       string     `json:"agent,omitempty"`
	Fingerprint string     `json:"fingerprint"`
	Assessment  string     `json:"assessment"`
	Signals     []string   `json:"signals,omitempty"`
	Proposals   []Proposal `json:"proposals,omitempty"`
	Revisions   []Revision `json:"revisions,omitempty"`
	// MaintainerRefs are the ids of the task's answered decisions (D1...) and human PR
	// comments (C1...). A maintainer source counts only when it cites some of them
	// and nothing else.
	MaintainerRefs []string `json:"maintainer_refs,omitempty"`
	// Dropped lists rejected proposals and revisions by position and reason, never
	// their text.
	Dropped []string `json:"dropped,omitempty"`
}

// Evidence is one task's support of a learning, from that task's newest evaluation.
type Evidence struct {
	Task   string
	At     time.Time
	Source Source
	Note   string
	Cites  []string
}

// Learning is one piece of guidance as the fold derives it.
type Learning struct {
	ID       string
	Kind     Kind
	Text     string
	Status   Status
	Score    float64
	Pinned   bool
	Evidence []Evidence
}

// Tasks counts the distinct tasks behind a learning.
func (l Learning) Tasks() int {
	seen := map[string]bool{}
	for _, e := range l.Evidence {
		seen[e.Task] = true
	}
	return len(seen)
}

// ErrLocked means another process is evaluating the same repository.
var ErrLocked = errors.New("knowledge: repository is locked by another evaluation")

var (
	repoPart = regexp.MustCompile(`^[\w.-]+$`)
	taskID   = regexp.MustCompile(`^[\w.-]+$`)
)

func validName(s string, pattern *regexp.Regexp) bool {
	return pattern.MatchString(s) && s != "." && s != ".."
}

func validKind(k Kind) bool { return k == Convention || k == Fact || k == Practice }

func validSource(s Source) bool { return s == Maintainer || s == Observed }

func errTask(id string) error { return fmt.Errorf("knowledge: invalid task id %q", id) }

// ValidRepo reports whether repo is an owner/repo name the store accepts.
func ValidRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && validName(owner, repoPart) && validName(name, repoPart)
}

func checkRepo(repo string) error {
	if !ValidRepo(repo) {
		return fmt.Errorf("knowledge: invalid repository %q", repo)
	}
	return nil
}

func normalize(text string) string {
	return strings.TrimRight(strings.ToLower(strings.Join(strings.Fields(text), " ")), ".")
}
