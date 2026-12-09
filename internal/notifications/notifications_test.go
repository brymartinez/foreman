package notifications

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/task"
)

type post struct {
	Content         string `json:"content"`
	AllowedMentions struct {
		Parse []string `json:"parse"`
	} `json:"allowed_mentions"`
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

const webhookURL = "https://discord.example/api/webhooks/1/secret-token"

func discord(t *testing.T, transport transportFunc) Discord {
	t.Helper()
	return Discord{
		WebhookURL: webhookURL,
		LogPath:    filepath.Join(t.TempDir(), "logs", "notifications.log"),
		Client:     &http.Client{Transport: transport},
		Now:        func() time.Time { return time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC) },
	}
}

// webhook records each request's JSON and returns the given status.
func webhook(t *testing.T, status int) (Discord, *[]post) {
	t.Helper()
	var posts []post
	d := discord(t, func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		raw, err := io.ReadAll(req.Body)
		var p post
		if err != nil || req.Method != http.MethodPost || req.URL.String() != webhookURL ||
			req.Header.Get("Content-Type") != "application/json" || json.Unmarshal(raw, &p) != nil {
			t.Errorf("unexpected webhook request with method %s and body %q", req.Method, raw)
		}
		posts = append(posts, p)
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})
	return d, &posts
}

var key = task.Key{Repo: "acme/widgets", Number: 42}

func TestDiscordPostsStateRepoAndLink(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	if err := d.Notify(app.Alert{State: task.ReadyForHuman, Key: key, URL: "https://github.com/acme/widgets/pull/7"}); err != nil {
		t.Fatal(err)
	}
	want := "**Ready for human review** · acme/widgets#42 (READY_FOR_HUMAN)\nhttps://github.com/acme/widgets/pull/7"
	if len(*posts) != 1 || (*posts)[0].Content != want {
		t.Errorf("posts = %+v, want one with %q", *posts, want)
	}
	if _, err := os.Stat(d.LogPath); err == nil {
		t.Error("a delivered alert wrote the error log")
	}
}

func TestDiscordOmitsLinkWhenNone(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	if err := d.Notify(app.Alert{State: task.Failed, Cancelled: true, Key: key}); err != nil {
		t.Fatal(err)
	}
	want := "**Run cancelled** · acme/widgets#42 (FAILED)\nOpen the task in Foreman for details and the local run log."
	if len(*posts) != 1 || (*posts)[0].Content != want {
		t.Errorf("posts = %+v, want one with %q", *posts, want)
	}
}

func TestDiscordDisablesMentions(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	if err := d.Notify(app.Alert{State: task.NeedsDecision, Key: key}); err != nil {
		t.Fatal(err)
	}
	if len(*posts) != 1 || (*posts)[0].AllowedMentions.Parse == nil || len((*posts)[0].AllowedMentions.Parse) != 0 {
		t.Errorf("posts = %+v, want allowed_mentions.parse = []", *posts)
	}
}

