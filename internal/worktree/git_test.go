package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/app"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repoWithOrigin builds a bare "origin" whose main is one commit ahead of the local clone,
// proving Ensure fetches before branching.
func repoWithOrigin(t *testing.T) (clone, originHead string) {
	root := t.TempDir()
	origin, seed := filepath.Join(root, "origin.git"), filepath.Join(root, "seed")
	clone = filepath.Join(root, "clone")
	run(t, root, "init", "-q", "--bare", "-b", "main", origin)
	run(t, root, "clone", "-q", origin, seed)
	run(t, seed, "commit", "-q", "--allow-empty", "-m", "one")
	run(t, seed, "push", "-q", "origin", "main")
	run(t, root, "clone", "-q", origin, clone)
	run(t, seed, "commit", "-q", "--allow-empty", "-m", "two")
	run(t, seed, "push", "-q", "origin", "main")
	return clone, run(t, seed, "rev-parse", "HEAD")
}

func TestEnsureCreatesFromFreshBaseAndIsIdempotent(t *testing.T) {
	clone, originHead := repoWithOrigin(t)
	req := app.WorktreeRequest{
		RepoDir: clone,
		Path:    filepath.Join(t.TempDir(), "testorg-example", "825-provider-retries"),
		Branch:  "agent/825-provider-retries",
		BaseRef: "origin/main",
	}
	ctx := context.Background()
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got := run(t, req.Path, "rev-parse", "HEAD"); got != originHead {
		t.Errorf("worktree HEAD = %s, want fetched origin/main %s", got, originHead)
	}
	if got := run(t, req.Path, "branch", "--show-current"); got != req.Branch {
		t.Errorf("branch = %s", got)
	}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatalf("second Ensure: %v", err)
	}

	os.RemoveAll(req.Path)
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatalf("Ensure after worktree dir removed (branch kept): %v", err)
	}
	if got := run(t, req.Path, "branch", "--show-current"); got != req.Branch {
		t.Errorf("recreated branch = %s", got)
	}
}

func TestEnsureWithoutABaseRefRequiresTheBranchToExist(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a"}
	err := (Git{}).Ensure(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "agent/825-a does not exist") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(req.Path); !os.IsNotExist(statErr) {
		t.Errorf("worktree created: %v", statErr)
	}
}

