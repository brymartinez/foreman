package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/agent"
	"github.com/brymartinez/foreman/internal/task"
)

func TestStartCapturesReviewBeforePR(t *testing.T) {
	for _, on := range []bool{false, true} {
		f := newFixture()
		f.app.ReviewBeforePR = on
		rec, err := f.app.Start(context.Background(), startReq(t))
		if err != nil {
			t.Fatal(err)
		}
		if rec.Delegation.ReviewBeforePR != on {
			t.Errorf("config %t: task captured %t", on, rec.Delegation.ReviewBeforePR)
		}
	}
}

func TestRestartKeepsTheCapturedReviewBeforePR(t *testing.T) {
	for _, on := range []bool{false, true} {
		f := newFixture()
		f.app.ReviewBeforePR = on
		key := task.Key{Repo: "testorg/example", Number: 825}
		f.store.recs[key] = &task.Record{Key: key, Kind: task.Issue, State: task.Failed,
			Delegation: &task.Delegation{Implementer: task.Session{Agent: task.Claude}, Branch: "feat/825-provider-retries", ReviewBeforePR: !on}}
		rec, err := f.app.Start(context.Background(), startReq(t))
		if err != nil {
			t.Fatal(err)
		}
		if rec.Delegation.ReviewBeforePR != !on {
			t.Errorf("config %t: the restart replaced the task's %t", on, !on)
		}
	}
}

func TestRestartKeepsTheLocalCommitAndProposalAtTheSameHead(t *testing.T) {
	f := newFixture()
	f.app.ReviewBeforePR = true
	head, _ := f.wt.Head(context.Background(), "")
	key := task.Key{Repo: "testorg/example", Number: 825}
	f.store.recs[key] = &task.Record{Key: key, Kind: task.Issue, State: task.Failed,
		Delegation: &task.Delegation{Implementer: task.Session{Agent: task.Claude}, Branch: "feat/825-provider-retries",
			ReviewBeforePR: true, LocalHead: head, ProposedTitle: "feat: retries", ProposedBody: "Closes #825"},
		Reviews: []task.Review{{Head: head, Proposal: task.ProposalDigest("feat: retries", "Closes #825"), Clean: true}}}
	rec, err := f.app.Start(context.Background(), startReq(t))
	if err != nil {
		t.Fatal(err)
	}
	d := rec.Delegation
	if d.LocalHead != head || d.ProposedTitle != "feat: retries" || d.ProposedBody != "Closes #825" || !rec.OpenPending() {
		t.Fatalf("delegation = %+v; the restart lost the reviewed commit", d)
	}
}

func TestRestartDropsTheLocalCommitWhenTheHeadMoved(t *testing.T) {
	f := newFixture()
	f.app.ReviewBeforePR = true
	key := task.Key{Repo: "testorg/example", Number: 825}
	f.store.recs[key] = &task.Record{Key: key, Kind: task.Issue, State: task.Failed,
		Delegation: &task.Delegation{Implementer: task.Session{Agent: task.Claude}, Branch: "feat/825-provider-retries",
			ReviewBeforePR: true, LocalHead: "0ld0001", ProposedTitle: "feat: retries", ProposedBody: "Closes #825"}}
	rec, err := f.app.Start(context.Background(), startReq(t))
	if err != nil {
		t.Fatal(err)
	}
	if d := rec.Delegation; d.LocalHead != "" || d.ProposedBody != "" {
		t.Fatalf("delegation = %+v; a commit that is not the head was kept", d)
	}
}

func reviewReadyTurn(id, body string) agent.Turn {
	return agent.Turn{Session: task.Session{Agent: task.Claude, ID: id}, Outcome: agent.Outcome{
		Status: agent.ReviewReady, Summary: "committed", PRTitle: "feat: retry 5xx", PRBody: body,
		Validation: []task.Check{{Command: "go test ./...", Passed: true}},
	}}
}

// localTask starts a task with review_before_pr on and its plan posted. The branch
// has no PR on GitHub until a test opens one.
func localTask(t *testing.T, f fixture) task.Key {
	t.Helper()
	f.app.ReviewBeforePR = true
	key := started(t, f, startReq(t))
	postedPlan(f, f.store.recs[key])
	delete(f.gh.prs, 912)
	return key
}

// fixturePR is the fixture's PR #912 on the task branch.
func fixturePR() PullRequest {
	return newFixture().gh.prs[912]
}

