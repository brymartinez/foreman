package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/logs"
	"github.com/brymartinez/foreman/internal/task"
)

// logChunk bounds one read of a runner log: the tail read when a log opens, and each
// read of older lines as the reader scrolls back. A task that runs for hours writes far
// more than a pane can show. Tests shrink it.
var logChunk int64 = 128 << 10

// makeRaw and restoreTerm switch the terminal's mode. Tests replace them to run the
// dashboard on pipes.
var makeRaw, restoreTerm = term.MakeRaw, term.Restore

type Options struct {
	In          *os.File
	Out         *os.File
	Source      Source
	IssueSource task.Source
	// GitHubEvery is how often the searches, the gate, and the cleanup run.
	GitHubEvery time.Duration
	// LocalEvery is how often the task files and the selected log are re-read.
	LocalEvery time.Duration
	Auto       Auto
	// Route says routing.yaml is in use, even one that failed to load: Route then
	// reports the error rather than starting with the wrong agent.
	Route bool
	// Version is the foreman version the help shows.
	Version string
	// TaskFile is the path of a task's file, for the reset confirmation.
	TaskFile func(task.Key) string
	// Triage runs an interactive triage session on the terminal and returns when it
	// ends. The dashboard has given the terminal up for the call and takes it back.
	Triage func(ctx context.Context, req TriageRequest) error
	Intake Intake
}

// result is one finished background call. The event loop owns the model, so a
// goroutine never writes to it.
type result struct {
	report  *app.InboxReport
	message string
	err     error
	// finished marks a Start, Cancel, or answer coming back, which quitting waits for. A
	// refresh does not write anything, so it is safe to abandon.
	finished bool
	// key is the issue a start or resume was for, so its auto mode slot can be freed.
	key task.Key
	// auto marks a start auto mode made rather than the developer.
	auto bool
	// reset is the issue a reset discarded the run of.
	reset task.Key
	// respond marks an answer coming back; answered is the record it left.
	respond  bool
	answered *task.Record
	// allRepos is the view a refresh fetched.
	allRepos bool
	// routed is a manual route's result, for the request numbered routeSeq.
	routed      *app.Decision
	routeSeq    int
	repository  *app.RepositoryProposal
	proposal    *app.BranchProposal
	proposalSeq int
	// wait is why an auto start was held back; selection is what routing chose. full
	// says no slot was free, so nothing was routed.
	full      bool
	wait      string
	selection agent.Selection
	// historyLoad marks a PR history load coming back, for the allRepos view.
	// historySeq numbers the request, so only the latest one is shown.
	historyLoad     bool
	historySeq      int
	history         []app.HistoryRow
	historyWarnings []error
	intake          ActionKind
	intakeView      IntakeView
	intakeID        string
	intakeDiscarded bool
}

// staleView reports a refresh fetched for the view the developer has since left.
func (r result) staleView(m *Model) bool {
	return r.report != nil && r.allRepos != m.AllRepos
}