func TestEnsureRefusesConflicts(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	base := t.TempDir()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(base, "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}

	sameBranchElsewhere := req
	sameBranchElsewhere.Path = filepath.Join(base, "825-b")
	if err := (Git{}).Ensure(ctx, sameBranchElsewhere); err == nil || !strings.Contains(err.Error(), "already checked out") {
		t.Errorf("same branch, other path: %v", err)
	}

	otherBranchSamePath := req
	otherBranchSamePath.Branch = "agent/826-x"
	if err := (Git{}).Ensure(ctx, otherBranchSamePath); err == nil || !strings.Contains(err.Error(), "not agent/826-x") {
		t.Errorf("other branch, same path: %v", err)
	}

	stray := filepath.Join(base, "stray")
	os.MkdirAll(stray, 0o755)
	strayReq := app.WorktreeRequest{RepoDir: clone, Path: stray, Branch: "agent/9-s", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, strayReq); err == nil || !strings.Contains(err.Error(), "not a worktree") {
		t.Errorf("stray dir: %v", err)
	}
}

func TestCheckpointRequiresAnAdvancingCleanCommitOnTheTaskBranch(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	wt := filepath.Join(t.TempDir(), "task")
	branch := "agent/825-a"
	if err := (Git{}).Ensure(context.Background(), app.WorktreeRequest{RepoDir: clone, Path: wt, Branch: branch, BaseRef: "origin/main"}); err != nil {
		t.Fatal(err)
	}
	base, err := (Git{}).Head(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (Git{}).Checkpoint(context.Background(), wt, branch, base); err == nil || !strings.Contains(err.Error(), "no new commit") {
		t.Fatalf("unchanged head: %v", err)
	}
	write(t, wt, "change.txt", "done\n")
	if _, err := (Git{}).Checkpoint(context.Background(), wt, branch, base); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("untracked file: %v", err)
	}
	run(t, wt, "add", "change.txt")
	run(t, wt, "commit", "-q", "-m", "part one")
	if _, err := (Git{}).Checkpoint(context.Background(), wt, "another-branch", base); err == nil || !strings.Contains(err.Error(), "not another-branch") {
		t.Fatalf("wrong branch: %v", err)
	}
	head, err := (Git{}).Checkpoint(context.Background(), wt, branch, base)
	if err != nil || head == base || head != run(t, wt, "rev-parse", "HEAD") {
		t.Fatalf("checkpoint head %q: %v", head, err)
	}
	if _, err := (Git{}).Checkpoint(context.Background(), wt, branch, head); err == nil || !strings.Contains(err.Error(), "no new commit") {
		t.Fatalf("repeated head: %v", err)
	}
	if reviewed, err := (Git{}).ReviewHead(context.Background(), wt, branch, head); err != nil || reviewed != head {
		t.Fatalf("review accepted checkpoint %q: %v", reviewed, err)
	}
}

func TestRemove(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	rm := app.WorktreeRemoval{Path: req.Path, Branch: req.Branch}

	os.WriteFile(filepath.Join(req.Path, "notes.txt"), []byte("wip"), 0o644)
	if err := (Git{}).Remove(ctx, rm); !errors.Is(err, app.ErrWorktreeDirty) {
		t.Fatalf("untracked work must block removal, got %v", err)
	}
	os.Remove(filepath.Join(req.Path, "notes.txt"))

	if err := (Git{}).Remove(ctx, rm); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(req.Path); !os.IsNotExist(err) {
		t.Errorf("worktree still on disk: %v", err)
	}
	if strings.Contains(run(t, clone, "worktree", "list"), "825-a") {
		t.Error("worktree still registered")
	}
	if run(t, clone, "branch", "--list", req.Branch) == "" {
		t.Error("branch deleted without DeleteBranch")
	}
	if err := (Git{}).Remove(ctx, rm); err != nil {
		t.Errorf("removing again must be a no-op: %v", err)
	}

	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	rm.DeleteBranch = true
	if err := (Git{}).Remove(ctx, rm); err != nil {
		t.Fatal(err)
	}
	if run(t, clone, "branch", "--list", req.Branch) != "" {
		t.Error("branch kept with DeleteBranch")
	}
}

func TestNestedWorktreeCanBeCreatedRemovedAndRecreated(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "owner-repo", "fix", "825-provider-retries"), Branch: "fix/825-provider-retries", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got := run(t, req.Path, "branch", "--show-current"); got != req.Branch {
		t.Fatalf("branch = %q", got)
	}
	if err := (Git{}).Remove(ctx, app.WorktreeRemoval{Path: req.Path, Branch: req.Branch}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(req.Path); !os.IsNotExist(err) {
		t.Fatalf("removed worktree still exists: %v", err)
	}
	if err := (Git{}).Ensure(ctx, app.WorktreeRequest{RepoDir: clone, Path: req.Path, Branch: req.Branch}); err != nil {
		t.Fatal(err)
	}
	if got := run(t, req.Path, "branch", "--show-current"); got != req.Branch {
		t.Fatalf("recreated branch = %q", got)
	}
}

// prWorktree builds a bare origin with main and a pushed task branch, and a worktree on
// the branch. seed is a clone that can push new commits to either.
func prWorktree(t *testing.T) (wt, seed string) {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed, wt = filepath.Join(root, "seed"), filepath.Join(root, "wt")
	run(t, root, "init", "-q", "--bare", "-b", "main", origin)
	run(t, root, "clone", "-q", origin, seed)
	write(t, seed, "a.txt", "base\n")
	write(t, seed, "b.txt", "base\n")
	run(t, seed, "add", ".")
	run(t, seed, "commit", "-q", "-m", "base")
	run(t, seed, "push", "-q", "origin", "main")
	run(t, seed, "checkout", "-q", "-b", "agent/1-x")
	write(t, seed, "a.txt", "branch\n")
	write(t, seed, "b.txt", "branch\n")
	run(t, seed, "commit", "-q", "-am", "branch")
	run(t, seed, "push", "-q", "origin", "agent/1-x")
	run(t, seed, "checkout", "-q", "main")
	run(t, root, "clone", "-q", "-b", "agent/1-x", origin, wt)
	return wt, seed
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func advanceMain(t *testing.T, seed string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		write(t, seed, name, body)
	}
	run(t, seed, "add", ".")
	run(t, seed, "commit", "-q", "-m", "main moves")
	run(t, seed, "push", "-q", "origin", "main")
}

var check = app.MergeCheck{Branch: "agent/1-x", Base: "main"}

func TestMergeConflictsListsConflictingFiles(t *testing.T) {
	wt, seed := prWorktree(t)
	advanceMain(t, seed, map[string]string{"b.txt": "main\n", "a.txt": "main\n", "c.txt": "new\n"})
	c := check
	c.Dir = wt
	got, err := (Git{}).MergeConflicts(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a.txt,b.txt" {
		t.Errorf("conflicts = %v, want [a.txt b.txt]", got)
	}
}

func TestMergeConflictsCleanWhenBaseAdvances(t *testing.T) {
	wt, seed := prWorktree(t)
	advanceMain(t, seed, map[string]string{"c.txt": "new\n"})
	head := run(t, wt, "rev-parse", "HEAD")
	c := check
	c.Dir = wt
	got, err := (Git{}).MergeConflicts(context.Background(), c)
	if err != nil || got != nil {
		t.Fatalf("conflicts = %v, %v; want none", got, err)
	}
	if after := run(t, wt, "rev-parse", "HEAD"); after != head {
		t.Errorf("HEAD moved from %s to %s", head, after)
	}
	if status := run(t, wt, "status", "--porcelain"); status != "" {
		t.Errorf("worktree changed:\n%s", status)
	}
}

func TestMergeConflictsFetchesLatestBase(t *testing.T) {
	wt, seed := prWorktree(t)
	c := check
	c.Dir = wt
	if got, err := (Git{}).MergeConflicts(context.Background(), c); err != nil || got != nil {
		t.Fatalf("before main moved: %v, %v", got, err)
	}
	advanceMain(t, seed, map[string]string{"a.txt": "main\n"})
	got, err := (Git{}).MergeConflicts(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a.txt" {
		t.Errorf("conflicts = %v, want [a.txt] from the fetched main", got)
	}
}

func TestMergeConflictsErrorsOnMissingBranch(t *testing.T) {
	wt, _ := prWorktree(t)
	c := app.MergeCheck{Dir: wt, Branch: "agent/gone", Base: "main"}
	if _, err := (Git{}).MergeConflicts(context.Background(), c); err == nil {
		t.Fatal("want an error for a branch origin doesn't have")
	}
}

func TestContains(t *testing.T) {
	clone, originHead := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Git{}).Contains(ctx, req.Path, originHead, "HEAD"); err != nil || !ok {
		t.Fatalf("branch made from the base: %v, %v", ok, err)
	}

	// A commit pushed to origin from elsewhere, which the worktree has not fetched yet.
	run(t, clone, "checkout", "-q", "-b", "side")
	run(t, clone, "commit", "-q", "--allow-empty", "-m", "side")
	run(t, clone, "push", "-q", "origin", "side")
	side := run(t, clone, "rev-parse", "HEAD")
	if ok, err := (Git{}).Contains(ctx, req.Path, side, "HEAD"); err != nil || ok {
		t.Fatalf("unmerged commit: %v, %v", ok, err)
	}

	run(t, req.Path, "merge", "-q", "--no-edit", "origin/side")
	if ok, err := (Git{}).Contains(ctx, req.Path, side, "HEAD"); err != nil || !ok {
		t.Fatalf("merged commit: %v, %v", ok, err)
	}
	if _, err := (Git{}).Contains(ctx, req.Path, "0123456789012345678901234567890123456789", "HEAD"); err == nil {
		t.Error("a commit git does not have must be an error")
	}
}

