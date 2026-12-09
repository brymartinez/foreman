package tui

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/task"
)

// Auto is how the dashboard starts assigned INBOX issues on its own.
type Auto struct {
	Enabled bool
	Agent   task.Agent
	// Max caps active runs, manual ones included, before auto mode waits for a slot.
	Max int
	// Save keeps the choice for the next launch. Run calls it on each toggle.
	Save func(bool) error
	// LoadErr is why the saved choice could not be read. The dashboard shows it once.
	LoadErr error
}

// SetAuto applies the launch settings.
func (m *Model) SetAuto(a Auto) {
	m.AutoOn, m.AutoAgent, m.AutoMax = a.Enabled, a.Agent, a.Max
	if a.LoadErr != nil {
		m.Message = fmt.Sprintf("! read auto mode: %v; auto mode is on", a.LoadErr)
	}
}

// awaitingTriage reports whether the issue still needs a planning session.
func awaitingTriage(e app.InboxEntry) bool {
	return (autoCandidate(e) || e.LocalTriage && e.Item.Kind == task.Issue && e.Item.State == "open") && !triaged(e)
}

func hasTrackerTriage(e app.InboxEntry) bool {
	return e.Item.Key.Source != task.Local && slices.Contains(e.Item.Labels, "triaged")
}

// autoCandidate is an open issue assigned to the developer that foreman has
// never delegated. FAILED and REVIEWED work also sits in INBOX, but resuming it
// is the developer's call, and so is starting a reset issue again.
func autoCandidate(e app.InboxEntry) bool {
	return e.Item.Kind == task.Issue && e.Item.State == "open" && !e.Delegated && !e.Reset &&
		slices.Contains(e.Item.Reasons, task.Assigned)
}

func eligible(e app.InboxEntry) bool {
	return autoCandidate(e) && triaged(e)
}

func triaged(e app.InboxEntry) bool {
	if e.LocalTriage {
		return e.Triaged
	}
	return slices.Contains(e.Item.Labels, "triaged")
}

// active counts the slots in use: runs in a stage plus starts still in
// flight. A start that has landed but is not yet read from disk stays in starting
// until its result comes back, so it is never missed. Runs from a hidden source count
// too, because the limit covers every run.
func (m *Model) active() int {
	n := len(m.starting)
	for _, rec := range slices.Concat(m.Tasks, m.hidden) {
		if rec.State.Active() && !m.starting[rec.Key] {
			n++
		}
	}
	return n
}

// AutoStarts returns the issues to start now, oldest first, and marks them as
// started. Each is tried once per dashboard session, so a failed start is not
// retried until the dashboard is reopened. The inbox is only as fresh as the last
// refresh, so an issue already in the task list is skipped even when the inbox
// still shows it as never delegated.
func (m *Model) AutoStarts() []app.StartRequest {
	if !m.AutoOn || m.tasksStale || !m.githubFresh || m.AllRepos {
		return nil
	}
	free := m.AutoMax - m.active()
	if free <= 0 {
		return nil
	}
	tracked := map[task.Key]bool{}
	for _, rec := range m.Tasks {
		tracked[rec.Key] = true
	}
	var picks []app.InboxItem
	for _, e := range m.Inbox {
		k := e.Item.Key
		if m.Mode != Browsing && sameInboxIssue(requestKey(m.pending), k) {
			continue
		}
		if eligible(e) && !containsIssue(m.tried, k) && !containsIssue(m.starting, k) && !containsIssue(tracked, k) {
			picks = append(picks, e.Item)
		}
	}
	slices.SortFunc(picks, func(a, b app.InboxItem) int {
		if a.CreatedAt.IsZero() != b.CreatedAt.IsZero() {
			if a.CreatedAt.IsZero() {
				return 1
			}
			return -1
		}
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Key.Repo, b.Key.Repo), cmp.Compare(a.Key.Number, b.Key.Number))
	})
	// Starts in one repository share its managed checkout, which App.Start clones
	// when it is missing, so they go one at a time.
	busy := map[task.Repo]bool{}
	for k := range m.starting {
		busy[k.Repo] = true
	}
	var reqs []app.StartRequest
	for _, it := range picks {
		if len(reqs) == free {
			break
		}
		if busy[it.Key.Repo] {
			continue
		}
		busy[it.Key.Repo] = true
		m.tried = mark(m.tried, it.Key)
		m.starting = mark(m.starting, it.Key)
		// The task list leaves out inactive work such as PR_CLOSED, so only App.Start
		// can see that another command delegated this issue since the refresh. With
		// routing on, the agent is left empty for autoStart to route.
		req := app.StartRequest{Repo: it.Key.Repo, Issue: it.Key.Number, Agent: m.AutoAgent, NewOnly: true}
		if it.Key.Source == task.Local {
			req.Key = it.Key
		}
		if m.RouteOn {
			req.Agent = ""
		}
		reqs = append(reqs, req)
	}
	return reqs
}

// TasksFailed records that the last task read failed. The task list on screen may
// then miss a run that just started, so auto mode cannot count its slots.
func (m *Model) TasksFailed() { m.tasksStale = true }

// Done frees the slot a start or resume held once its result comes back.
func (m *Model) Done(key task.Key) {
	delete(m.starting, key)
}

// wait is an auto start held back: no slot was free, or no suitable profile could run.
type wait struct {
	reason    string
	selection agent.Selection
	unrouted  bool // routing has not chosen for it, so there is nothing to reuse
}

// autoWaiting marks an issue routing held back. It stays tried until the next
// GitHub refresh.
func (m *Model) autoWaiting(key task.Key, reason string, sel agent.Selection) {
	if m.waiting == nil {
		m.waiting = map[task.Key]wait{}
	}
	m.waiting[key] = wait{reason: reason, selection: sel}
}

// autoFull marks an issue that found no free slot. Like a routing wait it stays tried
// until the next refresh, and it keeps what an earlier route chose.
func (m *Model) autoFull(key task.Key, reason string) {
	w, routed := m.waiting[key]
	if !routed {
		w.unrouted = true
	}
	if m.waiting == nil {
		m.waiting = map[task.Key]wait{}
	}
	w.reason = reason
	m.waiting[key] = w
}

// retryWaiting lets auto mode route the waiting issues again after a refresh.
func (m *Model) retryWaiting() {
	for k := range m.waiting {
		delete(m.tried, k)
	}
}

// prior is the selection an earlier route of key made, so a retry skips the selector.
func (m *Model) prior(key task.Key) *agent.Selection {
	w, ok := m.waiting[key]
	if !ok || w.unrouted {
		return nil
	}
	return &w.selection
}

func (m *Model) toggleAuto() Action {
	m.AutoOn = !m.AutoOn
	if m.AutoOn {
		m.Message = "Auto mode on: triaged, assigned issues start on their own."
	} else {
		m.Message = "Auto mode off: running agents keep going."
	}
	return Action{Kind: ActionAuto}
}

func mark(set map[task.Key]bool, key task.Key) map[task.Key]bool {
	if set == nil {
		set = map[task.Key]bool{}
	}
	set[key] = true
	return set
}

// Local issue discovery and delegation have the same UUID before and after a repository is chosen.
func containsIssue(keys map[task.Key]bool, key task.Key) bool {
	if keys[key] {
		return true
	}
	if key.Source == task.Local {
		for known, present := range keys {
			if present && sameInboxIssue(known, key) {
				return true
			}
		}
	}
	return false
}

func sameInboxIssue(a, b task.Key) bool {
	return a == b || a.Source == task.Local && b.Source == task.Local && a.ExternalID == b.ExternalID
}
