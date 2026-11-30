package github

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/subprocess"
	"github.com/brymartinez/foreman/internal/task"
)

func fixtures(t *testing.T) Runner {
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		for flag, file := range map[string]string{
			"--assignee=@me":                    "assigned",
			"issues --mentions=@me":             "mentioned",
			"prs --mentions=@me":                "mentioned_prs",
			"--review-requested=@me":            "review_requested",
			"repos/testorg/example/issues/912":  "merged_pr",
			"issue view 825":                    "issue",
			"repo view":                         "repo",
			"pr view 912":                       "pr",
			"--head agent/825-provider-retries": "pr_list",
			"--head agent/1-none":               "empty_list",
		} {
			if strings.Contains(cmd, flag) {
				if strings.HasPrefix(cmd, "search") && !strings.Contains(cmd, "--state=open") {
					t.Errorf("search without --state=open: %s", cmd)
				}
				return os.ReadFile("testdata/" + file + ".json")
			}
		}
		return nil, fmt.Errorf("unexpected gh call: %s", cmd)
	}
}

func TestInboxItemsMergesReasons(t *testing.T) {
	search, err := Client{Run: fixtures(t)}.InboxItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	items := search.Items
	if len(items) != 4 || len(search.Truncated) != 0 {
		t.Fatalf("want 3 merged items, got %d: %+v", len(items), items)
	}
	first := items[0]
	if first.Key != (task.Key{Repo: "testorg/example", Number: 825}) ||
		!slices.Equal(first.Reasons, []task.InboxReason{task.Assigned, task.Mentioned}) ||
		!slices.Equal(first.Labels, []string{"bug", "triaged"}) {
		t.Errorf("825 = %+v", first)
	}
	if pr := items[2]; pr.Kind != task.PullRequest || pr.Key.Number != 930 || pr.Reasons[0] != task.Mentioned {
		t.Errorf("PR mention = %+v", pr)
	}
	if pr := items[3]; pr.Kind != task.PullRequest || pr.Reasons[0] != task.ReviewRequested {
		t.Errorf("review request = %+v", pr)
	}
}

func TestInboxItemsReportsSearchesAtTheLimit(t *testing.T) {
	full := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if !slices.Contains(args, "--assignee=@me") {
			return []byte("[]"), nil
		}
		hits := make([]string, searchLimit)
		for i := range hits {
			hits[i] = fmt.Sprintf(`{"number":%d,"title":"t","url":"u","state":"OPEN","updatedAt":"2026-09-24T10:00:00Z","repository":{"nameWithOwner":"a/b"}}`, i+1)
		}
		return []byte("[" + strings.Join(hits, ",") + "]"), nil
	}
	search, err := Client{Run: full}.InboxItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(search.Truncated, []string{"issues assigned to you"}) {
		t.Fatalf("truncated = %q", search.Truncated)
	}
}

func TestGetItemDetectsMergedPR(t *testing.T) {
	item, err := Client{Run: fixtures(t)}.GetItem(context.Background(), task.Key{Repo: "testorg/example", Number: 912})
	if err != nil {
		t.Fatal(err)
	}
	if item.Kind != task.PullRequest || item.State != "merged" || item.UpdatedAt.IsZero() ||
		!slices.Equal(item.Labels, []string{"triaged"}) {
		t.Errorf("got %+v", item)
	}
}

