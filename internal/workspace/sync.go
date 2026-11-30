package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/hostlock"
	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/localissues"
	"github.com/brymartinez/foreman/internal/store"
	"github.com/brymartinez/foreman/internal/task"
)

// KnowledgeStore is the host's knowledge, as the sync needs it.
type KnowledgeStore interface {
	Snapshot(repo string) (knowledge.Snapshot, error)
	Replace(repo string, x knowledge.Snapshot) error
	Repos() ([]string, error)
	Busy(repo string) bool
	// Lock is the learner's lock: it fails with knowledge.ErrLocked while a learner
	// holds it.
	Lock(repo string) (func(), error)
}

// Sync keeps the host database and the workspace store in step. It implements
// app.Workspace. It reads saved state only: it has no agent, runner, or network
// dependency besides the Backend.
type Sync struct {
	DB        *sql.DB
	Backend   Backend
	Tasks     store.SQLite
	Issues    localissues.Store
	Knowledge KnowledgeStore
	Now       func() time.Time
	// Log receives problems that do not stop a refresh: a failed publish, an entry
	// that does not parse.
	Log func(format string, args ...any)
	// LockWait bounds how long a publish waits for another publish of the same entry.
	LockWait time.Duration
	// Reseed makes publishes carry the host's confirmed triage into entries that
	// already exist. `storage move` sets it while it owns the workspace.
	Reseed bool

	pullAt   time.Time // when the running pull began
	mu       sync.Mutex
	problems []string
}

var _ app.Workspace = (*Sync)(nil)

func (s *Sync) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Sync) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.problems = append(s.problems, msg)
	if len(s.problems) > 50 {
		s.problems = s.problems[1:]
	}
	s.mu.Unlock()
	if s.Log != nil {
		s.Log("%s", msg)
	}
}

// Problems lists what the last refreshes could not do, newest last.
func (s *Sync) Problems() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.problems...)
}

// ForemanID is the stable ID of a task: L-xxxxxxxx or owner/repo#N.
func ForemanID(key task.Key) string {
	if key.Source == task.Local {
		return key.ExternalID
	}
	return fmt.Sprintf("%s#%d", key.Repo, key.Number)
}

// KeyOf is the task key a Foreman ID names. A local issue's key has no repository
// until work binds one.
func KeyOf(id string) (task.Key, error) {
	if localissues.IDPattern.MatchString(id) {
		return localissues.Key(id, ""), nil
	}
	repo, n, err := splitGitHubID(id)
	if err != nil || !githubID.MatchString(id) {
		return task.Key{}, fmt.Errorf("%q is not a Foreman ID", id)
	}
	// The store keeps a GitHub task's source empty, and Get compares keys exactly.
	return task.Key{Repo: repo, Number: n}, nil
}

type row struct {
	Ref, Digest, AnswerDigest, Stage, StageAt string
	// Question identifies the question the store was last told is pending, so an
	// answer left in the store before that question was published is never applied.
	Question string
	// FieldsSeen and TriageSeen hash what the store held when the host last
	// reconciled it. A pull applies the store's copy only when it differs, so a
	// change made on the host is not undone by the stale copy the store still has.
	FieldsSeen, TriageSeen string
	// Attempts is what each create that did not finish tried to write, oldest first.
	Attempts []TaskSeed
}

func (s *Sync) row(kind, key string) (row, error) {
	var r row
	var attempts string
	err := s.DB.QueryRow(`SELECT ref, published_digest, answer_digest, stage, stage_at, question, fields_seen, triage_seen, attempts FROM workspace_entries WHERE kind = ? AND key = ?`, kind, key).
		Scan(&r.Ref, &r.Digest, &r.AnswerDigest, &r.Stage, &r.StageAt, &r.Question, &r.FieldsSeen, &r.TriageSeen, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, nil
	}
	if err == nil && attempts != "" {
		err = json.Unmarshal([]byte(attempts), &r.Attempts)
	}
	return r, err
}

// saveRow writes the columns publishing and acks own. FieldsSeen, TriageSeen, and
// Attempts are written only by setSeen, so a publish never overwrites what a pull recorded.
func (s *Sync) saveRow(kind, key string, r row) error {
	_, err := s.DB.Exec(`INSERT INTO workspace_entries (kind, key, ref, published_digest, answer_digest, stage, stage_at, question) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(kind, key) DO UPDATE SET ref = excluded.ref, published_digest = excluded.published_digest, answer_digest = excluded.answer_digest,
	stage = excluded.stage, stage_at = excluded.stage_at, question = excluded.question`, kind, key, r.Ref, r.Digest, r.AnswerDigest, r.Stage, r.StageAt, r.Question)
	return err
}