// Run draws the dashboard on o.Out until the user quits or signalled ends. It puts the
// terminal in raw mode and restores it, so the caller must have checked that
// o.In and o.Out are terminals.
func Run(signalled context.Context, o Options) (err error) {
	ctx, cancel := context.WithCancel(signalled)
	defer cancel()

	state, err := makeRaw(int(o.In.Fd()))
	if err != nil {
		return fmt.Errorf("put the terminal in raw mode: %w", err)
	}
	pasteEnabled := false
	defer func() {
		if pasteEnabled {
			fmt.Fprint(o.Out, disablePaste)
		}
		// Restore the terminal even on a panic, so the shell stays usable.
		fmt.Fprint(o.Out, showCursor+leaveAlt)
		if restoreErr := restoreTerm(int(o.In.Fd()), state); err == nil {
			err = restoreErr
		}
	}()
	fmt.Fprint(o.Out, enterAlt+hideCursor+clear)

	// The message line starts empty and only ever holds a result or an error. The
	// header carries the loading state, so there is no first message to go stale.
	var m Model
	m.Width, m.Height = size(o.Out)
	m.SetAuto(o.Auto)
	m.RouteOn, m.Version, m.TaskFile = o.Route, o.Version, o.TaskFile
	m.IssueSource = o.IssueSource

	keys := make(chan Key, 64)
	input := &pausable{f: o.In}
	go readKeys(ctx, input, keys, escapeWait)
	results := make(chan result, 8)
	// pending counts Start, Cancel, and Respond calls in flight. Quitting waits for
	// them: App.Start records the first stage before it spawns the runner, so exiting
	// in that window would leave a task with no runner that nothing reaps.
	pending := 0

	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)
	defer signal.Stop(resize)

	local := time.NewTicker(o.LocalEvery)
	defer local.Stop()
	remote := time.NewTicker(o.GitHubEvery)
	defer remote.Stop()

	// A refresh starts queued runs and relaunches others. Every way out waits for the
	// launches under way, so none leaves a task claimed with no runner.
	defer func() { awaitLaunches(o.Out, &m, o.Source.StopLaunches()) }()

	refreshAfterSave := false
	refresh := func() {
		if m.Refreshing {
			return
		}
		m.beginRefresh()
		allRepos := m.AllRepos
		go func() {
			report, err := o.Source.InboxSources(ctx, o.IssueSource)
			results <- result{report: &report, err: err, allRepos: allRepos}
		}()
	}
	reloadHistory := func() {
		allRepos, seq := m.AllRepos, m.historySeq
		go func() { results <- loadHistory(ctx, o.Source, allRepos, seq) }()
	}
	refresh()
	readLocal(ctx, o.Source, &m)
	screen := painter{out: o.Out}
	screen.paint(m)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-resize:
			m.Width, m.Height = size(o.Out)
			screen.resize()
		case <-local.C:
			readLocal(ctx, o.Source, &m)
			// A run that left its stages frees its slot here, without waiting for GitHub.
			pending += launchAuto(ctx, o.Source, &m, results)
		case <-remote.C:
			refresh()
		case r := <-results:
			if r.finished {
				pending--
			}
			stale := r.staleView(&m)
			pending += settle(ctx, o.Source, &m, r, results)
			if r.intake == ActionSaveIntake && r.err == nil {
				refreshAfterSave = m.Refreshing
				refresh()
			}
			if stale || (refreshAfterSave && r.report != nil) {
				refreshAfterSave = false
				refresh()
			}
		case k := <-keys:
			before := m.Selected()
			wasOpen := m.LogOpen
			src, _ := m.logSource()
			switch a := m.Key(k); a.Kind {
			case ActionQuit:
				// A command still launching a runner must not hold the exit for long.
				o.Source.HurryLaunches()
				return finish(signalled, cancel, o.Out, &m, keys, results, pending)
			case ActionRefresh:
				refresh()
			case ActionToggleView:
				refresh()
				if m.HistoryOpen {
					reloadHistory()
				}
			case ActionLoadHistory:
				reloadHistory()
			case ActionStart:
				req := a.Start
				pending++
				go func() { results <- start(ctx, o.Source, req, false) }()
			case ActionRepository:
				req, seq := a.Start, a.ProposalSeq
				go func() {
					p, err := o.Source.ProposeRepository(ctx, req.Key)
					results <- result{repository: &p, proposalSeq: seq, err: err}
				}()
			case ActionPropose:
				req, seq := a.Start, a.ProposalSeq
				go func() { results <- propose(ctx, o.Source, req, seq) }()
			case ActionRoute:
				req, seq := a.Route, a.RouteSeq
				go func() { results <- route(ctx, o.Source, req, seq) }()
			case ActionCancel:
				rec := a.Cancel
				pending++
				go func() { results <- stop(ctx, o.Source, rec) }()
			case ActionReset:
				rec := a.Reset
				pending++
				go func() { results <- resetDone(ctx, o.Source, rec) }()
			case ActionResume:
				key := a.Resume
				pending++
				go func() { results <- resume(ctx, o.Source, key) }()
			case ActionRespond:
				key, raw := a.Respond, a.Answer
				pending++
				go func() { results <- respond(ctx, o.Source, key, raw) }()
			case ActionLoadIntake, ActionReplyIntake, ActionSaveIntake, ActionDiscardIntake:
				if o.Intake == nil {
					apply(&m, result{intake: a.Kind, err: fmt.Errorf("local issue intake is unavailable")})
					break
				}
				finished := a.Kind == ActionSaveIntake || a.Kind == ActionDiscardIntake
				if finished {
					pending++
				}
				go func() {
					r := runIntake(ctx, o.Intake, a)
					r.finished = finished
					results <- r
				}()
			case ActionTriage:
				if o.Triage == nil {
					m.Message = "! triage sessions are not available"
					break
				}
				req := a.Triage
				sessionErr, termErr := handoff(o, input, &state, func() error { return o.Triage(ctx, req) })
				if termErr != nil {
					return termErr
				}
				screen.resize()
				m.Message = triageMessage(sessionErr)
				// The session may have confirmed triage.
				refresh()
			case ActionReadLog:
				readLog(&m)
			case ActionLoadOlder:
				loadOlder(&m)
			case ActionAuto:
				if o.Auto.Save != nil {
					if err := o.Auto.Save(m.AutoOn); err != nil {
						m.Message = "! save auto mode: " + err.Error()
					}
				}
				pending += launchAutoFresh(ctx, o.Source, &m, results)
			}
			if now, _ := m.logSource(); m.Selected() != before || (!wasOpen && m.LogOpen) || now != src {
				// The heading names the new task, so the body must not still hold the
				// old task's lines until the next local tick.
				readLog(&m)
			}
		}
		if intakeOpen := m.intake.panel != intakeClosed; intakeOpen != pasteEnabled {
			pasteEnabled = intakeOpen
			if pasteEnabled {
				fmt.Fprint(o.Out, enablePaste)
			} else {
				fmt.Fprint(o.Out, disablePaste)
			}
		}
		screen.paint(m)
	}
}

