package tui

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/task"
)

func awaiting(repo task.Repo, n int, title string) app.InboxEntry {
	e := entry(repo, n, title)
	e.Item.State = "open"
	e.LocalTriage = true
	return e
}

func TestFTriagesTheSelectedIssueAwaitingTriage(t *testing.T) {
	m := Model{Width: 100, Height: 30}
	issue := awaiting("a/b", 1462, "First")
	m.SetInbox([]app.InboxEntry{issue})
	a := press(&m, rune_('f'))
	if a.Kind != ActionPropose || requestKey(a.Start) != issue.Item.Key {
		t.Fatalf("f = %+v; want a branch proposal for %v", a, issue.Item.Key)
	}
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "fix/1462-first"}, nil)
	if !strings.Contains(footer(m), "enter triage") {
		t.Errorf("branch footer = %q; want triage action", footer(m))
	}
	m.Key(rune_(' '))
	m.Key(rune_('x'))
	if a = m.Key(Key{Kind: KeyEnter}); a.Kind != ActionNone || m.Mode != TypingBranch {
		t.Fatalf("invalid branch = %+v in mode %v; want to keep editing", a, m.Mode)
	}
	m.Key(Key{Kind: KeyBackspace})
	m.Key(Key{Kind: KeyBackspace})
	a = press(&m, rune_('-'), rune_('x'), Key{Kind: KeyEnter})
	if a.Kind != ActionTriage || a.Triage != (TriageRequest{Key: issue.Item.Key, Title: "First", BranchName: "fix/1462-first-x"}) {
		t.Fatalf("confirm edited branch = %+v; want to triage the selected issue on the edited branch", a)
	}
	if containsIssue(m.starting, issue.Item.Key) {
		t.Fatal("opening the interview left the branch proposal reserved")
	}
}

func TestTriagedGitHubIssueAwaitsPlan(t *testing.T) {
	e := awaiting("a/b", 1282, "Welcome series")
	e.Item.Labels = []string{"triaged"}
	e.Item.Reasons = []task.InboxReason{task.Assigned}
	m := autoModel(1, e)
	if detail := strings.Join(inboxPane(m).rows[0].lines, " "); !strings.Contains(detail, "awaiting plan") || strings.Contains(detail, "awaiting triage") {
		t.Errorf("inbox detail = %q; want awaiting plan", detail)
	}
	if starts := m.AutoStarts(); len(starts) != 0 {
		t.Errorf("auto starts = %v; want none before plan confirmation", starts)
	}
	if action := press(&m, Key{Kind: KeyEnter}); action.Kind != ActionNone || !strings.Contains(m.Message, "Awaiting plan") {
		t.Errorf("Enter = %v, message %q; want awaiting plan", action.Kind, m.Message)
	}
	if action := press(&m, rune_('f')); action.Kind != ActionPropose || requestKey(action.Start) != e.Item.Key {
		t.Errorf("f = %+v; want a branch proposal before planning for %v", action, e.Item.Key)
	}
}

func TestFTriagesALocalIssueByItsStableID(t *testing.T) {
	e := awaiting("", 0, "Local work")
	e.Item.Key = task.Key{Source: task.Local, ExternalID: "L-0000002A"}
	m := Model{Width: 100, Height: 30}
	m.SetInbox([]app.InboxEntry{e})
	a := press(&m, rune_('f'))
	if a.Kind != ActionRepository || requestKey(a.Start) != e.Item.Key {
		t.Fatalf("f on a local issue = %+v; want repository choice for %v", a, e.Item.Key)
	}
	m.RepositoryProposed(a.ProposalSeq, app.RepositoryProposal{Repo: "a/b"}, nil)
	a = press(&m, Key{Kind: KeyEnter})
	key := e.Item.Key
	key.Repo = "a/b"
	if a.Kind != ActionPropose || requestKey(a.Start) != key {
		t.Fatalf("confirm repository = %+v; want branch proposal for %v", a, key)
	}
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "fix/local-work"}, nil)
	if a = press(&m, Key{Kind: KeyEnter}); a.Kind != ActionTriage || a.Triage.Key != key || a.Triage.BranchName != "fix/local-work" {
		t.Fatalf("confirm branch = %+v; want triage with resolved repository and branch", a)
	}
}

func TestTriageOfFailedDelegationKeepsItsBranch(t *testing.T) {
	e := awaiting("a/b", 1462, "Retry")
	e.Delegated, e.State = true, task.Failed
	m := Model{Width: 100, Height: 30}
	m.SetInbox([]app.InboxEntry{e})
	if a := press(&m, rune_('f')); a.Kind != ActionTriage || a.Triage.Key != e.Item.Key || a.Triage.BranchName != "" {
		t.Fatalf("f on a failed delegation = %+v; want triage with no new branch choice", a)
	}
}

