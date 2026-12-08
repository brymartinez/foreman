package tui

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/task"
)

func entry(repo task.Repo, n int, title string) app.InboxEntry {
	return app.InboxEntry{Item: app.InboxItem{Key: task.Key{Repo: repo, Number: n}, Kind: task.Issue, Title: title}, Changes: []string{"assigned to you"}}
}

func record(n int, state task.State) *task.Record {
	return &task.Record{
		Key: task.Key{Repo: "a/b", Number: n}, Title: "Task", State: state,
		Delegation: &task.Delegation{Implementer: task.Session{Agent: task.Claude}, Reviewer: task.Codex, RunnerPID: 4242, RunnerLog: "/logs/b.log"},
	}
}

func model() Model {
	m := Model{Width: 100, Height: 30}
	m.SetInbox([]app.InboxEntry{entry("a/b", 1, "First"), entry("a/b", 2, "Second")})
	m.SetTasks([]*task.Record{record(10, task.Implementing), record(11, task.WaitingForCI), record(12, task.Failed)})
	return m
}

func TestLogFollowsMostRecentDelegationUntilTaskIsPicked(t *testing.T) {
	older := record(10, task.NeedsDecision)
	newer := record(11, task.Implementing)
	older.Delegation.StartedAt = time.Date(2026, 9, 29, 9, 0, 0, 0, time.UTC)
	newer.Delegation.StartedAt = older.Delegation.StartedAt.Add(time.Hour)
	m := Model{Width: 100, Height: 30}
	m.SetTasks([]*task.Record{older, newer}) // attention order puts the older task first
	if m.Selected().Key != newer.Key {
		t.Fatalf("log follows %v; want the newest delegation %v", m.Selected().Key, newer.Key)
	}
	// A new delegation takes over while the user has not picked a task.
	latest := record(12, task.Implementing)
	latest.Delegation.StartedAt = newer.Delegation.StartedAt.Add(time.Hour)
	m.SetTasks([]*task.Record{older, newer, latest})
	if m.Selected().Key != latest.Key {
		t.Fatalf("log did not follow the new delegation: %v", m.Selected().Key)
	}
	m.Focus = TaskPane
	m.Key(Key{Kind: KeyUp})
	m.SetTasks([]*task.Record{latest, older, newer})
	if m.Selected().Key != newer.Key {
		t.Fatalf("manual task selection was lost: %v", m.Selected().Key)
	}
}

func TestCancelTargetsTheLogTaskFromTheInbox(t *testing.T) {
	m := model() // inbox starts focused
	if got := press(&m, rune_('c'), rune_('y')); got.Kind != ActionCancel || got.Cancel.Key != m.Selected().Key {
		t.Fatalf("cancel targeted %+v; want the task shown in the log", got)
	}
}

func press(m *Model, keys ...Key) Action {
	var last Action
	for _, k := range keys {
		last = m.Key(k)
	}
	return last
}

func rune_(r rune) Key { return Key{Kind: KeyRune, Rune: r} }

func confirmBranch(t *testing.T, m *Model, a Action) Action {
	t.Helper()
	if a.Kind != ActionPropose || m.Mode != ProposingBranch {
		t.Fatalf("action %+v mode %v; want branch proposal", a, m.Mode)
	}
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "feat/proposed", Reason: "repository convention"}, nil)
	if m.Mode != TypingBranch {
		t.Fatalf("mode %v; want editable branch", m.Mode)
	}
	return press(m, Key{Kind: KeyEnter})
}

func TestArrowsMoveAndClamp(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	press(&m, Key{Kind: KeyDown}, Key{Kind: KeyDown})
	if m.TaskCursor != 2 {
		t.Fatalf("task cursor = %d; want 2", m.TaskCursor)
	}
	press(&m, Key{Kind: KeyDown}, Key{Kind: KeyDown})
	if m.TaskCursor != 2 {
		t.Errorf("task cursor ran past the end: %d", m.TaskCursor)
	}
	press(&m, rune_('k'), rune_('k'), rune_('k'), rune_('k'))
	if m.TaskCursor != 0 {
		t.Errorf("task cursor ran past the start: %d", m.TaskCursor)
	}
	m.Focus = InboxPane
	press(&m, rune_('j'), rune_('j'))
	if m.InboxCursor != 1 || m.TaskCursor != 0 {
		t.Errorf("inbox cursor = %d, task cursor = %d; only the focused pane moves", m.InboxCursor, m.TaskCursor)
	}
}

func TestTabMovesFocus(t *testing.T) {
	m := model()
	if m.Focus != InboxPane {
		t.Fatalf("focus starts at %v", m.Focus)
	}
	press(&m, Key{Kind: KeyTab})
	if m.Focus != TaskPane {
		t.Errorf("tab left focus at %v", m.Focus)
	}
	press(&m, Key{Kind: KeyTab})
	if m.Focus != InboxPane {
		t.Errorf("tab did not cycle back to the inbox: %v", m.Focus)
	}
	press(&m, rune_('l'))
	if m.Focus != TaskPane {
		t.Errorf("l did not focus delegated work: %v", m.Focus)
	}
	press(&m, rune_('h'))
	if m.Focus != InboxPane {
		t.Errorf("h did not focus the inbox: %v", m.Focus)
	}
}

