package workspace

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/db"
	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/localissues"
	"github.com/brymartinez/foreman/internal/store"
	"github.com/brymartinez/foreman/internal/task"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Minute)
	return c.t
}

type harness struct {
	t    *testing.T
	s    *Sync
	mem  *Memory
	ctx  context.Context
	know knowledge.SQLStore
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	d, err := db.Open(t.TempDir() + "/foreman.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	c := &clock{t: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	mem := &Memory{Now: c.now}
	know := knowledge.SQLStore{DB: d}
	s := &Sync{DB: d, Backend: mem, Tasks: store.SQLite{DB: d}, Issues: localissues.Store{DB: d}, Knowledge: know, Now: c.now, LockWait: 5 * time.Second}
	return &harness{t: t, s: s, mem: mem, ctx: context.Background(), know: know}
}

func (h *harness) saveTask(rec *task.Record) {
	h.t.Helper()
	if err := h.s.Tasks.Save(h.ctx, rec); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) issue(id string) {
	h.t.Helper()
	li := localissues.Issue{ID: id, Title: "Add storage", Description: "desc", Status: localissues.Open, CreatedAt: t0, UpdatedAt: t0}
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) entries() []TaskEntry {
	h.t.Helper()
	es, err := h.mem.ListTasks(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	return es
}

func (h *harness) pull() app.WorkspacePull {
	h.t.Helper()
	p, err := h.s.Pull(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func TestPublishSkipsAWriteWhenTheRecordIsUnchanged(t *testing.T) {
	h := newHarness(t)
	rec := fullTask()
	h.saveTask(rec)
	for range 3 {
		if err := h.s.Publish(h.ctx, rec.Key); err != nil {
			t.Fatal(err)
		}
	}
	if h.mem.Writes != 1 {
		t.Fatalf("writes = %d, want 1", h.mem.Writes)
	}
	rec.State = task.Implementing
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	if h.mem.Writes != 2 {
		t.Fatalf("writes = %d after a status change, want 2", h.mem.Writes)
	}
	es := h.entries()
	if len(es) != 1 || es[0].Record == nil || es[0].Record.Status != "IMPLEMENTING" {
		t.Fatalf("entries = %+v", es)
	}
}

func TestPublishNeedsOnlySavedStateAndNoAgent(t *testing.T) {
	// Sync has no agent, runner, or network dependency: this builds one from the
	// database and a backend alone and publishes a task that has every host-local field.
	h := newHarness(t)
	rec := fullTask()
	h.saveTask(rec)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	raw, _ := h.entries()[0].Record.Encode()
	if strings.Contains(string(raw), "SECRET") {
		t.Fatal("a host-local value reached the store")
	}
}

func TestAFailedPublishLeavesTheDigestAndTheNextRefreshRetries(t *testing.T) {
	h := newHarness(t)
	rec := fullTask()
	h.saveTask(rec)
	h.mem.Fail = errors.New("store is down")
	if err := h.s.Publish(h.ctx, rec.Key); err == nil {
		t.Fatal("must report the failure")
	}
	row, _ := h.s.row("task", ForemanID(rec.Key))
	if row.Digest != "" {
		t.Fatal("a failed publish must not record a digest")
	}
	got, _ := h.s.Tasks.Get(h.ctx, rec.Key)
	if got == nil || got.State != rec.State {
		t.Fatal("a failed publish must not change the task")
	}
	h.mem.Fail = nil
	h.pull() // the refresh republishes stale tasks
	if es := h.entries(); len(es) != 1 || es[0].Record == nil {
		t.Fatalf("the retry did not publish: %+v", es)
	}
}

func TestPublishedEntryShowsNeedsDecisionAndTheOldestQuestion(t *testing.T) {
	h := newHarness(t)
	rec := fullTask()
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	e := h.entries()[0]
	if e.Record.StatusLabel() != "Needs decision" || e.Record.QuestionText() != "Second?" {
		t.Fatalf("status %q question %q", e.Record.StatusLabel(), e.Record.QuestionText())
	}
}

func TestBlockedPublishShowsTheReasonAndChangesTheDigest(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	key := localissues.Key("L-0A1B2C3D", "")
	h.s.Publish(h.ctx, key)
	w := h.mem.Writes
	h.s.Blocked(h.ctx, key, "no confirmed triage")
	h.s.Blocked(h.ctx, key, "no confirmed triage")
	if h.mem.Writes != w+1 {
		t.Fatalf("writes = %d, want one more than %d", h.mem.Writes, w)
	}
}

func TestPullGivesAUserCreatedEntryANewIDAndAnInboxIssue(t *testing.T) {
	h := newHarness(t)
	ref := h.mem.UserCreate(TaskEntry{Name: "From my phone", Description: "do it", Repository: "o/r", Tags: []string{"x"}})
	h.pull()
	es := h.entries()
	if len(es) != 1 || !localissues.IDPattern.MatchString(es[0].ID) {
		t.Fatalf("entries = %+v", es)
	}
	li, err := localissues.GetIn(h.s.DB, es[0].ID)
	if err != nil || li.Title != "From my phone" || li.Description != "do it" || li.Repo != "o/r" || li.Status != localissues.Open {
		t.Fatalf("issue = %+v, %v", li, err)
	}
	if es[0].Ref != ref {
		t.Fatal("the entry must be kept, not replaced")
	}
	h.pull()
	if issues, _ := h.s.Issues.List(h.ctx); len(issues) != 1 {
		t.Fatalf("a second refresh made %d issues", len(issues))
	}
}

func TestPullSavesConfirmedTriageOnlyWhileScopeIsConfirmed(t *testing.T) {
	h := newHarness(t)
	ref := h.mem.UserCreate(TaskEntry{Name: "Task", ConfirmedTriage: "first scope"})
	h.pull()
	id := h.entries()[0].ID
	key := localissues.Key(id, "")
	if got, _ := h.s.triage(key); got != "" {
		t.Fatalf("triage saved without the box ticked: %q", got)
	}
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.ScopeConfirmed = true })
	h.pull()
	if got, _ := h.s.triage(key); got != "first scope" {
		t.Fatalf("triage = %q", got)
	}
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.ConfirmedTriage = "second scope" })
	h.pull()
	if got, _ := h.s.triage(key); got != "second scope" {
		t.Fatalf("a later edit must replace the scope: %q", got)
	}
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.ScopeConfirmed = false })
	h.pull()
	if got, _ := h.s.triage(key); got != "second scope" {
		t.Fatalf("unticking must not remove confirmed scope: %q", got)
	}
}