func TestReviewReadyTurnRecordsTheCommitAndItsProposalTogether(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turn = reviewReadyTurn("sid-1", "Retry 5xx only.\n\nCloses #825")
	rec := f.store.recs[key]
	res := f.app.runTurn(context.Background(), rec, turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
	if res.err != nil {
		t.Fatal(res.err)
	}
	applyTurnResult(rec, res, now)
	d := rec.Delegation
	if rec.State != task.Implementing || d.LocalHead != "commit1" || d.ProposedTitle != "feat: retry 5xx" || d.ProposedBody != "Retry 5xx only.\n\nCloses #825" || d.PR != 0 {
		t.Fatalf("state %s delegation %+v", rec.State, d)
	}
	if len(rec.Validation) != 1 || !rec.ReviewPending() {
		t.Fatalf("validation %v pending %t", rec.Validation, rec.ReviewPending())
	}
	p := f.claude.prompts[0]
	if !strings.Contains(p, `"review_ready"`) || strings.Contains(p, "gh pr create") {
		t.Fatalf("the implementer was told to open the PR:\n%s", p)
	}
}

func TestReviewReadyAcceptsTheLastAcceptedCheckpoint(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	rec := f.store.recs[key]
	rec.Delegation.CheckpointHead = "commit1"
	rec.Delegation.CheckpointNext = "Validate Terraform"
	rec.Delegation.Checkpoints = 1
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turn = reviewReadyTurn("sid-2", "Retry 5xx only.\n\nCloses #825")

	res := f.app.runTurn(context.Background(), rec, turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
	if res.err != nil {
		t.Fatal(res.err)
	}
	applyTurnResult(rec, res, now)
	if rec.Delegation.LocalHead != "commit1" || rec.Delegation.CheckpointNext != "" || !rec.ReviewPending() {
		t.Fatalf("checkpoint commit did not advance to review: %+v", rec.Delegation)
	}
}

func TestReviewReadyStillRequiresAnInitialCommit(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.wt.checkpointHeads = []string{"basehead"}
	f.wt.reviewBase = "basehead"
	f.claude.turn = reviewReadyTurn("sid-1", "Closes #825")
	res := f.app.runTurn(context.Background(), f.store.recs[key], turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
	if res.err == nil || !strings.Contains(res.err.Error(), "no commits beyond origin/main") {
		t.Fatalf("unchanged initial branch: %v", res.err)
	}
}

func TestReviewReadyFailsWithoutAVerifiedCommit(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.wt.checkpointErr = errors.New("checkpoint has uncommitted or untracked files")
	f.claude.turn = reviewReadyTurn("sid-1", "Closes #825")
	rec := f.store.recs[key]
	res := f.app.runTurn(context.Background(), rec, turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
	if res.err == nil || !strings.Contains(res.err.Error(), "uncommitted") {
		t.Fatalf("err = %v", res.err)
	}
	applyTurnResult(rec, res, now)
	if rec.State != task.Failed || rec.Delegation.LocalHead != "" {
		t.Fatalf("state %s local head %q", rec.State, rec.Delegation.LocalHead)
	}
}

func TestReviewReadyIsRejectedOutsideALocalReview(t *testing.T) {
	f := newFixture()
	key := started(t, f, startReq(t))
	postedPlan(f, f.store.recs[key])
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turn = reviewReadyTurn("sid-1", "Closes #825")
	res := f.app.runTurn(context.Background(), f.store.recs[key], turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
	if res.err == nil || !strings.Contains(res.err.Error(), "review_ready") {
		t.Fatalf("err = %v", res.err)
	}
}

func TestPROpenedBeforeACleanLocalReviewFailsTheTurn(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.claude.turn = prTurn("sid-1")
	res := f.app.runTurn(context.Background(), f.store.recs[key], turnRequest{}, f.app.verifiedPR(io.Discard), io.Discard)
	if res.err == nil || !strings.Contains(res.err.Error(), "before a clean review") {
		t.Fatalf("err = %v", res.err)
	}
}

const (
	proposedTitle = "feat: retry 5xx"
	proposedBody  = "Retry 5xx only.\n\nCloses #825"
)

// opensPR makes the PR appear on GitHub only during the implementer's next resumed
// turn, as the agent's push and gh pr create would. reviews is how many reviews the
// reviewer must have finished by then.
func opensPR(t *testing.T, f fixture, head, title, body string, reviews int) {
	t.Helper()
	pr := fixturePR()
	pr.HeadSHA, pr.Title, pr.Body = head, title, body
	f.claude.onResume = func() {
		if !strings.Contains(f.claude.resumed[len(f.claude.resumed)-1], "gh pr create") {
			return
		}
		if got := len(f.codex.reviewed); got != reviews {
			t.Errorf("the PR opened after %d reviews, want %d", got, reviews)
		}
		f.gh.prs[912] = pr
	}
}

func openTurns(f fixture) int {
	n := 0
	for _, r := range f.claude.resumed {
		if strings.Contains(r, "gh pr create") {
			n++
		}
	}
	for _, p := range f.claude.prompts {
		if strings.Contains(p, "gh pr create") && strings.Contains(p, "Push it and open the pull request now") {
			n++
		}
	}
	return n
}

func TestReviewBeforePRReviewsTheLocalCommitThenOpensThePR(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), prTurn("sid-1")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 1)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if len(f.codex.reviewed) != 1 || !strings.Contains(f.codex.reviewed[0], "Assigned diff command: `git diff --no-ext-diff --no-textconv --ignore-submodules=none basehead...commit1 --") || strings.Contains(f.codex.reviewed[0], "Retry 5xx only.") {
		t.Fatalf("reviews = %q", f.codex.reviewed)
	}
	if openTurns(f) != 1 {
		t.Fatalf("open turns = %d, want 1", openTurns(f))
	}
	d := got.Delegation
	if got.State != task.WaitingForCI || d.PR != 912 || d.PRHead != "commit1" || d.LocalHead != "" || d.ProposedBody != "" {
		t.Fatalf("state %s delegation %+v", got.State, d)
	}
	if r := got.LatestReview(); r == nil || !r.Clean || r.PR != 912 || r.Head != "commit1" || len(got.CompetingReviews()) != 1 {
		t.Fatalf("reviews = %+v", got.Reviews)
	}
	if got.ReviewPending() || got.PhaseOf() != task.PhaseCI {
		t.Fatalf("pending %t phase %s; the clean local review must cover the PR head", got.ReviewPending(), got.PhaseOf())
	}
}

func TestReviewBeforePRCanSkipSelfReview(t *testing.T) {
	f := newFixture()
	f.app.SkipSelfReview = true
	key := localTask(t, f)
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), prTurn("sid-1")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 1)
	got := run(t, f, key)
	if got.State != task.WaitingForCI || openTurns(f) != 1 || len(f.claude.reviewed) != 0 || len(f.codex.reviewed) != 1 {
		t.Fatalf("state %s, PR turns %d, self reviews %d, adversarial reviews %d", got.State, openTurns(f), len(f.claude.reviewed), len(f.codex.reviewed))
	}
}

func TestReviewBeforePRFixesFindingsLocallyAndOpensWithTheUpdatedDescription(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	updated := "Retry 5xx only, never 4xx.\n\nCloses #825"
	f.wt.checkpointHeads = []string{"commit1", "commit2"}
	f.codex.reviews = []agent.ReviewOutcome{findings("blocking")}
	initial, corrected := reviewReadyTurn("sid-1", proposedBody), reviewReadyTurn("repair", updated)
	screenshots := true
	initial.Outcome.ScreenshotsRequested = &screenshots
	corrected.Outcome.ScreenshotsRequested = &screenshots
	f.claude.turns = []agent.Turn{initial, corrected, prTurn("repair")}
	opensPR(t, f, "commit2", proposedTitle, updated, 2)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	fix := f.claude.prompts[1]
	if !strings.Contains(fix, "4xx retried") || !strings.Contains(fix, "review_ready") || strings.Contains(fix, "pr_opened") ||
		!strings.Contains(fix, proposedBody) || !strings.Contains(fix, "screenshotsRequested set to true") {
		t.Fatalf("fix turn = %q", fix)
	}
	if len(f.codex.reviewed) != 2 || strings.Contains(f.codex.reviewed[1], "never 4xx") {
		t.Fatalf("the fix review received a PR description: %q", f.codex.reviewed)
	}
	if got.State != task.WaitingForCI || got.Delegation.PR != 912 || got.Delegation.PRHead != "commit2" || openTurns(f) != 1 {
		t.Fatalf("state %s delegation %+v open turns %d", got.State, got.Delegation, openTurns(f))
	}
	if cr := got.CompetingReviews(); cr[0].Head != "commit1" || cr[0].PR != 0 || cr[1].Head != "commit2" || cr[1].PR != 912 {
		t.Fatalf("reviews = %+v", got.Reviews)
	}
	// Local history may be rewritten before the push, so each commit only has to
	// extend the commit the work started from.
	if p := f.wt.checkpointPrior; len(p) != 2 || p[0] != "basehead" || p[1] != "basehead" {
		t.Fatalf("checkpoint priors = %v", p)
	}
}

// pausedAtFixLimit runs a local task whose reviewer still has findings after one fix.
func pausedAtFixLimit(t *testing.T) (fixture, task.Key) {
	t.Helper()
	f := newFixture()
	f.app.FixRounds = 1
	key := localTask(t, f)
	f.wt.checkpointHeads = []string{"commit1", "commit2"}
	f.codex.reviews = []agent.ReviewOutcome{findings("blocking"), findings("blocking")}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), reviewReadyTurn("sid-1", proposedBody)}
	opensPR(t, f, "commit3", proposedTitle, proposedBody, 3)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.NeedsDecision || got.Delegation.PR != 0 || openTurns(f) != 0 {
		t.Fatalf("state %s pr %d open turns %d", got.State, got.Delegation.PR, openTurns(f))
	}
	q := got.Pending().Question
	if strings.Contains(q.Context, "PR #") || len(q.Options) != 2 || !strings.Contains(q.Options[1].Description, "without opening a pull request") {
		t.Fatalf("question = %+v", q)
	}
	return f, key
}