func TestArrowKeysSelectPanes(t *testing.T) {
	arrows, letters := model(), model()
	for i, k := range []Key{{Kind: KeyRight}, {Kind: KeyLeft}, {Kind: KeyRight}} {
		press(&arrows, k)
		press(&letters, rune_(map[KeyKind]rune{KeyRight: 'l', KeyLeft: 'h'}[k.Kind]))
		if arrows.Focus != letters.Focus {
			t.Fatalf("press %d: arrow left focus at %v, the letter at %v", i, arrows.Focus, letters.Focus)
		}
	}
	if arrows.Focus != TaskPane {
		t.Errorf("right did not focus delegated work: %v", arrows.Focus)
	}
}

func TestEnterOpensSelectedLogAndKeysScrollIt(t *testing.T) {
	m := model()
	m.Log = make([]string, 200)
	for i := range m.Log {
		m.Log[i] = strconv.Itoa(i)
	}
	press(&m, rune_('l'), Key{Kind: KeyEnter})
	if !m.LogOpen || m.Focus != TaskPane {
		t.Fatalf("enter did not open the selected task's log: %+v", m)
	}
	press(&m, rune_('u'))
	if m.LogOffset != m.logPage() {
		t.Fatalf("u scrolled %d lines; want one page", m.LogOffset)
	}
	press(&m, Key{Kind: KeyCtrlU})
	if m.LogOffset != m.logPage()+max(m.logPage()/2, 1) {
		t.Fatalf("ctrl-u did not scroll half a page: %d", m.LogOffset)
	}
	press(&m, Key{Kind: KeyCtrlD}, rune_('d'))
	if m.LogOffset != 0 {
		t.Fatalf("downward page keys did not reach the tail: %d", m.LogOffset)
	}
	press(&m, rune_('g'))
	if m.LogOffset != len(m.Log)-m.logPage() {
		t.Fatalf("g did not reach the oldest log line: %d", m.LogOffset)
	}
	press(&m, rune_('G'))
	if m.LogOffset != 0 {
		t.Fatalf("G did not follow the tail: %d", m.LogOffset)
	}
	if m.TaskCursor != 0 || m.InboxCursor != 0 {
		t.Fatalf("log navigation moved a list cursor: task=%d inbox=%d", m.TaskCursor, m.InboxCursor)
	}
	press(&m, rune_('j'))
	if m.TaskCursor != 1 || m.LogOpen {
		t.Fatalf("moving to another task did not close the old log: task=%d open=%t", m.TaskCursor, m.LogOpen)
	}
	press(&m, Key{Kind: KeyEscape})
}

func TestDelegateWithConfiguredModelsThenContext(t *testing.T) {
	m := model()
	m.SetAuto(Auto{Agent: task.Codex})
	press(&m, Key{Kind: KeyDown}, Key{Kind: KeyEnter})
	if m.Mode != ChoosingAgent {
		t.Fatalf("mode after enter = %v", m.Mode)
	}
	press(&m, rune_('1'))
	if m.Mode != TypingContext {
		t.Fatalf("mode after starting with configured models = %v", m.Mode)
	}
	press(&m, rune_('c'), rune_('t'), rune_('x'), rune_('y'), Key{Kind: KeyBackspace})
	if m.Input != "ctx" {
		t.Fatalf("input = %q", m.Input)
	}
	got := confirmBranch(t, &m, press(&m, Key{Kind: KeyEnter}))
	want := app.StartRequest{Repo: "a/b", Issue: 2, Agent: task.Codex, ContextFile: "ctx", BranchName: "feat/proposed"}
	if got.Kind != ActionStart || got.Start != want {
		t.Fatalf("action = %+v; want start %+v", got, want)
	}
	if m.Mode != Browsing {
		t.Errorf("mode after starting = %v", m.Mode)
	}
}

func TestDelegateWithoutAContextFile(t *testing.T) {
	m := model()
	got := confirmBranch(t, &m, press(&m, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter}))
	want := app.StartRequest{Repo: "a/b", Issue: 1, BranchName: "feat/proposed"}
	if got.Kind != ActionStart || got.Start != want {
		t.Fatalf("action = %+v; want start %+v", got, want)
	}
}

func TestManualStartCanEditAnUncertainBranchBeforeStarting(t *testing.T) {
	m := model()
	a := press(&m, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter})
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "bryan/eng-189-x", Reason: "workstream unclear", Uncertain: true}, nil)
	if m.Mode != TypingBranch || !strings.Contains(m.Message, "needs your choice") {
		t.Fatalf("mode %v message %q", m.Mode, m.Message)
	}
	m.Input = "bryan/db-eng-189-x"
	got := press(&m, Key{Kind: KeyEnter})
	if got.Kind != ActionStart || got.Start.BranchName != "bryan/db-eng-189-x" {
		t.Fatalf("start = %+v", got)
	}
}

