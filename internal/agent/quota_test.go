package agent

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

func TestClaudeReviewReportsQuotaResetFromStream(t *testing.T) {
	exec := func(_ context.Context, c Command) error {
		io.WriteString(c.Stdout, `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796565600}}`+"\n")
		io.WriteString(c.Stdout, `{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0}`+"\n")
		return errors.New("exit status 1")
	}
	_, err := (Claude{Exec: exec}).Review(context.Background(), StartInput{})
	var quota *QuotaError
	if !errors.As(err, &quota) || quota.Agent != task.Claude || quota.ResetAt.Unix() != 1796565600 {
		t.Fatalf("Claude review returned %v, want the provider reset time", err)
	}
}

func TestCodexReportsQuotaEvenWithoutStartingAThread(t *testing.T) {
	exec := func(_ context.Context, c Command) error {
		io.WriteString(c.Stdout, `{"type":"error","message":"You’ve hit your usage limit. Visit the usage page or try again at Dec 6th, 2026 8:16 PM."}`+"\n")
		io.WriteString(c.Stdout, `{"type":"turn.failed","error":{"message":"Usage limit reached."}}`+"\n")
		return errors.New("exit status 1")
	}
	turn, err := (Codex{Exec: exec}).Start(context.Background(), StartInput{}, func(task.Session) {
		t.Error("Codex did not emit a thread ID")
	})
	var quota *QuotaError
	want := time.Date(2026, 12, 6, 20, 16, 0, 0, time.Local)
	if !errors.As(err, &quota) || quota.Agent != task.Codex || !quota.ResetAt.Equal(want) || turn.Session.ID != "" {
		t.Fatalf("Codex returned %v, session %v, want retry at %s with no session", err, turn.Session, want)
	}
}

func TestCodexTransientRateLimitIsNotQuotaExhaustion(t *testing.T) {
	exec := func(_ context.Context, c Command) error {
		io.WriteString(c.Stdout, `{"type":"thread.started","thread_id":"thread-1"}`+"\n")
		io.WriteString(c.Stdout, `{"type":"turn.failed","error":{"message":"429: rate limit reached for requests per minute"}}`+"\n")
		return errors.New("exit status 1")
	}
	_, err := (Codex{Exec: exec}).Start(context.Background(), StartInput{}, func(task.Session) {})
	var quota *QuotaError
	if err == nil || errors.As(err, &quota) || !strings.Contains(err.Error(), "requests per minute") {
		t.Fatalf("Codex returned %v, want an ordinary turn failure", err)
	}
}