func answer(f fixture, key task.Key, text string) {
	rec := f.store.recs[key]
	p := rec.Pending()
	p.Answer, p.AnsweredAt = text, now
	rec.State = task.Implementing
}

func TestReviewBeforePRPausesAtTheFixLimitWithoutOpeningAPR(t *testing.T) {
	pausedAtFixLimit(t)
}

func TestReviewBeforePRAnotherRoundResetsTheLimitAndContinues(t *testing.T) {
	f, key := pausedAtFixLimit(t)
	answer(f, key, optionText(task.Option{Label: "A", Description: f.store.recs[key].Pending().Question.Options[0].Description}))
	f.wt.checkpointHeads = []string{"commit3"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), prTurn("sid-1")}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if len(f.claude.prompts) != 3 || !strings.Contains(f.claude.prompts[2], "Answer: A.") || !strings.Contains(f.claude.prompts[2], "review_ready") {
		t.Fatalf("answer turns = %q", f.claude.prompts)
	}
	if got.State != task.WaitingForCI || got.Delegation.PR != 912 || got.Delegation.PRHead != "commit3" || openTurns(f) != 1 {
		t.Fatalf("state %s delegation %+v", got.State, got.Delegation)
	}
}

func TestReviewBeforePRStopAnswerFailsWithoutAPR(t *testing.T) {
	f, key := pausedAtFixLimit(t)
	rec := f.store.recs[key]
	stop := rec.Pending().Question.Options[1]
	answer(f, key, optionText(stop))
	dir := t.TempDir()
	rec.Delegation.RunnerLog = filepath.Join(dir, "task.log")
	f.gh.issue.Labels = nil
	turns := len(f.claude.resumed) + f.claude.starts
	var log bytes.Buffer
	if err := f.run(context.Background(), key, 4242, &log); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.Failed || !strings.Contains(got.LastOutcome.Summary, "no PR opened") || got.Delegation.PR != 0 {
		t.Fatalf("state %s outcome %+v", got.State, got.LastOutcome)
	}
	if len(f.claude.resumed)+f.claude.starts != turns || len(got.Undelivered()) != 0 {
		t.Fatalf("the stop ran an agent turn or left the answer undelivered")
	}
	checkStopHandoff(t, dir, log.String(), rec.Delegation.Worktree, rec.Delegation.Branch,
		"commit2", "retry.go:40", "4xx retried", "https://example.test/plan/plan")
}