func TestSearchErrorPropagates(t *testing.T) {
	failing := func(context.Context, string, ...string) ([]byte, error) { return nil, fmt.Errorf("gh: not logged in") }
	if _, err := (Client{Run: failing}).InboxItems(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

func TestGetIssueAndRepoAt(t *testing.T) {
	c := Client{Run: fixtures(t)}
	issue, err := c.GetIssue(context.Background(), task.Key{Repo: "testorg/example", Number: 825})
	if err != nil || issue.Title != "Provider retries" || !strings.Contains(issue.Body, "5xx") || issue.State != "open" || len(issue.Labels) != 1 || issue.Labels[0] != "bug" {
		t.Fatalf("issue = %+v, %v", issue, err)
	}
	info, err := c.RepoAt(context.Background(), "/some/checkout")
	if err != nil || info.Repo != "testorg/example" || info.DefaultBranch != "main" {
		t.Fatalf("repo = %+v, %v", info, err)
	}
}

// makeRepo makes a repository with one commit at dir.
func makeRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// emptyRepo makes a repository with no commits at dir, as an interrupted clone leaves.
func emptyRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
}

func TestEnsureCheckoutClonesMissingRepository(t *testing.T) {
	var calls []string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if strings.HasPrefix(strings.Join(args, " "), "repo clone") {
			makeRepo(t, args[3])
			return nil, nil
		}
		return fixtures(t)(context.Background(), "", args...)
	}
	path := filepath.Join(t.TempDir(), "checkout")
	info, err := (Client{Run: run}).Ensure(context.Background(), "testorg/example", path)
	if err != nil || info.Repo != "testorg/example" {
		t.Fatalf("info = %+v, err = %v", info, err)
	}
	const prefix = "repo clone testorg/example "
	if len(calls) == 0 || !strings.HasPrefix(calls[0], prefix) {
		t.Fatalf("clone calls = %v", calls)
	}
	into := strings.TrimPrefix(calls[0], prefix)
	if into == path || filepath.Dir(filepath.Dir(into)) != filepath.Dir(path) {
		t.Fatalf("cloned into %s, want a directory made inside %s", into, filepath.Dir(path))
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatalf("the clone is not at the final path: %v", err)
	}
}

// standInGH puts a gh first on PATH that clones as STAND_IN_MODE says and answers
// repo view.
func standInGH(t *testing.T, mode string) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
case "$1 $2" in
"repo clone")
	case "$STAND_IN_MODE" in
	hang)
		mkdir -p "$4/.git"
		( while :; do echo x >> "$STAND_IN_TICKS"; sleep 0.02; done ) &
		touch "$STAND_IN_STARTED"
		wait
		;;
	real) git clone -q "$STAND_IN_ORIGIN" "$4" ;;
	esac
	;;
"repo view") echo '{"nameWithOwner":"testorg/example","defaultBranchRef":{"name":"main"}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STAND_IN_MODE", mode)
}

func TestACancelledCloneStopsAndLeavesNothing(t *testing.T) {
	was := subprocess.WaitDelay
	subprocess.WaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { subprocess.WaitDelay = was })
	work := t.TempDir()
	started, ticks := filepath.Join(work, "started"), filepath.Join(work, "ticks")
	t.Setenv("STAND_IN_STARTED", started)
	t.Setenv("STAND_IN_TICKS", ticks)
	standInGH(t, "hang")
	repos := filepath.Join(work, "repos")
	path := filepath.Join(repos, "testorg-example")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if _, err := New().Ensure(ctx, "testorg/example", path); err == nil {
		t.Fatal("a cancelled clone succeeded")
	}
	size := func() int64 {
		info, err := os.Stat(ticks)
		if err != nil {
			return 0
		}
		return info.Size()
	}
	before := size()
	time.Sleep(200 * time.Millisecond)
	if after := size(); after != before {
		t.Fatalf("the clone's git went on writing after the cancel: %d to %d bytes", before, after)
	}
	if entries, _ := os.ReadDir(repos); len(entries) != 0 {
		t.Fatalf("the repositories directory holds %v", entries)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the final path exists: %v", err)
	}

	origin := filepath.Join(work, "origin")
	makeRepo(t, origin)
	t.Setenv("STAND_IN_ORIGIN", origin)
	t.Setenv("STAND_IN_MODE", "real")
	info, err := New().Ensure(context.Background(), "testorg/example", path)
	if err != nil || info.Repo != "testorg/example" {
		t.Fatalf("info = %+v, err = %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatalf("the clone is missing: %v", err)
	}
	if entries, _ := os.ReadDir(repos); len(entries) != 1 {
		t.Fatalf("the repositories directory holds %v", entries)
	}
}

