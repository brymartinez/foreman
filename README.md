# foreman

A local CLI that hands GitHub issues, and local issues saved in Foreman, to Claude Code or Codex. It gives the
PR back to you once it is ready for your review.

```
foreman  →  pick issue #825 in the inbox, choose Claude
        ↓
  Claude plans and implements in its own worktree, pushes, and opens the PR
        ↓
  planning, implementation, self-review, and adversarial review use configured model targets
        ↓
  foreman reads the PR's CI checks on GitHub
        ↓
foreman  →  READY_FOR_HUMAN in delegated work
```

You review and merge. Foreman never merges, and it doesn't run as a background service.
Nothing happens while the dashboard is closed except the per-task runner that works on
an issue you started.

## Requirements

- Go 1.27 or newer, to build.
- [`gh`](https://cli.github.com), authenticated (`gh auth status`).
- [Claude Code](https://docs.claude.com/en/docs/claude-code) (`claude`) and/or
  [Codex](https://github.com/openai/codex) (`codex`), both logged in. Each agent reviews
  the other's work, so install both for the review loop.
- Optional: [`quota-axi`](https://github.com/kunchenguid/quota-axi) on `PATH`, so
  Foreman can avoid providers that have run out of quota.

## Install

Download the archive for your platform from
[GitHub Releases](https://github.com/brymartinez/foreman/releases), for example:

```bash
gh release download --repo brymartinez/foreman --pattern '*darwin_arm64.tar.gz'
tar -xzf foreman_*_darwin_arm64.tar.gz
mv foreman_*_darwin_arm64/foreman ~/.local/bin/
mkdir -p ~/.config/foreman/stages
if [ ! -e ~/.config/foreman/config.yaml ]; then
  install -m 600 foreman_*_darwin_arm64/config.yaml ~/.config/foreman/config.yaml
fi
cp -n foreman_*_darwin_arm64/stages/*.md ~/.config/foreman/stages/
```

The binaries are not notarized. If you downloaded the archive in a browser, macOS may
block the binary; run `xattr -d com.apple.quarantine ~/.local/bin/foreman` to allow it.

To build from source instead, clone the repository and run:

```bash
make setup
```

`make setup` builds foreman, installs it to `~/.local/bin`, copies the shipping
`defaults/config.yaml` into `~/.config/foreman/config.yaml`, copies the default stage
instructions from `defaults/stages/` into `~/.config/foreman/stages/`, and copies the
starter `defaults/routing.yaml` to `~/.config/foreman/routing.yaml` for older
installations. New tasks use the stage models in `config.yaml`. It never
overwrites a config, stage, or routing file you already have. When a stage file differs
from the current default, it prints `differs <path>` and the `cp` command that replaces
it. `make install` and `make config` run the
steps separately; set `BIN_DIR` or `CONFIG_DIR` to change where they go.

## Usage

Foreman is a dashboard. Everything you do with a task happens there.

```bash
foreman                         # dashboard for default_source (GitHub unless set)
foreman -a                      # auto mode on for this launch
foreman --no-auto               # auto mode off for this launch
foreman -s github               # show GitHub issues and delegated tasks
foreman --source local          # show local issues and delegated tasks
foreman -s all                  # show GitHub and local issues
foreman --mentions              # show mention-only items for this launch
foreman -c                      # edit config in $VISUAL, $EDITOR, or vi
foreman issue add --title "Fix cache" --url <link> --triage-file triage.md   # save a local issue
foreman issue list | show L-0000002A | triage L-0000002A --file triage.md
foreman issue export [L-0000002A] [--learnings] -o work.yaml
foreman issue import work.yaml [--dry-run] [--on-conflict fail|skip|replace]
foreman export markdown ~/vault/foreman       # one-way copy of tasks for Obsidian
foreman knowledge export owner/repo -o knowledge.md
foreman knowledge ingest knowledge.md --dry-run
foreman knowledge review owner/repo
foreman knowledge approve owner/repo --digest <shared-sha256> --host-digest <host-sha256>
foreman --help
foreman --version
```

Dashboard launch flags override a setting for one launch and save nothing:

| Launch override | Effect |
|---|---|
| `-s`, `--source github\|local\|all` | Select the issue source for INBOX, DELEGATED WORK, and auto mode's starts. `all` selects both. Overrides `default_source`. |
| `-a`, `--auto` | Turn auto mode on. Overrides the choice saved with `a`. |
| `--no-auto` | Turn auto mode off. Overrides the choice saved with `a`. |
| `--mentions` | Show items found only because they mention you. Overrides `mentions`. |
| `--no-mentions` | Hide those items. Overrides `mentions`. |

Conflicting flags, such as `--mentions --no-mentions` or `-s github -s all`, are a
usage error. The other flags are inputs to one command:

| Command | Flags |
|---|---|
| `foreman -c` | Open the config editor. Use it alone, without launch overrides. |
| `foreman knowledge export owner/repo` | `-o`, `--output FILE` |
| `foreman knowledge ingest FILE` | `--repo owner/repo`, `--rebind`, `--dry-run` |
| `foreman -h`, `--help` | Print command help. |
| `foreman --version` | Print the version. |

Precedence for the dashboard's source and mentions is the launch flag, then
`default_source` or `mentions` in `config.yaml`, then the built-in default
(`github`, and mention-only items shown). Auto mode has no config key: the launch
flag wins, then the choice saved by pressing `a`, and with no saved choice auto mode
is off. Every other setting lives in `config.yaml` and has no
launch flag.

`-c` opens the config even if it cannot load. A missing or empty config is filled
with defaults before the editor opens. Foreman checks it again when the editor exits.

`knowledge export owner/repo` writes to stdout unless you pass `-o FILE` or
`--output FILE`. `knowledge ingest FILE` accepts `--dry-run` and `--repo owner/repo`. Use `--rebind` with `--repo` to import an export under a
different repository. See [Moving knowledge between machines](#moving-knowledge-between-machines).

## Dashboard

Run `foreman` with no arguments to open a live view. This example shows the log after
pressing Enter on a delegated task:

```
foreman · 2 delegated · 3 in the inbox · auto on 1/3 · refreshed 10:01:22
▸ INBOX                           │ DELEGATED WORK
> midsoln/foreman#1  Be interactive │ testorg/example#340   Codex   READY_FOR_HUMAN
    assigned to you                │   Cache fleet lookups
                                   │   PR #912 · reviewer: Claude · CI ✓ · review ✓
  testorg/example#351  Retry 5xx  │
    mentions you                   │ > midsoln/foreman#2      Claude  IMPLEMENTING
────────────────────────────────────────────────────────────────────────────────
LOG · midsoln/foreman#2 · ~/.local/share/foreman/logs/2.log
2026-09-29T10:01:04Z claude Bash go test ./internal/tui
j/k task · u/d log page · ctrl-u/d half page · g/G ends · s show/log · R raw · esc close · ? help
```

The left pane holds issues you can delegate, and the right pane holds delegated work.
Press `←`/`→`, `h`/`l`, or `tab` to switch between them. In DELEGATED WORK, use `j`/`k`
to pick a task and Enter to open its log below the lists. Escape closes the log. With
the log open, `u`/`d` and `g`/`G` scroll it while `j`/`k` still select tasks. The log
opens at its tail. Scrolling past the oldest loaded line reads older lines from the log
file, and `g` reads back to its first line. Press `R` to switch between cleaned lines
and the raw agent JSONL; the log returns to its tail and the heading says `raw`. Press
`s`, with a log open, to swap it for everything recorded for the task: its state,
branch, worktree, PR, planning comments, CI, usage, and last outcome, scrolled with the
same keys. Press `s` again to return to the log. Press `c` from either list to cancel
the highlighted delegated task, after confirmation. Press `?` for the keys and the
foreman version; any key closes it.

Row text is drawn in your terminal's own foreground, so it reads on a light theme and a
dark one alike. Color is kept for the headings, the dividers, the message line, and each
task's state. The selected row is drawn in reverse video with no color inside it.

| Key | What it does |
|---|---|
| `tab`, `←` `→`, `h` `l` | switch between inbox and delegated work |
| `↑` `↓`, `k` `j` | move the focused list cursor |
| `enter` on an issue | delegate it with the configured stage models, type an optional context file, then review and edit the proposed branch. A `FAILED` issue starts again on its stored branch |
| `↑` `↓`, `pgup` `pgdn` in the branch prompt | scroll the proposal rationale; the branch field stays visible |
| `←` `→`, `home` `end`, `backspace` `delete` in the branch prompt | move the branch cursor or remove a character; typing inserts at the cursor |
| `enter` on a task | open its log below, or the waiting question on a `NEEDS_DECISION` task |
| `c` | cancel the highlighted delegated task, after a `y`/`n` confirm |
| `x` on a `FAILED` task | confirm a reset of its local run, then offer the issue for a manual start |
| `a` | turn auto mode on or off; the choice is kept for the next launch |
| `r` | refresh the selected issue sources now |
| `p` | open merged and closed PR history; Enter or Tab focuses its log, and Esc returns |
| `space` with a log open | pause or resume log redraws; any navigation key resumes |
| `u` `d` with a log open | scroll up or down one page |
| `ctrl+u` `ctrl+d` with a log open | scroll up or down half a page |
| `g` `G` with a log open | jump to the log's first line or follow the tail |
| `R` with a log open | switch between cleaned and raw log lines |
| `s` with a log open | switch between the log and everything recorded for the task |
| `pgup` `pgdn`, `end` | optional log scroll keys for keyboards that have them |
| `esc` | close the log or abandon a prompt |
| `?` | show the keys and the version |
| `q`, `ctrl+c` | quit; while it finishes a command, ctrl+c stops that command |

The branch prompt shows why Foreman proposed the name or needs a manual choice.
Its heading marks proposals that need your choice. The line range shows where you are
when the rationale is longer than the screen. The branch field scrolls horizontally
around the cursor for long names. Press Enter to start with the edited name, or Escape
to cancel.

The dashboard reads delegated work from the host database every second. The selected
issue sources refresh every `refresh` seconds, 60 by default,
and when you press `r`. A refresh runs the searches, the readiness gate, and the DONE cleanup. The
dashboard refreshes only while it is open and starts no background process.

The dashboard needs a terminal at least
60 by 12; below that it says so. When stdin or stdout is not a terminal, `foreman`
prints the usage text and exits 0, so pipes and scripts are unaffected.

Enter on a `NEEDS_DECISION` task shows its oldest unanswered question below the lists:
the issue, context, options, recommendation, and impact. Type an option label or your
own answer and press Enter; an empty Enter takes the recommended option. With several
questions waiting, the
next one follows, and after the last the agent resumes and the pane shows its log.
`↑` `↓` and `pgup` `pgdn` scroll a long question. Every other key is answer text. Esc
closes the prompt; answers already recorded are kept, and Enter asks the next one. A
task whose log is open switches to its question on its own when it needs a decision.

Auto mode is off until you turn it on with `a` or `-a`. While it is on, it starts open issues
assigned to you that foreman has never delegated, from the selected source, oldest first, with the
configured implementation provider and no context file. It looks after the first refresh, after each successful refresh, and
when a run ends. Auto mode only starts triaged issues. Mentions, FAILED
tasks, and previously REVIEWED tasks never start on their own. At most `auto.max_concurrent`
runs are active at once, and
runs you start by hand count toward that limit. Issues in one repository start one
at a time, because they share its checkout. You can still start an issue by hand
when the limit is full. The header shows `auto on 1/3` (active runs and the limit) or
`auto off`.

Auto mode uses the configured implementation provider. Foreman stores all three stage
targets on the task before planning begins. Quota can pause a role, but cannot switch
it to another provider or model.

Press `a` to turn auto mode off or on. Turning it off leaves running agents alone. The
choice is saved in `~/.local/share/foreman/state.json` and read at the next launch,
unless you launch with `-a` or `--no-auto`. A
start that fails is shown on the message line and is not retried until you reopen the
dashboard. An issue that lacks detail goes through the usual decision flow.

For GitHub repositories, the inbox searches for open issues assigned to you, open
issues and PRs that mention you, and PRs that request your review. It also lists your
open local issues, which need no credentials or network. INBOX groups
delegatable issues under GITHUB and LOCAL, with
what changed since the last refresh beneath each one. Each search returns up to 1000
results.

Set `mentions: false`, or launch with `--no-mentions`, to leave out the items found only because they mention you, in the
inbox and in the dashboard's INBOX pane. An item that is also assigned to you, or that
requests your review, still appears. The searches keep running either way, so the
changes an item reports stay accurate and the items come back the moment you turn the
setting on. A hidden item stays hidden when it leaves GitHub, so it does not announce
itself on the way out; foreman still stops checking it. It also stays hidden when a
search hits its result limit and foreman has to fetch it by key, because the setting
is applied to the involvement foreman recorded for it.

Missing undelegated items are checked until a successful
refresh with complete searches clears their involvement reasons, then stop being
refetched. Delegated work stays tracked. Missing items are not offered for new
delegation. A failed item lookup warns without aborting the inbox, keeps its stored
state, and retries next time. An undelegated issue that no longer exists or is
inaccessible in its source is dropped and not checked again. Failed PR or CI lookups
are counted as warnings in the header.

Local builds show the commit in `foreman --version` and in the `?` help, for example
`foreman 0.1.0-dev (72a70ce12345-dirty)`. The `dirty` suffix means the build included
uncommitted changes. Builds without Git metadata show `unknown`; release builds
show their stamped version.

INBOX shows repo-qualified identities such as `acme/widgets#825`. When you delegate
one, Foreman clones or reuses its source checkout under `repositories_dir`, then
creates the agent worktree under `worktrees_dir`, so you can run `foreman` from any
directory.

The optional context file is available to routing and remains on the task record. It
is not passed to planning or implementation; put requirements into the issue and
confirmed triage decisions before delegation.

### What a start does

1. For a new task, Foreman proposes a branch from the issue. Manual starts let
   you edit the name. Auto mode waits if the proposal is invalid or reserved by a
   prior PR. Foreman validates the chosen name and fetches the remote base when it
   creates a new branch. A branch named `fix/825-provider-retries` uses
   `<worktrees_dir>/<owner>-<repo>/fix/825-provider-retries`. Each slash in the branch
   name separates directories. Existing tasks keep their stored branch and worktree
   path, including paths from before this convention.
   - A GitHub issue defaults to a name like `fix/825-provider-retries`. Foreman
     takes the type from a title prefix (`fix: …`) or a label (`bug` → `fix`,
     `documentation` → `docs`). It uses `feat` if neither supplies a type.
     The slug is capped at five words and 40 characters.
   - A local issue uses the type, its ID, and the title, as in
     `fix/local-l-0000002a-fix-cache`.
2. It launches a detached runner that logs to `~/.local/share/foreman/logs/`. The
   runner keeps going after you quit the dashboard.
3. The runner has the agent implement the issue, run validation, push, and open a PR
   with `gh pr create`. Foreman then checks with GitHub that the PR exists and targets
   the right branch. When screenshots are requested or the agent captured them, the
   opening agent attaches them in a PR comment after the PR exists, or reports why it
   could not. It uses the repository's documented setup and sample data when taking
   screenshots; Foreman does not create sample data. It leaves the PR description as
   written for review.
4. Each task has a planner, an implementer, and an adversarial reviewer. Self-review
   runs by default. Each reviewer starts a fresh read-only session for each pass.
   Reviewers read the full branch diff on the first pass and the verified fix
   range on follow-ups. They can inspect surrounding code and tests.
   Task requirements, plans, decisions, PR text, validation results, and earlier
   findings stay out of both code review prompts.
   Findings return to the implementer, then directly to the reviewer that raised
   them. The implementer fixes or rejects each self-review finding with evidence;
   adversarial findings require a clean adversarial review. Findings cannot be
   waived because of quota or a fix limit. A missing session or uncertain launch
   pauses the role until it is available or explicitly replaced. Retries resume
   retained planner and implementer sessions. A review retry uses the pinned range
   when it still matches the current revisions. Code changes need review.
   The implementer runs the repository's full documented suite before the first
   review and focused checks for each fix. Before handoff, Foreman needs a full-suite
   result that covers the final commit or maintainer approval for a reproduced baseline failure. If a fix changed behavior or a validation
   input since the last full run, the implementer runs the suite once more, and a fix
   it commits then is reviewed again. A repository with no identifiable full suite is
   handed off with the agent's explanation of what it could not verify.
   Foreman has no `wait_for_pr` flag or config key: the first push and PR happen
   before this review. Fixes found during review are committed and pushed to the
   same PR before the next review pass.
5. On the next GitHub refresh, foreman reads the PR's CI checks on
   GitHub, the same list as at the bottom of the PR page. Once they finish, the task is
   `READY_FOR_HUMAN`.
   - Passing checks show as `✓ CI`. Failing checks are listed as `✗ CI: test`, with
     links.
   - CI belongs to the repo's owners, so foreman never runs or fixes it. You decide
     whether a failure comes from the change or from CI itself.
   - A repo with no checks shows `✓ CI (no checks)`.
   - A merged PR marks the task DONE. A PR closed without merging marks it
     `PR_CLOSED` and stops the run.
6. Every review records the revision it covered. If the PR gets new commits
   before `READY_FOR_HUMAN`, the next refresh sends the change through both
   reviews again. Once the PR is ready, Foreman flags new commits for you.
   If the runner crashes during review, restart the `FAILED` task from the inbox
   to resume at review.

## Planning

Run the standalone `foreman-triage` skill in Claude Code or Codex for an
issue marked **Awaiting triage**, or press `f` on it in the dashboard to open that
session in place; the dashboard returns and refreshes when the session exits.
Once the skill confirms the decisions and applies the `triaged` label in GitHub,
refresh Foreman and start the issue. Foreman reads the confirmed triage comments, or the issue description
if there are no triage comments.

Foreman also accepts existing confirmed Markdown records under `triage_dir`
(default `~/.local/share/foreman/triage`). GitHub records use
`github/<owner>/<repo>/<issue-number>.md`; they are moved into the database on
upgrade, and `foreman issue triage` saves local ones. When a valid local record exists at the first start,
the task uses it as its triage source. To revise it, edit the decisions and
keep the issue marker and heading.

Before changing code, the planner checks the confirmed decisions and writes
**Requirements** and a short **Implementation plan**. The plan gives the agent
ordered changes and references the requirements by ID. Foreman saves both
documents and review findings in the host database.
Use `s` on the task to see its record. Changes to confirmed scope or the
issue description trigger a plan recheck. An implementer that needs to change
the plan returns the affected step to the planner.

Existing runs retain their triage and planning sources. New runs still use the issue as input and open a
PR with a change summary and verification.

## Stage instructions

Each stage of the work has an instruction file that holds the agents' working rules:
how to implement, when to ask, what a review counts as a finding, and how a PR
description reads. Foreman's own prompts keep only what it needs to run the task: the
worktree and branch, the push and `gh pr` commands, `Closes #N`, the read-only
reviewer, the question format, and the JSON response. The stage files add to the
agents' own `CLAUDE.md` and `AGENTS.md`, which the agents keep loading as usual.
Foreman never reads or changes those files.

| Stage | Given to | Global file | Repo file (committed) |
|---|---|---|---|
| `plan` | the planner, for the two planning documents | `~/.config/foreman/stages/plan.md` | `.foreman/plan.md` |
| `implement` | the implementer | `~/.config/foreman/stages/implement.md` | `.foreman/implement.md` |
| `self-review` | the self-reviewer | `~/.config/foreman/stages/self-review.md` | `.foreman/self-review.md` |
| `review` | the adversarial reviewer | `~/.config/foreman/stages/review.md` | `.foreman/review.md` |
| `pr` | the implementer, for the PR description | `~/.config/foreman/stages/pr.md` | `.foreman/pr.md` |

- The five global files are required. The dashboard won't open when one is missing,
  and says which. `make config` installs the defaults from `defaults/stages/`, and the
  release archives carry them in `stages/`. Edit your copies freely.
- Update installed stage files with the copy commands printed by `make config`.
  Review the new `self-review.md` and update customized `.foreman/` stage files to
  assign self-review and adversarial review separately.
- Repo files are optional.
- When both files exist, the agent gets both: global first, then the repo's more
  specific rules.
- Use `.foreman/implement.md` for the repo's validation recipe. Give the relevant
  working directories, focused and full checks, and any local prerequisites.
  The implementer uses documented checks where the recipe leaves a gap.
  Foreman decides when the full suite is due. When every failed full check also fails on the unchanged base and focused checks
  pass, the task can enter local review. After a clean review, Foreman asks whether
  to rerun validation or open the reviewed PR with the failure disclosed.
- If you customized the installed `implement.md`, merge the new running-checks
  guidance from `defaults/stages/implement.md` into your copy. Remove
  test-first and full-suite scheduling text repeated by the generated prompt.
  Keep your repo-specific commands and setup. If you customized `plan.md`, merge
  the instruction to refer to the validation recipe. The installer preserves
  existing stage files.
- The repository's `AGENTS.md` and PR template take precedence over the global
  `pr.md` defaults when they give different title or body rules.
- The checked Requirements and Implementation plan are the implementer's task specification. Answers
  to later blocking questions take precedence over stage instructions.
- Tasks read `.foreman/` from their worktree, so only the version committed on the base
  branch counts.
- A GitHub issue PR body includes `Closes #N`; a local issue PR carries its ID in the title and never its source link or notes.
  A review always ends in foreman's JSON format. Stage targets come from `models` in
  `config.yaml`; no agent chooses a provider or model. Quota checks can pause work but
  cannot skip a review. Automatic learning and diagnostic calls do not run in a task.
  Otherwise the text is passed through as written.

## Cleaning up worktrees

When a refresh finds a task DONE, it removes the task's worktree. When the PR was
merged, it also deletes the local branch. A PR_CLOSED task keeps its worktree and
branch. A FAILED task also keeps them so you can retry the run.

To discard a FAILED run, select it in DELEGATED WORK and press `x`. Foreman shows
the task record it will replace and the runner log, worktree, and local branch it
will remove. Press `y` to confirm. The replacement task record keeps the PR link,
and Foreman offers the
issue for a manual start. The reset does not change GitHub; inspect the branch for
uncommitted work before confirming.

- DONE cleanup keeps a worktree with uncommitted or untracked changes. A later
  refresh removes it once it is tidy. A confirmed reset of a FAILED run removes
  its worktree even when it has such changes.
- A branch whose PR wasn't merged is kept, so a new start can pick the work up again.
- Remote branches are left to GitHub's "Automatically delete head branches" setting.

Turn either behavior off in the config, under `cleanup`.

## When the agent needs a decision

Agents make routine calls themselves. When something needs your judgment, such as a
product choice or conflicting requirements, the agent stops and returns one or more structured
questions. The task becomes `NEEDS_DECISION`, and the agent process ends. Nothing waits in
a terminal.

Foreman posts to a Discord webhook when a task needs a decision, fails, is cancelled,
or becomes ready for review. Each post names the alert, the task
(`owner/repo#N`) and its state, and links the PR, or the issue when there is no PR yet.
Failure and cancellation alerts include the workflow phase when known and point to
the local task details and run log. When Foreman knows the failure reason, the alert
includes a short description. Full outcome summaries stay in Foreman.
Set the webhook URL in `notifications.webhook_url` (see Configuration). The URL is a
secret: keep the config file `chmod 600`. Foreman warns when the URL is missing or the
file is readable by other users, and never prints the URL. Delivery is best effort. A
failed post never changes a task, and Foreman appends the error to `notifications.log`
in the log directory. The dashboard shows the task's state the same either way.

In the dashboard, Enter on the `NEEDS_DECISION` task shows each waiting question in
turn: the issue, context, options, recommendation, and impact if wrong. You can type
an option label, write your own answer, or press Enter to take the recommendation. Esc
leaves the remaining questions waiting. Foreman saves each answer in the task record
and, once all are answered, resumes the current stage's session when one exists.
If the session is unavailable, the replacement gets the checked plan, answered
decisions, and outstanding findings. The answer also appears in the PR description.

Foreman checks provider quota before each role call. Exhaustion pauses the role and
preserves its session and work. Quota never skips a review. Set `skip_self_review: true`
in `config.yaml` to send new tasks directly to adversarial review for their first
review. Adversarial review remains required. A task keeps the setting it started
with, including on restart. Both reviewers inspect the verified fix range
on follow-ups. Each new set of findings starts a fresh correction session with the
checked plan and the findings for that round. If the correction is interrupted or
asks a question, Foreman resumes that session. The change then goes back to the
reviewer that raised the findings. At the fix limit, choose another round or stop.
If you stop, Foreman saves a private Markdown handoff beside the task log and logs
its path. Give the handoff to another agent to continue manually in the saved
worktree.

With `review_before_pr: true`, a new task is reviewed before its PR opens, so
automated reviews that run on new PRs see the finished change. The implementer
commits locally and proposes a PR title and description. Reviewers read the
local diff and fixes stay local. After a clean review, Foreman pushes the reviewed
commit and opens the PR with the reviewed title and description. If the change
needs screenshots, the implementer opens the PR and posts them in a comment.
Foreman checks that the PR matches the review. If the fix limit is reached first,
you choose whether to run another round or stop without a PR. A task keeps the
setting it started with, including when you restart it.

## When you close a PR

Closing a delegated PR without merging it ends the task. On the next GitHub refresh,
foreman stops the agent if one is still running, moves the task to `PR_CLOSED`, and
drops it from DELEGATED WORK. Foreman keeps the task record, worktree, and branch.
Closing the issue as well leaves the task `PR_CLOSED` rather than DONE, so the worktree
is not cleaned up behind you.
The run did not fail, so there is no failure notification.

Reopen the PR and the task comes back on the following refresh. Foreman reads the PR's
CI and uses the review it already has: a clean review of the PR's current head with
finished CI makes the task `READY_FOR_HUMAN`, and with CI still running it waits in
`WAITING_FOR_CI`. A clean review of an earlier head starts a run that reviews the PR again. Without a clean review, the task shows the stage it needs next and
waits for a start.

If the agent does not stop at once, the task is `PR_CLOSED` but keeps its runner, and
every refresh tries again.

## States

| State | Meaning | Your move |
|---|---|---|
| `PLANNING` | The planner writes Requirements and the Implementation plan | Wait, or `c` on the task to stop it |
| `IMPLEMENTING` | The implementer changes the branch: code, review fixes, answers, or a merge | Wait, or `c` on the task to stop it |
| `SELF_REVIEW` | The implementer reviews its own change in a fresh session | Wait, or `c` on the task to stop it |
| `ADVERSARIAL_REVIEW` | The competing agent reviews the change | Wait, or `c` on the task to stop it |
| `OPENING_PR` | Foreman publishes the reviewed commit and verifies its PR | Wait, or `c` on the task to stop it |
| `WAITING_FOR_CI` | The PR passed the adversarial review; foreman waits for CI | Wait |
| `NEEDS_DECISION` | The agent asked a question | Enter on the task to answer |
| `READY_FOR_HUMAN` | Review clean, CI finished (✓ or ✗ shown) | Review and merge the PR |
| `DONE` | PR merged or issue closed | Nothing |
| `FAILED` | The agent failed, the run was cancelled, or the runner died | `s` on the task to see why, then Enter on it in the inbox to retry or `x` on the task to reset its local run |
| `PR_CLOSED` | You closed the PR without merging it | Nothing, or reopen the PR |

## Task records

In SQLite mode, the `database` file in `config.yaml` (default
`<data>/foreman.db`) holds tasks, triage, local issues, and repository knowledge.
The dashboard works directly from that database.

For notes that sync with Foreman, configure the [Obsidian backend](#obsidian).
For a one-way set of Markdown copies, run `foreman export markdown DIR`.

## Learning

Task runs do not evaluate or update repository knowledge. Knowledge export and ingest
remain explicit commands and operate separately from the four task roles.

What it learns is kept per repository under `knowledge_dir`:

```
~/.local/share/foreman/knowledge/<owner>/<repo>/
  knowledge.md            active learnings, for people and prompts
  learnings.yaml          every learning with its status, evidence, and history
  evaluations/<task>.yaml each task's assessment, signals, and proposals
  attempts/<task>.yaml    the last evaluation attempt
  learning.lock           one evaluation per repository at a time
```

A learning becomes active when the developer backs it, through a decision answer or a
PR comment, or when two tasks support it. The evaluator must cite the decision or
comment by id; a claim without a real citation from the task counts as one task's
observation. One task's observation stays a candidate.
The developer's correction retires or rewrites a learning at once; observed work does
so only from a newer task. Learnings are short and generic: foreman drops any with
issue or PR numbers, issue keys such as `ABC-12`, commit hashes, URLs, emails, absolute paths, or secret-shaped
text. Paths inside the repository are kept.

The triage interview can use repository knowledge while researching an issue.
Planning, implementation, correction, and review prompts omit repository knowledge.

In shared-store mode, refresh leaves a new or changed knowledge snapshot in the store
until you approve it on the execution host. The host keeps using its last approved
snapshot. Run `foreman knowledge review owner/repo` to inspect the current host and
shared snapshots and their digests. Run the printed `foreman knowledge approve`
command to approve the exact shared snapshot you reviewed. Approval checks both
digests again while it holds the repository publish and learner locks. If either
snapshot changed, review it again. Refresh never applies an unapproved shared snapshot.
Host-authored publication and the existing SQLite move remain trusted.

Set `learning.enabled: false` to stop new evaluations. Triage can still use what is already learned. To forget a repository's knowledge, delete its directory. To remove
one learning, delete its entry from `learnings.yaml`. Prompts read that file, and the
next evaluation rewrites `knowledge.md`.

### Moving knowledge between machines

`foreman knowledge export owner/repo -o knowledge.md` writes the repository's
knowledge to one Markdown file: the active guidance to read, then a versioned YAML
block with every learning (active, candidate, and retired), its evidence and
history, and every evaluation. Without `-o` it writes to stdout.

`foreman knowledge ingest knowledge.md` stores it under the repository the export
names. `--repo owner/repo` must name the same repository unless you add `--rebind`.
A file that is not a valid export changes nothing.

- If this machine has no knowledge for the repository, the export is restored as it
  is, with no agent call.
- If both machines have learnings, one tool-less agent turn groups equivalent
  learnings, and Foreman combines their evidence. The merge uses `models.planning`.
  A Claude turn is capped at `learning.budget_usd`.
- Ingesting the same export again changes nothing and calls no agent. The same task
  on both machines counts once; a different task under the same issue number keeps
  its own evidence under a renamed id.
- A maintainer's correction beats observed work. When two maintainer corrections
  disagree, the later wins if they were recorded at least a minute apart. Otherwise the ingest
  stops, prints both, and saves nothing.
- `--dry-run` prints the resulting `knowledge.md` without saving.

The ingest replaces `learnings.yaml`, `evaluations/`, and `knowledge.md` together. If
it is interrupted after it commits, the next learner, refresh, export, or ingest
finishes it. An export waits for no one: it fails while an evaluation holds the
repository's lock, so run it again. It does not touch tasks, worktrees, config, `attempts/`, or the lock, and
it fails without saving when an evaluation runs at the same time.

`knowledge.md` is the contract for other tools, such as the `foreman-triage` skill.
It starts with a `# Repository knowledge` heading and a line saying the learnings are
fallible, then has up to three sections, `## Conventions`, `## Repository facts`,
and `## Working practices`, each a list of one-sentence bullets. It holds no ids,
issue or PR numbers, or evidence. A reader should pick the file by the verified target
repository, use the bullets that fit the issue, and not publish the file wholesale.

## Configuration

Foreman reads `~/.config/foreman/config.yaml`, or the file named in
`FOREMAN_CONFIG`. Run `foreman -c` to create or edit your file. Every key is
optional; unset keys keep the built-in defaults below, even when no shipping config
has been installed. A key foreman does not know, such as a misspelling, stops it
with an error that names the key and its line.

The shipped `defaults/config.yaml` is installed by `make setup` only when you have
no config. Its `models` block fixes the provider and model for planning,
implementation, and adversarial review. Self-review uses the implementation target.
Each task saves that resolved policy, so config edits affect new tasks only.

Built-in defaults:

```yaml
triage_dir: ~/.local/share/foreman/triage
tasks_dir: ~/.local/share/foreman/tasks # legacy Markdown task import
worktrees_dir: ~/.local/share/foreman/worktrees
repositories_dir: ~/.local/share/foreman/repositories # source checkouts for delegated work
log_dir: ~/.local/share/foreman/logs
knowledge_dir: ~/.local/share/foreman/knowledge # what foreman learns, per repository
review_rounds: 1                     # complete diff passes per review call
fix_rounds: 3                        # fixes asked by either review before foreman asks you
review_before_pr: false              # open the PR before review; set true to review locally first
skip_self_review: false              # set true to start new tasks with adversarial review
mentions: true                       # show items found only because they mention you
default_source: github               # dashboard issue source: github, local, or all
refresh: 60                          # seconds between dashboard issue-source refreshes
auto:                                # on/off is not here; press a or launch with -a
  max_concurrent: 3                  # active runs, manual ones included
budgets:
  task_tokens: 2000000               # reported input + output across task calls
  planning_tokens: 400000            # planning turns
  call_timeout_seconds: 1800         # cancels one call; 0 disables each limit
  implementer_usd: 3.00              # Claude maximum per implementation turn
  reviewer_usd: 1.00                 # Claude maximum per review call
learning:
  enabled: true                      # evaluate finished tasks; off keeps existing knowledge in prompts
  budget_usd: 0.50                   # Claude maximum per evaluation; 0 sets no cap; Codex has none
notifications:
  enabled: true                      # decision, failure, and readiness alerts
  webhook_url: ""                    # Discord webhook URL; a secret, keep this file chmod 600
models:
  planning:
    agent: claude
    model: claude-opus-5-5
    reasoning_effort: medium
  implementation:
    agent: claude
    model: claude-sonnet-5            # use claude-haiku-4-5-20251001 to change implementation and self-review together
    reasoning_effort: medium
  adversarial_review:
    agent: codex
    model: gpt-6.1-sol
    reasoning_effort: medium
include_repositories: []             # exact owner/name; when set, the inbox shows only these
exclude_repositories: []             # exact owner/name hidden from the inbox when include is empty
database: ""                        # SQLite file; "" uses <data>/foreman.db
cleanup:
  on_done: true                   # each refresh removes DONE tasks' worktrees
  delete_merged_branch: true      # and the local branch, once the PR is merged
```

`FOREMAN_TASKS_DIR` overrides `tasks_dir` after Foreman reads the file. Directory
values beginning with `~/` expand to your home directory. The `stages/` directory
The `stages/` directory sits beside the selected config file; it has no separate
config key. Auto mode's on/off choice lives in
`~/.local/share/foreman/state.json`, outside `config.yaml`.

Each code reviewer gets one call per round. `review_rounds` controls how many
passes that call makes over the complete diff and defaults to one. Foreman records
B1 writing advice locally without adding a correction turn. Missing or unclear
requirements still block planning.

Foreman saves planning drafts and their checks in the host database. A restart can
finish posting a checked draft without planning again. If a revision changes no
planning text, Foreman asks for a decision before spending another check. PR title
and description edits keep existing code reviews; empty descriptions block handoff.

Runner limits live under `budgets`: `task_tokens` (2,000,000), `planning_tokens`
(400,000), and `call_timeout_seconds` (1,800). Zero disables a limit. Token limits
count reported input and output, including cached input, and are checked between
calls. One call can exceed the remaining tokens. Task totals survive restarts;
planning totals use the saved call history. Older missing usage is not backfilled.
Dollar limits apply to Claude only. The task record stores each runner call with its
stage, model, usage, times, and error; the task view shows calls and tokens by stage.

## Local issues

A local issue is work from anywhere else, such as Linear, Jira, or a chat message, kept
in Foreman's own database. Foreman holds no tracker credentials and never reads or
writes the source: the link is context for you and the agent. Each issue has a stable
ID like `L-0000002A`.

- Press `Shift+F` in the dashboard to open the local issue chat. Send a source link or
  paste the issue text. If the planning agent cannot read the link, paste the content.
  Press `Tab` to review a proposed draft, then `y` to save the issue and its triage.
  Press `Esc` to return to the dashboard. `Shift+F` reopens the chat, even after a
  restart. Inside the chat, press `Ctrl+D` and confirm to discard it.
- Run the standalone `foreman-triage` skill to take in an issue from an agent CLI.
  Press `f` on an issue marked **Awaiting triage** to open the skill for that issue.
  Press `c` in the dashboard to cancel a task.
- Without confirmed triage a local issue cannot start. With it, delegate it like any
  issue: Foreman proposes a repository from `owner/repo` links in the issue and triage,
  or you enter one. Auto mode starts it only when triage is confirmed and one
  repository is allowed.
- The PR is opened on GitHub with the local ID in its title. The source link, private
  notes, and any `Closes #N` stay out of it. A finished task closes the issue.
- `foreman issue export [ID] -o work.yaml` writes a portable `foreman-work/1` file with
  decisions, notes, tags, requirements, plans, review findings, checkpoints, and
  branch, commit, and PR references. It leaves out credentials, raw logs, provider
  session IDs, runner state, and machine paths. `--learnings` (all work only) adds
  active, retired, and superseded learnings with history, not pending proposals.
  `foreman issue import work.yaml` is atomic and repeatable, `--dry-run` previews
  conflicts, and it never starts an agent or touches a tracker.

## Workspace storage

`storage.backend` in `config.yaml` picks where your issues, plans, questions, and PR
links live so you can reach them from any device: `notion`, `obsidian`, or `sqlite`.
Without a value or a configured store target, an existing workspace (including one
from the Markdown versions) stays on `sqlite` and a new one uses `notion`. The agent host keeps the local SQLite
database, credentials, provider sessions, worktrees, and raw logs.

The machine that runs the agents (a VPS, say) keeps the dashboard open, for example
`tmux new -s foreman foreman`. There is no daemon: each refresh pulls from the store and
pushes to it. From a laptop or phone you only edit the store.

### Notion

1. Create a blank Notion page for Foreman.
2. Create an internal connection at notion.so/profile/integrations, then share the page
   with it (page menu, Connections).
3. Put its token in `FOREMAN_NOTION_TOKEN` on the machine that runs the dashboard.
   The token is never read from `config.yaml` and never printed.
4. Set the page's ID or URL:

```yaml
storage:
  backend: notion
  notion:
    parent_page_id: https://www.notion.so/Foreman-0123456789abcdef0123456789abcdef
```

5. Run `foreman storage check`. It creates the **Tasks** and **Repository Knowledge**
   databases under the page, then creates, updates, reads, and trashes a test task and
   reports each step.

For a board, add a view of **Tasks** grouped by `Status`; Foreman creates no views.

For a live read-back check, run `scripts/probe-notion.sh PAGE` on a disposable page
shared with the integration. It reads the created task, its generated record, and
its confirmed scope back from Notion. Use `scripts/probe-notion.sh --workflow PAGE`
with an empty disposable page to drive queueing, two replies, and PR-link
publication against live Notion using local stand-ins for GitHub and the agents.
Both modes leave their test data on the disposable page.

### Obsidian

```yaml
storage:
  backend: obsidian
  obsidian:
    vault: ~/Documents/vault
    folder: Foreman   # optional, the default
```

Tasks are notes in `<vault>/<folder>/Tasks/`, and knowledge is in
`<vault>/<folder>/Repository Knowledge/<owner>/<repo>.md` (a leading or trailing dot in a name is written as `%2E`). Run `foreman storage check` to
test it. Sync the vault to the host with whatever you already use.

### Moving an existing workspace

With a config that says `notion` or `obsidian`, an old database that still holds work is
refused until you run `foreman storage move` on the machine that has it. Stop the
dashboard and runners first. The move runs the check, copies every task, local issue,
confirmed triage, and repository knowledge, reads everything back, and only then
switches over. If anything differs it names the entries and stays on SQLite. Close
other Foreman commands before the move. On retry, Foreman updates the earlier copies
from SQLite and leaves the queue alone. Moving back to `sqlite` is not supported.

### Working from the store

- **Create** a page in Tasks (or a note in `Tasks/`). The next refresh gives it an
  `L-` ID.
- **Confirm scope** by filling `Confirmed triage` (Obsidian: a `## Confirmed triage`
  section) and ticking `Scope confirmed`. In Obsidian, keep the hidden
  `foreman:triage` line under the heading Foreman wrote. A note without it needs
  exactly one such heading outside code blocks and HTML comments. Foreman leaves an
  ambiguous note unread and says why in `workspace.log`. A Notion property holds at
  most 200,000 characters; Foreman never cuts longer triage. It publishes the task
  without it and says so in `workspace.log`.
- **Queue** ticks start the task on the host at the next refresh, even with auto mode off.
  The box clears when it starts. If it cannot start, it stays ticked and the Foreman
  section says why. A task that has not started uses the `Repository` field, or the
  links in its description and triage when the field is empty. A reset task has to be
  started from the dashboard.
- **Answer in Notion** by copying the code in brackets shown with the current
  question into `Answer`, followed by a space and your reply. For example, if
  `Question` reads `[0123456789ab] Which approach?`, enter `0123456789ab A`.
  Foreman resumes the same run and leaves the last reply visible. Replace it
  with the new question's code and reply when you answer again.
- **Answer in Obsidian** by typing an option label or text into the `answer`
  key. It resumes the same run and Foreman clears the field.
- **Status, question, branch, and PR** update after every change on the host.

Foreman writes only its own fields (Obsidian: `foreman_*` keys and the region between
`<!-- foreman:begin -->` and `<!-- foreman:end -->`). Your other keys and text are kept.

## Storage and upgrading

On the first start after an upgrade from legacy Markdown storage, Foreman imports
tasks, triage records, and repository knowledge into the host database. It keeps
the original task files in `tasks_dir/.pre-sqlite/`. Stop running tasks before
upgrading. **Linear support was removed:** saved Linear task records, active and
completed, are deleted without migration. Branches, worktrees, PRs, and Linear tickets
are untouched. Delete `linear_team`, `linear_teams`, and `linear_projects`, and use
`github`, `local`, or `all` for `default_source`; Foreman stops with a message until you
do. Save Linear work you still want as local issues.

`foreman export markdown DIR` writes each task as Markdown for an Obsidian vault. It is
one way; edits to the copies are not read back.

Task models are selected by stage. PR creation, fixes, merges, and final checks use
the implementation target. Self-review uses that same target. Adversarial review uses
its own target. `agent` selects the CLI provider for each target; model strings pass
through to that CLI. Run `foreman -c` to edit the values. For example:

```yaml
models:
  planning:
    agent: claude
    model: claude-opus-5-5
    reasoning_effort: medium
  implementation:
    agent: claude
    model: claude-sonnet-5
    reasoning_effort: medium
  adversarial_review:
    agent: codex
    model: gpt-6.1-sol
    reasoning_effort: medium
```

`refresh` must be at least 5 seconds; foreman refuses to start with a smaller value.
The dashboard reads task records and the open log every second. Press `r` to refresh
the selected issue sources.

`include_repositories` and `exclude_repositories` accept exact repository names such as
`acme/widgets`. A nonempty include list limits the inbox to those repositories and the
exclude list is then ignored. With an empty include list, the exclude list hides its
repositories. The filter applies to fresh inbox results and tracked-task refreshes
from GitHub and local issues alike. DELEGATED WORK lists only tasks from the source `-s`
selects. Hidden tasks keep running, count toward `auto.max_concurrent`, and show again
in a dashboard that includes their source. A failed refresh of either selected
source keeps results from the successful source visible with a warning and pauses all
automatic starts until both sources refresh successfully.

## Model policy

The configured stage targets choose the providers and models for new tasks. Foreman
uses the implementation target for code changes and self-review, the planning target
for planning, and the adversarial-review target for the independent review. Each
stage defaults to `reasoning_effort: medium` for Claude and Codex. Quota
checks can pause a role but cannot switch its provider or waive review. The resolved
targets stay with the task across retries and config edits.