func TestBranchEditorMovesAndInsertsAtTheCursor(t *testing.T) {
	m := model()
	a := press(&m, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter})
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "feat/old-suffix"}, nil)
	if m.BranchCursor != len([]rune(m.Input)) {
		t.Fatalf("initial cursor = %d", m.BranchCursor)
	}
	press(&m, Key{Kind: KeyHome})
	if m.BranchCursor != 0 {
		t.Fatalf("home cursor = %d", m.BranchCursor)
	}
	press(&m, Key{Kind: KeyLeft}, Key{Kind: KeyRight}, Key{Kind: KeyEnd}, Key{Kind: KeyRight})
	for range "old-suffix" {
		press(&m, Key{Kind: KeyLeft})
	}
	press(&m, rune_('n'), rune_('e'), rune_('w'))
	if m.Input != "feat/newold-suffix" {
		t.Fatalf("input %q", m.Input)
	}
	if m.BranchCursor != len([]rune("feat/new")) {
		t.Fatalf("insert cursor = %d", m.BranchCursor)
	}
}

func TestBranchEditorDeletesAdjacentRunesAndStartsWithEditedName(t *testing.T) {
	m := model()
	a := press(&m, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter})
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "feat/界old-tail"}, nil)
	press(&m, Key{Kind: KeyHome})
	for range "feat/" {
		press(&m, Key{Kind: KeyRight})
	}
	press(&m, Key{Kind: KeyDelete}, Key{Kind: KeyDelete}, Key{Kind: KeyDelete}, Key{Kind: KeyDelete})
	press(&m, rune_('n'), rune_('e'), rune_('w'), Key{Kind: KeyBackspace}, rune_('w'))
	if m.Input != "feat/new-tail" {
		t.Fatalf("edited input = %q", m.Input)
	}
	got := press(&m, Key{Kind: KeyEnter})
	if got.Kind != ActionStart || got.Start.BranchName != "feat/new-tail" {
		t.Fatalf("start = %+v", got)
	}
}

func TestBranchPromptScrollKeysKeepEditorActive(t *testing.T) {
	m := model()
	m.Width, m.Height = minWidth, minHeight
	a := press(&m, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter})
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "fix/86-prompt", Reason: strings.Repeat("guidance applies here. ", 40)}, nil)
	press(&m, Key{Kind: KeyDown})
	if !strings.Contains(screen(m), "lines 2-") || m.Mode != TypingBranch {
		t.Fatalf("down did not scroll prompt: %v", m.Mode)
	}
	press(&m, Key{Kind: KeyPageDown})
	if strings.Contains(screen(m), "lines 2-") {
		t.Fatal("page down did not move beyond the second line")
	}
	press(&m, Key{Kind: KeyPageUp}, Key{Kind: KeyUp})
	if !strings.Contains(screen(m), "lines 1-") {
		t.Fatal("scroll up did not return to the first line")
	}
	if got := press(&m, Key{Kind: KeyEnter}); got.Kind != ActionStart || got.Start.BranchName != "fix/86-prompt" {
		t.Fatalf("scrolling changed the branch action: %+v", got)
	}
}

func TestBranchEditorKeepsInvalidNameForCorrectionAndEscapeCancels(t *testing.T) {
	m := model()
	a := press(&m, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter})
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "feat/name"}, nil)
	press(&m, Key{Kind: KeyHome})
	press(&m, rune_(' '))
	press(&m, Key{Kind: KeyEnd}, rune_(' '), rune_('!'))
	if got := press(&m, Key{Kind: KeyEnter}); got.Kind != ActionNone || m.Mode != TypingBranch {
		t.Fatalf("invalid name started: %+v mode %v", got, m.Mode)
	}
	press(&m, Key{Kind: KeyBackspace}, Key{Kind: KeyBackspace})
	if got := press(&m, Key{Kind: KeyEnter}); got.Kind != ActionStart || got.Start.BranchName != "feat/name" {
		t.Fatalf("trimmed name = %+v", got)
	}
	m = model()
	a = press(&m, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter})
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "feat/name"}, nil)
	press(&m, Key{Kind: KeyEscape})
	if m.Mode != Browsing || m.Input != "" || m.starting[requestKey(m.pending)] {
		t.Fatalf("escape left mode %v input %q starting %v", m.Mode, m.Input, m.starting)
	}
}

func TestEscapeAbandonsDelegation(t *testing.T) {
	for _, keys := range [][]Key{
		{Key{Kind: KeyEnter}, {Kind: KeyEscape}},
		{Key{Kind: KeyEnter}, rune_('1'), {Kind: KeyEscape}},
	} {
		m := model()
		if got := press(&m, keys...); got.Kind != ActionNone {
			t.Errorf("escape produced %+v", got)
		}
		if m.Mode != Browsing || m.Input != "" {
			t.Errorf("escape left mode %v input %q", m.Mode, m.Input)
		}
	}
}

// asking is a NEEDS_DECISION task with two questions waiting.
func asking(n int) *task.Record {
	rec := record(n, task.NeedsDecision)
	rec.Decisions = []task.Decision{
		{Question: task.Question{Issue: "Retry 4xx?", Context: "The client retries 5xx only.", Options: []task.Option{{Label: "A", Description: "Retry"}, {Label: "B", Description: "Fail fast"}}, Recommendation: "A", ImpactIfWrong: "Duplicate writes."}},
		{Question: task.Question{Issue: "Log the body?", Options: []task.Option{{Label: "A", Description: "Yes"}, {Label: "B", Description: "No"}}, Recommendation: "B"}},
	}
	return rec
}

