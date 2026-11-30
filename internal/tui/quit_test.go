package tui

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/term"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/task"
)

// quitLimit only ends a test that has already failed.
const quitLimit = 10 * time.Second

// errEnded is what a blocked command returns once it is let go.
var errEnded = errors.New("command ended")

// quitSource blocks every command until block lets it go, and records what the exit
// asks of it.
type quitSource struct {
	stubSource
	entered  chan struct{}
	block    func(ctx context.Context) error
	hurried  chan struct{}
	hurry    func()
	stopping chan struct{}
	stop     func()
	onStop   func()
	launched chan struct{}
}

func newQuitSource() *quitSource {
	s := &quitSource{
		entered: make(chan struct{}, 1), hurried: make(chan struct{}),
		stopping: make(chan struct{}), launched: make(chan struct{}),
	}
	s.hurry = sync.OnceFunc(func() { close(s.hurried) })
	s.stop = sync.OnceFunc(func() { close(s.stopping) })
	s.block = func(context.Context) error { return errEnded }
	return s
}

func (s *quitSource) command(ctx context.Context) error {
	s.entered <- struct{}{}
	return s.block(ctx)
}

func (s *quitSource) HurryLaunches() { s.hurry() }
func (s *quitSource) StopLaunches() <-chan struct{} {
	s.stop()
	if s.onStop != nil {
		s.onStop()
	}
	return s.launched
}
func (s *quitSource) Start(ctx context.Context, _ app.StartRequest) (*task.Record, error) {
	return nil, s.command(ctx)
}
func (s *quitSource) Cancel(ctx context.Context, _ *task.Record) (*task.Record, error) {
	return nil, s.command(ctx)
}
func (s *quitSource) Reset(ctx context.Context, _ *task.Record) (*task.Record, error) {
	return nil, s.command(ctx)
}
func (s *quitSource) Respond(ctx context.Context, _ task.Key, _ string) (*task.Record, error) {
	return nil, s.command(ctx)
}
func (s *quitSource) Resume(ctx context.Context, _ task.Key) (*task.Record, error) {
	return nil, s.command(ctx)
}

// blockedIntake opens with a draft ready to save, and its save is a blocked command.
type blockedIntake struct{ s *quitSource }

func (i blockedIntake) Load(context.Context) (IntakeView, error) {
	return IntakeView{Revision: 1, Draft: &IntakeDraft{Title: "Saved draft"}}, nil
}
func (i blockedIntake) Reply(context.Context, int64, string) (IntakeView, error) {
	return IntakeView{}, nil
}
func (i blockedIntake) Save(ctx context.Context, _ int64) (string, error) {
	return "", i.s.command(ctx)
}
func (i blockedIntake) Discard(ctx context.Context, _ int64) error { return i.s.command(ctx) }

// dashboard is the real Run on pipes.
type dashboard struct {
	t      *testing.T
	in     *os.File
	done   chan error
	cancel context.CancelFunc

	mu    sync.Mutex
	drawn strings.Builder
	more  chan struct{}
}

func runDashboard(t *testing.T, s Source, auto Auto, intake Intake) *dashboard {
	t.Helper()
	mk, restore := makeRaw, restoreTerm
	makeRaw = func(int) (*term.State, error) { return nil, nil }
	restoreTerm = func(int, *term.State) error { return nil }
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &dashboard{t: t, in: inW, done: make(chan error, 1), cancel: cancel, more: make(chan struct{}, 1)}
	read := make(chan struct{})
	go func() {
		defer close(read)
		buf := make([]byte, 4096)
		for {
			n, err := outR.Read(buf)
			d.mu.Lock()
			d.drawn.Write(buf[:n])
			d.mu.Unlock()
			select {
			case d.more <- struct{}{}:
			default:
			}
			if err != nil {
				return
			}
		}
	}()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		d.done <- Run(ctx, Options{In: inR, Out: outW, Source: s, Auto: auto, Intake: intake,
			GitHubEvery: time.Hour, LocalEvery: time.Hour})
	}()
	t.Cleanup(func() {
		cancel()
		inW.Close() // ends the key reader
		select {
		case <-returned:
		case <-time.After(quitLimit):
			t.Error("Run is still going") // its globals are left as they are
			return
		}
		outW.Close()
		<-read
		makeRaw, restoreTerm = mk, restore
	})
	return d
}

func (d *dashboard) press(keys string) {
	d.t.Helper()
	if _, err := d.in.WriteString(keys); err != nil {
		d.t.Fatal(err)
	}
}

// shows waits for text on the screen.
func (d *dashboard) shows(text string) {
	d.t.Helper()
	limit := time.After(quitLimit)
	for {
		d.mu.Lock()
		drawn := d.drawn.String()
		d.mu.Unlock()
		if strings.Contains(drawn, text) {
			return
		}
		select {
		case <-d.more:
		case err := <-d.done:
			d.t.Fatalf("the dashboard exited (%v) before it showed %q", err, text)
		case <-limit:
			d.t.Fatalf("the screen never showed %q", text)
		}
	}
}