func TestEnsureReusesARealCheckoutAndRefusesAnInterruptedOne(t *testing.T) {
	var cloned bool
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "repo" && args[1] == "clone" {
			cloned = true
		}
		return fixtures(t)(context.Background(), "", args...)
	}
	real := filepath.Join(t.TempDir(), "real")
	makeRepo(t, real)
	extra := filepath.Join(real, "notes.txt")
	if err := os.WriteFile(extra, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := (Client{Run: run}).Ensure(context.Background(), "testorg/example", real); err != nil || cloned {
		t.Fatalf("a real checkout: err = %v, cloned = %v", err, cloned)
	}
	if _, err := os.Stat(extra); err != nil {
		t.Fatalf("the untracked file is gone: %v", err)
	}
	partial := filepath.Join(t.TempDir(), "partial")
	emptyRepo(t, partial)
	_, err := (Client{Run: run}).Ensure(context.Background(), "testorg/example", partial)
	if err == nil || !strings.Contains(err.Error(), "interrupted clone") || cloned {
		t.Fatalf("a checkout without commits: err = %v, cloned = %v", err, cloned)
	}
	if _, err := os.Stat(partial); err != nil {
		t.Fatalf("the refused checkout was removed: %v", err)
	}
}

func TestACloneThatAnotherStartFinishedFirstIsNotReplaced(t *testing.T) {
	for _, tc := range []struct {
		name    string
		appear  func(t *testing.T, path string)
		refused bool
	}{
		{"with commits", makeRepo, false},
		{"without commits", emptyRepo, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			path := filepath.Join(parent, "checkout")
			run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if args[0] == "repo" && args[1] == "clone" {
					tc.appear(t, path)
					if err := os.WriteFile(filepath.Join(path, "theirs"), nil, 0o644); err != nil {
						t.Fatal(err)
					}
					makeRepo(t, args[3])
					return nil, nil
				}
				return fixtures(t)(context.Background(), "", args...)
			}
			_, err := (Client{Run: run}).Ensure(context.Background(), "testorg/example", path)
			if tc.refused != (err != nil) || tc.refused && !strings.Contains(err.Error(), "interrupted clone") {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(filepath.Join(path, "theirs")); err != nil {
				t.Fatalf("the checkout that appeared was replaced: %v", err)
			}
			if entries, _ := os.ReadDir(parent); len(entries) != 1 {
				t.Fatalf("the parent holds %v", entries)
			}
		})
	}
}

func TestACloneThatMadeNoCommitsLeavesNothing(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "checkout")
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "repo" && args[1] == "clone" {
			emptyRepo(t, args[3])
			return nil, nil
		}
		return fixtures(t)(context.Background(), "", args...)
	}
	if _, err := (Client{Run: run}).Ensure(context.Background(), "testorg/example", path); err == nil {
		t.Fatal("a clone without commits was accepted")
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Fatalf("the parent holds %v", entries)
	}
}

func TestAPlainDirectoryInsideAnotherRepositoryIsNotACheckout(t *testing.T) {
	outer := t.TempDir()
	makeRepo(t, outer)
	path := filepath.Join(outer, "checkout")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return fixtures(t)(context.Background(), "", args...)
	}}
	if _, err := c.Ensure(context.Background(), "testorg/example", path); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("err = %v; the repository above answered for a plain directory", err)
	}
}

func TestPullRequests(t *testing.T) {
	c := Client{Run: fixtures(t)}
	pr, err := c.GetPullRequest(context.Background(), task.Key{Repo: "testorg/example", Number: 912})
	if err != nil || pr.State != "open" || pr.HeadRefName != "agent/825-provider-retries" || pr.HeadSHA != "c0ffee1c0ffee1c0ffee1c0ffee1c0ffee1c0ffe" || pr.BaseRefName != "main" || pr.URL == "" {
		t.Fatalf("pr = %+v, %v", pr, err)
	}
	found, err := c.OpenPullRequestForBranch(context.Background(), "testorg/example", "agent/825-provider-retries")
	if err != nil || found == nil || found.Key.Number != 912 {
		t.Fatalf("by branch = %+v, %v", found, err)
	}
	none, err := c.OpenPullRequestForBranch(context.Background(), "testorg/example", "agent/1-none")
	if err != nil || none != nil {
		t.Fatalf("empty = %+v, %v", none, err)
	}
}

