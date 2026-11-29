package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/localissues"
	"github.com/brymartinez/foreman/internal/portable"
	"github.com/brymartinez/foreman/internal/task"
)

// importedTask saves a local issue with imported work in repo that never started.
func (h *harness) importedTask(id, repo string, pr int, at time.Time) *task.Record {
	h.t.Helper()
	work := &portable.Work{Repo: repo, State: "open", Branch: "feat/x"}
	if pr > 0 {
		work.PR = &portable.PR{Number: pr, URL: "https://github.com/" + repo + "/pull/7"}
	}
	rec := portable.RecordFor(portable.Issue{ID: id, Title: "Add storage", Work: work}, at)
	h.saveTask(rec)
	return rec
}

func (h *harness) queueWithRepository(repo string) TaskEntry {
	h.t.Helper()
	es := h.entries()
	if len(es) != 1 {
		h.t.Fatalf("entries = %d", len(es))
	}
	h.mem.UserEdit(es[0].Ref, func(e *TaskEntry) { e.Repository, e.Queue = repo, true })
	return es[0]
}

func TestQueueingAnIdleImportedTaskDoesNotKeepItsOldRepository(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	rec := h.importedTask("L-0A1B2C3D", "o/old", 0, t0)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	h.queueWithRepository("o/new")
	queued := h.pull().Queued
	if len(queued) != 1 || queued[0].BlockedReason != "" {
		t.Fatalf("queued = %+v", queued)
	}
	if queued[0].Key.Repo != "o/new" {
		t.Fatalf("the start is bound to %q; the issue now names o/new", queued[0].Key.Repo)
	}
	if li, err := h.s.issueFor(queued[0].Key); err != nil || li.Repo != "o/new" {
		t.Fatalf("issue = %+v, %v", li, err)
	}
}

func TestQueueingAResetTaskIsHeldForTheDashboard(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	rec := h.importedTask("L-0A1B2C3D", "o/old", 7, t0)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	// No Repository value can make a queued start continue a reset task.
	for _, repo := range []string{"o/new", "o/old"} {
		h.queueWithRepository(repo)
		queued := h.pull().Queued
		if len(queued) != 1 || queued[0].Key != rec.Key {
			t.Fatalf("queued = %+v", queued)
		}
		if reason := queued[0].BlockedReason; !strings.Contains(reason, "o/old") || !strings.Contains(reason, "dashboard") || strings.Contains(reason, "set Repository") {
			t.Fatalf("reason = %q", reason)
		}
	}
}

func TestClearingTheSharedSourceURLClearsTheIssue(t *testing.T) {
	h := newHarness(t)
	ref := h.mem.UserCreate(TaskEntry{Name: "With a link", SourceURL: "https://example.com/1"})
	h.pull()
	id := h.entries()[0].ID
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.SourceURL = "" })
	h.pull()
	li, err := localissues.GetIn(h.s.DB, id)
	if err != nil || li.SourceURL != "" {
		t.Fatalf("source URL = %q, %v", li.SourceURL, err)
	}
}

// editsBeforeWrite runs a person's edit after the host decided to write and before
// the store applies the write.
type editsBeforeWrite struct {
	*Memory
	upsert, confirm func()
}

func (b *editsBeforeWrite) UpsertTask(ctx context.Context, p TaskPublish) (string, error) {
	if edit := b.upsert; edit != nil {
		b.upsert = nil
		edit()
	}
	return b.Memory.UpsertTask(ctx, p)
}

func (b *editsBeforeWrite) ConfirmScope(ctx context.Context, id, triage string, unchanged func(string) bool) (bool, error) {
	if edit := b.confirm; edit != nil {
		b.confirm = nil
		edit()
	}
	return b.Memory.ConfirmScope(ctx, id, triage, unchanged)
}