func triageMessage(err error) string {
	if err != nil {
		return "! triage session: " + err.Error()
	}
	return "Triage session ended. The inbox is refreshing."
}

// painter writes Run's frames. A paused log gets one frame with its indicator, then
// nothing, so a mouse selection in the terminal survives refreshes and log reads.
type painter struct {
	out    io.Writer
	frozen bool
	// held marks a resize that came while frozen; its clear waits for the next frame.
	held bool
}

func (p *painter) resize() {
	if p.frozen {
		p.held = true
		return
	}
	fmt.Fprint(p.out, clear)
}

func (p *painter) paint(m Model) {
	if p.frozen && m.LogPaused {
		return
	}
	if p.held {
		fmt.Fprint(p.out, clear)
		p.held = false
	}
	draw(p.out, Frame(m))
	p.frozen = m.LogPaused
}

// quitGrace is how long a quit waits for the commands in flight before it stops them,
// and quitSettle how long a stopped command then has to return: longer than
// internal/subprocess takes to kill a command, and SQLite to give up on a lock. Tests
// shorten them.
var (
	quitGrace  = 30 * time.Second
	quitSettle = 20 * time.Second
)

// finish waits for the commands in flight, so a quit right after a key still does what
// the key asked. After quitGrace, or on ctrl-c, stop cancels them: what is not saved
// yet is given up, and awaitLaunches covers what is. It waits for a stopped command to
// return, so none leaves a child process behind, but not past quitSettle. A second q
// changes nothing, because it is easily pressed by accident. ctx ends on a signal
// alone, and then nothing is waited for.
func finish(ctx context.Context, stop context.CancelFunc, out io.Writer, m *Model, keys <-chan Key, results <-chan result, pending int) error {
	// Not every screen has the message line.
	m.intake.panel, m.HelpOpen, m.Mode = intakeClosed, false, Browsing
	message := "Finishing the last command… ctrl-c stops it"
	limit, stopped := time.After(quitGrace), false
	for pending > 0 {
		m.Message = message
		draw(out, Frame(*m))
		giveUp := false
		select {
		case <-ctx.Done():
			return nil
		case <-limit:
			if stopped {
				return nil
			}
			giveUp = true
		case k := <-keys:
			giveUp = k.Kind == KeyCtrlC
		case r := <-results:
			if r.finished {
				pending--
				m.Done(r.key)
			}
			apply(m, r)
		}
		if giveUp && !stopped {
			stop()
			message = "Stopping the last command…"
			limit, stopped = time.After(quitSettle), true
		}
	}
	return nil
}