func TestPullRequestMergeable(t *testing.T) {
	for raw, want := range map[string]string{"MERGEABLE": "mergeable", "CONFLICTING": "conflicting", "UNKNOWN": "unknown", "": "unknown", "OTHER": "unknown"} {
		c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if !strings.Contains(strings.Join(args, " "), "mergeable") {
				t.Errorf("gh call does not ask for mergeable: %v", args)
			}
			return []byte(fmt.Sprintf(`{"number":5,"state":"OPEN","mergeable":%q}`, raw)), nil
		}}
		pr, err := c.GetPullRequest(context.Background(), task.Key{Repo: "a/b", Number: 5})
		if err != nil || pr.Mergeable != want {
			t.Errorf("%q: mergeable = %q, %v; want %q", raw, pr.Mergeable, err, want)
		}
	}
}

func TestPullRequestBody(t *testing.T) {
	c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if !strings.Contains(strings.Join(args, " "), "body") {
			t.Errorf("gh call does not ask for body: %v", args)
		}
		return []byte(`{"number":5,"state":"OPEN","body":"Retry 5xx only.\n\nCloses #4"}`), nil
	}}
	pr, err := c.GetPullRequest(context.Background(), task.Key{Repo: "a/b", Number: 5})
	if err != nil || pr.Body != "Retry 5xx only.\n\nCloses #4" {
		t.Errorf("body = %q, %v", pr.Body, err)
	}
}

func TestPullRequestReadsTitleAndCloseTimes(t *testing.T) {
	c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if call := strings.Join(args, " "); !strings.Contains(call, "title") || !strings.Contains(call, "closedAt") || !strings.Contains(call, "mergedAt") {
			t.Errorf("gh call does not ask for the title and close times: %v", args)
		}
		return []byte(`{"number":5,"state":"MERGED","title":"Retry 5xx","closedAt":"2026-09-25T08:00:00Z","mergedAt":"2026-09-25T08:00:00Z"}`), nil
	}}
	pr, err := c.GetPullRequest(context.Background(), task.Key{Repo: "a/b", Number: 5})
	want := time.Date(2026, 9, 25, 8, 0, 0, 0, time.UTC)
	if err != nil || pr.Title != "Retry 5xx" || pr.State != "merged" || !pr.ClosedAt.Equal(want) || !pr.MergedAt.Equal(want) {
		t.Errorf("pr = %+v, %v", pr, err)
	}
}

func TestBranchHead(t *testing.T) {
	var got string
	c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		got = strings.Join(args, " ")
		return []byte("abc123\n"), nil
	}}
	sha, err := c.BranchHead(context.Background(), "a/b", "release/1.2")
	if err != nil || sha != "abc123" {
		t.Fatalf("sha = %q, %v", sha, err)
	}
	if got != "api repos/a/b/git/ref/heads/release/1.2 --jq .object.sha" {
		t.Errorf("gh call = %q", got)
	}
	empty := Client{Run: func(context.Context, string, ...string) ([]byte, error) { return []byte("\n"), nil }}
	if _, err := empty.BranchHead(context.Background(), "a/b", "main"); err == nil {
		t.Error("an empty answer must be an error")
	}
}

func TestCIStatus(t *testing.T) {
	key := task.Key{Repo: "testorg/example", Number: 912}
	for _, tc := range []struct {
		name    string
		out     string
		err     error
		want    task.CIState
		failing []string
	}{
		{"all pass or skipped", `[{"name":"test","bucket":"pass"},{"name":"deploy","bucket":"skipping"}]`, nil, task.CIPassing, nil},
		{"pending exits 8", `[{"name":"test","bucket":"pass"},{"name":"lint","bucket":"pending"}]`, errors.New("exit status 8"), task.CIPending, nil},
		{"failure wins over pending", `[{"name":"test","bucket":"fail","link":"https://ci/1"},{"name":"lint","bucket":"pending"},{"name":"e2e","bucket":"cancel"}]`, errors.New("exit status 1"), task.CIFailing, []string{"test", "e2e"}},
		{"empty list", `[]`, nil, task.CINone, nil},
		{"no checks at all", ``, errors.New("gh pr checks: exit status 1: no checks reported on the 'agent/825' branch"), task.CINone, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if got := strings.Join(args, " "); got != "pr checks 912 --repo testorg/example --json name,bucket,link" {
					t.Errorf("args = %s", got)
				}
				return []byte(tc.out), tc.err
			}}
			st, err := c.CIStatus(context.Background(), key)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, f := range st.Failing {
				names = append(names, f.Name)
			}
			if st.State != tc.want || !slices.Equal(names, tc.failing) {
				t.Errorf("got %s %v, want %s %v", st.State, names, tc.want, tc.failing)
			}
		})
	}
	c := Client{Run: func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("HTTP 502") }}
	if _, err := c.CIStatus(context.Background(), key); err == nil {
		t.Error("a gh failure without output must be an error")
	}
}