// setSeen records the hash of the store's copy of an entry's issue fields or
// confirmed triage that the host has reconciled.
func (s *Sync) setSeen(key, col, value string) error {
	if col != "fields_seen" && col != "triage_seen" && col != "queued_at" && col != "attempts" {
		return fmt.Errorf("unknown column %q", col)
	}
	_, err := s.DB.Exec(`INSERT INTO workspace_entries (kind, key, `+col+`) VALUES ('task', ?, ?)
ON CONFLICT(kind, key) DO UPDATE SET `+col+` = excluded.`+col, key, value)
	return err
}

// queuedAt is when a pull first saw the entry's Queue box ticked, or "" while it is
// not. The store's edit time moves with every unrelated edit and with Foreman's own
// writes, so it cannot say who asked first.
func (s *Sync) queuedAt(id string) (string, error) {
	var at string
	err := s.DB.QueryRow(`SELECT queued_at FROM workspace_entries WHERE kind = 'task' AND key = ?`, id).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return at, err
}

// fieldsHash holds one hash per shared issue field, so a pull can tell which
// field a person edited and leave the others as the host has them.
func fieldsHash(e TaskEntry) string {
	parts := fieldParts(e)
	return strings.Join(parts[:], ",")
}

// legacyFieldsHash is the single aggregate hash older databases recorded.
func legacyFieldsHash(e TaskEntry) string {
	return hash(strings.TrimSpace(e.Name), strings.TrimSpace(e.Description), e.SourceURL, strings.TrimSpace(e.Repository), strings.Join(e.Tags, "\x00"))
}

func fieldParts(e TaskEntry) [5]string {
	return [5]string{hash(strings.TrimSpace(e.Name)), hash(strings.TrimSpace(e.Description)), hash(e.SourceURL), hash(strings.TrimSpace(e.Repository)), hash(strings.Join(e.Tags, "\x00"))}
}

func triageHash(text string) string { return hash(strings.TrimSpace(text)) }

const flockTokenPrefix = "flock:"