func TestPullReturnsAnAnswerOnceAndNeverOneTypedBeforeTheQuestion(t *testing.T) {
	h := newHarness(t)
	rec := fullTask()
	rec.Decisions = rec.Decisions[:1] // nothing pending yet
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	ref := h.entries()[0].Ref
	// An answer typed while no question is waiting is stale once one appears, even
	// if someone edits the entry afterwards.
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "old" })
	rec = fullTask()
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Tags = []string{"unrelated edit"} })
	if p := h.pull(); len(p.Answers) != 0 {
		t.Fatalf("a stale answer was returned: %+v", p.Answers)
	}
	if h.entries()[0].Answer != "" {
		t.Fatal("publishing a new question must clear an answer typed before it")
	}
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "B" })
	p := h.pull()
	if len(p.Answers) != 1 || p.Answers[0].Text != "B" || p.Answers[0].Key != rec.Key {
		t.Fatalf("answers = %+v", p.Answers)
	}
	if err := h.s.Ack(h.ctx, app.WorkspaceAck{Key: rec.Key, Kind: app.AckAnswer, Token: p.Answers[0].Token, Question: p.Answers[0].Question}); err != nil {
		t.Fatal(err)
	}
	if h.entries()[0].Answer != "" {
		t.Fatal("the answer was not cleared")
	}
	// The clear is lost (the field comes back): the answer must not apply again.
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "B" })
	if p := h.pull(); len(p.Answers) != 0 {
		t.Fatalf("an applied answer came back: %+v", p.Answers)
	}
	if h.entries()[0].Answer != "" {
		t.Fatal("the leftover answer was not cleared")
	}
}

func twoQuestionTask() *task.Record {
	rec := fullTask()
	at := rec.Decisions[1].AskedAt
	rec.Decisions = []task.Decision{
		{AskedAt: at, Question: rec.Decisions[1].Question},
		{AskedAt: at, Question: task.Question{Issue: "Other?", Options: []task.Option{{Label: "A"}, {Label: "B"}}}},
	}
	return rec
}

func TestTwoQuestionsFromOneTurnTakeTheSameAnswerTextAndAckKeepsTheNextAnswer(t *testing.T) {
	h := newHarness(t)
	rec := twoQuestionTask()
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	ref := h.entries()[0].Ref
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "A" })
	p := h.pull()
	if len(p.Answers) != 1 {
		t.Fatalf("answers = %+v", p.Answers)
	}
	first := p.Answers[0]
	// Production order: Respond records the answer and publishes the next question,
	// then the app acks. The person answers the new question in between.
	rec.Decisions[0].Answer = "A"
	h.saveTask(rec)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	if h.entries()[0].Answer != "" {
		t.Fatal("publishing the next question must clear the old answer")
	}
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "A" })
	if err := h.s.Ack(h.ctx, app.WorkspaceAck{Key: rec.Key, Kind: app.AckAnswer, Token: first.Token, Question: first.Question}); err != nil {
		t.Fatal(err)
	}
	if h.entries()[0].Answer != "A" {
		t.Fatal("the ack of the first answer erased the answer to the second question")
	}
	p = h.pull()
	if len(p.Answers) != 1 || p.Answers[0].Token == first.Token || p.Answers[0].Question == first.Question {
		t.Fatalf("the second question's answer must be its own: %+v", p.Answers)
	}
}