func TestGetItemReportsMissingItemsAsGone(t *testing.T) {
	for _, tc := range []struct {
		stderr string
		gone   bool
	}{
		{"gh: Not Found (HTTP 404)", true},
		{"gh: This issue was deleted (HTTP 410)", true},
		{"gh: Server Error (HTTP 500)", false},
	} {
		run := func(context.Context, string, ...string) ([]byte, error) {
			return []byte(`{"message":"x"}`), fmt.Errorf("gh api repos/a/b/issues/5: exit status 1: %s", tc.stderr)
		}
		_, err := Client{Run: run}.GetItem(context.Background(), task.Key{Repo: "a/b", Number: 5})
		if errors.Is(err, app.ErrGone) != tc.gone {
			t.Errorf("%s: gone = %t, want %t (%v)", tc.stderr, !tc.gone, tc.gone, err)
		}
	}
}

func TestPostIssueCommentCreatesOrEdits(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if strings.Contains(strings.Join(args, " "), "comments/77") {
			return []byte(`{"message":"Not Found"}`), errors.New("gh: Not Found (HTTP 404)")
		}
		return []byte(`{"id":3301,"html_url":"https://github.com/a/b/issues/7#issuecomment-3301","body":"@team ## PRD"}`), nil
	}
	c := Client{Run: run}
	key := task.Key{Repo: "a/b", Number: 7}
	got, err := c.PostIssueComment(context.Background(), key, 0, "@team ## PRD")
	if err != nil || got.ID != 3301 || got.URL != "https://github.com/a/b/issues/7#issuecomment-3301" {
		t.Fatalf("create = %+v, %v", got, err)
	}
	if want := []string{"api", "--method", "POST", "repos/a/b/issues/7/comments", "-f", "body=@team ## PRD"}; !slices.Equal(calls[0], want) {
		t.Errorf("create argv = %q, want %q", calls[0], want)
	}
	if _, err := c.PostIssueComment(context.Background(), key, 3301, "new"); err != nil || !slices.Equal(calls[1][:4], []string{"api", "--method", "PATCH", "repos/a/b/issues/comments/3301"}) {
		t.Errorf("edit argv = %q, %v", calls[1], err)
	}
	if _, err := c.PostIssueComment(context.Background(), key, 77, "x"); !errors.Is(err, app.ErrGone) {
		t.Errorf("editing a deleted comment err = %v", err)
	}
	if got, err := c.GetIssueComment(context.Background(), "a/b", 3301); err != nil || got.Body != "@team ## PRD" {
		t.Errorf("get = %+v, %v", got, err)
	}
}