// awaitLaunches blocks until done closes, saying why when that is not at once.
func awaitLaunches(out io.Writer, m *Model, done <-chan struct{}) {
	select {
	case <-done:
		return
	default:
	}
	m.Message = "Finishing the last launch or reset…"
	draw(out, Frame(*m))
	<-done
}

// settle applies a background result and returns how many auto starts it launched.
// A failed refresh starts nothing.
func settle(ctx context.Context, s Source, m *Model, r result, results chan<- result) int {
	if r.finished {
		m.Done(r.key)
	}
	stale := r.staleView(m)
	apply(m, r)
	if r.respond || r.historyLoad {
		// The last answer opens the log, and a history load can move the selected
		// attempt's range, so the log is read now rather than on the next tick.
		readLog(m)
	}
	if !r.finished && (r.report == nil || r.err != nil || stale) {
		return 0
	}
	return launchAutoFresh(ctx, s, m, results)
}

// launchAutoFresh re-reads the task files before auto mode counts slots. A start
// that just came back, or a run another foreman command started during a refresh,
// is then counted, so auto mode never goes past its limit on a stale task list.
func launchAutoFresh(ctx context.Context, s Source, m *Model, results chan<- result) int {
	if !m.AutoOn {
		return 0
	}
	readLocal(ctx, s, m)
	return launchAuto(ctx, s, m, results)
}

// launchAuto starts what auto mode picks, each in its own goroutine like a manual
// start, and returns how many it launched so quitting waits for them.
func launchAuto(ctx context.Context, s Source, m *Model, results chan<- result) int {
	reqs := m.AutoStarts()
	for _, req := range reqs {
		prior := m.prior(requestKey(req))
		go func() { results <- autoStart(ctx, s, req, prior) }()
	}
	return len(reqs)
}

func apply(m *Model, r result) {
	if r.intake != ActionNone {
		m.applyIntake(r)
		return
	}
	if r.staleView(m) {
		m.Refreshing = false
		return
	}
	if r.routed != nil {
		m.Routed(r.routeSeq, *r.routed, r.err)
		return
	}
	if r.repository != nil {
		m.RepositoryProposed(r.proposalSeq, *r.repository, r.err)
		return
	}
	if r.proposal != nil {
		m.Proposed(r.proposalSeq, *r.proposal, r.err)
		return
	}
	if r.historyLoad {
		// r or v while the load ran asked for a newer load, which is on its way.
		if r.historySeq == m.historySeq {
			m.SetHistory(r.history, r.historyWarnings, r.err)
		}
		return
	}
	if r.report != nil {
		m.Refreshing = false
		m.RefreshedAt = time.Now()
		m.githubFresh = r.err == nil && r.report.SourcesFresh
		if r.err == nil {
			m.SetInbox(app.Delegable(*r.report))
			m.Warnings = r.report.Warnings
			if !r.report.SourcesFresh && len(r.report.Warnings) > 0 {
				m.Message = "! " + r.report.Warnings[0].Error()
			} else {
				if strings.HasPrefix(m.Message, "! local issues refresh:") || strings.HasPrefix(m.Message, "! GitHub refresh:") {
					m.Message = ""
				}
				m.retryWaiting()
			}
		}
	}
	if r.auto && r.finished {
		switch {
		case r.full:
			m.autoFull(r.key, r.wait)
		case r.wait != "":
			m.autoWaiting(r.key, r.wait, r.selection)
		default:
			delete(m.waiting, r.key)
		}
	}
	if r.reset != (task.Key{}) {
		m.ResetDone(r.reset)
	}
	if r.respond {
		if r.err != nil {
			m.AnswerFailed()
		} else {
			m.Answered(r.answered)
		}
	}
	switch {
	case r.err != nil:
		m.Message = "! " + r.err.Error()
	case r.auto && !strings.HasPrefix(r.message, "!") && strings.HasPrefix(m.Message, "!"):
		// Auto starts land in bursts. A failed one stays on screen while the rest
		// succeed; the task list shows those.
	case r.message != "":
		m.Message = r.message
	}
}