func TestForcedRemoveDeletesADirtyWorktreeAndItsBranch(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	write(t, req.Path, "notes.txt", "wip")
	write(t, req.Path, "README", "changed")
	run(t, req.Path, "add", "README")

	rm := app.WorktreeRemoval{RepoDir: clone, Path: req.Path, Branch: req.Branch, DeleteBranch: true, Force: true}
	if err := (Git{}).Remove(ctx, rm); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(req.Path); !os.IsNotExist(err) {
		t.Errorf("worktree still on disk: %v", err)
	}
	if run(t, clone, "branch", "--list", req.Branch) != "" {
		t.Error("branch kept")
	}
	if err := (Git{}).Remove(ctx, rm); err != nil {
		t.Errorf("removing again must be a no-op: %v", err)
	}
}

func TestForcedRemoveKeepsAWorktreeOnAnotherBranchAtThePath(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-b", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	write(t, req.Path, "notes.txt", "other work")

	rm := app.WorktreeRemoval{RepoDir: clone, Path: req.Path, Branch: "agent/825-a", DeleteBranch: true, Force: true}
	if err := (Git{}).Remove(ctx, rm); err == nil || !strings.Contains(err.Error(), "agent/825-b") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(req.Path, "notes.txt")); err != nil {
		t.Errorf("the other worktree's work is gone: %v", err)
	}
}