func TestStopAtFixLimitWithOpenPR(t *testing.T) {
	for _, writable := range []bool{true, false} {
		name := "write handoff"
		if !writable {
			name = "log write failure and stop"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			f.app.FixRounds = 1
			key := started(t, f, startReq(t))
			f.claude.turn = prTurn("sid-1")
			f.codex.reviews = []agent.ReviewOutcome{findings("blocking"), findings("blocking")}
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			if !writable {
				// Pending questions from earlier versions keep their original wording.
				f.store.recs[key].Pending().Question.Options[1].Description = "Stop the task. The pull request and branch stay as they are, and the task is not handed over."
			}
			f.accts.err = errors.New("GitHub account unavailable")
			if _, err := f.app.Respond(context.Background(), key, "B"); err != nil {
				t.Fatal(err)
			}
			rec := f.store.recs[key]
			dir := t.TempDir()
			if !writable {
				dir = filepath.Join(dir, "task.log")
				if err := os.WriteFile(dir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rec.Delegation.RunnerLog = filepath.Join(dir, "task.log")
			turns, requests := f.claude.starts+len(f.claude.resumed), f.gh.prCommentReads
			var log bytes.Buffer
			if err := f.run(context.Background(), key, 4243, &log); err != nil {
				t.Fatal(err)
			}
			got := f.store.recs[key]
			if got.State != task.Failed || got.Delegation.PR != 912 || len(got.Undelivered()) != 0 {
				t.Fatalf("state %s PR %d, undelivered answers %d", got.State, got.Delegation.PR, len(got.Undelivered()))
			}
			if turns != f.claude.starts+len(f.claude.resumed) || requests != f.gh.prCommentReads {
				t.Fatal("the stop ran an agent turn or read PR feedback")
			}
			if writable {
				checkStopHandoff(t, dir, log.String(), got.Delegation.PRURL, got.Delegation.PRHead, "retry.go", "4xx retried", "go test ./...")
			} else if !strings.Contains(log.String(), "could not write manual handoff") {
				t.Fatalf("write failure missing from task log: %s", &log)
			}
		})
	}
}

func checkStopHandoff(t *testing.T, dir, log string, want ...string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*-handoff-*.md"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("handoff paths = %v, %v; log: %s", paths, err, log)
	}
	if !strings.Contains(log, paths[0]) {
		t.Fatalf("handoff path missing from task log: %s", log)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range want {
		if !strings.Contains(string(data), part) {
			t.Errorf("handoff missing %q:\n%s", part, data)
		}
	}
	info, err := os.Stat(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("handoff permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestReviewBeforePRFreeTextAnswerReachesTheImplementer(t *testing.T) {
	f, key := pausedAtFixLimit(t)
	answer(f, key, "Keep 4xx retries; fix only the logging")
	f.wt.checkpointHeads = []string{"commit3"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), prTurn("sid-1")}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.claude.prompts) != 3 || !strings.Contains(f.claude.prompts[2], "Keep 4xx retries; fix only the logging") {
		t.Fatalf("answer turns = %q", f.claude.prompts)
	}
	if got := f.store.recs[key]; got.Delegation.PR != 912 {
		t.Fatalf("state %s pr %d", got.State, got.Delegation.PR)
	}
}

func TestReviewBeforePRMergesTheBaseLocallyBeforeReview(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.wt.checkpointHeads = []string{"commit1", "commit2"}
	f.wt.conflicts = [][]string{{"go.mod"}}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), reviewReadyTurn("sid-1", proposedBody), prTurn("sid-1")}
	opensPR(t, f, "commit2", proposedTitle, proposedBody, 1)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.wt.checks) == 0 || !f.wt.checks[0].Local || f.wt.checks[0].Base != "main" {
		t.Fatalf("checks = %+v", f.wt.checks)
	}
	merge := f.claude.resumed[0]
	if !strings.Contains(merge, "go.mod") || strings.Contains(merge, "git push") || !strings.Contains(merge, "review_ready") {
		t.Fatalf("merge turn = %q", merge)
	}
	got := f.store.recs[key]
	if len(f.codex.reviewed) != 1 || got.Delegation.PRHead != "commit2" || got.State != task.WaitingForCI {
		t.Fatalf("reviews %d state %s delegation %+v", len(f.codex.reviewed), got.State, got.Delegation)
	}
}