func TestAnAnswerFromASnapshotOlderThanTheQuestionIsNotApplied(t *testing.T) {
	h := newHarness(t)
	rec := twoQuestionTask()
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	ref := h.entries()[0].Ref
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "A" })
	snapshot := h.entries()[0] // taken by a refresh that has not read the task yet
	// Meanwhile another process answers the first question and publishes the second.
	rec.Decisions[0].Answer = "A"
	h.saveTask(rec)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	if got := h.s.pendingAnswer(h.ctx, snapshot, ForemanID(rec.Key), rec.Key); got != nil {
		t.Fatalf("the old snapshot's answer was handed to the new question: %+v", got)
	}
}

func TestAnAnswerTypedAfterAQuestionPublishedUnderTheEarlierKeyFormatIsStillApplied(t *testing.T) {
	h := newHarness(t)
	rec := fullTask()
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	// The earlier revision stored this question under its own key format.
	if _, err := h.s.DB.Exec(`UPDATE workspace_entries SET question = ?`, legacyQuestionKey(rec)); err != nil {
		t.Fatal(err)
	}
	ref := h.entries()[0].Ref
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "B" })
	// A publish forced by an unrelated change must not treat the answer as stale.
	rec.LastOutcome = &task.Outcome{Status: "BLOCKED", Summary: "still waiting", At: t0}
	h.saveTask(rec)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	if h.entries()[0].Answer != "B" {
		t.Fatal("a publish after the upgrade cleared a valid answer")
	}
	if p := h.pull(); len(p.Answers) != 1 || p.Answers[0].Text != "B" {
		t.Fatalf("answers = %+v", p.Answers)
	}
}

func TestAnAnswerInTheStoreIsNotTrustedWhenTheRowCannotSayWhichQuestionWasPublished(t *testing.T) {
	// An earlier revision stored an empty key both for "no question yet" and for
	// rows it never tracked, so an answer next to one may belong to no question.
	h := newHarness(t)
	rec := fullTask()
	rec.Decisions = rec.Decisions[:1] // nothing pending
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	if _, err := h.s.DB.Exec(`UPDATE workspace_entries SET question = ''`); err != nil {
		t.Fatal(err)
	}
	ref := h.entries()[0].Ref
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Answer = "typed for nothing" })
	// The runner saves its first question before the next successful publish.
	rec = fullTask()
	h.saveTask(rec)
	if p := h.pull(); len(p.Answers) != 0 {
		t.Fatalf("an old answer was bound to the new question: %+v", p.Answers)
	}
	if h.entries()[0].Answer != "" {
		t.Fatal("the stale answer was not cleared")
	}
}

func TestPullDoesNotUndoTriageOrIssueEditsMadeOnTheHost(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	if _, err := h.s.DB.Exec(`INSERT INTO triage (id, decisions, confirmed_at) VALUES ('local/l-0a1b2c3d', 'Scope A', 'x')`); err != nil {
		t.Fatal(err)
	}
	if err := h.s.Publish(h.ctx, localissues.Key("L-0A1B2C3D", "")); err != nil {
		t.Fatal(err)
	}
	h.pull() // the store still holds scope A and the old issue fields
	// `foreman issue triage` and a replacing import change the host, and publish.
	if err := h.s.saveTriage(localissues.Key("L-0A1B2C3D", ""), "Scope B"); err != nil {
		t.Fatal(err)
	}
	li := localissues.Issue{ID: "L-0A1B2C3D", Title: "Renamed on the host", Description: "new", Status: localissues.Open, CreatedAt: t0, UpdatedAt: t0.Add(time.Hour)}
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		t.Fatal(err)
	}
	h.pull()
	if got, _ := h.s.triage(localissues.Key("L-0A1B2C3D", "")); got != "Scope B" {
		t.Fatalf("triage = %q: a pull restored the store's older text", got)
	}
	got, _ := localissues.GetIn(h.s.DB, "L-0A1B2C3D")
	if got.Title != "Renamed on the host" {
		t.Fatalf("title = %q: a pull restored the store's older title", got.Title)
	}
	// A person editing the store field still wins.
	h.mem.UserEdit(h.entries()[0].Ref, func(e *TaskEntry) { e.ConfirmedTriage = "Scope C"; e.ScopeConfirmed = true })
	h.pull()
	if got, _ := h.s.triage(localissues.Key("L-0A1B2C3D", "")); got != "Scope C" {
		t.Fatalf("triage = %q, want the store edit", got)
	}
}