func TestForcedRemoveKeepsAWorktreeOfAnotherRepositoryAtThePath(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	other, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: other, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	write(t, req.Path, "notes.txt", "other work")

	rm := app.WorktreeRemoval{RepoDir: clone, Path: req.Path, Branch: req.Branch, DeleteBranch: true, Force: true}
	if err := (Git{}).Remove(ctx, rm); err == nil || !strings.Contains(err.Error(), "another repository") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(req.Path, "notes.txt")); err != nil {
		t.Errorf("the other repository's work is gone: %v", err)
	}
	if run(t, other, "branch", "--list", req.Branch) == "" {
		t.Error("the other repository's branch was deleted")
	}
}

func TestForcedRemoveDeletesAWorktreeStoppedMidRebase(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	run(t, req.Path, "commit", "-q", "--allow-empty", "-m", "work")
	// A failing --exec stops the rebase with HEAD detached from the branch.
	cmd := exec.Command("git", "-C", req.Path, "rebase", "-q", "--exec", "false", "HEAD~1")
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("rebase did not stop: %s", out)
	}

	rm := app.WorktreeRemoval{RepoDir: clone, Path: req.Path, Branch: req.Branch, DeleteBranch: true, Force: true}
	if err := (Git{}).Remove(ctx, rm); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(req.Path); !os.IsNotExist(err) {
		t.Errorf("worktree still on disk: %v", err)
	}
}

func TestForcedRemoveDeletesTheBranchOfAWorktreeAlreadyGone(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := (Git{}).Remove(ctx, app.WorktreeRemoval{Path: req.Path, Branch: req.Branch}); err != nil {
		t.Fatal(err)
	}
	rm := app.WorktreeRemoval{RepoDir: clone, Path: req.Path, Branch: req.Branch, DeleteBranch: true, Force: true}
	if err := (Git{}).Remove(ctx, rm); err != nil {
		t.Fatal(err)
	}
	if run(t, clone, "branch", "--list", req.Branch) != "" {
		t.Error("branch kept")
	}
}