func TestDiscordPostsQuotaRetryTime(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	if err := d.Notify(app.Alert{
		State: task.Paused, Key: key, PreviousState: task.AdversarialReviewing,
		FailureReason: task.FailureQuota, RetryAt: time.Unix(1_800_000_000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	want := "**Paused for provider quota** · acme/widgets#42 (PAUSED)\n" +
		"Phase: Adversarial review\nReason: The agent provider's usage limit was reached.\n" +
		"Eligible to retry <t:1800000000:R> (<t:1800000000:f>)."
	if len(*posts) != 1 || (*posts)[0].Content != want {
		t.Errorf("posts = %+v, want one with %q", *posts, want)
	}
}

func TestDiscordPostsDecisionActionAndCount(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	const decision = "Choose whether to keep or revise the plan."
	if err := d.Notify(app.Alert{State: task.NeedsDecision, Key: key, Decision: decision, PendingCount: 2}); err != nil {
		t.Fatal(err)
	}
	want := "**Needs your decision** · acme/widgets#42 (NEEDS_DECISION)\n" + decision + "\n2 questions awaiting answers."
	if len(*posts) != 1 || (*posts)[0].Content != want {
		t.Errorf("posts = %+v, want one with %q", *posts, want)
	}
}

func TestDiscordNon2xxIsLoggedWithoutURL(t *testing.T) {
	d, _ := webhook(t, http.StatusInternalServerError)
	err := d.Notify(app.Alert{State: task.Reviewed, Key: key})
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("err = %v, want an error without the URL", err)
	}
	logged, _ := os.ReadFile(d.LogPath)
	want := "2026-10-03T09:00:00Z acme/widgets#42 PR feedback to answer: Discord returned 500 Internal Server Error\n"
	if string(logged) != want {
		t.Errorf("log = %q, want %q", logged, want)
	}
}

func TestDiscordNetworkErrorIsLoggedWithoutURL(t *testing.T) {
	d := discord(t, func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("connection failed for " + req.URL.String())
	})
	err := d.Notify(app.Alert{State: task.Failed, Key: key})
	if err == nil || strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), webhookURL) {
		t.Fatalf("err = %v, want an error without the URL", err)
	}
	logged, _ := os.ReadFile(d.LogPath)
	if !strings.HasPrefix(string(logged), "2026-10-03T09:00:00Z acme/widgets#42 Run failed: ") ||
		strings.Contains(string(logged), "secret-token") || strings.Contains(string(logged), webhookURL) {
		t.Errorf("log = %q, want the failure without the URL", logged)
	}
}

func TestDiscordStatusReasonIsNotLogged(t *testing.T) {
	d := discord(t, func(req *http.Request) (*http.Response, error) {
		// The server can echo the request URL in its own reason phrase.
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 bad gateway for " + req.URL.String(),
			Body:       http.NoBody,
		}, nil
	})
	err := d.Notify(app.Alert{State: task.Failed, Key: key})
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("err = %v, want an error without the URL", err)
	}
	logged, _ := os.ReadFile(d.LogPath)
	want := "2026-10-03T09:00:00Z acme/widgets#42 Run failed: Discord returned 502 Bad Gateway\n"
	if string(logged) != want {
		t.Errorf("log = %q, want %q", logged, want)
	}
}

func TestDiscordPostsFailureDetails(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	const link = "https://github.com/acme/widgets/issues/42"
	if err := d.Notify(app.Alert{
		State: task.Failed, Key: key, URL: link,
		PreviousState: task.Implementing, FailureReason: task.FailureRunnerExit,
	}); err != nil {
		t.Fatal(err)
	}
	want := "**Run failed** · acme/widgets#42 (FAILED)\n" + link +
		"\nPhase: Implementation\nReason: The runner exited before recording an outcome." +
		"\nOpen the task in Foreman for details and the local run log."
	if len(*posts) != 1 || (*posts)[0].Content != want {
		t.Fatalf("posts = %+v, want one with %q", *posts, want)
	}
	if parse := (*posts)[0].AllowedMentions.Parse; parse == nil || len(parse) != 0 {
		t.Errorf("allowed_mentions.parse = %v, want an empty array", parse)
	}
}

func TestDiscordOmitsUnknownFailureDetails(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	if err := d.Notify(app.Alert{
		State: task.Failed, Key: key,
		PreviousState: task.NeedsDecision, FailureReason: "synthetic-secret /private/agent.log",
	}); err != nil {
		t.Fatal(err)
	}
	want := "**Run failed** · acme/widgets#42 (FAILED)\nOpen the task in Foreman for details and the local run log."
	if len(*posts) != 1 || (*posts)[0].Content != want {
		t.Errorf("posts = %+v, want one with %q", *posts, want)
	}
}

func TestDiscordPostsTimeoutReason(t *testing.T) {
	d, posts := webhook(t, http.StatusNoContent)
	if err := d.Notify(app.Alert{
		State: task.Failed, Key: key,
		PreviousState: task.Planning, FailureReason: task.FailureTimeout,
	}); err != nil {
		t.Fatal(err)
	}
	want := "**Run failed** · acme/widgets#42 (FAILED)\n" +
		"Phase: Planning\nReason: The agent turn timed out.\n" +
		"Open the task in Foreman for details and the local run log."
	if len(*posts) != 1 || (*posts)[0].Content != want {
		t.Fatalf("posts = %+v, want one with %q", *posts, want)
	}
}
