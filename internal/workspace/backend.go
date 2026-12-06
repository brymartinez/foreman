package workspace

import (
	"context"
	"errors"
	"time"

	"github.com/brymartinez/foreman/internal/knowledge"
)

// ErrScopeUnreadable is ConfirmScope's refusal of an entry whose confirmed scope it
// cannot tell from the rest of the user's text. The rest of the entry still takes
// publishes.
var ErrScopeUnreadable = errors.New("the entry's confirmed scope cannot be read")

// ErrScopeTooLong is a store's refusal of confirmed scope longer than its field
// holds. Cut short, the prefix would read back as an edit.
var ErrScopeTooLong = errors.New("the confirmed triage is too long for the store")

// TaskEntry is one task as the store holds it: the user's fields, the
// Foreman-owned fields it last published, and the parsed payload.
type TaskEntry struct {
	// Ref locates the entry in the store: a Notion page ID or a note path.
	Ref string
	// ID is the Foreman ID, empty for an entry a user just created.
	ID        string
	CreatedAt time.Time
	// EditedAt is when the store last saw any edit, Foreman's included.
	EditedAt time.Time

	// User-owned fields.
	Name            string
	Repository      string
	SourceURL       string
	Tags            []string
	Description     string
	ConfirmedTriage string
	ScopeConfirmed  bool
	Queue           bool
	Answer          string
	ReplyCode       string // the code published with the visible question

	// Record is the parsed payload, nil when the entry has none yet. ParseErr says
	// why a present payload was not accepted.
	Record   *Record
	ParseErr error
}

// TaskPublish is what Foreman writes for a task. Create seeds the user-owned
// fields only when the entry does not exist yet; an existing entry's user fields
// are never touched.
type TaskPublish struct {
	Record    Record
	ReplyCode string
	// Reason is why a queued task could not start, shown in the Foreman section.
	Reason string
	// Create holds the user fields to seed a new entry with.
	Create TaskSeed
	// Resume says an earlier publish created the entry and failed before it finished
	// writing it, so a description that is only the start of Create.Description is
	// completed.
	Resume bool
	// Reseed copies the host's confirmed triage and scope flag.
	Reseed bool
	// Move rewrites the task fields copied by an earlier attempt at cutover.
	Move bool
	// ClearAnswer empties an existing entry's answer in the same write that shows
	// the new question, so no reply to the old question survives into the new one.
	ClearAnswer bool
}

// TaskSeed is the user-owned content of a new entry.
type TaskSeed struct {
	Name, Repository, SourceURL, Description, ConfirmedTriage string
	Tags                                                      []string
	ScopeConfirmed                                            bool
}

// KnowledgeEntry is one repository's knowledge log as the store holds it.
type KnowledgeEntry struct {
	Repo     string
	Ref      string
	EditedAt time.Time
	// Events are the log's lines that parse, in the order the log holds them.
	Events []knowledge.Event
	// Bad counts the log's lines that do not parse. They are skipped, never
	// rewritten: an append cut short, or someone's edit, costs only those lines.
	Bad int
	// Legacy reports knowledge written in an earlier format. The next publish
	// replaces it with the log.
	Legacy bool
}

// KnowledgePublish is what Foreman writes for one repository: the rendered guidance,
// which replaces the guidance shown before, and the events the store's log lacks,
// which are appended after what it holds.
type KnowledgePublish struct {
	Repo     string
	Guidance string
	Active   int
	Append   []knowledge.Event
}

// Duplicate is a Foreman ID that more than one entry holds. Refs are oldest first.
type Duplicate struct {
	ID   string
	Refs []string
}

// Step is one reported step of a connectivity check.
type Step struct {
	Name string
	Err  error
}

// Backend is the store-neutral workspace store. Notion and Obsidian implement it.
type Backend interface {
	// Ensure creates whatever the store needs (databases, folders) and adds
	// missing fields. It never removes anything. It is safe to repeat.
	Ensure(ctx context.Context) error
	// Check runs the connectivity check, reports each step through report, and
	// stops at the first failure. It changes no real task.
	Check(ctx context.Context, report func(Step)) error

	ListTasks(ctx context.Context) ([]TaskEntry, error)
	// TaskFields looks up the current user fields by Foreman ID without requiring the task payload.
	TaskFields(ctx context.Context, id string) (*TaskEntry, error)
	// CodedAnswers reports whether submitted answers carry the visible question's reply code.
	CodedAnswers() bool
	// UpsertTask finds the entry by Foreman ID and creates or updates it.
	UpsertTask(ctx context.Context, p TaskPublish) (ref string, err error)
	// ConfirmScope writes confirmed scope to an existing entry, only while unchanged
	// accepts the scope the entry holds at the time of the write. Empty triage clears
	// the scope and unticks the checkbox. It reports whether it wrote.
	ConfirmScope(ctx context.Context, id, triage string, unchanged func(current string) bool) (bool, error)
	// AssignID writes the Foreman ID of an entry a user created.
	AssignID(ctx context.Context, ref, id string) error
	ClearQueue(ctx context.Context, ref string) error
	ClearAnswer(ctx context.Context, ref string) error
	// Duplicates lists Foreman IDs held by more than one entry.
	Duplicates(ctx context.Context) ([]Duplicate, error)
	// Trash moves an entry out of use. It is how duplicates and the check's test
	// entry go.
	Trash(ctx context.Context, ref string) error

	ListKnowledge(ctx context.Context) ([]KnowledgeEntry, error)
	// AppendKnowledge creates the repository's entry if it has none, replaces its
	// guidance, and appends p.Append to its log. It never rewrites or removes a log
	// line already there.
	AppendKnowledge(ctx context.Context, p KnowledgePublish) error
}