// answered returns rec with its oldest pending question answered.
func answered(rec *task.Record, answer string) *task.Record {
	next := *rec
	next.Decisions = slices.Clone(rec.Decisions)
	for i := range next.Decisions {
		if next.Decisions[i].Answer == "" {
			next.Decisions[i].Answer = answer
			break
		}
	}
	if next.Pending() == nil {
		next.State = task.Implementing
	}
	return &next
}

// prompting opens the decision prompt on a task with two questions waiting.
func prompting() Model {
	m := model()
	m.SetTasks([]*task.Record{asking(10)})
	m.Focus = TaskPane
	press(&m, Key{Kind: KeyEnter})
	return m
}

func TestEnterOnNeedsDecisionOpensPrompt(t *testing.T) {
	m := prompting()
	if m.Mode != AnsweringDecision || !m.LogOpen || m.ShowOpen {
		t.Fatalf("enter left mode %v log %t show %t; want the decision prompt in the lower pane", m.Mode, m.LogOpen, m.ShowOpen)
	}
	if strings.Contains(m.Message, "foreman respond") {
		t.Errorf("message still points at foreman respond: %q", m.Message)
	}
}

func TestEnterOnNeedsDecisionWithNothingPendingOpensLog(t *testing.T) {
	m := model()
	m.SetTasks([]*task.Record{record(10, task.NeedsDecision)})
	m.Focus = TaskPane
	press(&m, Key{Kind: KeyEnter})
	if m.Mode != Browsing || !m.LogOpen {
		t.Fatalf("mode %v log %t; want the log with no question to answer", m.Mode, m.LogOpen)
	}
}

func TestPromptTypingEditsInputAndKeysAreText(t *testing.T) {
	m := prompting()
	if got := press(&m, rune_('q'), rune_('j'), rune_('s'), rune_('c'), Key{Kind: KeyTab}, rune_('x'), Key{Kind: KeyBackspace}); got.Kind != ActionNone {
		t.Fatalf("typing returned %+v", got)
	}
	if m.Input != "qjsc" || m.Mode != AnsweringDecision || m.ShowOpen || m.Focus != TaskPane {
		t.Fatalf("input %q mode %v show %t focus %v; want runes typed as text", m.Input, m.Mode, m.ShowOpen, m.Focus)
	}
	if got := press(&m, Key{Kind: KeyCtrlC}); got.Kind != ActionQuit {
		t.Errorf("ctrl-c returned %+v; want quit", got)
	}
}

func TestPromptEnterReturnsRespondAction(t *testing.T) {
	m := prompting()
	got := press(&m, rune_('B'), Key{Kind: KeyEnter})
	if got.Kind != ActionRespond || got.Respond != m.Selected().Key || got.Answer != "B" {
		t.Fatalf("enter returned %+v; want a respond action for a/b#10 with B", got)
	}
	if !m.starting[m.Selected().Key] {
		t.Error("an answer in flight does not hold the task's slot")
	}
	if again := press(&m, Key{Kind: KeyEnter}); again.Kind != ActionNone {
		t.Errorf("a second enter while recording returned %+v", again)
	}

	m = prompting()
	if got := press(&m, Key{Kind: KeyEnter}); got.Kind != ActionRespond || got.Answer != "" {
		t.Errorf("empty enter returned %+v; want an empty answer so Respond picks the recommendation", got)
	}
}

func TestPromptScrollKeysMoveDecisionTop(t *testing.T) {
	m := prompting()
	m.Height = minHeight + 2
	limit := m.decisionLimit()
	if limit == 0 {
		t.Fatal("the question fits the pane; the test needs it to scroll")
	}
	press(&m, Key{Kind: KeyDown})
	if m.DecisionTop != 1 {
		t.Fatalf("down moved to %d; want 1", m.DecisionTop)
	}
	press(&m, Key{Kind: KeyPageDown})
	if m.DecisionTop != 1+m.decisionPage() {
		t.Fatalf("page down moved to %d; want %d", m.DecisionTop, 1+m.decisionPage())
	}
	for range limit {
		press(&m, Key{Kind: KeyPageDown})
	}
	press(&m, Key{Kind: KeyDown})
	if m.DecisionTop != limit {
		t.Fatalf("page down reached %d; want the limit %d", m.DecisionTop, limit)
	}
	for range limit {
		press(&m, Key{Kind: KeyPageUp})
	}
	press(&m, Key{Kind: KeyUp})
	if m.DecisionTop != 0 {
		t.Fatalf("page up reached %d; want 0", m.DecisionTop)
	}
}

func TestAnsweredWithMorePendingKeepsPrompt(t *testing.T) {
	m := prompting()
	press(&m, rune_('A'), Key{Kind: KeyDown}, Key{Kind: KeyEnter})
	next := answered(m.Selected(), "A. Retry")
	m.Answered(next)
	if m.Mode != AnsweringDecision || m.Input != "" || m.DecisionTop != 0 {
		t.Fatalf("mode %v input %q top %d; want a fresh prompt", m.Mode, m.Input, m.DecisionTop)
	}
	if m.Selected().Pending().Question.Issue != "Log the body?" {
		t.Errorf("the prompt shows %q; want the next question", m.Selected().Pending().Question.Issue)
	}
	if got := press(&m, Key{Kind: KeyEnter}); got.Kind != ActionRespond {
		t.Errorf("enter after an answer returned %+v; want the next answer", got)
	}
}