func start(ctx context.Context, s Source, req app.StartRequest, auto bool) result {
	r := startResult(ctx, s, req)
	r.key = requestKey(req)
	r.auto, r.finished = auto, true
	if !auto {
		return r
	}
	if r.err != nil {
		r.err = fmt.Errorf("auto: %w", r.err)
	} else if msg, ok := strings.CutPrefix(r.message, "! "); ok {
		r.message = "! auto: " + msg
	} else {
		r.message = "auto: " + r.message
	}
	return r
}

func requestKey(req app.StartRequest) task.Key {
	if req.Key != (task.Key{}) {
		return req.Key
	}
	return task.Key{Repo: req.Repo, Number: req.Issue}
}

// route asks App.Route for a manual start's profile. It writes nothing, so it is not
// counted as pending.
func route(ctx context.Context, s Source, req app.RouteRequest, seq int) result {
	d, err := s.Route(ctx, req)
	if err != nil {
		err = fmt.Errorf("route %s#%d: %w", req.Repo, req.Issue, err)
	}
	return result{routed: &d, routeSeq: seq, err: err}
}

func propose(ctx context.Context, s Source, req app.StartRequest, seq int) result {
	p, err := s.ProposeBranch(ctx, req)
	return result{proposal: &p, proposalSeq: seq, err: err}
}

// autoStart routes an auto start that has no agent, then starts it with the chosen
// profile. When no suitable profile can run, nothing starts and the result says why.
func autoStart(ctx context.Context, s Source, req app.StartRequest, prior *agent.Selection) result {
	key := requestKey(req)
	// Held through routing and the branch proposal, so a queued start in a running
	// refresh cannot take this slot.
	slot, err := s.ReserveSlot(ctx, key)
	switch {
	case errors.Is(err, app.ErrNoSlot):
		name := fmt.Sprintf("%s#%d", req.Repo, req.Issue)
		if key.Source == task.Local {
			name = key.ExternalID
		}
		return result{message: fmt.Sprintf("! auto: %s waits: %v", name, err), wait: err.Error(), full: true, key: key, auto: true, finished: true}
	case err != nil:
		return result{err: fmt.Errorf("auto: %w", err), key: key, auto: true, finished: true}
	}
	defer slot.Release()
	req.Slot = slot
	if req.Key.Source == task.Local && req.Repo == "" {
		p, err := s.ProposeRepository(ctx, req.Key)
		if err != nil {
			return result{err: fmt.Errorf("auto: repository selection: %w", err), key: key, auto: true, finished: true}
		}
		if p.Repo == "" {
			return result{message: "! auto: repository needs a choice: " + p.Reason, wait: p.Reason, key: key, auto: true, finished: true}
		}
		req.Repo, req.Key.Repo = p.Repo, p.Repo
	}
	var selection agent.Selection
	if req.Agent == "" {
		d, err := s.Route(ctx, app.RouteRequest{Key: req.Key, Repo: req.Repo, Issue: req.Issue, Prior: prior})
		switch {
		case err != nil:
			return result{err: fmt.Errorf("auto: route %s#%d: %w", req.Repo, req.Issue, err), key: key, auto: true, finished: true}
		case d.Profile == nil:
			return result{message: fmt.Sprintf("! auto: %s#%d waits: %s", req.Repo, req.Issue, d.Wait), wait: d.Wait, selection: d.Selection, key: key, auto: true, finished: true}
		}
		req.Profile, req.RouteReason = d.Profile, d.Reason
		selection = d.Selection
	}
	p, err := s.ProposeBranch(ctx, req)
	if err != nil {
		return result{err: fmt.Errorf("auto: branch proposal %s#%d: %w", req.Repo, req.Issue, err), key: key, auto: true, finished: true}
	}
	if p.Uncertain {
		reason := "branch needs a choice: " + p.Reason
		return result{message: fmt.Sprintf("! auto: %s#%d waits: %s", req.Repo, req.Issue, reason), wait: reason, selection: selection, key: key, auto: true, finished: true}
	}
	req.BranchName = p.Name
	r := start(ctx, s, req, true)
	r.key = key
	return r
}

