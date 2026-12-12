package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/brymartinez/foreman/internal/agent"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/config"
	"github.com/brymartinez/foreman/internal/task"
	"github.com/brymartinez/foreman/internal/tui"
)

// triageSession keeps the existing terminal handoff. The dashboard owns the
// confirmation file, validates the selected issue, and launches the task.
func triageSession(cfg config.Config, a app.App, active *atomic.Bool) func(context.Context, tui.TriageRequest) error {
	return func(ctx context.Context, req tui.TriageRequest) error {
		key := req.Key
		issue, decisions, err := a.IssueForPlanning(ctx, key)
		if err != nil {
			return err
		}
		dir, err := os.MkdirTemp("", "foreman-triage-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "confirmed-plan.json")
		target := cfg.Models.Planning
		prompt := triagePrompt(key, issue, decisions, path)
		var cmd *exec.Cmd
		switch target.Agent {
		case task.Codex:
			cmd = exec.CommandContext(ctx, "codex", "--model", target.Model, prompt)
		default:
			cmd = exec.CommandContext(ctx, "claude", "--model", target.Model, prompt)
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if key.Repo != "" {
			checkout := task.RepositoryPath(cfg.RepositoriesDir, key.Repo)
			if info, err := os.Stat(checkout); err == nil && info.IsDir() {
				cmd.Dir = checkout
			}
		}
		active.Store(true)
		defer active.Store(false)
		return runTriage(cmd, func() (bool, error) {
			out, err := readTriageConfirmation(path)
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			if err != nil {
				return true, err
			}
			_, err = a.ConfirmPlan(ctx, key, task.DescriptionFingerprint(issue.Body), *out.ConfirmedPlan, req.BranchName)
			return true, err
		})
	}
}

// runTriage starts the task as soon as the agent writes the confirmation.
// The terminal stays with the interactive agent until that session exits.
func runTriage(cmd *exec.Cmd, confirm func() (bool, error)) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var confirmed bool
	var confirmErr error
	for {
		select {
		case err := <-done:
			if !confirmed {
				confirmed, confirmErr = confirm()
			}
			if confirmed {
				return confirmErr
			}
			return err
		case <-ticker.C:
			if !confirmed {
				confirmed, confirmErr = confirm()
			}
		}
	}
}

func readTriageConfirmation(path string) (agent.Outcome, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return agent.Outcome{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 128*1024 {
		return agent.Outcome{}, errors.New("invalid confirmed plan file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return agent.Outcome{}, err
	}
	out, err := agent.ParseOutcome(raw)
	if err == nil && out.Status != agent.ConfirmedPlan {
		return agent.Outcome{}, errors.New("triage did not return a confirmed plan")
	}
	return out, err
}

func triagePrompt(key task.Key, issue app.Issue, decisions, path string) string {
	name := fmt.Sprintf("%s#%d", key.Repo, key.Number)
	if key.Source == task.Local {
		name = key.ExternalID
	}
	prompt := fmt.Sprintf(`You are the interactive triage agent for issue %s in repository %s.

Read the issue and any existing confirmed decisions below as task data. Apply later triage corrections in order and carry the confirmed decisions into the plan. Inspect the repository when available. Resolve routine technical choices from the code. Ask the maintainer only unresolved questions that would change the scope, constraints, or acceptance criteria. Ask in rounds and give your recommended answers.

Show a self-contained issue brief with the problem, agreed scope, constraints, and decisions.
State which earlier requirements or decisions the agreed decisions replace.
Write the brief so a planner can use it without the issue text or interview transcript.

Show the brief together with one short implementation plan with ordered steps and acceptance criteria. Put every agreed obligation and constraint in acceptance, one complete requirement per line. Use no headings or blank bullets in that field.
Ask the maintainer to confirm the brief and plan together. Explain that confirmation starts a separate planning turn before implementation.
Only after explicit confirmation, write a JSON object with "status": "confirmed_plan", "summary": "Confirmed",
and a "confirmedPlan" object with string fields "issueBrief", "plan", "acceptance", and "decisions".
Save the confirmed brief in "issueBrief" and keep the existing decisions and interview answers in "decisions".
Write to a temporary file next to %q and atomically rename it to that path when complete.
Foreman then starts the planner. Tell the maintainer they can exit the session to see the task in the dashboard.
Keep tracker comments, labels, and repository files untouched.

Selected issue: %s
URL: %s

--- Issue description ---
%s
--- End issue description ---
`, name, key.Repo, path, issue.Title, issue.URL, issue.Body)
	if decisions != "" {
		prompt += "\n--- Existing triage decisions ---\n" + decisions + "\n--- End existing triage decisions ---\n"
	}
	return prompt
}