func TestAnsweredLastAnswerShowsLog(t *testing.T) {
	m := prompting()
	m.Answered(answered(m.Selected(), "A. Retry"))
	press(&m, Key{Kind: KeyEnter})
	m.LogOffset = 3
	m.Answered(answered(m.Selected(), "B. No"))
	if m.Mode != Browsing || !m.LogOpen || m.ShowOpen || m.LogOffset != 0 {
		t.Fatalf("mode %v log %t show %t offset %d; want the log following its tail", m.Mode, m.LogOpen, m.ShowOpen, m.LogOffset)
	}
	if m.Selected().State != task.Implementing {
		t.Errorf("the task list still shows %s", m.Selected().State)
	}
}

func TestAnswerFailedKeepsPromptAndText(t *testing.T) {
	m := prompting()
	press(&m, rune_('Z'), Key{Kind: KeyEnter})
	m.AnswerFailed()
	if m.Mode != AnsweringDecision || m.Input != "Z" {
		t.Fatalf("mode %v input %q; want the prompt and the typed text kept", m.Mode, m.Input)
	}
	if got := press(&m, Key{Kind: KeyEnter}); got.Kind != ActionRespond {
		t.Errorf("enter after a failure returned %+v; want another try", got)
	}
}

func TestEscClosesPromptAndKeepsAnswers(t *testing.T) {
	m := prompting()
	m.Answered(answered(m.Selected(), "A. Retry"))
	press(&m, rune_('x'), Key{Kind: KeyEscape})
	if m.Mode != Browsing || m.LogOpen || m.Input != "" {
		t.Fatalf("esc left mode %v log %t input %q", m.Mode, m.LogOpen, m.Input)
	}
	if m.Selected().Decisions[0].Answer != "A. Retry" {
		t.Errorf("esc lost the recorded answer: %+v", m.Selected().Decisions[0])
	}
	press(&m, Key{Kind: KeyEnter})
	if m.Mode != AnsweringDecision || m.Selected().Pending().Question.Issue != "Log the body?" {
		t.Errorf("reopening shows mode %v on %q; want the next unanswered question", m.Mode, m.Selected().Pending().Question.Issue)
	}
}

func TestSetTasksSwitchesOpenLogToPrompt(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	press(&m, Key{Kind: KeyEnter}, rune_('s'))
	rec := asking(m.Selected().Number)
	m.SetTasks([]*task.Record{rec, record(11, task.WaitingForCI), record(12, task.Failed)})
	if m.Mode != AnsweringDecision || !m.LogOpen || m.ShowOpen {
		t.Fatalf("mode %v log %t show %t; want the prompt in place of the open pane", m.Mode, m.LogOpen, m.ShowOpen)
	}
}

func TestSetTasksLeavesAClosedPaneClosed(t *testing.T) {
	m := model()
	m.SetTasks([]*task.Record{asking(10)})
	if m.Mode != Browsing || m.LogOpen {
		t.Fatalf("mode %v log %t; a closed pane must stay closed", m.Mode, m.LogOpen)
	}
}

func TestSetTasksWaitsWhileCollectingInput(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	press(&m, Key{Kind: KeyEnter}, rune_('h'), Key{Kind: KeyEnter}, rune_('1'))
	if m.Mode != TypingContext {
		t.Fatalf("setup left mode %v", m.Mode)
	}
	recs := []*task.Record{asking(m.Selected().Number), record(11, task.WaitingForCI), record(12, task.Failed)}
	m.SetTasks(recs)
	if m.Mode != TypingContext {
		t.Fatalf("a decision took over the footer while it collected a context file: %v", m.Mode)
	}
	press(&m, Key{Kind: KeyEscape})
	m.SetTasks(recs)
	if m.Mode != AnsweringDecision {
		t.Errorf("mode %v after the footer was freed; want the prompt", m.Mode)
	}
}

func TestSetTasksClosesPromptWhenTaskNoLongerWaiting(t *testing.T) {
	m := prompting()
	press(&m, rune_('x'))
	m.SetTasks([]*task.Record{record(10, task.Implementing)})
	if m.Mode != Browsing || !m.LogOpen || m.Input != "" {
		t.Fatalf("mode %v log %t input %q; want the log for the task answered elsewhere", m.Mode, m.LogOpen, m.Input)
	}
}

func TestPromptKeepsItsTaskWhenANewerDelegationArrives(t *testing.T) {
	m := prompting()
	newer := record(11, task.Implementing)
	newer.Delegation.StartedAt = time.Now()
	m.SetTasks([]*task.Record{m.Selected(), newer})
	if m.Mode != AnsweringDecision || m.Selected().Number != 10 {
		t.Fatalf("mode %v on #%d; a new delegation must not take the prompt away", m.Mode, m.Selected().Number)
	}
}