func TestPullReturnsQueuedTasksOldestFirstAndAckClearsQueue(t *testing.T) {
	h := newHarness(t)
	b := h.mem.UserCreate(TaskEntry{Name: "Second", Queue: true})
	a := h.mem.UserCreate(TaskEntry{Name: "First", Queue: true})
	h.pull()
	h.mem.mu.Lock()
	h.mem.find(a).EditedAt = t0
	h.mem.find(b).EditedAt = t0.Add(time.Hour)
	h.mem.mu.Unlock()
	p := h.pull()
	if len(p.Queued) != 2 || p.Queued[0].QueuedAt.After(p.Queued[1].QueuedAt) {
		t.Fatalf("queued = %+v", p.Queued)
	}
	k := p.Queued[0].Key
	if err := h.s.Ack(h.ctx, app.WorkspaceAck{Key: k, Kind: app.AckQueue, Token: p.Queued[0].Token}); err != nil {
		t.Fatal(err)
	}
	queued := 0
	for _, e := range h.entries() {
		if e.Queue {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("%d entries still queued, want 1", queued)
	}
}

func TestPullRestoresMissingWorkFromThePublishedRecord(t *testing.T) {
	// One host publishes; a second host with an empty database pulls.
	h1 := newHarness(t)
	rec := fullTask()
	h1.saveTask(rec)
	h1.issue("L-0A1B2C3D")
	h1.s.Publish(h1.ctx, rec.Key)
	h2 := newHarness(t)
	h2.mem = h1.mem
	h2.s.Backend = h1.mem
	h2.pull()
	got, _ := h2.s.taskFor(h2.ctx, localissues.Key("L-0A1B2C3D", ""))
	if got == nil {
		t.Fatal("the task was not restored")
	}
	if got.State != task.Discovered || got.Delegation != nil || got.Reset == nil || got.Reset.PR != 7 || got.Imported == nil {
		t.Fatalf("restored task must be idle with a reset mark and imported plan: %+v", got)
	}
	if li, err := localissues.GetIn(h2.s.DB, "L-0A1B2C3D"); err != nil || li.Title == "" {
		t.Fatalf("issue = %+v, %v", li, err)
	}
}

func TestPullKeepsTheOldestOfTwoEntriesWithOneForemanID(t *testing.T) {
	h := newHarness(t)
	a := h.mem.UserCreate(TaskEntry{ID: "L-0A1B2C3D", Name: "first"})
	time.Sleep(5 * time.Millisecond)
	h.mem.UserCreate(TaskEntry{ID: "L-0A1B2C3D", Name: "second"})
	h.mem.mu.Lock()
	h.mem.find(a).CreatedAt = t0
	h.mem.mu.Unlock()
	h.pull()
	es := h.entries()
	if len(es) != 1 || es[0].Name != "first" {
		t.Fatalf("entries = %+v", es)
	}
}

func knowledgeEvent(task, text string) knowledge.Event {
	return knowledge.NewEvaluated(knowledge.Evaluation{
		Task: task, TaskAt: t0, At: t0, Fingerprint: task, Assessment: "reviewed",
		Proposals: []knowledge.Proposal{{Kind: knowledge.Convention, Text: text, Scope: knowledge.Reusable, Source: knowledge.Observed}},
	})
}

func (h *harness) appendKnowledge(events ...knowledge.Event) {
	h.t.Helper()
	if _, err := h.know.Append("o/r", events...); err != nil {
		h.t.Fatal(err)
	}
}

func TestPullUnionsSharedAndLocalEventsDespiteABadLine(t *testing.T) {
	h := newHarness(t)
	local := knowledgeEvent("t1", "Use tabs.")
	shared := knowledgeEvent("t2", "Wrap errors.")
	h.appendKnowledge(local)
	line, err := shared.Line()
	if err != nil {
		t.Fatal(err)
	}
	h.mem.UserEditKnowledgeLog("o/r", line+"\nmalformed\n")
	h.pull()
	h.pull()
	host, err := h.know.Events("o/r")
	if err != nil || len(host) != 2 {
		t.Fatalf("host log = %+v, %v", host, err)
	}
	log := h.mem.KnowledgeLog("o/r")
	events, bad := knowledge.ReadLog(log)
	ids := map[string]bool{}
	for _, e := range events {
		ids[e.ID] = true
	}
	if bad != 1 || len(events) != 2 || !ids[local.ID] || !ids[shared.ID] || !strings.Contains(log, "malformed") {
		t.Fatalf("shared log = %s", log)
	}
}

func TestPublishesOfOneTaskFromManyCallersAreSerialized(t *testing.T) {
	h := newHarness(t)
	rec := fullTask()
	h.saveTask(rec)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- h.s.Publish(h.ctx, rec.Key)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if h.mem.Writes != 1 || len(h.entries()) != 1 {
		t.Fatalf("writes = %d, entries = %d; concurrent publishes must write the entry once", h.mem.Writes, len(h.entries()))
	}
}

func TestPullFillsAnExistingLegacyKnowledgeEntry(t *testing.T) {
	h := newHarness(t)
	event := knowledgeEvent("t1", "Use tabs.")
	h.appendKnowledge(event)
	h.mem.UserLegacyKnowledge("o/r")
	h.pull()
	entries, err := h.mem.ListKnowledge(h.ctx)
	if err != nil || len(entries) != 1 || entries[0].Legacy || len(entries[0].Events) != 1 || entries[0].Events[0].ID != event.ID {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
}

func TestAHalfWrittenEntryIsNotReadBackAsAnEditAndTheNextPublishCompletesIt(t *testing.T) {
	h := newHarness(t)
	li := localissues.Issue{ID: "L-0A1B2C3D", Title: "Add storage", Description: "first half and second half of a long description", Status: localissues.Open, CreatedAt: t0, UpdatedAt: t0}
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		t.Fatal(err)
	}
	h.mem.PartialOnWrite = 1
	if err := h.s.Publish(h.ctx, localissues.Key(li.ID, "")); err == nil {
		t.Fatal("the dropped write must be reported")
	}
	if got := h.entries()[0].Description; got == li.Description {
		t.Fatal("the test needs a half written entry")
	}
	h.mem.PartialOnWrite = 0
	h.s.LockWait = time.Second
	// The pull reads the partial description first; it must not replace the host's.
	h.s.Backend = &noRepublish{h.mem}
	h.pull()
	got, _ := localissues.GetIn(h.s.DB, li.ID)
	if got.Description != li.Description {
		t.Fatalf("the host's description became %q", got.Description)
	}
	h.s.Backend = h.mem
	if err := h.s.Publish(h.ctx, localissues.Key(li.ID, "")); err != nil {
		t.Fatal(err)
	}
	if d := h.entries()[0].Description; d != li.Description {
		t.Fatalf("the entry holds %q, want the full description", d)
	}
}

// noRepublish is a backend whose writes do nothing, so a pull shows what it reads
// before any republish could repair the entry.
type noRepublish struct{ *Memory }

func (noRepublish) UpsertTask(context.Context, TaskPublish) (string, error) {
	return "", errors.New("no writes during this pull")
}

func TestAnAnswerBesideAnUntrackedRowIsNeverAppliedEvenWhenTheDigestMatches(t *testing.T) {
	// The publisher before question tracking saved the record without clearing the
	// Answer field, so an answer typed before the first question was published sits
	// next to a matching digest and an empty key. Nothing tells it from a reply.
	h := newHarness(t)
	rec := fullTask()
	h.saveTask(rec)
	h.s.Publish(h.ctx, rec.Key)
	if _, err := h.s.DB.Exec(`UPDATE workspace_entries SET question = ''`); err != nil {
		t.Fatal(err)
	}
	h.mem.UserEdit(h.entries()[0].Ref, func(e *TaskEntry) { e.Answer = "B" })
	if p := h.pull(); len(p.Answers) != 0 {
		t.Fatalf("an answer of unknown age was applied: %+v", p.Answers)
	}
	if h.entries()[0].Answer != "" {
		t.Fatal("the unverifiable answer was not cleared")
	}
	h.mem.UserEdit(h.entries()[0].Ref, func(e *TaskEntry) { e.Answer = "B" })
	if p := h.pull(); len(p.Answers) != 1 {
		t.Fatalf("a reply typed after the row was tracked again must apply: %+v", p.Answers)
	}
}

func TestACopiedNoteNeverOverwritesTheTaskItsPayloadNames(t *testing.T) {
	h := newHarness(t)
	live := fullTask()
	h.saveTask(live)
	h.issue("L-0A1B2C3D")
	if err := h.s.Publish(h.ctx, live.Key); err != nil {
		t.Fatal(err)
	}
	orig := h.entries()[0]
	// Someone copies the note and clears its Foreman ID.
	cp := orig
	cp.ID, cp.Name = "", "Copy of note"
	h.mem.UserCreate(cp)
	h.pull()
	got, err := h.s.taskFor(h.ctx, live.Key)
	if err != nil || got == nil || got.Delegation == nil || got.Delegation.RunnerPID != live.Delegation.RunnerPID || got.State != live.State {
		t.Fatalf("the live task was replaced: %+v, %v", got, err)
	}
	if issues, _ := h.s.Issues.List(h.ctx); len(issues) != 2 {
		t.Fatalf("the copy must become its own issue, have %d issues", len(issues))
	}
}

func TestPublishKeepsSharedEventsTheHostHasNotSeen(t *testing.T) {
	h := newHarness(t)
	shared := knowledgeEvent("t1", "Use tabs.")
	local := knowledgeEvent("t2", "Wrap errors.")
	if err := h.mem.AppendKnowledge(h.ctx, KnowledgePublish{Repo: "o/r", Append: []knowledge.Event{shared}}); err != nil {
		t.Fatal(err)
	}
	h.appendKnowledge(local)
	if err := h.s.PublishKnowledge(h.ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	entries, err := h.mem.ListKnowledge(h.ctx)
	if err != nil || len(entries) != 1 || len(entries[0].Events) != 2 {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	h.pull()
	host, err := h.know.Events("o/r")
	if err != nil || len(host) != 2 {
		t.Fatalf("host log = %+v, %v", host, err)
	}
}

func TestConfirmingAPublishedIssueOnTheHostFillsTheSharedConfirmationFields(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	key := localissues.Key("L-0A1B2C3D", "")
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	if e := h.entries()[0]; e.ScopeConfirmed || e.ConfirmedTriage != "" {
		t.Fatalf("entry = %+v", e)
	}
	if err := h.s.saveTriage(key, "Ship the small version."); err != nil {
		t.Fatal(err)
	}
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	if e := h.entries()[0]; !e.ScopeConfirmed || e.ConfirmedTriage != "Ship the small version." {
		t.Fatalf("someone on another device sees %+v", e)
	}
	h.pull()
	if got, _ := h.s.triage(key); got != "Ship the small version." {
		t.Fatalf("the refresh undid the scope: %q", got)
	}
}

func TestConfirmingOnTheHostKeepsAScopeSomeoneTypedInTheStore(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	key := localissues.Key("L-0A1B2C3D", "")
	h.s.Publish(h.ctx, key)
	h.mem.UserEdit(h.entries()[0].Ref, func(e *TaskEntry) { e.ConfirmedTriage, e.ScopeConfirmed = "From my phone.", true })
	h.s.saveTriage(key, "From the CLI.")
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	if e := h.entries()[0]; e.ConfirmedTriage != "From my phone." {
		t.Fatalf("the store's edit was overwritten: %+v", e)
	}
}

func TestAnUnrelatedEditDoesNotMoveAnOlderQueueRequestBehindANewerOne(t *testing.T) {
	h := newHarness(t)
	a := h.mem.UserCreate(TaskEntry{Name: "A", Queue: true})
	h.pull()
	b := h.mem.UserCreate(TaskEntry{Name: "B", Queue: true})
	h.pull()
	// A's title changes while both wait, so A has the newer edit time.
	h.mem.UserEdit(a, func(e *TaskEntry) { e.Name = "A, renamed" })
	p := h.pull()
	if len(p.Queued) != 2 || p.Queued[0].Token != a || p.Queued[1].Token != b {
		t.Fatalf("queued order = %+v, want A then B", p.Queued)
	}
	// Unticking and ticking again is a new request.
	h.mem.UserEdit(a, func(e *TaskEntry) { e.Queue = false })
	h.pull()
	h.mem.UserEdit(a, func(e *TaskEntry) { e.Queue = true })
	p = h.pull()
	if len(p.Queued) != 2 || p.Queued[0].Token != b {
		t.Fatalf("a request made again must queue behind B: %+v", p.Queued)
	}
}

func TestEditingOnlyTagsInTheStoreKeepsATitleAndDescriptionReplacedOnTheHost(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	if err := h.s.Publish(h.ctx, localissues.Key("L-0A1B2C3D", "")); err != nil {
		t.Fatal(err)
	}
	h.pull()
	li := localissues.Issue{ID: "L-0A1B2C3D", Title: "Replaced on the host", Description: "new text", Status: localissues.Open, CreatedAt: t0, UpdatedAt: t0.Add(time.Hour)}
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		t.Fatal(err)
	}
	h.mem.UserEdit(h.entries()[0].Ref, func(e *TaskEntry) { e.Tags = []string{"urgent"} })
	h.pull()
	got, _ := localissues.GetIn(h.s.DB, "L-0A1B2C3D")
	if got.Title != "Replaced on the host" || got.Description != "new text" {
		t.Fatalf("title = %q, description = %q: the tag edit restored the store's older text", got.Title, got.Description)
	}
	if len(got.Tags) != 1 || got.Tags[0] != "urgent" {
		t.Fatalf("tags = %v, want the store edit", got.Tags)
	}
}

func TestACreateWhoseResponseWasLostIsNotReadBackAsAnEdit(t *testing.T) {
	h := newHarness(t)
	li := localissues.Issue{ID: "L-0A1B2C3D", Title: "Add storage", Description: "first half and second half of a long description", Status: localissues.Open, CreatedAt: t0, UpdatedAt: t0}
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		t.Fatal(err)
	}
	h.mem.LoseRefOnWrite = 1
	if err := h.s.Publish(h.ctx, localissues.Key(li.ID, "")); err == nil {
		t.Fatal("the lost response must be reported")
	}
	h.mem.LoseRefOnWrite = 0
	h.s.Backend = &noRepublish{h.mem}
	h.pull()
	got, _ := localissues.GetIn(h.s.DB, li.ID)
	if got.Description != li.Description {
		t.Fatalf("the host's description became %q", got.Description)
	}
	h.s.Backend = h.mem
	if err := h.s.Publish(h.ctx, localissues.Key(li.ID, "")); err != nil {
		t.Fatal(err)
	}
	if d := h.entries()[0].Description; d != li.Description {
		t.Fatalf("the entry holds %q, want the full description", d)
	}
	if n := len(h.entries()); n != 1 {
		t.Fatalf("%d entries, want 1", n)
	}
}

// staleKnowledge lists the entries it was armed with once, as a listing taken
// before a publish finished would.
type staleKnowledge struct {
	*Memory
	stale []KnowledgeEntry
}

func (s *staleKnowledge) ListKnowledge(ctx context.Context) ([]KnowledgeEntry, error) {
	if s.stale != nil {
		out := s.stale
		s.stale = nil
		return out, nil
	}
	return s.Memory.ListKnowledge(ctx)
}

func TestPullWithAStaleListingKeepsEventsAndDeduplicatesInSQLite(t *testing.T) {
	h := newHarness(t)
	h.appendKnowledge(knowledgeEvent("t1", "Use tabs."))
	h.pull()
	old, err := h.mem.ListKnowledge(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.appendKnowledge(knowledgeEvent("t2", "Use spaces."))
	if err := h.s.PublishKnowledge(h.ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	h.s.Backend = &staleKnowledge{Memory: h.mem, stale: old}
	h.pull()
	host, err := h.know.Events("o/r")
	if err != nil || len(host) != 2 {
		t.Fatalf("host log = %+v, %v", host, err)
	}
	entries, err := h.mem.ListKnowledge(h.ctx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	ids := map[string]bool{}
	for _, event := range entries[0].Events {
		ids[event.ID] = true
	}
	if len(ids) != 2 || !ids[host[0].ID] || !ids[host[1].ID] {
		t.Fatalf("shared events = %+v; host events = %+v", entries[0].Events, host)
	}
}

func TestPullDoesNotPublishAQueuedTaskBeforeTheAppGivesItsReason(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	key := localissues.Key("L-0A1B2C3D", "")
	h.s.Publish(h.ctx, key)
	h.s.Blocked(h.ctx, key, "no confirmed triage")
	h.mem.UserEdit(h.entries()[0].Ref, func(e *TaskEntry) { e.Queue = true })
	w := h.mem.Writes
	h.pull()
	if h.mem.Writes != w {
		t.Fatalf("a pull wrote %d times for a queued task the app publishes itself", h.mem.Writes-w)
	}
}

func TestPullKeepsHostIssueEditsWhenTheStoreHoldsTheOlderAggregateFieldsHash(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	if err := h.s.Publish(h.ctx, localissues.Key("L-0A1B2C3D", "")); err != nil {
		t.Fatal(err)
	}
	h.pull()
	e := h.entries()[0]
	if _, err := h.s.DB.Exec(`UPDATE workspace_entries SET fields_seen = ? WHERE kind = 'task' AND key = 'L-0A1B2C3D'`, legacyFieldsHash(e)); err != nil {
		t.Fatal(err)
	}
	li := localissues.Issue{ID: "L-0A1B2C3D", Title: "Replaced on the host", Description: "new text", Status: localissues.Open, CreatedAt: t0, UpdatedAt: t0.Add(time.Hour)}
	if err := localissues.PutIn(h.s.DB, li); err != nil {
		t.Fatal(err)
	}
	h.pull()
	got, _ := localissues.GetIn(h.s.DB, "L-0A1B2C3D")
	if got.Title != "Replaced on the host" || got.Description != "new text" {
		t.Fatalf("title = %q, description = %q: an unchanged store entry restored its text", got.Title, got.Description)
	}
	row, _ := h.s.row("task", "L-0A1B2C3D")
	if row.FieldsSeen != fieldsHash(e) {
		t.Fatalf("fields_seen = %q, want the per-field format", row.FieldsSeen)
	}
}

func TestCorrectingAnInvalidRepositoryAppliesTheOtherEditsMadeWithIt(t *testing.T) {
	h := newHarness(t)
	h.issue("L-0A1B2C3D")
	if err := h.s.Publish(h.ctx, localissues.Key("L-0A1B2C3D", "")); err != nil {
		t.Fatal(err)
	}
	h.pull()
	ref := h.entries()[0].Ref
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Name = "Renamed"; e.Repository = "not a repo" })
	h.pull()
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Repository = "acme/api" })
	h.pull()
	got, _ := localissues.GetIn(h.s.DB, "L-0A1B2C3D")
	if got.Title != "Renamed" || got.Repo != "acme/api" {
		t.Fatalf("title = %q, repo = %q, want both edits", got.Title, got.Repo)
	}
}