func startResult(ctx context.Context, s Source, req app.StartRequest) result {
	if req.ContextFile != "" {
		// The runner a later answer spawns reads this path from its own working
		// directory, so store it absolute.
		abs, err := filepath.Abs(req.ContextFile)
		if err != nil {
			return result{err: fmt.Errorf("context file %s: %w", req.ContextFile, err), finished: true}
		}
		req.ContextFile = abs
	}
	rec, err := s.Start(ctx, req)
	if err != nil {
		return result{err: fmt.Errorf("start %s#%d: %w", req.Repo, req.Issue, err), finished: true}
	}
	if rec.State == task.Failed {
		return result{message: fmt.Sprintf("! %s could not start: %s", recordRef(rec), rec.LastOutcome.Summary), finished: true}
	}
	if p := rec.Delegation.Profile; p != nil {
		return result{message: fmt.Sprintf("Started %s with profile %s on %s", recordRef(rec), p.Name, rec.Delegation.Branch), finished: true}
	}
	return result{message: fmt.Sprintf("Started %s on %s", recordRef(rec), rec.Delegation.Branch), finished: true}
}

func recordRef(rec *task.Record) string {
	if rec.Source == task.Local {
		return fmt.Sprintf("%s · %s", rec.Repo, rec.Identifier)
	}
	return fmt.Sprintf("%s#%d", rec.Repo, rec.Number)
}

// resume puts a REVIEWED task back to work on the comments on its pull request. Like
// start, it is counted as pending, because App.Resume records IMPLEMENTING before it
// spawns the runner.
func resume(ctx context.Context, s Source, key task.Key) result {
	r := resumeResult(ctx, s, key)
	r.key = key
	return r
}

func resumeResult(ctx context.Context, s Source, key task.Key) result {
	rec, err := s.Resume(ctx, key)
	if err != nil {
		return result{err: fmt.Errorf("resume %s#%d: %w", key.Repo, key.Number, err), finished: true}
	}
	if rec.State == task.Failed {
		return result{message: fmt.Sprintf("! %s#%d could not resume: %s", rec.Repo, rec.Number, rec.LastOutcome.Summary), finished: true}
	}
	return result{message: fmt.Sprintf("Resumed %s#%d on PR #%d", rec.Repo, rec.Number, rec.Delegation.PR), finished: true}
}

// respond records an answer typed in the dashboard through App.Respond, so it is
// resolved by the same rules as every answer. It is counted as pending, because
// the last answer records the next stage before App.Respond spawns the runner.
func respond(ctx context.Context, s Source, key task.Key, raw string) result {
	r := respondResult(ctx, s, key, raw)
	r.key, r.respond, r.finished = key, true, true
	return r
}

func respondResult(ctx context.Context, s Source, key task.Key, raw string) result {
	rec, err := s.Respond(ctx, key, raw)
	if err != nil {
		return result{err: fmt.Errorf("answer %s#%d: %w", key.Repo, key.Number, err)}
	}
	r := result{answered: rec}
	switch {
	case rec.State == task.NeedsDecision:
		n := rec.PendingCount()
		r.message = fmt.Sprintf("Recorded the answer for %s#%d; %d %s still waiting", rec.Repo, rec.Number, n, plural(n, "question", "questions"))
	case rec.State == task.Failed:
		r.message = fmt.Sprintf("! %s#%d could not resume: %s", rec.Repo, rec.Number, rec.LastOutcome.Summary)
	default:
		r.message = fmt.Sprintf("Resumed %s#%d with the answers", rec.Repo, rec.Number)
	}
	return r
}

// loadHistory reads the PR history. It writes nothing, so it is not counted as pending.
func loadHistory(ctx context.Context, s Source, allRepos bool, seq int) result {
	rows, warnings, err := s.History(ctx, allRepos)
	return result{historyLoad: true, historySeq: seq, history: rows, historyWarnings: warnings, err: err, allRepos: allRepos}
}

// resetDone discards a FAILED task's local run. A reset that fails after saving the
// PR link still returns the record, and the issue goes back to INBOX with the error.
func resetDone(ctx context.Context, s Source, rec *task.Record) result {
	updated, err := s.Reset(ctx, rec)
	r := result{finished: true}
	if updated != nil {
		r.reset = updated.Key
	}
	if err != nil {
		r.err = fmt.Errorf("reset %s#%d: %w", rec.Repo, rec.Number, err)
		return r
	}
	r.message = fmt.Sprintf("Reset %s#%d; start it from INBOX", rec.Repo, rec.Number)
	if updated.Reset != nil && updated.Reset.PR != 0 {
		r.message += fmt.Sprintf(" with PR #%d as context", updated.Reset.PR)
	}
	return r
}