func TestAReplyTypedWhileTheQuestionIsBeingReplacedIsNotApplied(t *testing.T) {
	h := newHarness(t)
	backend := &editsBeforeWrite{Memory: h.mem}
	h.s.Backend = backend
	rec := twoQuestionTask()
	h.saveTask(rec)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	ref := h.entries()[0].Ref
	rec.Decisions[0].Answer, rec.Decisions[0].AnsweredAt = "A", t0
	h.saveTask(rec)
	backend.upsert = func() { h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "typed for the first question" }) }
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	if answers := h.pull().Answers; len(answers) != 0 {
		t.Fatalf("a reply to the earlier question was applied to the next: %+v", answers)
	}
}

func TestAScopeEditMadeDuringAHostConfirmationIsKept(t *testing.T) {
	h := newHarness(t)
	backend := &editsBeforeWrite{Memory: h.mem}
	h.s.Backend = backend
	h.issue("L-0A1B2C3D")
	key := localissues.Key("L-0A1B2C3D", "")
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	ref := h.entries()[0].Ref
	if err := h.s.saveTriage(key, "Scope from the host"); err != nil {
		t.Fatal(err)
	}
	backend.confirm = func() {
		h.mem.UserEdit(ref, func(e *TaskEntry) { e.ConfirmedTriage, e.ScopeConfirmed = "Newer scope from a person", true })
	}
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	if got := h.entries()[0].ConfirmedTriage; got != "Newer scope from a person" {
		t.Fatalf("the shared edit was overwritten: %q", got)
	}
	h.pull()
	if got, err := h.s.triage(key); err != nil || got != "Newer scope from a person" {
		t.Fatalf("host triage = %q, %v", got, err)
	}
}

// delegatedElsewhere seeds a local issue with idle imported work in one repository
// and a run in another.
func (h *harness) delegatedElsewhere() (idle, run *task.Record) {
	h.t.Helper()
	h.issue("L-0A1B2C3D")
	idle = h.importedTask("L-0A1B2C3D", "a/idle", 0, t0.Add(time.Hour))
	run = fullTask()
	run.Delegation.RunnerPID, run.Delegation.Launch = 0, nil
	h.saveTask(run)
	return idle, run
}

func TestEitherRecordOfOneIssuePublishesTheDelegatedOne(t *testing.T) {
	h := newHarness(t)
	idle, run := h.delegatedElsewhere()
	for _, key := range []task.Key{idle.Key, run.Key, localissues.Key("L-0A1B2C3D", "")} {
		if err := h.s.Publish(h.ctx, key); err != nil {
			t.Fatal(err)
		}
		es := h.entries()
		if len(es) != 1 || es[0].Record.Repo != "o/r" || es[0].Record.Status != string(task.NeedsDecision) {
			t.Fatalf("after publishing %+v: %+v", key, es[0].Record)
		}
	}
	h.pull()
	if h.mem.Writes != 1 {
		t.Fatalf("writes = %d: the two records took turns in the entry", h.mem.Writes)
	}
}

func TestMoveCopiesAnIssueThatHasRecordsInTwoRepositories(t *testing.T) {
	h := newHarness(t)
	h.delegatedElsewhere()
	var said []string
	m := h.mover()
	m.Report = func(format string, args ...any) { said = append(said, format) }
	res, err := m.Run(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Tasks != 1 || res.Issues != 0 {
		t.Fatalf("result = %+v", res)
	}
	if es := h.entries(); len(es) != 1 || es[0].Record.Repo != "o/r" {
		t.Fatalf("entries = %+v", es)
	}
	if !strings.Contains(strings.Join(said, "\n"), "stays in the local database") {
		t.Fatalf("the move did not name the record it left: %v", said)
	}
}

func TestAQueuedIssueStartsInTheRepositoryItNames(t *testing.T) {
	h := newHarness(t)
	h.mem.UserCreate(TaskEntry{Name: "New work", Description: "See https://github.com/o/other.", Repository: "o/named", Queue: true})
	queued := h.pull().Queued
	if len(queued) != 1 || queued[0].Key.Repo != "o/named" || queued[0].BlockedReason != "" {
		t.Fatalf("queued = %+v", queued)
	}
}

// halfWritten publishes an issue whose entry is created without the end of its
// description, and returns the issue and the entry's reference.
func (h *harness) halfWritten() (localissues.Issue, string) {
	h.t.Helper()
	li := localissues.Issue{ID: "L-0A1B2C3D", Title: "Add storage", Description: "first half and second half of a long description", Status: localissues.Open, CreatedAt: t0, UpdatedAt: t0}
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		h.t.Fatal(err)
	}
	h.mem.PartialOnWrite = h.mem.Writes + 1
	if err := h.s.Publish(h.ctx, localissues.Key(li.ID, "")); err == nil {
		h.t.Fatal("the dropped write must be reported")
	}
	h.mem.PartialOnWrite = 0
	return li, h.entries()[0].Ref
}