func TestReviewBeforePRAsksTheDeveloperWhenTheLocalMergeKeepsConflicting(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.wt.checkpointHeads = []string{"commit1", "commit2", "commit3"}
	f.wt.conflicts = [][]string{{"go.mod"}, {"go.mod"}, {"go.mod"}}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), reviewReadyTurn("sid-1", proposedBody), reviewReadyTurn("sid-1", proposedBody)}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.NeedsDecision || len(f.codex.reviewed) != 0 {
		t.Fatalf("state %s reviews %d", got.State, len(f.codex.reviewed))
	}
	q := got.Pending().Question
	if strings.Contains(q.Context, "PR #") || strings.Contains(q.Options[0].Description, "push") {
		t.Fatalf("question = %+v", q)
	}
}

func TestReviewBeforePRResumesAStoredCommitAtItsReview(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	d := f.store.recs[key].Delegation
	d.LocalHead, d.ProposedTitle, d.ProposedBody = "commit1", proposedTitle, proposedBody
	f.claude.turns = []agent.Turn{prTurn("sid-1")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 1)
	f.claude.during = func() {
		if len(f.codex.reviewed) != 1 {
			t.Error("the implementer ran before the stored commit was reviewed")
		}
		f.gh.prs[912] = PullRequest{Key: task.Key{Repo: "testorg/example", Number: 912}, URL: "https://github.com/testorg/example/pull/912",
			State: "open", HeadRefName: "feat/825-provider-retries", BaseRefName: "main", HeadSHA: "commit1", Title: proposedTitle, Body: proposedBody}
	}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := f.store.recs[key]; got.State != task.WaitingForCI || got.Delegation.PR != 912 || len(f.codex.reviewed) != 1 {
		t.Fatalf("state %s pr %d reviews %d", got.State, got.Delegation.PR, len(f.codex.reviewed))
	}
}