func stop(ctx context.Context, s Source, rec *task.Record) result {
	updated, err := s.Cancel(ctx, rec)
	if err != nil {
		return result{err: fmt.Errorf("cancel %s#%d: %w", rec.Repo, rec.Number, err), finished: true}
	}
	return result{message: fmt.Sprintf("Cancelled %s#%d; the branch and worktree are kept", updated.Repo, updated.Number), finished: true}
}

// readLocal re-reads the task files and the selected task's log. Both are local, so
// this runs on the event loop rather than in a goroutine.
func readLocal(ctx context.Context, s Source, m *Model) {
	recs, err := s.Tasks(ctx)
	if err != nil {
		m.Message = "! " + err.Error()
		m.TasksFailed()
		return
	}
	m.SetTasks(recs)
	readLog(m)
}

// readLog brings the open log up to date: the selected task's runner log, or the
// selected history row's part of its task log. It reads the tail when the log is new
// to the pane, and after that only the bytes the runner has added, so older lines
// loaded by scrolling back stay. Moving the cursor calls it too, so the pane never
// shows one task's lines under another task's heading.
func readLog(m *Model) {
	src, ok := m.logSource()
	if !ok {
		m.clearLog()
		return
	}
	if err := appendLog(m, src); err != nil {
		m.clearLog()
		m.LogErr = err.Error()
	}
}

func appendLog(m *Model, src logSource) error {
	f, err := os.Open(src.path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	end := size
	if src.ceil > 0 && src.ceil < size {
		end = src.ceil
	}
	if src.path != m.LogPath || src.floor != m.logFloor || src.ceil != m.logCeil || size < m.logEnd {
		// A new log, a new range of it, or one rewritten from the start: read its tail.
		start, err := logs.Back(f, end, logChunk)
		if err != nil {
			return err
		}
		start = max(start, src.floor)
		lines, next, partial, err := logs.Lines(f, start, end, m.LogRaw)
		if err != nil {
			return err
		}
		m.clearLog()
		m.Log, m.LogPath, m.LogAtStart = lines, src.path, start <= src.floor
		m.logStart, m.logEnd, m.logPartial, m.logFloor, m.logCeil = start, next, partial, src.floor, src.ceil
		return nil
	}
	if m.logEnd >= end {
		return nil
	}
	lines, next, partial, err := logs.Lines(f, m.logEnd, end, m.LogRaw)
	if err != nil {
		return err
	}
	before := len(m.Log)
	m.Log = append(m.Log[:len(m.Log)-m.logPartial], lines...)
	m.logEnd, m.logPartial = next, partial
	if m.LogOffset > 0 {
		// The offset counts back from the tail, so a running agent's new lines would
		// slide the view forward while the reader is scrolled back. Move the offset by
		// the growth to hold the same lines on screen until End follows again.
		m.scrollLog(len(m.Log) - before)
	}
	return nil
}

// loadOlder reads chunks of the open log before its oldest loaded line until the
// scroll step that asked for them is taken or the file start is reached. Each chunk
// is bounded; g asks for the whole file. A failed read keeps what is loaded.
func loadOlder(m *Model) {
	for a := (Action{Kind: ActionLoadOlder}); a.Kind == ActionLoadOlder; {
		lines, start, err := readOlder(m.LogPath, m.logFloor, m.logStart, m.LogRaw)
		if err != nil {
			m.logShort = 0
			m.Message = "! read older log lines: " + err.Error()
			return
		}
		a = m.LoadedOlder(lines, start)
	}
}

// readOlder reads the chunk before end, stopping at floor, the first byte the pane
// may show.
func readOlder(path string, floor, end int64, raw bool) ([]string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	start, err := logs.Back(f, end, logChunk)
	if err != nil {
		return nil, 0, err
	}
	start = max(start, floor)
	lines, _, _, err := logs.Lines(f, start, end, raw)
	return lines, start, err
}

// escapeWait is how long bytes that could still grow into a key wait for the rest. A
// terminal writes an arrow key's three bytes at once, so anything slower than this is
// the escape key itself, or a rune the terminal never finished.
const escapeWait = 40 * time.Millisecond

// readKeys decodes stdin into whole keys until stdin ends. A read in progress when Run
// returns cannot be interrupted, so the caller must exit soon after.
func readKeys(ctx context.Context, in io.Reader, out chan<- Key, wait time.Duration) {
	raw := make(chan []byte, 8)
	go readBytes(in, raw)

	var buf []byte
	var paste []byte
	var pasting, pasteTooLarge bool
	// pending ticks only while buf holds bytes that are not yet a whole key.
	var pending <-chan time.Time
	// emit sends every whole key in buf and reports whether to keep reading. What it
	// leaves in buf is a key that is not finished arriving.
	emit := func(final bool) bool {
		for len(buf) > 0 {
			var k Key
			if pasting {
				end := bytes.Index(buf, []byte(pasteEnd))
				n := end
				if end < 0 {
					// Keep only the bytes that could still form the closing marker.
					n = max(len(buf)-len(pasteEnd)+1, 0)
				}
				if !pasteTooLarge && len(paste)+n <= maxIntakeInput {
					paste = append(paste, buf[:n]...)
				} else {
					paste, pasteTooLarge = nil, true
				}
				if end < 0 {
					buf = buf[n:]
					return true
				}
				buf = buf[end+len(pasteEnd):]
				pasting = false
				if pasteTooLarge {
					k = Key{Kind: keyPasteTooLarge}
				} else {
					k = Key{Kind: KeyPaste, Text: pasteText(string(paste))}
				}
				paste, pasteTooLarge = nil, false
			} else {
				decoded, used, ok := DecodeKey(buf, final)
				if !ok {
					return true
				}
				buf = buf[used:]
				if decoded.Kind == keyPasteStart {
					pasting = true
					continue
				}
				k = decoded
			}
			select {
			case out <- k:
			case <-ctx.Done():
				return false
			}
		}
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return
		case b, ok := <-raw:
			if !ok {
				// stdin ended, so nothing more is coming: decode what is left as it is.
				emit(true)
				return
			}
			buf = append(buf, b...)
			if !emit(false) {
				return
			}
			pending = nil
			if len(buf) > 0 && !pasting {
				pending = time.After(wait)
			}
		case <-pending:
			pending = nil
			if !emit(true) {
				return
			}
		}
	}
}