func TestRemoveRetriesBranchDeletionAfterWorktreeRemoval(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "task"), Branch: "agent/retry", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	holder := filepath.Join(t.TempDir(), "holder")
	run(t, clone, "worktree", "add", "-q", "--force", holder, req.Branch)
	removal := app.WorktreeRemoval{RepoDir: clone, Path: req.Path, Branch: req.Branch, DeleteBranch: true}
	if err := (Git{}).Remove(ctx, removal); !errors.Is(err, app.ErrBranchNotDeleted) {
		t.Fatalf("first removal = %v", err)
	}
	if _, err := os.Stat(req.Path); !os.IsNotExist(err) {
		t.Fatalf("task worktree still exists: %v", err)
	}
	if got := run(t, holder, "branch", "--show-current"); got != req.Branch {
		t.Fatalf("holder branch = %q", got)
	}
	if err := (Git{}).Remove(ctx, removal); !errors.Is(err, app.ErrBranchNotDeleted) {
		t.Fatalf("retry while branch is held = %v", err)
	}
	run(t, clone, "worktree", "remove", holder)
	if err := (Git{}).Remove(ctx, removal); err != nil {
		t.Fatalf("retry after branch is released: %v", err)
	}
	if got := run(t, clone, "branch", "--list", req.Branch); got != "" {
		t.Fatalf("branch remains: %q", got)
	}
	if err := (Git{}).Remove(ctx, removal); err != nil {
		t.Fatalf("already absent branch: %v", err)
	}
}

func TestRemoveReportsABranchKeptAfterTheWorktreeIsGone(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	// A second worktree has the branch checked out, so git refuses to delete it.
	run(t, clone, "worktree", "add", "-q", "--force", filepath.Join(t.TempDir(), "825-a-again"), req.Branch)
	err := (Git{}).Remove(ctx, app.WorktreeRemoval{Path: req.Path, Branch: req.Branch, DeleteBranch: true, Force: true})
	if !errors.Is(err, app.ErrBranchNotDeleted) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(req.Path); !os.IsNotExist(err) {
		t.Errorf("worktree still on disk: %v", err)
	}
}

func TestRemoveReportsUnknownBranchStatusWithoutARecordedCheckout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "already-gone")
	err := (Git{}).Remove(context.Background(), app.WorktreeRemoval{Path: path, Branch: "agent/old", DeleteBranch: true})
	if err == nil || !strings.Contains(err.Error(), "repository checkout is unknown") {
		t.Fatalf("remove = %v", err)
	}
	if !errors.Is(err, app.ErrBranchStatusUnknown) {
		t.Fatalf("remove did not report unknown branch status: %v", err)
	}
}

func TestRemoveReportsUnknownBranchStatusWhenTheRecordedCheckoutIsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "already-gone")
	repo := filepath.Join(t.TempDir(), "checkout-gone")
	err := (Git{}).Remove(context.Background(), app.WorktreeRemoval{Path: path, Branch: "agent/old", DeleteBranch: true, RepoDir: repo})
	if !errors.Is(err, app.ErrBranchStatusUnknown) {
		t.Fatalf("remove = %v", err)
	}
}

func TestBranchExists(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	if ok, err := (Git{}).BranchExists(ctx, clone, "main"); err != nil || !ok {
		t.Errorf("main: %v, %v", ok, err)
	}
	if ok, err := (Git{}).BranchExists(ctx, clone, "agent/none"); err != nil || ok {
		t.Errorf("missing branch: %v, %v", ok, err)
	}
	if _, err := (Git{}).BranchExists(ctx, filepath.Join(t.TempDir(), "nowhere"), "main"); err == nil {
		t.Error("a missing checkout must be an error, not a missing branch")
	}
}

func TestCommonDirFindsTheCheckoutThatHoldsTheBranch(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	ctx := context.Background()
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(ctx, req); err != nil {
		t.Fatal(err)
	}
	dir, err := (Git{}).CommonDir(ctx, req.Path)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := (Git{}).BranchExists(ctx, dir, req.Branch); err != nil || !ok {
		t.Errorf("branch in %s: %v, %v", dir, ok, err)
	}
}

// staleBranch builds a clone whose local agent/825-a sits on an older commit than the
// same branch on origin, as a branch left from an earlier run would.
func staleBranch(t *testing.T) (clone, seed, remoteHead string) {
	t.Helper()
	clone, _ = repoWithOrigin(t)
	seed = filepath.Join(filepath.Dir(clone), "seed")
	run(t, seed, "checkout", "-q", "-b", "agent/825-a")
	run(t, seed, "commit", "-q", "--allow-empty", "-m", "pr one")
	run(t, seed, "push", "-q", "origin", "agent/825-a")
	run(t, clone, "fetch", "-q", "origin")
	run(t, clone, "branch", "agent/825-a", "origin/agent/825-a")
	run(t, seed, "commit", "-q", "--allow-empty", "-m", "pr two")
	run(t, seed, "push", "-q", "origin", "agent/825-a")
	return clone, seed, run(t, seed, "rev-parse", "HEAD")
}