func TestCancelConfirmsBeforeStopping(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	press(&m, rune_('c'))
	if m.Mode != ConfirmingCancel {
		t.Fatalf("mode = %v", m.Mode)
	}
	if got := press(&m, rune_('n')); got.Kind != ActionNone || m.Mode != Browsing {
		t.Fatalf("n gave %+v in mode %v", got, m.Mode)
	}
	got := press(&m, rune_('c'), rune_('y'))
	if got.Kind != ActionCancel || got.Cancel == nil || got.Cancel.Number != 10 {
		t.Fatalf("action = %+v", got)
	}
	if m.Mode != Browsing {
		t.Errorf("mode after cancelling = %v", m.Mode)
	}
}

func TestCancelRefusesATaskWithNoRunner(t *testing.T) {
	m := model()
	rec := record(10, task.ReadyForHuman)
	rec.Delegation.RunnerPID = 0
	m.SetTasks([]*task.Record{rec})
	m.Focus = TaskPane
	if got := press(&m, rune_('c')); got.Kind != ActionNone || m.Mode != Browsing {
		t.Fatalf("action = %+v mode = %v", got, m.Mode)
	}
	if !strings.Contains(m.Message, "no runner") {
		t.Errorf("message = %q", m.Message)
	}
}

func TestCancelConfirmationKeepsItsOriginalTask(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	press(&m, rune_('c')) // confirm a/b#10
	m.SetTasks([]*task.Record{record(11, task.Implementing)})
	if got := footer(m); !strings.Contains(got, "a/b#10") || strings.Contains(got, "a/b#11") {
		t.Fatalf("confirmation changed target after refresh: %q", got)
	}
	if got := press(&m, rune_('y')); got.Kind == ActionCancel {
		t.Fatalf("cancel switched to another task: %+v", got.Cancel.Key)
	}
	if !strings.Contains(m.Message, "a/b#10") {
		t.Errorf("message = %q; want the original task", m.Message)
	}
}

func TestCancelStopsTheTaskItAskedAboutAfterAReorder(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	press(&m, Key{Kind: KeyDown}) // a/b#11
	press(&m, rune_('c'))
	// The gate reordered the list while the prompt was up.
	m.SetTasks([]*task.Record{record(12, task.Failed), record(11, task.Implementing), record(10, task.Implementing)})
	got := press(&m, rune_('y'))
	if got.Kind != ActionCancel || got.Cancel == nil || got.Cancel.Number != 11 {
		t.Fatalf("action = %+v; want the task the prompt named", got)
	}
}

func TestARefreshThatMovesTheCursorFollowsTheNewTail(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	m.Log = make([]string, 200)
	press(&m, Key{Kind: KeyPageUp})
	m.SetTasks([]*task.Record{record(11, task.WaitingForCI), record(12, task.Failed)})
	if m.LogOffset != 0 {
		t.Errorf("offset = %d; the task the cursor was on is gone", m.LogOffset)
	}
}

func TestSelectionFollowsTheTaskAcrossARefresh(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	press(&m, Key{Kind: KeyDown}) // a/b#11
	if m.Selected().Number != 11 {
		t.Fatalf("selected %d", m.Selected().Number)
	}
	// The gate moved #11 to the top of the list, and #10 finished.
	m.SetTasks([]*task.Record{record(11, task.ReadyForHuman), record(12, task.Failed)})
	if m.Selected() == nil || m.Selected().Number != 11 {
		t.Fatalf("selection lost across the refresh: %+v", m.Selected())
	}
	m.SetTasks([]*task.Record{record(12, task.Failed)})
	if m.Selected() == nil || m.Selected().Number != 12 {
		t.Fatalf("cursor not clamped after the task vanished: %+v", m.Selected())
	}
	m.SetTasks(nil)
	if m.Selected() != nil {
		t.Errorf("selection from an empty list: %+v", m.Selected())
	}
}

func TestSelectionFollowsTheInboxEntryAcrossARefresh(t *testing.T) {
	m := model()
	press(&m, Key{Kind: KeyDown}) // a/b#2
	m.SetInbox([]app.InboxEntry{entry("a/b", 3, "New"), entry("a/b", 2, "Second")})
	if m.InboxCursor != 1 {
		t.Errorf("inbox cursor = %d; want the same issue still selected", m.InboxCursor)
	}
}

func TestQuitKeys(t *testing.T) {
	for _, k := range []Key{rune_('q'), {Kind: KeyCtrlC}} {
		m := model()
		if got := press(&m, k); got.Kind != ActionQuit {
			t.Errorf("%+v gave %+v", k, got)
		}
	}
	// In the context prompt q is a character to type, but Ctrl+C still quits.
	m := model()
	if got := press(&m, Key{Kind: KeyEnter}, rune_('1'), rune_('q')); got.Kind != ActionNone || m.Input != "q" {
		t.Errorf("q in the context prompt gave %+v and input %q", got, m.Input)
	}
	m = model()
	if got := press(&m, Key{Kind: KeyEnter}, Key{Kind: KeyCtrlC}); got.Kind != ActionQuit {
		t.Errorf("ctrl+c in a prompt gave %+v", got)
	}
}

func TestRefreshKey(t *testing.T) {
	m := model()
	if got := press(&m, rune_('r')); got.Kind != ActionRefresh {
		t.Errorf("r gave %+v", got)
	}
}