// readBytes copies stdin onto ch until it ends. It is its own goroutine because a
// blocking read cannot be selected on alongside the escape timer.
func readBytes(in io.Reader, ch chan<- []byte) {
	defer close(ch)
	chunk := make([]byte, 64)
	for {
		n, err := in.Read(chunk)
		if n > 0 {
			ch <- append([]byte(nil), chunk[:n]...)
		}
		if err != nil {
			return
		}
	}
}

const (
	enablePaste  = "\x1b[?2004h"
	disablePaste = "\x1b[?2004l"
	enterAlt     = "\x1b[?1049h"
	leaveAlt     = "\x1b[?1049l"
	hideCursor   = "\x1b[?25l"
	showCursor   = "\x1b[?25h"
	clear        = "\x1b[2J"
	home         = "\x1b[H"
	eraseLine    = "\x1b[K"
)

// draw repaints the whole screen. At one frame a second a full repaint inside the
// alternate screen costs nothing and cannot leave stale text behind.
func draw(w io.Writer, lines []string) {
	var b strings.Builder
	b.WriteString(home)
	for i, l := range lines {
		if i > 0 {
			// Only between lines: a newline after the last one scrolls the screen.
			b.WriteString("\r\n")
		}
		b.WriteString(l)
		b.WriteString(eraseLine)
	}
	fmt.Fprint(w, b.String())
}

// size reports the terminal's size, falling back to a common default when the
// ioctl fails, which keeps the dashboard drawable rather than blank.
func size(out *os.File) (int, int) {
	w, h, err := term.GetSize(int(out.Fd()))
	if err != nil || w <= 0 || h <= 0 {
		return 80, 24
	}
	return w, h
}