func TestPullAppendsSharedEventsWhileTheLearnerHoldsItsLock(t *testing.T) {
	h := newHarness(t)
	local := knowledgeEvent("t1", "Use tabs.")
	shared := knowledgeEvent("t2", "Wrap errors.")
	h.appendKnowledge(local)
	if err := h.mem.AppendKnowledge(h.ctx, KnowledgePublish{Repo: "o/r", Append: []knowledge.Event{shared}}); err != nil {
		t.Fatal(err)
	}
	unlock, err := h.know.Lock("o/r")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	h.pull()
	host, err := h.know.Events("o/r")
	if err != nil || len(host) != 2 {
		t.Fatalf("host log = %+v, %v", host, err)
	}
}

type replyCodeStore struct {
	*Memory
	failBody bool
}

func (b *replyCodeStore) CodedAnswers() bool { return true }

func (b *replyCodeStore) UpsertTask(ctx context.Context, p TaskPublish) (string, error) {
	ref, err := b.Memory.UpsertTask(ctx, p)
	if err != nil {
		return ref, err
	}
	b.UserEdit(ref, func(entry *TaskEntry) { entry.ReplyCode = p.ReplyCode })
	if b.failBody {
		return ref, errors.New("body write failed after page properties changed")
	}
	return ref, nil
}