func TestPageKeysScrollTheLogAndEndResumesFollowing(t *testing.T) {
	m := model()
	m.LogOpen = true
	m.Log = make([]string, 200)
	press(&m, Key{Kind: KeyPageUp})
	if m.LogOffset == 0 {
		t.Fatal("page up did not scroll the log")
	}
	first := m.LogOffset
	press(&m, Key{Kind: KeyPageDown})
	if m.LogOffset != 0 {
		t.Errorf("page down left the offset at %d", m.LogOffset)
	}
	press(&m, Key{Kind: KeyPageUp}, Key{Kind: KeyEnd})
	if m.LogOffset != 0 {
		t.Errorf("end left the offset at %d (paged %d)", m.LogOffset, first)
	}
}

func TestMovingTheTaskCursorFollowsTheNewTail(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	m.LogOpen = true
	m.Log = make([]string, 200)
	press(&m, Key{Kind: KeyPageUp})
	press(&m, Key{Kind: KeyDown})
	if m.LogOffset != 0 {
		t.Errorf("offset = %d; a new selection shows its own tail", m.LogOffset)
	}
}

func TestEnterOnReviewedResumesInsteadOfAsking(t *testing.T) {
	m := Model{Width: 100, Height: 30, Inbox: []app.InboxEntry{{
		Item:      app.InboxItem{Key: task.Key{Repo: "a/b", Number: 7}, Kind: task.Issue, Title: "Add retries"},
		Delegated: true,
		State:     task.Reviewed,
	}}}
	got := m.Key(Key{Kind: KeyEnter})
	if got.Kind != ActionResume || got.Resume != (task.Key{Repo: "a/b", Number: 7}) {
		t.Fatalf("action = %+v", got)
	}
	if m.Mode != Browsing {
		t.Errorf("mode = %v; a resume asks for no agent", m.Mode)
	}
}

func TestRetryKeyResumesSelectedPausedTaskOnce(t *testing.T) {
	key := task.Key{Repo: "a/b", Number: 7}
	m := Model{Focus: TaskPane, Tasks: []*task.Record{{Key: key, State: task.Paused}}}
	retry := Key{Kind: KeyRune, Rune: 't'}
	if got := m.Key(retry); got.Kind != ActionResume || got.Resume != key {
		t.Fatalf("action = %+v", got)
	}
	if got := m.Key(retry); got.Kind != ActionNone {
		t.Fatalf("duplicate retry = %+v", got)
	}
}

func TestEnterOnAnUndelegatedIssueStillAsksForAnAgent(t *testing.T) {
	m := Model{Width: 100, Height: 30, Inbox: []app.InboxEntry{
		{Item: app.InboxItem{Key: task.Key{Repo: "a/b", Number: 8}, Kind: task.Issue, Title: "New"}},
	}}
	if got := m.Key(Key{Kind: KeyEnter}); got.Kind != ActionNone || m.Mode != ChoosingAgent {
		t.Fatalf("action = %+v mode = %v", got, m.Mode)
	}
}

// longShow gives the selected task enough show text to scroll at any supported size.
func longShow(m *Model) {
	rec := m.Selected()
	rec.LastOutcome = &task.Outcome{Status: "failed", Summary: strings.Repeat("the outcome summary wraps ", 12)}
	rec.Reviews = []task.Review{{Round: 1, Reviewer: task.Codex, Findings: make([]task.Finding, 30)}}
	for i := range rec.Reviews[0].Findings {
		rec.Reviews[0].Findings[i] = task.Finding{Severity: "blocking", File: "internal/tui/model.go", Line: i + 1, Summary: "finding " + strconv.Itoa(i)}
	}
}

func TestShowToggle(t *testing.T) {
	m := model()
	longShow(&m)
	m.Log = make([]string, 200)
	press(&m, rune_('s'))
	if m.ShowOpen {
		t.Fatal("s opened the show view with the pane closed")
	}
	press(&m, rune_('l'), Key{Kind: KeyEnter})
	if m.ShowOpen {
		t.Fatal("the pane opened on the show view; it opens on the log")
	}
	press(&m, rune_('u'), rune_('s'))
	if !m.ShowOpen || m.ShowTop != 0 {
		t.Fatalf("s did not open show at its top: open=%t top=%d", m.ShowOpen, m.ShowTop)
	}
	press(&m, rune_('d'), rune_('s'))
	if m.ShowOpen || m.LogOffset != 0 {
		t.Fatalf("s did not return to the log tail: open=%t offset=%d", m.ShowOpen, m.LogOffset)
	}
	press(&m, rune_('h'), rune_('s'))
	if !m.ShowOpen || !m.LogOpen {
		t.Fatalf("s did not switch views with INBOX focused: show=%t log=%t", m.ShowOpen, m.LogOpen)
	}
	if m.InboxCursor != 0 || m.Mode != Browsing {
		t.Fatalf("s changed the inbox: cursor=%d mode=%v", m.InboxCursor, m.Mode)
	}
}