func TestCancelTriageBranchAndDelegateAnotherIssue(t *testing.T) {
	m := Model{Width: 100, Height: 30}
	triageIssue := awaiting("a/b", 1462, "First")
	readyIssue := awaiting("a/b", 1463, "Second")
	readyIssue.Triaged = true
	m.SetInbox([]app.InboxEntry{triageIssue, readyIssue})
	a := press(&m, rune_('f'))
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "fix/1462-first"}, nil)
	a = press(&m, Key{Kind: KeyEscape}, Key{Kind: KeyDown}, Key{Kind: KeyEnter}, rune_('1'), Key{Kind: KeyEnter})
	if a.Kind != ActionPropose || requestKey(a.Start) != readyIssue.Item.Key {
		t.Fatalf("delegate after canceling triage = %+v; want a branch proposal for %v", a, readyIssue.Item.Key)
	}
	m.Proposed(a.ProposalSeq, app.BranchProposal{Name: "fix/1463-second"}, nil)
	if a = press(&m, Key{Kind: KeyEnter}); a.Kind != ActionStart || a.Start.BranchName != "fix/1463-second" {
		t.Fatalf("confirm regular branch after canceling triage = %+v; want start", a)
	}
}

func TestFOnlyActsOnOpenUndelegatedIssuesAwaitingTriage(t *testing.T) {
	triaged := awaiting("a/b", 1, "Triaged")
	triaged.Triaged = true
	delegated := awaiting("a/b", 2, "Delegated")
	delegated.Delegated = true
	closed := awaiting("a/b", 3, "Closed")
	closed.Item.State = "closed"
	pr := awaiting("a/b", 4, "A PR")
	pr.Item.Kind = task.PullRequest
	broken := awaiting("a/b", 5, "Broken")
	broken.TriageError = "invalid confirmed triage record"
	for name, e := range map[string]app.InboxEntry{"triaged": triaged, "delegated": delegated, "closed": closed, "pull request": pr, "broken record": broken} {
		m := Model{Width: 100, Height: 30}
		m.SetInbox([]app.InboxEntry{e})
		if a := press(&m, rune_('f')); a.Kind != ActionNone || m.Message == "" {
			t.Errorf("%s: f = %+v, message %q; want no session and a reason", name, a, m.Message)
		}
	}
	m := Model{Width: 100, Height: 30}
	m.SetInbox([]app.InboxEntry{awaiting("a/b", 1, "First")})
	m.SetTasks([]*task.Record{record(10, task.Implementing)})
	m.Focus = TaskPane
	if a := press(&m, rune_('f')); a.Kind != ActionNone {
		t.Errorf("f in the task pane = %+v", a)
	}
	empty := Model{Width: 100, Height: 30}
	if a := press(&empty, rune_('f')); a.Kind != ActionNone || empty.Message == "" {
		t.Errorf("f with an empty inbox = %+v, message %q", a, empty.Message)
	}
}

func TestShiftFStartsLocalIntakeFromAnywhere(t *testing.T) {
	for _, focus := range []Pane{InboxPane, TaskPane} {
		m := model()
		m.Focus = focus
		if a := press(&m, rune_('F')); a.Kind != ActionLoadIntake || m.intake.panel != intakeChat {
			t.Errorf("F with focus %v = %+v", focus, a)
		}
	}
}

func TestCStillCancelsAndFDoesNotShadowIt(t *testing.T) {
	m := model()
	m.Focus = TaskPane
	if a := press(&m, rune_('c')); a.Kind != ActionNone || m.Mode != ConfirmingCancel {
		t.Fatalf("c = %+v, mode %v; want the cancel confirmation", a, m.Mode)
	}
}

func TestHelpAndFooterListTheTriageKeys(t *testing.T) {
	m := model()
	m.Width = 200
	if got := footer(m); !strings.Contains(got, "f triage") || !strings.Contains(got, "F chat") {
		t.Errorf("footer = %q", got)
	}
	var f, shiftF bool
	for _, k := range helpKeys {
		f = f || k.keys == "f"
		shiftF = shiftF || k.keys == "F"
	}
	if !f || !shiftF {
		t.Error("the help screen does not list f and F")
	}
}

func TestTriageMessageSaysHowTheSessionEnded(t *testing.T) {
	if got := triageMessage(nil); !strings.Contains(got, "Triage session ended") {
		t.Errorf("triage = %q", got)
	}
	if got := triageMessage(os.ErrInvalid); !strings.HasPrefix(got, "! triage session:") {
		t.Errorf("failure = %q", got)
	}
}

// A paused reader must leave the session's keystrokes in the terminal's buffer.
func TestPausedInputLeavesBytesUnreadUntilResumed(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	in := &pausable{f: r}
	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 16)
		n, _ := in.Read(buf)
		got <- string(buf[:n])
	}()
	time.Sleep(120 * time.Millisecond) // the reader is polling an empty pipe
	start := time.Now()
	in.Pause()
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Pause took %v; it must wait only for a poll", took)
	}
	w.WriteString("x")
	select {
	case s := <-got:
		t.Fatalf("a paused reader took %q from the session", s)
	case <-time.After(250 * time.Millisecond):
	}
	in.Resume()
	select {
	case s := <-got:
		if s != "x" {
			t.Fatalf("read %q, want the byte that waited", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the reader never resumed")
	}
}
