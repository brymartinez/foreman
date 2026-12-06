# Quota pause implementation log

## Before the change

Foreman called `quota-axi` before routing and before agent turns. The result
could prevent delegation or send an in-progress task to `FAILED`. The external
check ran separately from the Claude or Codex call that actually needed quota.

## What changed

- Removed the external quota adapter, preflight checks, and installation
  guidance. The Claude and Codex adapters now read usage-limit rejections from
  their own CLI output.
- Added a persisted `PAUSED` state with the prior stage and next retry time.
  The saved action, session, worktree, and pending review or conflict repair
  carry across the pause. Task history records the wait as paused time.
- The inbox and status refreshes retry due tasks through the normal runner
  launch claim. A paused task releases its slot and reserves a slot when it
  resumes. A task with a closed PR follows the existing PR lifecycle.
- Foreman uses the provider's future reset time when it can read one. A missing,
  unrecognized, or elapsed reset time gets a 30-minute retry delay. A provider
  that still rejects the retry leaves the task paused again.

## Verification

- `go test ./...` passed. Tests cover CLI quota errors, the saved pause,
  resumption with the same session, a pending adversarial review, conflict
  repair, and retry eligibility.
- `go vet ./...`, `go run ./cmd/foreman version`, and
  `bash -n scripts/e2e.sh` passed.
- The standalone E2E scenario now emits a Codex quota error and checks for a
  saved pause. Verification did not exercise the standalone scenario or exhaust
  a live provider's quota.

The adapter fixtures follow these CLI reports. [Claude Code usage limit event](https://github.com/anthropics/claude-code/issues/57096) and [Codex CLI reset message](https://github.com/openai/codex/issues/43892).