func TestShowResetsOnClose(t *testing.T) {
	m := model()
	press(&m, rune_('l'), Key{Kind: KeyEnter}, rune_('s'))
	press(&m, Key{Kind: KeyEnter})
	if !m.ShowOpen {
		t.Error("enter on an open pane left the show view")
	}
	press(&m, Key{Kind: KeyEscape}, Key{Kind: KeyEnter})
	if m.ShowOpen {
		t.Error("the pane reopened on show after esc")
	}
	press(&m, rune_('s'), rune_('j'), Key{Kind: KeyEnter})
	if m.TaskCursor != 1 || m.ShowOpen {
		t.Errorf("another task opened on show: task=%d show=%t", m.TaskCursor, m.ShowOpen)
	}
	press(&m, rune_('s'))
	m.SetTasks(m.Tasks[2:])
	if m.LogOpen || m.ShowOpen {
		t.Errorf("a refresh that changed the task left the pane open: log=%t show=%t", m.LogOpen, m.ShowOpen)
	}
}

func TestShowScrollKeys(t *testing.T) {
	m := model()
	m.Width, m.Height = minWidth, minHeight
	longShow(&m)
	press(&m, rune_('l'), Key{Kind: KeyEnter}, rune_('s'))
	page, limit := m.logPage(), m.showLimit()
	if limit < 3*page {
		t.Fatalf("the test text is too short to scroll: limit %d page %d", limit, page)
	}
	for _, step := range []struct {
		key  Key
		want int
	}{
		{rune_('d'), page},
		{Key{Kind: KeyCtrlD}, page + max(page/2, 1)},
		{Key{Kind: KeyPageDown}, 2*page + max(page/2, 1)},
		{rune_('u'), page + max(page/2, 1)},
		{Key{Kind: KeyCtrlU}, page},
		{Key{Kind: KeyPageUp}, 0},
		{Key{Kind: KeyPageUp}, 0},
		{rune_('G'), limit},
		{rune_('d'), limit},
		{rune_('g'), 0},
		{Key{Kind: KeyEnd}, limit},
	} {
		press(&m, step.key)
		if m.ShowTop != step.want {
			t.Fatalf("after %+v ShowTop = %d; want %d", step.key, m.ShowTop, step.want)
		}
	}
	if m.LogOffset != 0 {
		t.Errorf("scrolling show moved the log: %d", m.LogOffset)
	}
}

func TestShowReachesEveryLine(t *testing.T) {
	m := model()
	m.Width, m.Height = minWidth, minHeight
	longShow(&m)
	press(&m, rune_('l'), Key{Kind: KeyEnter}, rune_('s'))
	want := m.showLines()
	var seen []string
	for range len(want) + 1 {
		seen = append(seen, visibleShow(&m)...)
		press(&m, rune_('d'))
	}
	for _, w := range want {
		if strings.TrimSpace(w) != "" && !slices.Contains(seen, strings.TrimRight(w, " ")) {
			t.Errorf("paging never showed %q", w)
		}
	}
}

func TestShowScrollsUpAfterTheTextShrinks(t *testing.T) {
	m := model()
	m.Width, m.Height = minWidth, minHeight
	longShow(&m)
	press(&m, rune_('l'), Key{Kind: KeyEnter}, rune_('s'), rune_('G'))
	m.Selected().Reviews[0].Findings = m.Selected().Reviews[0].Findings[:2]
	limit := m.showLimit()
	press(&m, rune_('u'))
	if want := max(limit-m.logPage(), 0); m.ShowTop != want {
		t.Errorf("u after the text shrank left ShowTop at %d; want %d (limit %d)", m.ShowTop, want, limit)
	}
	press(&m, rune_('G'))
	m.Width = 200
	limit = m.showLimit()
	press(&m, Key{Kind: KeyPageUp})
	if want := max(limit-m.logPage(), 0); m.ShowTop != want {
		t.Errorf("page up after a resize left ShowTop at %d; want %d (limit %d)", m.ShowTop, want, limit)
	}
}

func TestSetTasksClearsTypedTextWhenTheQuestionIsAnsweredElsewhere(t *testing.T) {
	m := prompting()
	press(&m, rune_('B'), Key{Kind: KeyDown})
	m.SetTasks([]*task.Record{answered(m.Selected(), "A. Retry")})
	if m.Mode != AnsweringDecision || m.Input != "" || m.DecisionTop != 0 {
		t.Fatalf("mode %v input %q top %d; want the next question with no carried-over text", m.Mode, m.Input, m.DecisionTop)
	}
	if !strings.Contains(m.Message, "answered elsewhere") {
		t.Errorf("message = %q; want it to say why the text was cleared", m.Message)
	}
	m.SetTasks([]*task.Record{m.Selected()})
	press(&m, rune_('A'))
	m.SetTasks([]*task.Record{m.Selected()})
	if m.Input != "A" {
		t.Errorf("a refresh with the same question cleared the text: %q", m.Input)
	}
}

func TestRemovedViewKeyKeepsInboxRows(t *testing.T) {
	m := Model{Width: 100, Height: 30}
	m.SetInbox([]app.InboxEntry{entry("a/b", 1, "Outside the filter")})
	press(&m, rune_('v'))
	if len(m.Inbox) != 1 {
		t.Fatalf("inbox = %+v; want the current rows", m.Inbox)
	}
}

func TestBrowseViewKeyDoesNothing(t *testing.T) {
	var m Model
	if a := press(&m, rune_('v')); a.Kind != ActionNone || m.AllRepos {
		t.Fatalf("v = %+v, all repos %t; want no view change", a, m.AllRepos)
	}
}