func TestReviewBeforePRResumesACleanCommitAtThePROpening(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	rec := f.store.recs[key]
	rec.Delegation.LocalHead, rec.Delegation.ProposedTitle, rec.Delegation.ProposedBody = "commit1", proposedTitle, proposedBody
	rec.Delegation.Implementer.ID = "sid-1"
	rec.Reviews = []task.Review{{Round: 1, Reviewer: task.Codex, Head: "commit1", Proposal: task.ProposalDigest(proposedTitle, proposedBody), Clean: true, At: now}}
	rec.Reviews[0].Scope, rec.Reviews[0].Plan = rec.Delegation.ScopeDigest, rec.Delegation.PlanDigest
	f.claude.turns = []agent.Turn{prTurn("sid-1")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 0)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.WaitingForCI || got.Delegation.PR != 912 || len(f.codex.reviewed) != 0 || openTurns(f) != 1 {
		t.Fatalf("state %s pr %d reviews %d open turns %d", got.State, got.Delegation.PR, len(f.codex.reviewed), openTurns(f))
	}
	if got.LatestReview().PR != 912 || got.PhaseOf() != task.PhaseCI {
		t.Fatalf("review %+v phase %s", got.LatestReview(), got.PhaseOf())
	}
}

func TestReviewBeforePRAdoptsAMatchingPRWithoutAnotherTurn(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	rec := f.store.recs[key]
	rec.Delegation.LocalHead, rec.Delegation.ProposedTitle, rec.Delegation.ProposedBody = "commit1", proposedTitle, proposedBody
	rec.Reviews = []task.Review{{Round: 1, Reviewer: task.Codex, Head: "commit1", Proposal: task.ProposalDigest(proposedTitle, proposedBody), Clean: true, At: now}}
	rec.Reviews[0].Scope, rec.Reviews[0].Plan = rec.Delegation.ScopeDigest, rec.Delegation.PlanDigest
	pr := fixturePR()
	pr.HeadSHA, pr.Title, pr.Body = "commit1", proposedTitle, proposedBody+"\n\n<!-- codesmith:footer -->\nAutomated links\n<!-- /codesmith:footer -->"
	f.gh.prs[912] = pr
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.WaitingForCI || got.Delegation.PR != 912 || f.claude.starts != 0 || len(f.claude.resumed) != 0 {
		t.Fatalf("state %s pr %d starts %d resumes %d", got.State, got.Delegation.PR, f.claude.starts, len(f.claude.resumed))
	}
}