func TestCodedReplySurvivesPartialPublishAndRejectsPreviousQuestion(t *testing.T) {
	h := newHarness(t)
	backend := &replyCodeStore{Memory: h.mem}
	h.s.Backend = backend
	rec := twoQuestionTask()
	h.saveTask(rec)
	if err := h.s.Publish(h.ctx, rec.Key); err != nil {
		t.Fatal(err)
	}
	first := h.entries()[0]
	firstReply := first.ReplyCode + " B"
	h.mem.UserEdit(first.Ref, func(e *TaskEntry) { e.Answer = firstReply })
	pulled := h.pull()
	if len(pulled.Answers) != 1 || pulled.Answers[0].Text != "B" {
		t.Fatalf("first answer = %+v", pulled.Answers)
	}
	old := pulled.Answers[0]
	rec.Decisions[0].Answer = "B"
	h.saveTask(rec)
	backend.failBody = true
	if err := h.s.Publish(h.ctx, rec.Key); err == nil {
		t.Fatal("expected a partial publish")
	}
	second := h.entries()[0]
	if second.ReplyCode == "" || second.ReplyCode == first.ReplyCode {
		t.Fatalf("next visible code = %q, old = %q", second.ReplyCode, first.ReplyCode)
	}
	if got := h.pull().Answers; len(got) != 0 {
		t.Fatalf("the old reply matched the next question: %+v", got)
	}
	secondReply := second.ReplyCode + " B"
	h.mem.UserEdit(first.Ref, func(e *TaskEntry) { e.Answer = secondReply })
	if err := h.s.Ack(h.ctx, app.WorkspaceAck{Key: old.Key, Kind: app.AckAnswer, Token: old.Token, Question: old.Question}); err != nil {
		t.Fatal(err)
	}
	backend.failBody = false
	next := h.pull().Answers
	if len(next) != 1 || next[0].Text != "B" || next[0].Question == old.Question {
		t.Fatalf("second answer = %+v", next)
	}
	if got := h.entries()[0].Answer; got != secondReply {
		t.Fatalf("retry erased the answer: %q", got)
	}
}

