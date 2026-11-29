package subprocess

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func shortWait(t *testing.T) {
	t.Helper()
	was := WaitDelay
	WaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { WaitDelay = was })
}

func TestAChildHoldingTheOutputDoesNotOutlastTheDeadline(t *testing.T) {
	shortWait(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	cmd := Command(ctx, "sh", "-c", "sleep 30 & wait")
	cmd.Stdout = &out
	start := time.Now()
	if err := Run(cmd); err == nil {
		t.Fatal("a cancelled command succeeded")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("returned after %s", took)
	}
}

func TestACommandThatLeavesAChildBehindSucceeds(t *testing.T) {
	shortWait(t)
	var out bytes.Buffer
	cmd := Command(context.Background(), "sh", "-c", "echo done; sleep 30 &")
	cmd.Stdout = &out
	start := time.Now()
	if err := Run(cmd); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 10*time.Second || strings.TrimSpace(out.String()) != "done" {
		t.Fatalf("returned %q after %s", out.String(), took)
	}
}

func TestCancellingLetsACommandCleanUp(t *testing.T) {
	cleaned := filepath.Join(t.TempDir(), "cleaned")
	ready := cleaned + ".ready"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	cmd := Command(ctx, "sh", "-c", `trap 'touch "$1"; exit 1' TERM; touch "$2"; while :; do sleep 0.05; done`, "sh", cleaned, ready)
	if err := Run(cmd); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatalf("the command was not told to stop before it was killed: %v", err)
	}
}