// draws waits for n frames of a finishing quit.
func (d *dashboard) draws(n int) {
	d.t.Helper()
	limit := time.After(quitLimit)
	for {
		d.mu.Lock()
		got := strings.Count(d.drawn.String(), "Finishing the last command")
		d.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-d.more:
		case <-limit:
			d.t.Fatalf("drew %d frames, want %d", got, n)
		}
	}
}

func (d *dashboard) wait(what string, ch <-chan struct{}) {
	d.t.Helper()
	select {
	case <-ch:
	case err := <-d.done:
		d.t.Fatalf("the dashboard exited (%v) before %s", err, what)
	case <-time.After(quitLimit):
		d.t.Fatalf("no %s", what)
	}
}

func (d *dashboard) running() {
	d.t.Helper()
	select {
	case err := <-d.done:
		d.t.Fatalf("the dashboard exited (%v)", err)
	default:
	}
}

func (d *dashboard) exits() {
	d.t.Helper()
	select {
	case err := <-d.done:
		if err != nil {
			d.t.Fatal(err)
		}
	case <-time.After(quitLimit):
		d.t.Fatal("the dashboard never exited")
	}
}

func TestQuittingHurriesTheCommandItWaitsFor(t *testing.T) {
	for name, quit := range map[string]string{"q": "q", "ctrl-c": "\x03"} {
		t.Run(name, func(t *testing.T) {
			s := newQuitSource()
			close(s.launched)
			s.recs = []*task.Record{record(10, task.Implementing)}
			saved := make(chan struct{})
			s.block = func(context.Context) error {
				<-s.hurried
				<-saved
				return errEnded
			}
			d := runDashboard(t, s, Auto{}, nil)
			d.press("\tcy")
			d.wait("the command", s.entered)
			d.press(quit)
			d.wait("hurry", s.hurried)
			d.shows("Finishing the last command")
			d.running()
			close(saved)
			d.exits()
		})
	}
}

func TestEveryExitStopsLaunchesAndWaitsForThem(t *testing.T) {
	for name, leave := range map[string]func(*dashboard){
		"q":        func(d *dashboard) { d.press("q") },
		"ctrl-c":   func(d *dashboard) { d.press("\x03") },
		"a signal": func(d *dashboard) { d.cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			s := newQuitSource()
			d := runDashboard(t, s, Auto{}, nil)
			d.shows("foreman")
			leave(d)
			d.wait("stop", s.stopping)
			d.shows("Finishing the last launch")
			d.running()
			close(s.launched)
			d.exits()
		})
	}
}

// quitTimes sets the limits of a quit for one test.
func quitTimes(t *testing.T, grace, settle time.Duration) {
	t.Helper()
	g, s := quitGrace, quitSettle
	quitGrace, quitSettle = grace, settle
	t.Cleanup(func() { quitGrace, quitSettle = g, s })
}

func TestAStalledCommandDoesNotKeepTheDashboardOpen(t *testing.T) {
	inbox := app.InboxReport{Current: []app.InboxEntry{own(1, 0)}, SourcesFresh: true}
	reviewed := inboxReviewed()
	for name, tc := range map[string]struct {
		report app.InboxReport
		rec    *task.Record
		auto   Auto
		keys   []string // pressed once the screen shows the text before each
	}{
		"auto start":     {report: inbox, auto: Auto{Enabled: true, Agent: task.Claude, Max: 1}},
		"cancel":         {rec: record(10, task.Implementing), keys: []string{"a/b", "\tcy"}},
		"help is open":   {rec: record(10, task.Implementing), keys: []string{"a/b", "\tcy", "a/b", "?"}},
		"reset":          {rec: record(10, task.Failed), keys: []string{"a/b", "\tx", "y reset", "y"}},
		"answer":         {rec: asking(10), keys: []string{"a/b", "\t\r", "Retry 4xx?", "\r"}},
		"resume":         {report: reviewed, rec: record(10, task.Reviewed), keys: []string{"feedback", "\r"}},
		"save intake":    {keys: []string{"foreman", "F", "ctrl-d discard", "\t", "y save issue", "y"}},
		"discard intake": {keys: []string{"foreman", "F", "ctrl-d discard", "\x04", "y discard", "y"}},
	} {
		for how, quit := range map[string]struct {
			again string
			grace time.Duration
		}{
			"on its own": {"", time.Millisecond},
			"on ctrl-c":  {"\x03", time.Hour},
		} {
			t.Run(name+" "+how, func(t *testing.T) {
				quitTimes(t, quit.grace, time.Hour)
				s := newQuitSource()
				close(s.launched)
				s.report = tc.report
				if tc.rec != nil {
					s.recs = []*task.Record{tc.rec}
				}
				unwound := make(chan struct{})
				s.block = func(ctx context.Context) error {
					<-ctx.Done()
					close(unwound)
					return ctx.Err()
				}
				d := runDashboard(t, s, tc.auto, blockedIntake{s})
				for i := 0; i+1 < len(tc.keys); i += 2 {
					d.shows(tc.keys[i])
					d.press(tc.keys[i+1])
				}
				d.wait("the command", s.entered)
				d.press("\x03")
				if quit.again != "" {
					d.shows("Finishing the last command")
					d.running()
					d.press(quit.again)
				}
				d.exits()
				select {
				case <-unwound:
				default:
					t.Fatal("the dashboard left the command running")
				}
				select {
				case <-s.stopping:
				default:
					t.Fatal("launches were not stopped")
				}
			})
		}
	}
}

