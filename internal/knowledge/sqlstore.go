package knowledge

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

// SQLStore keeps every repository's knowledge log, and this host's evaluation
// attempts, in the shared database. knowledge_events only grows: a trigger refuses
// any update or delete, and every write is an insert that ignores an event already
// stored. Everything else is folded from the log when it is read.
type SQLStore struct {
	DB *sql.DB
	// Dir, when set, is where each repository's knowledge.md is rendered, as
	// <Dir>/<owner>/<repo>/knowledge.md. The file is a read-only copy for tools that
	// read guidance without Foreman, such as the triage skill. The database is the
	// source of truth, and nothing reads the file back.
	Dir string
	// Log receives why a proposal was dropped. It never receives the proposal's text.
	Log io.Writer
	// Now dates the ranking; nil is time.Now.
	Now func() time.Time
}

func (s SQLStore) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

type queryer interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
}

// Events reads repo's whole log, in the order the events happened.
func (s SQLStore) Events(repo string) ([]Event, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	return ReadEvents(s.DB, repo)
}

// ReadEvents reads repo's log through q.
func ReadEvents(q queryer, repo string) ([]Event, error) {
	rows, err := q.Query(`SELECT data FROM knowledge_events WHERE repo = ? ORDER BY at, id`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var e Event
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			return nil, fmt.Errorf("knowledge event of %s: %w", repo, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Append adds the events repo's log lacks and returns how many it added. Every
// event must validate. It never changes an event already stored. When it adds
// any, it renders knowledge.md again.
func (s SQLStore) Append(repo string, events ...Event) (int, error) {
	if err := checkRepo(repo); err != nil {
		return 0, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	added, err := AppendEvents(tx, repo, events)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if added > 0 {
		if err := s.WriteGuidance(repo); err != nil && s.Log != nil {
			fmt.Fprintf(s.Log, "knowledge: refresh knowledge.md for %s: %v\n", repo, err)
		}
	}
	return added, nil
}

// AppendEvents is Append through q, for a caller that holds a transaction. It
// leaves knowledge.md to the caller.
func AppendEvents(q queryer, repo string, events []Event) (int, error) {
	added := 0
	for _, e := range events {
		if err := e.Validate(); err != nil {
			return 0, fmt.Errorf("knowledge: %w", err)
		}
		raw, err := json.Marshal(e)
		if err != nil {
			return 0, err
		}
		res, err := q.Exec(`INSERT INTO knowledge_events (repo, id, at, type, data) VALUES (?, ?, ?, ?, ?) ON CONFLICT(repo, id) DO NOTHING`,
			repo, e.ID, e.At.UTC().Format(time.RFC3339Nano), string(e.Type), string(raw))
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, nil
}

// Learnings returns every learning for repo, ranked now, including candidates and
// retired ones.
func (s SQLStore) Learnings(repo string) ([]Learning, error) {
	events, err := s.Events(repo)
	if err != nil {
		return nil, err
	}
	return Fold(events, s.now()), nil
}

// newestEvaluations returns each task's newest evaluation.
func newestEvaluations(events []Event) []Evaluation {
	byTask := map[string]Evaluation{}
	for _, e := range sorted(events) {
		if e.Evaluation != nil {
			byTask[e.Evaluation.Task] = *e.Evaluation
		}
	}
	out := make([]Evaluation, 0, len(byTask))
	for _, ev := range byTask {
		out = append(out, ev)
	}
	slices.SortFunc(out, func(a, b Evaluation) int {
		if c := b.TaskAt.Compare(a.TaskAt); c != 0 {
			return c
		}
		return strings.Compare(a.Task, b.Task)
	})
	return out
}

// Evaluation returns the task's newest evaluation, or nil.
func (s SQLStore) Evaluation(repo, task string) (*Evaluation, error) {
	if !validName(task, taskID) {
		return nil, errTask(task)
	}
	events, err := s.Events(repo)
	if err != nil {
		return nil, err
	}
	for _, ev := range newestEvaluations(events) {
		if ev.Task == task {
			return &ev, nil
		}
	}
	return nil, nil
}

// Evaluations returns up to limit tasks' newest evaluations, newest task first.
func (s SQLStore) Evaluations(repo string, limit int) ([]Evaluation, error) {
	events, err := s.Events(repo)
	if err != nil {
		return nil, err
	}
	evs := newestEvaluations(events)
	if limit > 0 && len(evs) > limit {
		evs = evs[:limit]
	}
	return evs, nil
}

// Apply readies ev against the repository's current learnings and appends it as
// the task's newest evaluation. An earlier evaluation of the task stays in the log
// but no longer counts.
func (s SQLStore) Apply(repo string, ev Evaluation) error {
	if !validName(ev.Task, taskID) {
		return errTask(ev.Task)
	}
	learnings, err := s.Learnings(repo)
	if err != nil {
		return err
	}
	_, err = s.Append(repo, NewEvaluated(prepare(ev, learnings, s.Log)))
	return err
}

// Decide appends a maintainer's decision about one of repo's learnings.
func (s SQLStore) Decide(repo string, a Action) error {
	learnings, err := s.Learnings(repo)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(learnings, func(l Learning) bool { return l.ID == a.Learning }) {
		return fmt.Errorf("%s has no learning %s", repo, a.Learning)
	}
	if a.Action == ActRewrite {
		text, err := Sanitize(a.Text)
		if err != nil {
			return fmt.Errorf("the new text: %w", err)
		}
		a.Text = text
	}
	a.Reason = strings.Join(strings.Fields(a.Reason), " ")
	if Redact(a.Reason) != a.Reason {
		return errors.New("the reason must be short and hold no links, paths, or secrets")
	}
	_, err = s.Append(repo, NewDecided(a, s.now()))
	return err
}

// RecordUse appends the learnings a task's prompt carried. It records nothing when
// the prompt carried none.
func (s SQLStore) RecordUse(repo, task string, learnings []string) error {
	if len(learnings) == 0 {
		return nil
	}
	_, err := s.Append(repo, NewUsed(task, learnings, s.now()))
	return err
}

// RecordOutcome appends how a task ended, when one of its prompts carried
// learnings. Only the task's newest outcome counts.
func (s SQLStore) RecordOutcome(repo, task string, result Result) error {
	events, err := s.Events(repo)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(events, func(e Event) bool { return e.Use != nil && e.Use.Task == task }) {
		return nil
	}
	_, err = s.Append(repo, NewOutcome(task, result, s.now()))
	return err
}

// Select returns up to limit of repo's active learnings, in rank order, totalling
// at most maxChars as Markdown bullets.
func (s SQLStore) Select(repo, query string, limit, maxChars int) ([]Learning, error) {
	ls, err := s.Learnings(repo)
	if err != nil {
		return nil, err
	}
	return selectActive(ls, query, limit, maxChars), nil
}

// WriteGuidance renders repo's active learnings to knowledge.md under Dir. It does
// nothing without a Dir. A failure leaves the database correct and the copy stale,
// so it is reported to the caller to log, never treated as a failed save.
func (s SQLStore) WriteGuidance(repo string) error {
	if s.Dir == "" {
		return nil
	}
	if err := checkRepo(repo); err != nil {
		return err
	}
	ls, err := s.Learnings(repo)
	if err != nil {
		return err
	}
	owner, name, _ := strings.Cut(repo, "/")
	dir := filepath.Join(s.Dir, owner, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "knowledge.md"), []byte(Render(ls)))
}

// writeFile replaces path atomically, so a reader never sees half a file.
func writeFile(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Attempt is when an evaluation of a task last started and the evidence it started
// from. A refresh reads it to wait before retrying an evaluation that keeps failing.
// Attempts belong to this host and are not part of the log.
type Attempt struct {
	Fingerprint string    `yaml:"fingerprint"`
	At          time.Time `yaml:"at"`
}

func (s SQLStore) Attempt(repo, task string) (*Attempt, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	if !validName(task, taskID) {
		return nil, errTask(task)
	}
	var data string
	err := s.DB.QueryRow(`SELECT data FROM attempts WHERE repo = ? AND task = ?`, repo, task).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var at Attempt
	if err := yaml.Unmarshal([]byte(data), &at); err != nil {
		return nil, err
	}
	return &at, nil
}

func (s SQLStore) RecordAttempt(repo, task string, at Attempt) error {
	if err := checkRepo(repo); err != nil {
		return err
	}
	if !validName(task, taskID) {
		return errTask(task)
	}
	raw, err := yaml.Marshal(at)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT INTO attempts (repo, task, data) VALUES (?, ?, ?) ON CONFLICT(repo, task) DO UPDATE SET data = excluded.data`, repo, task, string(raw))
	return err
}

// Lock takes the repository's evaluation lock without waiting. It returns ErrLocked
// while a live process holds it. The lock names its holder's pid, so one left by a
// process that died is taken over.
func (s SQLStore) Lock(repo string) (func(), error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	tok := make([]byte, 8)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tok)
	name := "learning:" + repo
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var pid int
	err = tx.QueryRow(`SELECT pid FROM locks WHERE name = ?`, name).Scan(&pid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	case pidAlive(pid):
		return nil, ErrLocked
	}
	if _, err := tx.Exec(`INSERT INTO locks (name, pid, token, since) VALUES (?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET pid = excluded.pid, token = excluded.token, since = excluded.since`,
		name, lockPID(), token, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return func() {
		_, _ = s.DB.Exec(`DELETE FROM locks WHERE name = ? AND token = ?`, name, token)
	}, nil
}

// Busy reports whether an evaluation of repo holds the lock now.
func (s SQLStore) Busy(repo string) bool {
	unlock, err := s.Lock(repo)
	if err != nil {
		return errors.Is(err, ErrLocked)
	}
	unlock()
	return false
}

// Repos lists every repository with a knowledge log.
func (s SQLStore) Repos() ([]string, error) {
	return Repositories(s.DB)
}

// Repositories lists the repositories that have a knowledge log, read through q.
func Repositories(q queryer) ([]string, error) {
	rows, err := q.Query(`SELECT DISTINCT repo FROM knowledge_events ORDER BY repo`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// lockPID is the process taking a lock, swapped in tests that need a second holder.
var lockPID = func() int { return osGetpid() }

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