func TestPullRequestCommentsReadsEveryThread(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, args)
		mu.Unlock()
		switch path := args[1]; {
		case strings.HasSuffix(path, "/issues/912/comments"):
			return os.ReadFile("testdata/pr_issue_comments.json")
		case strings.HasSuffix(path, "/pulls/912/comments"):
			return os.ReadFile("testdata/pr_review_comments.json")
		case strings.HasSuffix(path, "/pulls/912/reviews"):
			return os.ReadFile("testdata/pr_reviews.json")
		}
		return nil, fmt.Errorf("unexpected gh call: %q", args)
	}
	got, err := Client{Run: run}.PullRequestComments(context.Background(), task.Key{Repo: "testorg/example", Number: 912})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range calls {
		if !slices.Contains(args, "--paginate") || !slices.Contains(args, "--slurp") {
			t.Errorf("argv %q reads one page only", args)
		}
	}
	// The approval with no body is dropped; it has nothing to answer.
	if len(got) != 5 {
		t.Fatalf("got %d comments, want 5: %+v", len(got), got)
	}
	want := []app.PRComment{
		{Kind: task.IssueComment, ID: 4401, Author: "brymartinez", Body: "Looks good, ship it.",
			URL: "https://github.com/testorg/example/pull/912#issuecomment-4401", UpdatedAt: time.Date(2026, 9, 25, 9, 0, 0, 0, time.UTC)},
		{Kind: task.IssueComment, ID: 4402, Author: "brymartinez", Body: "<!-- foreman:reply -->\nAnswered: the retry is capped.",
			URL: "https://github.com/testorg/example/pull/912#issuecomment-4402", UpdatedAt: time.Date(2026, 9, 25, 9, 10, 0, 0, time.UTC)},
		{Kind: task.ReviewComment, ID: 5501, Author: "brymartinez", Body: "This retries 4xx too.",
			URL: "https://github.com/testorg/example/pull/912#discussion_r5501", UpdatedAt: time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC),
			Path: "internal/retry/retry.go", Line: 42},
		{Kind: task.ReviewComment, ID: 5502, Author: "dependabot[bot]", Body: "Same here.",
			URL: "https://github.com/testorg/example/pull/912#discussion_r5502", UpdatedAt: time.Date(2026, 9, 25, 10, 5, 0, 0, time.UTC),
			Path: "internal/retry/retry.go", Line: 50, InReplyTo: 5501},
		{Kind: task.ReviewSummary, ID: 6601, Author: "brymartinez", Body: "Two things to fix before this goes in.",
			URL: "https://github.com/testorg/example/pull/912#pullrequestreview-6601", UpdatedAt: time.Date(2026, 9, 25, 10, 10, 0, 0, time.UTC)},
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("comment %d =\n %+v\nwant %+v", i, got[i], w)
		}
	}
}

func TestPullRequestCommentsReportsAFailedThread(t *testing.T) {
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if strings.HasSuffix(args[1], "/reviews") {
			return nil, errors.New("gh: Server Error (HTTP 500)")
		}
		return []byte("[[]]"), nil
	}
	if _, err := (Client{Run: run}).PullRequestComments(context.Background(), task.Key{Repo: "a/b", Number: 1}); err == nil {
		t.Fatal("a failed thread must not look like an empty conversation")
	}
}

func TestSearchParsesCreatedAt(t *testing.T) {
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if !slices.Contains(args, "--assignee=@me") {
			return []byte("[]"), nil
		}
		if !slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--json=") && strings.Contains(a, "createdAt") }) {
			t.Errorf("search does not request createdAt: %q", args)
		}
		return []byte(`[{"number":7,"title":"t","url":"u","state":"OPEN","createdAt":"2026-09-01T08:00:00Z","updatedAt":"2026-09-24T10:00:00Z","repository":{"nameWithOwner":"a/b"}}]`), nil
	}
	search, err := Client{Run: run}.InboxItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	if len(search.Items) != 1 || !search.Items[0].CreatedAt.Equal(want) {
		t.Fatalf("items = %+v, want created at %s", search.Items, want)
	}
}