func TestASecondQStopsNothing(t *testing.T) {
	quitTimes(t, time.Hour, time.Hour)
	s := newQuitSource()
	close(s.launched)
	s.recs = []*task.Record{record(10, task.Implementing)}
	saved := make(chan struct{})
	var stopped atomic.Bool
	s.block = func(ctx context.Context) error {
		<-saved
		stopped.Store(ctx.Err() != nil)
		return errEnded
	}
	d := runDashboard(t, s, Auto{}, nil)
	d.press("\tcy")
	d.wait("the command", s.entered)
	d.press("q")
	d.shows("Finishing the last command")
	// Each handled key draws a frame.
	d.press("qqqq")
	d.draws(5)
	close(saved)
	d.exits()
	if stopped.Load() {
		t.Fatal("a second q stopped the command")
	}
}

func TestAStoppedCommandHasTimeToReturn(t *testing.T) {
	quitTimes(t, time.Hour, time.Hour)
	s := newQuitSource()
	close(s.launched)
	s.recs = []*task.Record{record(10, task.Implementing)}
	var returned atomic.Bool
	s.block = func(ctx context.Context) error {
		<-ctx.Done()
		// Longer than a dashboard that does not wait takes to exit. A dashboard that
		// waits passes whatever this is.
		time.Sleep(100 * time.Millisecond)
		returned.Store(true)
		return ctx.Err()
	}
	s.onStop = func() {
		if !returned.Load() {
			t.Error("the dashboard exited before the command it stopped returned")
		}
	}
	d := runDashboard(t, s, Auto{}, nil)
	d.press("\tcy")
	d.wait("the command", s.entered)
	d.press("q")
	d.shows("Finishing the last command")
	d.press("\x03\x03")
	d.shows("Stopping the last command")
	d.exits()
}

func TestACommandThatCannotBeStoppedIsLeftBehind(t *testing.T) {
	quitTimes(t, time.Millisecond, time.Millisecond)
	s := newQuitSource()
	close(s.launched)
	s.recs = []*task.Record{record(10, task.Implementing)}
	ended := make(chan struct{})
	defer close(ended)
	s.block = func(context.Context) error { <-ended; return errEnded }
	d := runDashboard(t, s, Auto{}, nil)
	d.press("\tcy")
	d.wait("the command", s.entered)
	d.press("q")
	d.exits()
}

func TestASignalEndsAQuitThatWaits(t *testing.T) {
	quitTimes(t, time.Hour, time.Hour)
	s := newQuitSource()
	close(s.launched)
	s.recs = []*task.Record{record(10, task.Implementing)}
	ended := make(chan struct{})
	defer close(ended)
	s.block = func(context.Context) error { <-ended; return errEnded }
	d := runDashboard(t, s, Auto{}, nil)
	d.press("\tcy")
	d.wait("the command", s.entered)
	d.press("q")
	d.shows("Finishing the last command")
	d.cancel()
	d.exits()
}

// A launch claimed before the quit gave up on commands is still waited for.
func TestAStoppedCommandsLaunchIsWaitedFor(t *testing.T) {
	quitTimes(t, time.Millisecond, time.Millisecond)
	s := newQuitSource()
	s.recs = []*task.Record{record(10, task.Implementing)}
	s.block = func(context.Context) error { <-s.launched; return errEnded }
	d := runDashboard(t, s, Auto{}, nil)
	d.press("\tcy")
	d.wait("the command", s.entered)
	d.press("q")
	d.shows("Finishing the last launch")
	d.running()
	close(s.launched)
	d.exits()
}

// inboxReviewed is an inbox whose issue can be resumed.
func inboxReviewed() app.InboxReport {
	e := entry("a/b", 10, "feedback")
	e.Delegated, e.State = true, task.Reviewed
	return app.InboxReport{Current: []app.InboxEntry{e}, SourcesFresh: true}
}