type failingConfirm struct {
	*Memory
	err error
}

func (b *failingConfirm) ConfirmScope(ctx context.Context, id, triage string, unchanged func(string) bool) (bool, error) {
	if b.err != nil {
		return false, b.err
	}
	return b.Memory.ConfirmScope(ctx, id, triage, unchanged)
}

func TestHostTriageRetriesAfterSharedConfirmationReadFails(t *testing.T) {
	h := newHarness(t)
	backend := &failingConfirm{Memory: h.mem}
	h.s.Backend = backend
	h.issue("L-0A1B2C3D")
	key := localissues.Key("L-0A1B2C3D", "")
	if err := h.s.Publish(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := h.s.saveTriage(key, "Scope from the host"); err != nil {
		t.Fatal(err)
	}
	backend.err = errors.New("temporary read failure")
	if err := h.s.Publish(h.ctx, key); err == nil {
		t.Fatal("expected the publish to remain retryable")
	}
	backend.err = nil
	h.pull()
	if e := h.entries()[0]; !e.ScopeConfirmed || e.ConfirmedTriage != "Scope from the host" {
		t.Fatalf("host triage did not reach the store: %+v", e)
	}
}

func TestQueueWaitsForCurrentRepositoryToValidate(t *testing.T) {
	h := newHarness(t)
	entry := TaskEntry{Name: "Valid", Repository: "o/r", ScopeConfirmed: true, ConfirmedTriage: "Do the task"}
	ref := h.mem.UserCreate(entry)
	h.pull()
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Repository, e.Queue = "bad repo", true })
	queued := h.pull().Queued
	if len(queued) != 1 || queued[0].BlockedReason == "" {
		t.Fatalf("invalid edit did not block the queue: %+v", queued)
	}
	h.mem.UserEdit(ref, func(e *TaskEntry) { e.Repository = "o/other" })
	queued = h.pull().Queued
	if len(queued) != 1 || queued[0].BlockedReason != "" {
		t.Fatalf("corrected task is not eligible to start: %+v", queued)
	}
	issue, err := h.s.issueFor(queued[0].Key)
	if err != nil || issue == nil || issue.Repo != "o/other" {
		t.Fatalf("queue would start against stale issue fields: %+v %v", issue, err)
	}
}
