package knowledge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// EventType names what an event records.
type EventType string

const (
	// Evaluated is one evaluator turn over a finished task.
	Evaluated EventType = "evaluated"
	// Used is the learnings one prompt of a task carried.
	Used EventType = "used"
	// Ended is how a task that used learnings ended.
	Ended EventType = "outcome"
	// Decided is a maintainer's retire, restore, pin, unpin, or rewrite.
	Decided      EventType = "maintainer"
	MergedLesson EventType = "merged_pr_lesson"
)

// Result is how a task ended, for the learnings its prompts carried.
type Result string

const (
	Clean    Result = "clean"
	FixLimit Result = "fix_limit"
	Stopped  Result = "stopped"
)

// Maintainer actions.
const (
	ActRetire  = "retire"
	ActRestore = "restore"
	ActPin     = "pin"
	ActUnpin   = "unpin"
	ActRewrite = "rewrite"
)

// Use names the learnings a task's prompt carried.
type Use struct {
	Task      string   `json:"task"`
	Learnings []string `json:"learnings"`
}

// Outcome is how a task ended.
type Outcome struct {
	Task   string `json:"task"`
	Result Result `json:"result"`
}

// Action is one maintainer decision about a learning.
type Action struct {
	Learning string `json:"learning"`
	Action   string `json:"action"`
	// Text is a rewrite's new text.
	Text   string `json:"text,omitempty"`
	Reason string `json:"reason"`
}

type MergeLesson struct {
	Repository    string `json:"repository"`
	PR            int    `json:"pr"`
	URL           string `json:"url"`
	ManualHandoff bool   `json:"manual_handoff,omitempty"`
	WentWell      string `json:"went_well"`
	WentWrong     string `json:"went_wrong"`
	Feedback      string `json:"feedback,omitempty"`
}

// Event is one entry in the repository log. Merge lessons use the PR identity.
// Other event IDs identify the canonical event content.
type Event struct {
	Merge      *MergeLesson `json:"merge_lesson,omitempty"`
	ID         string       `json:"id"`
	Type       EventType    `json:"type"`
	At         time.Time    `json:"at"`
	Evaluation *Evaluation  `json:"evaluation,omitempty"`
	Use        *Use         `json:"use,omitempty"`
	Outcome    *Outcome     `json:"outcome,omitempty"`
	Action     *Action      `json:"action,omitempty"`
}

// Task is the task an event concerns, or empty for a maintainer action.
func (e Event) Task() string {
	switch {
	case e.Evaluation != nil:
		return e.Evaluation.Task
	case e.Use != nil:
		return e.Use.Task
	case e.Outcome != nil:
		return e.Outcome.Task
	}
	return ""
}

// NewMergeLesson records the first lesson captured for an immutable GitHub PR.
func NewMergeLesson(repo string, pr int, mergedAt time.Time, manual bool, well, wrong, feedback string) Event {
	return seal(Event{Type: MergedLesson, At: mergedAt, Merge: &MergeLesson{
		Repository: repo, PR: pr, URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr),
		ManualHandoff: manual, WentWell: Redact(well), WentWrong: Redact(wrong), Feedback: Redact(feedback),
	}})
}

// NewEvaluated records an evaluation, dated when the evaluation ran.
func NewEvaluated(ev Evaluation) Event {
	return seal(Event{Type: Evaluated, At: ev.At, Evaluation: &ev})
}

// NewUsed records the learnings a task's prompt carried.
func NewUsed(task string, learnings []string, at time.Time) Event {
	return seal(Event{Type: Used, At: at, Use: &Use{Task: task, Learnings: learnings}})
}

// NewOutcome records how a task ended.
func NewOutcome(task string, result Result, at time.Time) Event {
	return seal(Event{Type: Ended, At: at, Outcome: &Outcome{Task: task, Result: result}})
}

// NewDecided records a maintainer's decision.
func NewDecided(a Action, at time.Time) Event {
	return seal(Event{Type: Decided, At: at, Action: &a})
}

// seal puts every time in UTC and sets the ID from the canonical encoding.
func seal(e Event) Event {
	e.At = e.At.UTC()
	if e.Evaluation != nil {
		ev := *e.Evaluation
		ev.At, ev.TaskAt = ev.At.UTC(), ev.TaskAt.UTC()
		e.Evaluation = &ev
	}
	e.ID = eventID(e)
	return e
}