func TestEnsureOnARemoteBranchFastForwardsAStaleLocalBranchToTheRemoteHead(t *testing.T) {
	clone, _, remoteHead := staleBranch(t)
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/agent/825-a"}
	if err := (Git{}).Ensure(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := run(t, req.Path, "rev-parse", "HEAD"); got != remoteHead {
		t.Errorf("worktree HEAD = %s, want the PR head %s", got, remoteHead)
	}
}

func TestEnsureOnARemoteBranchRefusesALocalBranchWithCommitsTheRemoteLacks(t *testing.T) {
	clone, _, _ := staleBranch(t)
	other := filepath.Join(t.TempDir(), "other")
	run(t, clone, "worktree", "add", "-q", other, "agent/825-a")
	run(t, other, "commit", "-q", "--allow-empty", "-m", "local only")
	local := run(t, other, "rev-parse", "HEAD")
	run(t, clone, "worktree", "remove", other)

	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/agent/825-a"}
	err := (Git{}).Ensure(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "agent/825-a") {
		t.Fatalf("err = %v", err)
	}
	if got := run(t, clone, "rev-parse", "refs/heads/agent/825-a"); got != local {
		t.Errorf("local branch moved to %s; its commit %s would be lost", got, local)
	}
	if _, err := os.Stat(req.Path); !os.IsNotExist(err) {
		t.Errorf("worktree made: %v", err)
	}
}

func TestEnsureOnTheBaseKeepsAnExistingTaskBranch(t *testing.T) {
	clone, _, _ := staleBranch(t)
	local := run(t, clone, "rev-parse", "refs/heads/agent/825-a")
	req := app.WorktreeRequest{RepoDir: clone, Path: filepath.Join(t.TempDir(), "825-a"), Branch: "agent/825-a", BaseRef: "origin/main"}
	if err := (Git{}).Ensure(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := run(t, req.Path, "rev-parse", "HEAD"); got != local {
		t.Errorf("worktree HEAD = %s, want the task branch %s", got, local)
	}
}

func TestLocalMergeConflictsCompareTheUnpushedHeadWithTheBase(t *testing.T) {
	wt, seed := prWorktree(t)
	write(t, wt, "c.txt", "local\n")
	run(t, wt, "add", ".")
	run(t, wt, "commit", "-q", "-m", "local only")
	advanceMain(t, seed, map[string]string{"c.txt": "main\n"})
	c := check
	c.Dir, c.Local = wt, true
	got, err := (Git{}).MergeConflicts(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "c.txt" {
		t.Errorf("conflicts = %v, want [c.txt]", got)
	}
	if status := run(t, wt, "status", "--porcelain"); status != "" {
		t.Errorf("worktree changed:\n%s", status)
	}
}

func TestLocalMergeConflictsNeedNoBranchOnOrigin(t *testing.T) {
	wt, _ := prWorktree(t)
	run(t, wt, "checkout", "-q", "-b", "agent/2-unpushed")
	c := app.MergeCheck{Dir: wt, Branch: "agent/2-unpushed", Base: "main", Local: true}
	if got, err := (Git{}).MergeConflicts(context.Background(), c); err != nil || got != nil {
		t.Fatalf("conflicts = %v, %v; want none", got, err)
	}
}

func TestRemoteBranchHeadReportsOnlyPushedBranches(t *testing.T) {
	wt, _ := prWorktree(t)
	want := run(t, wt, "rev-parse", "origin/agent/1-x")
	if got, err := (Git{}).RemoteBranchHead(context.Background(), wt, "agent/1-x"); err != nil || got != want {
		t.Fatalf("pushed branch head = %q, %v; want %s", got, err, want)
	}
	if got, err := (Git{}).RemoteBranchHead(context.Background(), wt, "agent/2-unpushed"); err != nil || got != "" {
		t.Fatalf("unpushed branch head = %q, %v; want none", got, err)
	}
}

func TestReviewBasePinsTheFetchedBase(t *testing.T) {
	dir, base := repoWithOrigin(t)
	run(t, dir, "fetch", "origin")
	ctx := context.Background()
	got, err := (Git{}).ReviewBase(ctx, dir, "origin/main")
	if err != nil || got != base {
		t.Fatalf("review base = %q, %v; want %s", got, err, base)
	}
	if _, err := (Git{}).ReviewBase(ctx, dir, "origin/missing"); err == nil {
		t.Fatal("missing base accepted")
	}
}

func TestPushReviewedPushesOnlyTheCleanReviewedHead(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	branch := "agent/reviewed"
	run(t, clone, "switch", "-c", branch)
	head := run(t, clone, "rev-parse", "HEAD")
	g := Git{}
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(clone, "untracked"), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := g.PushReviewed(ctx, clone, branch, head, nil); err == nil {
		t.Fatal("pushed a dirty worktree")
	}
	run(t, clone, "add", "untracked")
	run(t, clone, "commit", "-m", "changes after review")
	if err := g.PushReviewed(ctx, clone, branch, head, nil); err == nil {
		t.Fatal("pushed a branch that advanced after review")
	}
	if got, err := g.RemoteBranchHead(ctx, clone, branch); got != "" || err != nil {
		t.Fatalf("remote head = %q, %v before publication", got, err)
	}

	head = run(t, clone, "rev-parse", "HEAD")
	for range 2 {
		if err := g.PushReviewed(ctx, clone, branch, head, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := g.RemoteBranchHead(ctx, clone, branch); got != head || err != nil {
		t.Fatalf("remote head = %q, %v, want %s", got, err, head)
	}
	if got := run(t, clone, "rev-parse", "--abbrev-ref", "@{upstream}"); got != "origin/"+branch {
		t.Fatalf("upstream = %q", got)
	}
}

func TestPushReviewedWithExpectedRemoteOnlyFastForwards(t *testing.T) {
	clone, _ := repoWithOrigin(t)
	const branch = "agent/reviewed"
	run(t, clone, "switch", "-c", branch)
	first := run(t, clone, "rev-parse", "HEAD")
	g := Git{}
	ctx := context.Background()
	absent := ""
	if err := g.PushReviewed(ctx, clone, branch, first, &absent); err != nil {
		t.Fatal(err)
	}
	run(t, clone, "commit", "-m", "someone else changes the pushed branch", "--allow-empty")
	other := run(t, clone, "rev-parse", "HEAD")
	run(t, clone, "push", "origin", branch)
	run(t, clone, "commit", "-m", "reviewed replacement", "--allow-empty")
	replacement := run(t, clone, "rev-parse", "HEAD")
	if err := g.PushReviewed(ctx, clone, branch, replacement, &first); err == nil {
		t.Fatal("an unexpected remote write was overwritten even though it was an ancestor")
	}
	if got, err := g.RemoteBranchHead(ctx, clone, branch); err != nil || got != other {
		t.Fatalf("rejected update left remote at %q, %v, want %s", got, err, other)
	}
	if err := g.PushReviewed(ctx, clone, branch, replacement, &other); err != nil {
		t.Fatalf("fast-forward from the expected remote: %v", err)
	}

	run(t, clone, "switch", "--detach", first)
	run(t, clone, "commit", "-m", "divergent replacement", "--allow-empty")
	divergent := run(t, clone, "rev-parse", "HEAD")
	run(t, clone, "branch", "-f", branch, divergent)
	run(t, clone, "switch", branch)
	if err := g.PushReviewed(ctx, clone, branch, divergent, &replacement); err == nil {
		t.Fatal("pushed a divergent candidate despite the fast-forward rule")
	}
	if got, err := g.RemoteBranchHead(ctx, clone, branch); err != nil || got != replacement {
		t.Fatalf("rejected update left remote at %q, %v, want %s", got, err, replacement)
	}
}