func (h *harness) hostTriage(text string) {
	h.t.Helper()
	if err := h.s.saveTriage(localissues.Key("L-0A1B2C3D", ""), text); err != nil {
		h.t.Fatal(err)
	}
}

func TestCompletingAHalfWrittenEntryKeepsWhatTheHostChangedMeanwhile(t *testing.T) {
	h := newHarness(t)
	h.hostTriage("the first scope")
	li, _ := h.halfWritten()
	li.Title, li.SourceURL, li.Description = "Renamed on the host", "https://example.com/1", "rewritten on the host"
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		t.Fatal(err)
	}
	h.hostTriage("the second scope")
	// Completes the entry, then copies the scope it still holds the old text of.
	for range 2 {
		h.pull()
		if err := h.s.Publish(h.ctx, localissues.Key(li.ID, "")); err != nil {
			t.Fatal(err)
		}
	}
	h.pull()
	got, err := localissues.GetIn(h.s.DB, li.ID)
	if err != nil || got.Title != li.Title || got.SourceURL != li.SourceURL || got.Description != li.Description {
		t.Fatalf("the host's issue became %+v, %v", got, err)
	}
	if scope, _ := h.s.triage(localissues.Key(li.ID, "")); scope != "the second scope" {
		t.Fatalf("the host's scope became %q", scope)
	}
	if e := h.entries()[0]; e.ConfirmedTriage != "the second scope" {
		t.Fatalf("the entry's scope is %q", e.ConfirmedTriage)
	}
}

func TestEditsTypedIntoAHalfWrittenEntryStillApply(t *testing.T) {
	for _, hostMoved := range []bool{false, true} {
		h := newHarness(t)
		li, ref := h.halfWritten()
		h.mem.UserEdit(ref, func(e *TaskEntry) {
			e.Name, e.ConfirmedTriage, e.ScopeConfirmed = "Renamed in the store", "typed in the store", true
		})
		if hostMoved {
			// A change to another field must not discard the store's edit.
			li.SourceURL = "https://example.com/1"
			if err := localissues.PutIn(h.s.DB, li); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.s.Publish(h.ctx, localissues.Key(li.ID, "")); err != nil {
			t.Fatal(err)
		}
		h.pull()
		got, err := localissues.GetIn(h.s.DB, li.ID)
		if err != nil || got.Title != "Renamed in the store" || got.SourceURL != li.SourceURL {
			t.Fatalf("host moved %v: issue = %+v, %v", hostMoved, got, err)
		}
		if scope, _ := h.s.triage(localissues.Key(li.ID, "")); scope != "typed in the store" {
			t.Fatalf("host moved %v: scope = %q", hostMoved, scope)
		}
		if e := h.entries()[0]; e.ConfirmedTriage != "typed in the store" {
			t.Fatalf("host moved %v: the typed scope was overwritten with %q", hostMoved, e.ConfirmedTriage)
		}
	}
}

// unlisted fails every listing while set.
type unlisted struct {
	*Memory
	err error
}

func (u *unlisted) ListTasks(ctx context.Context) ([]TaskEntry, error) {
	if u.err != nil {
		return nil, u.err
	}
	return u.Memory.ListTasks(ctx)
}

func TestAnEntryThatCannotBeReadBackStaysUnfinished(t *testing.T) {
	h := newHarness(t)
	li, _ := h.halfWritten()
	li.Title = "Renamed on the host"
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		t.Fatal(err)
	}
	backend := &unlisted{Memory: h.mem, err: errors.New("store is down")}
	h.s.Backend = backend
	key := localissues.Key(li.ID, "")
	if err := h.s.Publish(h.ctx, key); err == nil {
		t.Fatal("the failed read back was not reported")
	}
	if row, err := h.s.row("task", li.ID); err != nil || row.Digest != "" {
		t.Fatalf("row = %+v, %v", row, err)
	}
	backend.err = nil
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	h.pull()
	if got, _ := localissues.GetIn(h.s.DB, li.ID); got.Title != li.Title {
		t.Fatalf("title = %q", got.Title)
	}
}