func TestReviewBeforePRFailsWhenThePRDoesNotMatchTheReview(t *testing.T) {
	for name, change := range map[string]func(pr *PullRequest){
		"another head":    func(pr *PullRequest) { pr.HeadSHA = "commit9" },
		"an edited title": func(pr *PullRequest) { pr.Title = "feat: something else" },
		"an edited body":  func(pr *PullRequest) { pr.Body = "Retry everything.\n\nCloses #825" },
		"an edited body with footer": func(pr *PullRequest) {
			pr.Body = "Retry everything.\n\nCloses #825\n\n<!-- codesmith:footer -->\nAutomated links\n<!-- /codesmith:footer -->"
		},
		"text after footer": func(pr *PullRequest) {
			pr.Body += "\n\n<!-- codesmith:footer -->\nAutomated links\n<!-- /codesmith:footer -->\nMore text"
		},
		"a closed PR (state)": func(pr *PullRequest) { pr.State = "closed" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			key := localTask(t, f)
			rec := f.store.recs[key]
			rec.Delegation.LocalHead, rec.Delegation.ProposedTitle, rec.Delegation.ProposedBody = "commit1", proposedTitle, proposedBody
			rec.Delegation.Implementer.ID = "sid-1"
			rec.Reviews = []task.Review{{Round: 1, Reviewer: task.Codex, Head: "commit1", Proposal: task.ProposalDigest(proposedTitle, proposedBody), Clean: true, At: now}}
			f.claude.turns = []agent.Turn{prTurn("sid-1")}
			pr := fixturePR()
			pr.HeadSHA, pr.Title, pr.Body = "commit1", proposedTitle, proposedBody
			change(&pr)
			f.claude.onResume = func() { f.gh.prs[912] = pr }
			if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
				t.Fatal(err)
			}
			got := f.store.recs[key]
			if got.State != task.Failed || got.Delegation.PR != 0 {
				t.Fatalf("state %s pr %d outcome %+v", got.State, got.Delegation.PR, got.LastOutcome)
			}
		})
	}
}

func TestATaskKeepsItsWorkflowWhenTheSettingChanges(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.app.ReviewBeforePR = false
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turns = []agent.Turn{reviewReadyTurn("sid-1", proposedBody), prTurn("sid-1")}
	opensPR(t, f, "commit1", proposedTitle, proposedBody, 1)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.claude.prompts[0], `"review_ready"`) || f.store.recs[key].Delegation.PR != 912 {
		t.Fatal("a task started with review_before_pr lost it when config changed")
	}

	f = newFixture()
	key = started(t, f, startReq(t))
	postedPlan(f, f.store.recs[key])
	f.app.ReviewBeforePR = true
	f.claude.turn = prTurn("sid-1")
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.claude.prompts[0], "review_ready") || f.store.recs[key].State != task.WaitingForCI {
		t.Fatal("a task started without review_before_pr picked it up from config")
	}
}

func TestReviewBeforePRResumesAnUpdatedDescriptionAtItsReview(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	updated := "Retry 5xx only, never 4xx.\n\nCloses #825"
	rec := f.store.recs[key]
	rec.Delegation.LocalHead, rec.Delegation.ProposedTitle, rec.Delegation.ProposedBody = "commit1", proposedTitle, updated
	rec.Delegation.Implementer.ID = "sid-1"
	rec.Reviews = []task.Review{{Round: 1, Reviewer: task.Codex, Head: "commit1", Proposal: task.ProposalDigest(proposedTitle, proposedBody), At: now,
		Findings: []task.Finding{{Severity: "blocking", Summary: "description says 4xx"}}}}
	f.claude.turns = []agent.Turn{prTurn("sid-1")}
	opensPR(t, f, "commit1", proposedTitle, updated, 1)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if len(f.codex.reviewed) != 1 || strings.Contains(f.codex.reviewed[0], "never 4xx") {
		t.Fatalf("the updated description leaked into review: %q", f.codex.reviewed)
	}
	if got.Delegation.PR != 912 || got.LatestReview().Proposal != task.ProposalDigest(proposedTitle, updated) {
		t.Fatalf("pr %d reviews %+v", got.Delegation.PR, got.Reviews)
	}
}

