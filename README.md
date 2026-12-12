# foreman

A local CLI that hands GitHub issues, and local issues saved in Foreman, to Claude Code or Codex. It gives the
PR back to you once it is ready for your review.

```
Confirm triage → prepare plan → implement locally → standard review
                                       ↑              │
                                       └── fix P0–P2 ─┘
Clean standard review → final full-diff review → open PR for the approved commit
Final review blockers → fix locally and review the new commit
Review limit → extend or hand off
```

You review and merge. Foreman never merges, and it doesn't run as a background service.
Nothing happens while the dashboard is closed except the per-task runner that works on
an issue you started.

## Requirements

- Go 1.27 or newer, to build.
- [`gh`](https://cli.github.com), authenticated (`gh auth status`).
- [Claude Code](https://docs.claude.com/en/docs/claude-code) (`claude`) and/or
  [Codex](https://github.com/openai/codex) (`codex`). Install and sign in to
  each provider selected by your model settings. The defaults use both.

## Contributing

Use the main change's [Conventional Commit](https://www.conventionalcommits.org/en/v1.0.0/)
type as the branch prefix. For example, use `feat/triage-planning`,
`fix/825-provider-retries`, or `ci/release-checks`. Name the branch before
its first push. Follow the [repository rules](AGENTS.md) for branch names,
commit messages, and PR titles.

The [architecture guide](docs/control-layer/architecture.md) describes the
current Go workflow. [Plans](docs/plans) record the work as it was proposed.

## Install

Download the archive for your platform from
[GitHub Releases](https://github.com/brymartinez/foreman/releases), for example:

```bash
gh release download --repo brymartinez/foreman --pattern '*darwin_arm64.tar.gz'
tar -xzf foreman_*_darwin_arm64.tar.gz
mv foreman_*_darwin_arm64/foreman ~/.local/bin/
mkdir -p ~/.config/foreman
if [ ! -e ~/.config/foreman/config.yaml ]; then
  install -m 600 foreman_*_darwin_arm64/config.yaml ~/.config/foreman/config.yaml
fi
```

The binaries are not notarized. If you downloaded the archive in a browser, macOS may
block the binary; run `xattr -d com.apple.quarantine ~/.local/bin/foreman` to allow it.

To build from source instead, clone the repository and run:

```bash
make setup
```

`make setup` builds foreman, installs it to `~/.local/bin`, copies the shipping
`defaults/config.yaml` into `~/.config/foreman/config.yaml`, and copies the
starter `defaults/routing.yaml` to `~/.config/foreman/routing.yaml` for older
installations. New tasks use the stage models in `config.yaml`. It never
overwrites a config or routing file you already have. `make install` and `make config` run the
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
foreman knowledge list owner/repo
foreman knowledge pin owner/repo ID --reason "Keep this guidance active"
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
| `foreman knowledge list owner/repo` | |
| `foreman knowledge retire/restore/pin/unpin owner/repo ID` | `--reason TEXT` |
| `foreman knowledge rewrite owner/repo ID` | `--text TEXT`, `--reason TEXT` |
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
3. A separate planner reads the confirmed brief and the repository. Foreman saves
   the ordered steps and assigns an ID to each criterion with a way to verify it.
   The implementer follows that plan, runs the relevant repository checks,
   and commits locally. It adds tests where existing coverage misses the change.
   Before review, Foreman needs a passing result and evidence for each criterion
   at that commit. It sends missing or failed results back to the implementer.
   The implementer can still pause for a product decision or a hard blocker.
   If a required check fails, the implementer compares it with the unchanged base.
   A reproduced baseline failure is disclosed in the PR. A new failure or an
   inconclusive comparison prevents publication.
4. Standard review starts with the full diff. Follow-ups on the same base check
   the changes since the last reviewed commit and recheck open blockers.
   Foreman uses the full diff again when the base moves or Git cannot verify
   the previous commit's ancestry. Both reviewers get the confirmed scope,
   acceptance criteria, and later approved decisions.
5. After standard approval, a fresh read-only session checks the full diff for
   significant bugs, including regressions, edge cases, and failure paths.
   In both stages, P0 through P2 go back to the implementer. They stay open under
   stable IDs until the reviewer verifies the fix or finds the report invalid.
   A recurring blocker needs evidence for the original and latest cases.
   P3 and P4 are advisory.
6. The task gets three automatic review passes by default, including the final
   pass. If a required pass remains at the limit, `NEEDS_DECISION` offers one more
   pass or a private Markdown handoff.
7. Foreman pushes the approved commit. The implementer checks the branch and
   base again before opening the PR. A changed commit or base goes through
   review again. If publication stopped after the push, a newly approved
   candidate can extend the recorded remote commit.
   Foreman verifies the PR and shows CI status. Changes on an open PR are the
   maintainer's to review. After a manual handoff, the task remains visible
   with the handoff path under `HANDED_OFF`.

## Triage and planning

Select an issue marked **Awaiting triage** or **Awaiting plan** and press `f`.
For a new task, review the proposed branch name, edit it if needed, and press
Enter to open the triage session. If a local issue has no repository, choose
the repository first. A task you triage again keeps its existing branch.
The agent reads the issue and any existing GitHub triage decisions and corrections
on a GitHub issue labeled `triaged`. It asks about open decisions that affect
the work. It shows an issue brief with the problem, agreed scope, constraints,
and decisions, plus a short outline with acceptance criteria.
Confirm the brief and outline together to save them and start the planner.
The runner starts implementation once the plan covers every confirmed requirement.
Both code reviews use the confirmed scope and any later approved decisions.
Exit the session to return to the dashboard. Use `s` on the task to see the
saved plan and its brief, when present.

A changed issue description before implementation requires a new confirmation.
Saved triage stays valid. An unpublished prepared plan without requirement
mappings returns to planning with its worktree intact. If the previous run
already opened a PR, Foreman adopts it when it can verify the saved approval
and the PR. A retry stops if the remote branch already exists and Foreman has
no saved record of the publish attempt.
A legacy triage label or decisions-only record does not count as a plan.

## Agent instructions

Foreman gives each agent a built-in brief with its task and response format.
The agent CLI loads repository instructions such as `AGENTS.md` and `CLAUDE.md`.
Move repository check commands and prerequisites from `.foreman/implement.md`
to those instructions. Foreman ignores the old global and repository stage files.

The implementer follows the repository's PR conventions and default template
when drafting the description. A GitHub issue PR includes `Closes #N`. A local
issue PR carries its issue ID in the title and keeps private tracker notes local.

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

Foreman posts to Discord when a decision is due, a run fails or is cancelled,
provider quota pauses a run, a PR is ready for review, or its checks fail.
Each alert links the PR if one exists, or the issue otherwise. Decision alerts name
the action for decisions Foreman generates and tell you when the next question is due.
Quota alerts show the phase and when the task can retry. Failure alerts show the phase
and known cause. Agent-written question text, raw errors, and command output stay in
Foreman.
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

When Claude or Codex reports that its usage limit is exhausted, Foreman saves the
task as `PAUSED` with its pending action, session, and worktree. The dashboard or
`foreman status` retries it on the next refresh after the reported reset time.
To retry sooner, select the paused task in Delegated Work and press `t`.
If the reset time is missing, unrecognized, or already past, Foreman waits 30
minutes before trying again. A paused task frees its concurrency slot and needs a
free slot to resume. The task resumes with the same provider and model.

When the review limit is reached with blockers, choose **Continue one more
round** or **Create handoff**. Each extension grants one review. The handoff
file sits beside the runner log and tells another agent where to find the
worktree, plan, validation, and unresolved findings.

## When you close a PR

Closing without a merge moves the task to `PR_CLOSED`. Foreman tracks a reopened
PR's CI and merge status. It does not start agent work for the reopened PR.

## States

| State | Meaning | Your move |
|---|---|---|
| `PLANNING` | The planner turns confirmed triage into steps and verifiable criteria | Wait, or `c` on the task to stop it |
| `IMPLEMENTING` | The implementer changes the branch: code, review fixes, answers, or a merge | Wait, or `c` on the task to stop it |
| `ADVERSARIAL_REVIEW` | Standard review or final adversarial review checks the pinned candidate | Wait, or `c` on the task to stop it |
| `OPENING_PR` | Foreman publishes the reviewed commit and verifies its PR | Wait, or `c` on the task to stop it |
| `WAITING_FOR_CI` | The PR is open and CI is pending | Wait |
| `NEEDS_DECISION` | The agent needs input or the review limit was reached | Enter on the task to answer |
| `HANDED_OFF` | A private handoff is ready for another agent | Press `s` for the file path |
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

## Merge lessons

After GitHub confirms a merge, Foreman records one short entry on what went
well and what went wrong. It uses recorded review findings, checks, handoff
details, and available human PR feedback. The next dashboard refresh catches
up on PRs merged while Foreman was closed.

Foreman looks for PRs opened by another agent on the saved handoff branch.
If the PR used a different branch or the match is ambiguous, attach it
explicitly. Use `owner/repo#local:ID` for a local issue.

```bash
foreman link-pr 'owner/repo#42' https://github.com/owner/repo/pull/53
```

With Notion storage configured, refresh appends the lesson to the repository's
knowledge log. If publication fails, Foreman retains the entry locally and
retries it on refresh. Older guidance remains available through
`foreman knowledge list owner/repo`.

### Moving knowledge between machines

`foreman knowledge export owner/repo -o knowledge.md` saves the active guidance
and the complete event log in a Markdown file with a `foreman-knowledge/2` payload.
Omit `-o` to write to stdout.

`foreman knowledge ingest knowledge.md` adds any missing events to the repository
named in the export. Use `--repo owner/repo --rebind` to store the log under a
different repository. Use `--dry-run` to preview the resulting guidance. A repeat
import adds no events. If an evaluation holds the repository lock, retry the
export or import after it finishes.

## Configuration

Foreman reads `~/.config/foreman/config.yaml`, or the file named in
`FOREMAN_CONFIG`. Run `foreman -c` to create or edit your file. Every key is
optional; unset keys keep the built-in defaults below, even when no shipping config
has been installed. A key foreman does not know, such as a misspelling, stops it
with an error that names the key and its line.

The shipped `defaults/config.yaml` is installed by `make setup` only when you have
no config. Its `models` block fixes the provider and model for triage and
planning (`planning`), implementation, and both reviews (`adversarial_review`). Each task
saves its policy, so config edits affect new tasks only.

Set `run_full_suite: true` to require the repository's full validation suite,
including its local end-to-end checks. By default Foreman asks the implementer
to run the tests it adds or changes. Tasks capture this setting when they start.

Built-in defaults:

```yaml
max_review_rounds: 3
run_full_suite: false
triage_dir: ~/.local/share/foreman/triage
tasks_dir: ~/.local/share/foreman/tasks # legacy Markdown task import
worktrees_dir: ~/.local/share/foreman/worktrees
repositories_dir: ~/.local/share/foreman/repositories # source checkouts for delegated work
log_dir: ~/.local/share/foreman/logs
knowledge_dir: ~/.local/share/foreman/knowledge # what foreman learns, per repository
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
    model: claude-sonnet-5            # implementation and correction model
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
values beginning with `~/` expand to your home directory. Auto mode's on/off choice lives in
`~/.local/share/foreman/state.json`, outside `config.yaml`.

Each task saves `max_review_rounds` when it starts. The default is three and
the value must be positive. The old review pass, fix, and self-review settings
can stay in an existing config file, but no longer control new tasks.

Runner limits live under `budgets`: `task_tokens` (2,000,000) and
`call_timeout_seconds` (1,800). Zero disables a limit. Token limits
count reported input and output, including cached input, and are checked between
calls. One call can exceed the remaining tokens. Task totals survive restarts. Older missing usage is not backfilled.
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
  Press `f` on an issue marked **Awaiting triage** to confirm its implementation plan and start it.
  Press `c` in the dashboard to cancel a task.
- A local issue needs a confirmed plan. Use the same issue picker as for any
  issue: Foreman proposes a repository from `owner/repo` links in the issue and triage,
  or you enter one. Auto mode starts it only when triage is confirmed and one
  repository is allowed.
- The PR is opened on GitHub with the local ID in its title. The source link, private
  notes, and any `Closes #N` stay out of it. A finished task closes the issue.
- `foreman issue export [ID] -o work.yaml` writes a portable `foreman-work/1` file with
  decisions, notes, tags, requirements, plans, review findings, checkpoints, and
  branch, commit, and PR references. It leaves out credentials, raw logs, provider
  session IDs, runner state, and machine paths. `--learnings` (all work only) adds
  each repository's complete knowledge event log.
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

For a live read-back check, run `scripts/probe-notion.sh PAGE` on a disposable
page shared with the integration. It reads a created task and its confirmed
scope back from Notion. The local workflow smoke test is
`scripts/e2e.sh simplified`.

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
the implementation target. Standard and final adversarial review use the review
target. The `agent` field selects the CLI provider. Model strings pass through to
that CLI. Run `foreman -c` to edit the values. For example:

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

The configured targets choose the providers and models. Foreman uses
`models.planning` for triage and planning, `models.implementation` for
implementation and corrections, and `models.adversarial_review` for both
reviews. Each defaults to `reasoning_effort: medium`. The resolved targets
stay with the task across retries and config edits.