// shortScope is a store whose scope field holds at most ten characters.
type shortScope struct{ *Memory }

func (s shortScope) UpsertTask(ctx context.Context, p TaskPublish) (string, error) {
	existing, err := s.TaskFields(ctx, p.Record.ID)
	if err != nil {
		return "", err
	}
	if (existing == nil || p.Reseed) && len(p.Create.ConfirmedTriage) > 10 {
		return "", fmt.Errorf("%w: shorten it", ErrScopeTooLong)
	}
	return s.Memory.UpsertTask(ctx, p)
}

func (s shortScope) ConfirmScope(ctx context.Context, id, triage string, unchanged func(string) bool) (bool, error) {
	if len(triage) > 10 {
		return false, fmt.Errorf("%w: shorten it", ErrScopeTooLong)
	}
	return s.Memory.ConfirmScope(ctx, id, triage, unchanged)
}

func TestScopeTooLongForTheStoreStillPublishesTheTask(t *testing.T) {
	h := newHarness(t)
	h.s.Backend = shortScope{h.mem}
	h.issue("L-0A1B2C3D")
	key := localissues.Key("L-0A1B2C3D", "")
	const long = "a scope much longer than the field"
	h.hostTriage(long)
	for _, title := range []string{"first", "second"} {
		rec := &task.Record{Key: localissues.Key("L-0A1B2C3D", "o/r"), Identifier: "L-0A1B2C3D", Kind: task.Issue, Title: title, State: task.Planning, Delegation: &task.Delegation{}}
		h.saveTask(rec)
		if err := h.s.Publish(h.ctx, key); err != nil {
			t.Fatalf("publish %s: %v", title, err)
		}
		if es := h.entries(); len(es) != 1 || es[0].Record == nil || es[0].Record.Title != title || es[0].ConfirmedTriage != "" || es[0].ScopeConfirmed {
			t.Fatalf("entries = %+v", es)
		}
		h.pull()
		if scope, _ := h.s.triage(key); scope != long {
			t.Fatalf("the host's scope became %q", scope)
		}
	}
	h.hostTriage("short")
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	if e := h.entries()[0]; e.ConfirmedTriage != "short" || !e.ScopeConfirmed {
		t.Fatalf("entry = %+v", e)
	}
}

func TestAMoveKeepsRefusingScopeTooLongForTheStore(t *testing.T) {
	h := newHarness(t)
	h.s.Backend, h.s.Reseed = shortScope{h.mem}, true
	h.issue("L-0A1B2C3D")
	h.hostTriage("a scope much longer than the field")
	if err := h.s.Publish(h.ctx, localissues.Key("L-0A1B2C3D", "")); !errors.Is(err, ErrScopeTooLong) {
		t.Fatalf("publish = %v", err)
	}
}