func TestRestartWithTheSettingOffKeepsTheLocalReviewWorkflow(t *testing.T) {
	f := newFixture()
	f.app.ReviewBeforePR = false
	head, _ := f.wt.Head(context.Background(), "")
	key := task.Key{Repo: "testorg/example", Number: 825}
	f.store.recs[key] = &task.Record{Key: key, Kind: task.Issue, State: task.Failed,
		Delegation: &task.Delegation{Implementer: task.Session{Agent: task.Claude}, Branch: "feat/825-provider-retries",
			ReviewBeforePR: true, LocalHead: head, ProposedTitle: proposedTitle, ProposedBody: proposedBody}}
	rec, err := f.app.Start(context.Background(), startReq(t))
	if err != nil {
		t.Fatal(err)
	}
	if d := rec.Delegation; !d.ReviewBeforePR || d.LocalHead != head || !rec.ReviewPending() {
		t.Fatalf("delegation = %+v; the restart left the local review workflow", d)
	}
}

func TestReviewReadyFailsWhenThePRIsAlreadyOpen(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.gh.prs[912] = fixturePR()
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turn = reviewReadyTurn("sid-1", proposedBody)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.Failed || !strings.Contains(got.LastOutcome.Summary, "PR #912") || len(f.codex.reviewed) != 0 || got.Delegation.LocalHead != "" {
		t.Fatalf("state %s outcome %+v reviews %d", got.State, got.LastOutcome, len(f.codex.reviewed))
	}
}

func TestReviewReadyFailsWhenTheBranchIsPushed(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	f.wt.remoteHeads = map[string]string{"feat/825-provider-retries": "commit1"}
	f.wt.checkpointHeads = []string{"commit1"}
	f.claude.turn = reviewReadyTurn("sid-1", proposedBody)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.Failed || !strings.Contains(got.LastOutcome.Summary, "pushed") || len(f.codex.reviewed) != 0 {
		t.Fatalf("state %s outcome %+v reviews %d", got.State, got.LastOutcome, len(f.codex.reviewed))
	}
}

func TestReviewBeforePRReviewsAChangedTitleBeforeOpening(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	rec := f.store.recs[key]
	rec.Delegation.LocalHead, rec.Delegation.ProposedTitle, rec.Delegation.ProposedBody = "commit1", "feat: retry everything", proposedBody
	rec.Delegation.Implementer.ID = "sid-1"
	rec.Reviews = []task.Review{{Round: 1, Reviewer: task.Codex, Head: "commit1", Proposal: task.ProposalDigest(proposedTitle, proposedBody), Clean: true, At: now}}
	f.claude.turns = []agent.Turn{prTurn("sid-1")}
	opensPR(t, f, "commit1", "feat: retry everything", proposedBody, 1)
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(f.codex.reviewed) != 1 || strings.Contains(f.codex.reviewed[0], "feat: retry everything") {
		t.Fatalf("the new title leaked into review: %q", f.codex.reviewed)
	}
	if got := f.store.recs[key]; got.Delegation.PR != 912 {
		t.Fatalf("state %s pr %d", got.State, got.Delegation.PR)
	}
}

func TestReviewBeforePRPublishesWithoutAnAgentWhenScreenshotsAreUnneeded(t *testing.T) {
	f := newFixture()
	key := localTask(t, f)
	rec := f.store.recs[key]
	d := rec.Delegation
	d.LocalHead, d.ProposedTitle, d.ProposedBody = "commit1", proposedTitle, proposedBody
	d.ScreenshotsRequested = new(bool)
	rec.Reviews = []task.Review{{Round: 1, Reviewer: task.Codex, Head: d.LocalHead,
		Proposal: task.ProposalDigest(d.ProposedTitle, d.ProposedBody), Clean: true, At: now,
		Scope: d.ScopeDigest, Plan: d.PlanDigest}}
	f.app.Quota = fakeQuota{q: map[task.Agent]Quota{task.Claude: {Status: QuotaExhausted}}}
	f.gh.onCreate = func(branch, base, title, body string) {
		pr := fixturePR()
		pr.HeadRefName, pr.BaseRefName, pr.HeadSHA = branch, base, f.wt.pushedHead
		pr.Title, pr.Body = title, body
		f.gh.prs[912] = pr
	}
	if err := f.run(context.Background(), key, 4242, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := f.store.recs[key]
	if got.State != task.WaitingForCI || got.Delegation.PR != 912 || got.Delegation.PRHead != "commit1" ||
		f.claude.starts != 0 || len(f.claude.resumed) != 0 {
		t.Fatalf("state=%s outcome=%+v Claude starts=%d resumes=%d", got.State, got.LastOutcome, f.claude.starts, len(f.claude.resumed))
	}
}