func TestGetItemParsesCreatedAt(t *testing.T) {
	run := func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"number":7,"title":"t","html_url":"u","state":"open","created_at":"2026-09-01T08:00:00Z","updated_at":"2026-09-24T10:00:00Z"}`), nil
	}
	item, err := Client{Run: run}.GetItem(context.Background(), task.Key{Repo: "a/b", Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC); !item.CreatedAt.Equal(want) {
		t.Fatalf("created at = %s, want %s", item.CreatedAt, want)
	}
}

func TestIssueCommentsReadsEveryPage(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if len(args) > 1 && args[1] == "repos/testorg/example/issues/912/comments" {
			return os.ReadFile("testdata/pr_issue_comments.json")
		}
		return nil, fmt.Errorf("unexpected gh call: %q", args)
	}
	got, err := Client{Run: run}.IssueComments(context.Background(), task.Key{Repo: "testorg/example", Number: 912})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || !slices.Contains(calls[0], "--paginate") || !slices.Contains(calls[0], "--slurp") {
		t.Errorf("argv = %q", calls)
	}
	if len(got) != 2 || got[0].ID != 4401 || got[0].Body != "Looks good, ship it." || got[1].ID != 4402 {
		t.Fatalf("got %+v", got)
	}
}

func TestActiveAccountReadsTheLoginAndID(t *testing.T) {
	var got string
	c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		got = strings.Join(args, " ")
		return []byte(`{"login":"octo-work","id":42}` + "\n"), nil
	}}
	acct, err := c.ActiveAccount(context.Background())
	if err != nil || acct != (app.Account{Login: "octo-work", ID: 42}) {
		t.Fatalf("account = %+v, %v", acct, err)
	}
	if got != "api user --jq {login,id}" {
		t.Errorf("gh call = %q", got)
	}
	if acct.Email() != "42+octo-work@users.noreply.github.com" {
		t.Errorf("email = %q", acct.Email())
	}
}

func TestActiveAccountRejectsAnEmptyLogin(t *testing.T) {
	c := Client{Run: func(context.Context, string, ...string) ([]byte, error) { return []byte(`{"login":"","id":0}`), nil }}
	if _, err := c.ActiveAccount(context.Background()); err == nil {
		t.Error("an empty login must be an error")
	}
}

func TestActiveAccountReportsAGHFailure(t *testing.T) {
	c := Client{Run: func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("not logged in") }}
	if _, err := c.ActiveAccount(context.Background()); err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Errorf("err = %v", err)
	}
}

func TestPullRequestsForBranchListsEveryStateFromThisRepository(t *testing.T) {
	var asked string
	c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		asked = strings.Join(args, " ")
		return []byte(`[
			{"number":5,"state":"MERGED","headRefName":"feat/3-x"},
			{"number":6,"state":"OPEN","headRefName":"feat/3-x","isCrossRepository":true},
			{"number":7,"state":"CLOSED","headRefName":"feat/3-x"},
			{"number":8,"state":"OPEN","headRefName":"feat/3-x-other"}
		]`), nil
	}}
	prs, err := c.PullRequestsForBranch(context.Background(), "a/b", "feat/3-x")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(asked, "--state all") || !strings.Contains(asked, "--head feat/3-x") {
		t.Errorf("gh call %q does not list every state of the branch", asked)
	}
	if len(prs) != 2 || prs[0].Key.Number != 5 || prs[0].State != "merged" || prs[1].Key.Number != 7 {
		t.Fatalf("prs = %+v", prs)
	}
}

func TestPullRequestsForBranchReturnsTheGhError(t *testing.T) {
	c := Client{Run: func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("HTTP 502") }}
	if _, err := c.PullRequestsForBranch(context.Background(), "a/b", "feat/3-x"); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %v", err)
	}
}

func TestPullRequestsForBranchRefusesAListThatHitsTheLimit(t *testing.T) {
	c := Client{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		limit := 0
		for i, a := range args {
			if a == "--limit" {
				fmt.Sscan(args[i+1], &limit)
			}
		}
		prs := make([]string, limit)
		for i := range prs {
			prs[i] = fmt.Sprintf(`{"number":%d,"state":"CLOSED","headRefName":"feat/3-x","isCrossRepository":true}`, i+1)
		}
		return []byte("[" + strings.Join(prs, ",") + "]"), nil
	}}
	if _, err := c.PullRequestsForBranch(context.Background(), "a/b", "feat/3-x"); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("err = %v; a full page may hide another PR on the branch", err)
	}
}

func TestResolveReadsTheNameGitHubSpellsWithoutACheckout(t *testing.T) {
	var got string
	c := Client{Run: func(_ context.Context, dir string, args ...string) ([]byte, error) {
		got = dir + "|" + strings.Join(args, " ")
		return []byte(`{"nameWithOwner":"testorg/example","defaultBranchRef":{"name":"main"}}`), nil
	}}
	info, err := c.Resolve(context.Background(), "TestOrg/Example")
	if err != nil || info.Repo != "testorg/example" || info.DefaultBranch != "main" {
		t.Fatalf("info = %+v, %v", info, err)
	}
	if want := "|repo view TestOrg/Example --json nameWithOwner,defaultBranchRef"; got != want {
		t.Fatalf("gh call = %q, want %q", got, want)
	}
}