func eventID(e Event) string {
	if e.Type == MergedLesson && e.Merge != nil {
		key := "merged-pr:" + strings.ToLower(e.Merge.Repository) + "#" + strconv.Itoa(e.Merge.PR)
		sum := sha256.Sum256([]byte(key))
		return hex.EncodeToString(sum[:12])
	}
	e.ID = ""
	raw, err := json.Marshal(e)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// LearningID names the learning a text first proposed. It hashes the normalized
// text alone, so the same proposal from two hosts is one learning and an ingest
// under another repository keeps every reference.
func LearningID(text string) string {
	sum := sha256.Sum256([]byte(normalize(text)))
	return "L" + hex.EncodeToString(sum[:5])
}

// Validate checks an event the way the learner could have written it: a known
// type with its payload, fields the store accepts, text fit for knowledge.md, and
// an ID that matches the content.
func (e Event) Validate() error {
	set := 0
	for _, ok := range []bool{e.Evaluation != nil, e.Use != nil, e.Outcome != nil, e.Action != nil, e.Merge != nil} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return errors.New("an event needs exactly one payload")
	}
	if e.At.IsZero() {
		return errors.New("the event has no time")
	}
	switch e.Type {
	case Evaluated:
		if e.Evaluation == nil {
			return errors.New("an evaluated event needs an evaluation")
		}
		if err := validEvaluation(*e.Evaluation); err != nil {
			return err
		}
	case Used:
		if e.Use == nil || !validName(e.Use.Task, taskID) {
			return errors.New("a used event needs a valid task")
		}
		for _, id := range e.Use.Learnings {
			if !validName(id, taskID) {
				return fmt.Errorf("invalid learning id %q", id)
			}
		}
	case Ended:
		if e.Outcome == nil || !validName(e.Outcome.Task, taskID) {
			return errors.New("an outcome event needs a valid task")
		}
		if r := e.Outcome.Result; r != Clean && r != FixLimit && r != Stopped {
			return fmt.Errorf("unknown outcome %q", r)
		}
	case MergedLesson:
		m := e.Merge
		if m == nil || !ValidRepo(m.Repository) || m.PR <= 0 ||
			m.URL != fmt.Sprintf("https://github.com/%s/pull/%d", m.Repository, m.PR) {
			return errors.New("a merge lesson needs a GitHub pull request")
		}
		if m.WentWell == "" || m.WentWrong == "" || Redact(m.WentWell) != m.WentWell ||
			Redact(m.WentWrong) != m.WentWrong || Redact(m.Feedback) != m.Feedback {
			return errors.New("a merge lesson needs short redacted evidence")
		}
	case Decided:
		if err := validAction(e.Action); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown event type %q", e.Type)
	}
	if e.ID != eventID(e) {
		return errors.New("the event id does not match its content")
	}
	return nil
}

func validEvaluation(ev Evaluation) error {
	if !validName(ev.Task, taskID) {
		return fmt.Errorf("invalid task id %q", ev.Task)
	}
	for j, p := range ev.Proposals {
		if !validKind(p.Kind) || (p.Scope != Reusable && p.Scope != OneOff) || !validSource(p.Source) {
			return fmt.Errorf("proposal %d has an unknown kind, scope, or source", j+1)
		}
		if text, err := Sanitize(p.Text); err != nil || text != p.Text {
			return fmt.Errorf("proposal %d: text is not fit for knowledge.md", j+1)
		}
	}
	for j, r := range ev.Revisions {
		if (r.Action != Revise && r.Action != Retire) || !validSource(r.Source) || !validName(r.ID, taskID) {
			return fmt.Errorf("revision %d has an unknown learning, action, or source", j+1)
		}
		if r.Action == Revise {
			if text, err := Sanitize(r.Text); err != nil || text != r.Text {
				return fmt.Errorf("revision %d: text is not fit for knowledge.md", j+1)
			}
		}
	}
	return nil
}

func validAction(a *Action) error {
	if a == nil || !validName(a.Learning, taskID) {
		return errors.New("a maintainer event needs a valid learning id")
	}
	switch a.Action {
	case ActRetire, ActRestore, ActPin, ActUnpin:
		if a.Text != "" {
			return fmt.Errorf("a %s carries no text", a.Action)
		}
	case ActRewrite:
		if text, err := Sanitize(a.Text); err != nil || text != a.Text {
			return errors.New("the rewrite's text is not fit for knowledge.md")
		}
	default:
		return fmt.Errorf("unknown maintainer action %q", a.Action)
	}
	if strings.TrimSpace(a.Reason) == "" || Redact(a.Reason) != a.Reason {
		return errors.New("a maintainer event needs a short reason with no links, paths, or secrets")
	}
	return nil
}

// Line encodes e as one line of JSON, without the newline.
func (e Event) Line() (string, error) {
	raw, err := json.Marshal(e)
	return string(raw), err
}

// ParseEvent reads one line written by Line and validates it.
func ParseEvent(line string) (Event, error) {
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	var e Event
	if err := dec.Decode(&e); err != nil {
		return Event{}, fmt.Errorf("invalid event: %w", err)
	}
	if dec.More() {
		return Event{}, errors.New("invalid event: more than one value on the line")
	}
	if err := e.Validate(); err != nil {
		return Event{}, fmt.Errorf("invalid event %s: %w", e.ID, err)
	}
	return e, nil
}

// EncodeLog writes events as lines, each ending in a newline, after a leading
// newline. The leading newline keeps a batch appended after one that was cut
// short from joining its first line to the cut line.
func EncodeLog(events []Event) (string, error) {
	var b bytes.Buffer
	b.WriteByte('\n')
	for _, e := range events {
		line, err := e.Line()
		if err != nil {
			return "", err
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// ReadLog reads every event line of text written by EncodeLog, in any number of
// batches. A line that does not parse is counted in bad and skipped: an append that
// was cut short, or an edit someone made, costs only its own lines.
func ReadLog(text string) (events []Event, bad int) {
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		e, err := ParseEvent(strings.TrimSpace(line))
		if err != nil {
			bad++
			continue
		}
		events = append(events, e)
	}
	return events, bad
}