// lock serializes updates to a workspace entry across processes.
func (s *Sync) lock(ctx context.Context, name string) (func(), error) {
	dir, err := hostlock.ForDB(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	wait := s.LockWait
	if wait == 0 {
		wait = 20 * time.Second
	}
	deadline := time.Now().Add(wait)
	// Give a short-lived shared probe at least one chance to release its file,
	// even if the wait budget expires during the first attempt.
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		unlock, err := s.tryLock(ctx, dir, name)
		if unlock != nil || err != nil {
			return unlock, err
		}
		if attempt > 0 && time.Now().After(deadline) {
			return nil, fmt.Errorf("another publish of %s is still running", name)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (s *Sync) tryLock(ctx context.Context, dir hostlock.Dir, name string) (unlock func(), err error) {
	f, err := dir.Try("workspace:" + name)
	if err != nil || f == nil {
		return nil, err
	}
	defer func() {
		if unlock == nil {
			_ = f.Close()
		}
	}()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var pid int
	var previous string
	err = tx.QueryRowContext(ctx, `SELECT pid, token FROM locks WHERE name = ?`, name).Scan(&pid, &previous)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	case !strings.HasPrefix(previous, flockTokenPrefix) && pidAlive(pid):
		return nil, nil
	}
	token := flockTokenPrefix + rand.Text()
	if _, err := tx.ExecContext(ctx, `INSERT INTO locks (name, pid, token, since) VALUES (?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET pid = excluded.pid, token = excluded.token, since = excluded.since`, name, pidSelf(), token, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		defer f.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = s.DB.ExecContext(ctx, `DELETE FROM locks WHERE name = ? AND token = ?`, name, token)
	}), nil
}

func hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func triageRowID(key task.Key) (string, error) {
	if key.Source == task.Local {
		return "local/" + strings.ToLower(key.ExternalID), nil
	}
	repo, err := task.ParseRepo(string(key.Repo))
	if err != nil || key.Number <= 0 {
		return "", errors.New("invalid GitHub issue identity")
	}
	return fmt.Sprintf("github/%s/%d", strings.ToLower(string(repo)), key.Number), nil
}

func (s *Sync) triage(key task.Key) (string, error) {
	id, err := triageRowID(key)
	if err != nil {
		return "", err
	}
	var text string
	err = s.DB.QueryRow(`SELECT decisions FROM triage WHERE id = ?`, id).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return strings.TrimSpace(text), err
}

// saveTriage stores confirmed scope, replacing an earlier text. The plan check
// compares scope digests, so a changed scope invalidates the plan as before.
func (s *Sync) saveTriage(key task.Key, text string) error {
	id, err := triageRowID(key)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT INTO triage (id, decisions, confirmed_at) VALUES (?, ?, ?)
ON CONFLICT(id) DO UPDATE SET decisions = excluded.decisions`, id, strings.TrimSpace(text), s.now().Format(time.RFC3339))
	return err
}

// taskFor finds the task record of a key. A local issue has one shared entry, so
// every key of it, whatever its repository, reads the issue's primary record.
func (s *Sync) taskFor(ctx context.Context, key task.Key) (*task.Record, error) {
	if key.Source != task.Local {
		return s.Tasks.Get(ctx, key)
	}
	recs, err := s.Tasks.ListLocal(ctx, key.ExternalID)
	if err != nil {
		return nil, err
	}
	return task.LocalPrimary(recs, key.ExternalID), nil
}

func (s *Sync) issueFor(key task.Key) (*localissues.Issue, error) {
	if key.Source != task.Local {
		return nil, nil
	}
	li, err := localissues.GetIn(s.DB, key.ExternalID)
	if errors.Is(err, localissues.ErrNotFound) {
		return nil, nil
	}
	return &li, err
}

// Publish writes one task's saved state to the store. It skips the write when the
// record is what the store last received, and a failure leaves that memory alone so
// the next refresh tries again.
func (s *Sync) Publish(ctx context.Context, key task.Key) error { return s.publish(ctx, key, "") }

// Blocked publishes why a queued task could not start.
func (s *Sync) Blocked(ctx context.Context, key task.Key, reason string) error {
	return s.publish(ctx, key, reason)
}

// built is a task's shared record as the host's saved state builds it.
type built struct {
	rec     *task.Record
	r       Record
	li      *localissues.Issue
	triage  string
	status  string
	stageAt time.Time
	prev    row
}

func (b built) seed() TaskSeed {
	seed := TaskSeed{Name: b.r.Title, Repository: b.r.Repo, SourceURL: b.r.URL, ConfirmedTriage: b.triage, ScopeConfirmed: b.triage != ""}
	if b.li != nil {
		seed.Name, seed.Repository, seed.SourceURL = b.li.Title, b.li.Repo, b.li.SourceURL
		seed.Description, seed.Tags = b.li.Description, b.li.Tags
	}
	return seed
}

// build makes the record for key from saved state. It reports false when the host
// holds neither a task nor a local issue for key.
func (s *Sync) build(ctx context.Context, key task.Key) (built, bool, error) {
	id := ForemanID(key)
	rec, err := s.taskFor(ctx, key)
	if err != nil {
		return built{}, false, err
	}
	li, err := s.issueFor(key)
	if err != nil {
		return built{}, false, err
	}
	if rec == nil && li == nil {
		return built{}, false, nil
	}
	triage, err := s.triage(task.Key{Source: key.Source, ExternalID: key.ExternalID, Repo: key.Repo, Number: key.Number})
	if err != nil && key.Source == task.Local {
		return built{}, false, err
	}
	prev, err := s.row("task", id)
	if err != nil {
		return built{}, false, err
	}
	status := StatusInbox
	if rec != nil {
		status = string(rec.State)
	}
	stageAt := s.now()
	if t, perr := time.Parse(time.RFC3339, prev.StageAt); perr == nil && prev.Stage == status {
		stageAt = t
	}
	r, err := Build(Input{Task: rec, Issue: li, Triage: triage, StageAt: stageAt})
	if err != nil {
		return built{}, false, err
	}
	return built{rec: rec, r: r, li: li, triage: triage, status: status, stageAt: stageAt, prev: prev}, true, nil
}

func (s *Sync) publish(ctx context.Context, key task.Key, reason string) error {
	id := ForemanID(key)
	unlock, err := s.lock(ctx, "publish:task:"+id)
	if err != nil {
		return err
	}
	defer unlock()
	b, ok, err := s.build(ctx, key)
	if err != nil || !ok {
		return err
	}
	r, triage, prev, status, stageAt := b.r, b.triage, b.prev, b.status, b.stageAt
	digest := hash(r.Digest(), reason)
	qk := app.QuestionKey(b.rec)
	var code string
	coded := s.Backend.CodedAnswers()
	if coded && qk != "" {
		code = replyCode(id, qk)
		digest = hash(digest, code)
	}
	stored := qk
	if stored == "" {
		stored = noQuestion
	}
	// A row written by an earlier revision names the question in its own format. If
	// that is this question, the store was told about it and its answer is valid.
	// Any other value that is not this question's key, including the empty one that
	// cannot say whether a question was pending, makes an answer in the store
	// untrustworthy.
	adopt := qk != "" && prev.Question == legacyQuestionKey(b.rec)
	// An earlier attempt created the entry and did not finish writing it.
	unfinished := prev.Ref != "" && prev.Digest == ""
	// Scope confirmed on the host after the entry was created is copied to the
	// visible fields, unless someone changed them in the store since the host last
	// reconciled them. The backend makes that comparison as it writes. This runs
	// before an unchanged record is skipped, so a copy that could not be made is
	// tried again.
	if seen := seenOrEmpty(prev.TriageSeen); prev.Ref != "" && !unfinished && !s.Reseed && triageHash(triage) != seen {
		wrote, err := s.Backend.ConfirmScope(ctx, id, triage, func(current string) bool { return triageHash(current) == seen })
		switch {
		case errors.Is(err, ErrScopeUnreadable), errors.Is(err, ErrScopeTooLong):
			s.logf("copy the confirmed scope of %s: %v", id, err)
		case err != nil:
			return fmt.Errorf("copy the confirmed scope of %s: %w", id, err)
		case wrote:
			if err := s.setSeen(id, "triage_seen", triageHash(triage)); err != nil {
				return err
			}
		}
	}
	if digest == prev.Digest {
		if prev.Question != stored {
			if !coded && !adopt {
				if err := s.clearStaleAnswer(ctx, id); err != nil {
					return fmt.Errorf("publish %s: %w", id, err)
				}
			}
			prev.Question = stored
			return s.saveRow("task", id, prev)
		}
		return nil
	}
	seed := b.seed()
	// A reply already in the store answers the question it shows, so it goes in the
	// write that replaces that question.
	clearAnswer := !coded && stored != prev.Question && !adopt
	pub := TaskPublish{Record: r, ReplyCode: code, Reason: scrubHost(reason, b.rec), Create: seed, Resume: unfinished && prev.resumable(seed), Reseed: s.Reseed, Move: s.Reseed, ClearAnswer: clearAnswer}
	ref, err := s.Backend.UpsertTask(ctx, pub)
	if errors.Is(err, ErrScopeTooLong) && !s.Reseed {
		// The entry is made without the scope, so its status and questions still
		// show. A move must copy everything, so it keeps the refusal.
		s.logf("publish %s without its confirmed scope: %v", id, err)
		seed.ConfirmedTriage, seed.ScopeConfirmed = "", false
		pub.Create = seed
		ref, err = s.Backend.UpsertTask(ctx, pub)
	}
	if err != nil {
		if prev.Ref == "" {
			// The entry may exist half written, and a create whose response was lost
			// returns no reference. Remember it either way so the next pull does not
			// read its partial fields as an edit and the next publish completes it.
			if ref == "" {
				ref = unknownRef
			}
			if serr := s.saveRow("task", id, row{Ref: ref, AnswerDigest: prev.AnswerDigest, Stage: prev.Stage, StageAt: prev.StageAt, Question: prev.Question}); serr != nil {
				s.logf("%v", serr)
			}
			if prev.FieldsSeen == "" {
				// What this attempt wrote, for the publish that completes the entry.
				if serr := s.recordSeeded(id, seed); serr != nil {
					s.logf("%v", serr)
				}
			}
		}
		// Every failed attempt is kept, not only the first: a create that never
		// arrived leaves the next attempt to create the entry from newer text. An
		// entry with nothing recorded stays that way.
		if prev.Digest == "" && !(unfinished && prev.unrecorded()) {
			if serr := s.recordAttempt(id, prev.Attempts, seed); serr != nil {
				s.logf("%v", serr)
			}
		}
		return fmt.Errorf("publish %s: %w", id, err)
	}
	if unfinished {
		// Before the digest is saved, so a failure here leaves the entry unfinished.
		if err := s.recordCompleted(ctx, key, ref, prev, seed); err != nil {
			return fmt.Errorf("publish %s: %w", id, err)
		}
	}
	if err := s.saveRow("task", id, row{Ref: ref, Digest: digest, AnswerDigest: prev.AnswerDigest, Stage: status, StageAt: stageAt.Format(time.RFC3339), Question: stored}); err != nil {
		return err
	}
	if len(prev.Attempts) > 0 {
		// A leftover list is harmless once the digest is set.
		if err := s.setSeen(id, "attempts", ""); err != nil {
			s.logf("%v", err)
		}
	}
	if prev.Ref == "" {
		// A new entry was seeded from the host, so the store's copy is what the host has.
		return s.recordSeeded(id, seed)
	}
	return nil
}

// entry is the seed as the entry it creates holds it.
func (t TaskSeed) entry() TaskEntry {
	return TaskEntry{Name: t.Name, Description: t.Description, SourceURL: t.SourceURL, Repository: t.Repository, Tags: t.Tags}
}

// recordSeeded records a seed's fields and scope as what the store holds.
func (s *Sync) recordSeeded(id string, seed TaskSeed) error {
	if err := s.setSeen(id, "fields_seen", fieldsHash(seed.entry())); err != nil {
		return err
	}
	return s.setSeen(id, "triage_seen", triageHash(seed.ConfirmedTriage))
}

// unrecorded reports an unfinished entry whose first attempt recorded nothing, as
// older versions left it.
func (r row) unrecorded() bool {
	return r.FieldsSeen == "" && r.TriageSeen == "" && len(r.Attempts) == 0
}

// resumable reports that every unfinished attempt tried to write seed's description,
// so what the entry holds of it can be continued.
func (r row) resumable(seed TaskSeed) bool {
	if parts := strings.Split(r.FieldsSeen, ","); len(parts) == 5 && parts[1] != fieldParts(seed.entry())[1] {
		return false
	}
	return !slices.ContainsFunc(r.Attempts, func(a TaskSeed) bool {
		return strings.TrimSpace(a.Description) != strings.TrimSpace(seed.Description)
	})
}

// recordAttempt remembers the text of a create that did not finish, so the publish
// that completes the entry can tell it from what a person typed.
func (s *Sync) recordAttempt(id string, prior []TaskSeed, seed TaskSeed) error {
	if slices.ContainsFunc(prior, func(a TaskSeed) bool { return reflect.DeepEqual(a, seed) }) {
		return nil
	}
	raw, err := json.Marshal(append(slices.Clone(prior), seed))
	if err != nil {
		return err
	}
	return s.setSeen(id, "attempts", string(raw))
}

var fieldNames = [5]string{"title", "description", "source URL", "repository", "tags"}

// recordCompleted records what the host has reconciled once a half-written entry is
// complete. A value that is Foreman's own, one an unfinished attempt or this publish
// wrote, is recorded as the entry holds it. A value typed in the store is recorded as
// the host's, which differs from it, so the next pull applies it and ConfirmScope
// leaves it alone.
func (s *Sync) recordCompleted(ctx context.Context, key task.Key, ref string, prev row, seed TaskSeed) error {
	id := ForemanID(key)
	held, err := s.entryAt(ctx, ref)
	if err != nil {
		return fmt.Errorf("read back the completed entry: %w", err)
	}
	unrecorded := prev.unrecorded()
	seeds := append(slices.Clone(prev.Attempts), seed)
	recorded := strings.Split(prev.FieldsSeen, ",")
	parts, now, empty := fieldParts(held), fieldParts(seed.entry()), fieldParts(TaskEntry{})
	var typed []string
	for i := range parts {
		own := len(recorded) == len(parts) && recorded[i] == parts[i] || unrecorded && parts[i] == empty[i]
		for _, a := range seeds {
			own = own || fieldParts(a.entry())[i] == parts[i] ||
				i == 1 && strings.HasPrefix(strings.TrimSpace(a.Description), strings.TrimSpace(held.Description))
		}
		if !own {
			typed = append(typed, fieldNames[i])
			parts[i] = now[i]
		}
	}
	scope := triageHash(held.ConfirmedTriage)
	own := unrecorded && scope == triageHash("") || !unrecorded && scope == seenOrEmpty(prev.TriageSeen)
	for _, a := range seeds {
		own = own || scope == triageHash(a.ConfirmedTriage)
	}
	if !own {
		typed = append(typed, "confirmed triage")
		scope = triageHash(seed.ConfirmedTriage)
	}
	if key.Source != task.Local {
		// A pull never applies fields to a GitHub task; only its scope can be typed.
		typed = slices.DeleteFunc(typed, func(n string) bool { return n != "confirmed triage" })
	}
	if unrecorded && len(typed) > 0 {
		// Old host text and typed text cannot be told apart here, so the store's text
		// is used. Keep what it replaces where it can be recovered.
		s.logf("the entry of %s was completed with nothing recorded of its first attempt, so its %s from the store replace the host's: title %q, description %q, source URL %q, repository %q, tags %q, confirmed triage %q",
			id, strings.Join(typed, ", "), seed.Name, seed.Description, seed.SourceURL, seed.Repository, seed.Tags, seed.ConfirmedTriage)
	}
	if err := s.setSeen(id, "fields_seen", strings.Join(parts[:], ",")); err != nil {
		return err
	}
	return s.setSeen(id, "triage_seen", scope)
}

// entryAt reads the user fields of the entry at ref, its description included.
func (s *Sync) entryAt(ctx context.Context, ref string) (TaskEntry, error) {
	entries, err := s.Backend.ListTasks(ctx)
	if err != nil {
		return TaskEntry{}, err
	}
	for _, e := range entries {
		if e.Ref != ref {
			continue
		}
		if e.ID == "" {
			return TaskEntry{}, fmt.Errorf("the entry cannot be read: %v", e.ParseErr)
		}
		return e, nil
	}
	return TaskEntry{}, errors.New("the store does not list it yet")
}

// unknownRef marks an entry a create may have made without telling the host where.
const unknownRef = "unconfirmed"

func seenOrEmpty(seen string) string {
	if seen == "" {
		return triageHash("")
	}
	return seen
}

// legacyQuestionKey is the key an earlier revision stored for a task's pending
// question, kept so a question already published under it is recognized.
func legacyQuestionKey(rec *task.Record) string {
	if rec == nil {
		return ""
	}
	d := rec.Pending()
	if d == nil {
		return ""
	}
	answered := 0
	for _, x := range rec.Decisions {
		if x.Answer != "" {
			answered++
		}
	}
	return hash(d.AskedAt.UTC().Format(time.RFC3339Nano), fmt.Sprint(answered), d.Question.Issue)
}

// noQuestion is the stored question of a published record with nothing pending, so
// an empty value still means "never tracked".
const noQuestion = "-"

// clearStaleAnswer empties the Answer field of an entry that already shows the
// question the host is only now recording.
func (s *Sync) clearStaleAnswer(ctx context.Context, id string) error {
	e, err := s.Backend.TaskFields(ctx, id)
	if err != nil || e == nil || strings.TrimSpace(e.Answer) == "" {
		return err
	}
	return s.Backend.ClearAnswer(ctx, e.Ref)
}

func replyCode(id, question string) string {
	return hash(id, question)[:12]
}

// PublishKnowledge writes one repository's knowledge to the store, unless the
// store's entry for it does not parse: that entry is neither adopted nor
// overwritten until someone fixes it.
func (s *Sync) PublishKnowledge(ctx context.Context, repo string) error {
	unlock, err := s.lock(ctx, "publish:knowledge:"+repo)
	if err != nil {
		return err
	}
	defer unlock()
	prev, err := s.row("knowledge", repo)
	if err != nil {
		return err
	}
	if prev.AnswerDigest == pausedMark {
		return nil
	}
	snap, err := s.Knowledge.Snapshot(repo)
	if err != nil {
		return err
	}
	if snap.Empty() {
		return nil
	}
	digest := SnapshotDigest(snap)
	if digest == prev.Digest {
		return nil
	}
	if !s.Reseed {
		// Leave a shared edit pending for approval, keeping the host snapshot.
		entry, err := s.readKnowledgeEntry(ctx, repo)
		if err != nil {
			return fmt.Errorf("publish knowledge of %s: %w", repo, err)
		}
		if entry != nil && !errors.Is(entry.ParseErr, ErrNoPayload) &&
			(entry.ParseErr != nil || entry.Digest != prev.Digest) {
			return nil
		}
	}
	if err := s.Backend.WriteKnowledge(ctx, KnowledgePublish{Repo: repo, Snapshot: snap, Guidance: snap.Guidance(), Active: 0}); err != nil {
		return fmt.Errorf("publish knowledge of %s: %w", repo, err)
	}
	return s.saveRow("knowledge", repo, row{Ref: prev.Ref, Digest: digest})
}

// pausedMark in a knowledge row's answer_digest means the store's entry is broken.
const pausedMark = "paused"
