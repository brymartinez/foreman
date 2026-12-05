# Architecture

```
cmd/foreman           wiring: open the database, build adapters, open the dashboard, run a
                      task, or run an `issue`, `export`, or `knowledge` command
internal/cli          argv -> Command (launch flags, issue, export, and knowledge commands,
                      __run and __learn); no I/O beyond parsing
internal/config       config.yaml: database and directories, budgets, learning, default
                      source, and their validation, rejecting unknown and retired keys
internal/routing      legacy profile parsing for older task records/configs
internal/render       terminal formatting of app results
internal/tui          the dashboard: pure Model and Frame, one terminal loop
internal/app          orchestration + ports.go (the interfaces below)
  ├── github          GitHubClient, RepositoryManager, and AccountProvider over `gh`
  ├── localissues     LocalIssues: Foreman's own issue store, in the database
  ├── store           TaskStore and TriageStore over SQLite; the Markdown reader that
                      upgrades earlier versions
  ├── db              the SQLite file and its versioned schema
  ├── portable        versioned export and import of local work
  ├── worktree        WorktreeManager over `git worktree`; RemoteAuth over `ssh -T`
  ├── agent           outcome contract, role prompts, claude.go / codex.go adapters,
  │                   evaluator, knowledge merger
  ├── knowledge       KnowledgeStore: per-repository learnings and evaluations in the
  │                   database, a rendered knowledge.md, and their export and merge
  ├── quota           QuotaChecker over the optional `quota-axi`
  ├── runner          spawns and checks the detached `foreman __run` process, and
  │                   spawns the detached `foreman __learn` process
  └── stages          resolves ~/.config/foreman/stages/<stage>.md + <repo>/.foreman/<stage>.md
internal/subprocess   runs the captured git, ssh, and gh commands so each one returns
internal/task         the durable model: Record, State, Delegation, Decision, Attempt
```

`app` depends only on the interfaces in `internal/app/ports.go`. Presentation stays in
`cmd/foreman`, and process handling stays in `runner` and the adapters.
Work comes from two sources. GitHub owns its issues; Foreman reads them through
`GitHubClient`. A **local issue** lives in Foreman's own database behind the
`LocalIssues` port, so work from Linear, Jira, or a chat message is managed entirely in
Foreman. Foreman has no tracker credentials and never reads or writes a source tracker:
the source URL of a local issue is context for people and agents only. The detached
runner receives `owner/repo#local:<ID>` for local tasks and `owner/repo#<number>` for
GitHub tasks. Local runner logs use the stable issue ID, so tasks in one repository
cannot share a `#0` log. Repository and PR operations always use `GitHubClient`.

## Execution model

Runner turns are headless and return typed outcomes. The maintainer confirms
triage through the standalone skill or the dashboard's new local issue chat
before starting an issue in Foreman.

```
app.Start, from the dashboard (enter on an inbox issue, or auto mode)
  ├─ require confirmed triage for a new run
  ├─ gh: repo + default branch of the managed clone, fetch issue
  ├─ git: ensure worktree <root>/<owner>-<repo>/<branch> with branch slashes as directories
  ├─ store: task file, first stage (Record.NextStage), session id, launch claim
  │         (one locked write)
  ├─ pin: the active gh account (kept on restarts), worktree commit identity, SSH
  │       push account check; a mismatch is FAILED and nothing launches
  └─ spawn detached `foreman __run owner/repo#825` with the claim's token in
     FOREMAN_LAUNCH (pid + log recorded), exit

runner (one process per task; before each stage it rereads confirmed triage;
a changed scope invalidates the plan and reviews;
before each agent turn it writes the stage that turn
runs in: PLANNING, IMPLEMENTING, SELF_REVIEW, ADVERSARIAL_REVIEW, or OPENING_PR):
  if the gate flagged a merge conflict (IMPLEMENTING):
    turn = implementer.Resume(session, merge origin/<base>, resolve, validate, push)
    pr_opened, same PR, head moved, new head contains the base head, every
                    reported check passed -> SELF_REVIEW, then the review below
    blocked      -> NEEDS_DECISION with the agent's questions, exit
    anything else -> NEEDS_DECISION, "merge again" or "I fixed it", exit
    (a repair runner that cannot spawn or dies is also NEEDS_DECISION)
  if the verified PR head has no review (crash mid-review, or new commits):
    re-verify the PR, record its head, skip to the review below
  planner = Planner.Start or Resume(retained planner session, confirmed triage)
    planned -> validate documents and source fingerprints; save the checked plan
               in the task file; continue implementation
    plan_revision from the implementer -> replan before continuing
    blocked / failed -> save outcome and stop
  implementer = Start or Resume(retained implementation session, checked plan)
    continue through tested commits in the same call by default
    checkpoint -> verify clean descendant commit and start a fresh session
                  accept any number of verified checkpoints
    pr_opened / review_ready -> verify Git and PR facts; enter SELF_REVIEW
  for each reviewed revision:
    self-reviewer = fresh read-only session, when enabled
      first pass: pinned base...head; follow-up: verified reviewedHead..fixedHead
      findings -> fresh implementer correction, then self-reviewer reviews the fix range
    adversarial reviewer = fresh read-only session
      first pass: pinned base...head; follow-up: verified reviewedHead..fixedHead
      findings -> fresh implementer correction, then return directly to adversarial reviewer
      clean -> record verdict and covered head; run final-check and CI handoff gates
  missing or uncertain session / unavailable provider -> preserve progress and pause;
    resume when available or wait for explicit role replacement
  quota and fix limits pause work; they never skip review or accept unresolved findings
  when the loop ends on a clean adversarial review and the evidence changed since
    the stored evaluation: spawn detached `foreman __learn owner/repo#825`, then exit
    (learning is a side job, not a task role; it never changes the task)

  with review_before_pr captured on the task and no PR yet, the same four-role
  review sequence covers the local diff before Foreman publishes it


foreman __learn       -> one evaluation of one task; output goes to <log_dir>/learning.log
  ├─ knowledge: take the repository's lock without waiting; held -> exit 0, a later
  │             refresh retries
  ├─ build the evidence packet from the task record (decisions, review findings,
  │  phase times, cost or tokens, tool-call counts, PR outcome) and every human
  │  comment on the PR from gh; no logs, transcripts, CI, or tool arguments. The
  │  prompt adds the repository's current learnings, which revisions cite by id, and
  │  its 12 newest other evaluations, so recurrence is visible
  ├─ evaluator turn: the task's implementer agent, no tools, a scratch directory,
  │  learning.budget_usd for Claude; a turn that called a tool is discarded;
  │  agent.ParseEvaluation reads its output
  └─ knowledge.Apply: in one database transaction, store the evaluation and fold its
     proposals and revisions into the repository's learnings; then rewrite knowledge.md.
     A failed turn writes nothing, and never changes the task, its alerts, or the
     runner's exit code

app.Resume            -> disabled for legacy REVIEWED tasks; the next refresh
                         returns them to READY_FOR_HUMAN
app.Respond           -> answer each waiting question in order; after the last,
                         the record's next stage, spawn runner
                         runner: Resume(session, all answers); on ErrNoSession, a fresh
                         Start whose prompt lists all recorded decisions
app.Cancel            -> SIGTERM the runner, wait up to 30s for it to exit
                         runner: context cancelled -> agent process group stopped;
                         the failed step records FAILED, outcome cancelled, keeping
                         session, usage, branch, worktree, and PR
app.Reset             -> FAILED with no live runner only
                         gh: the stored PR (must be on the task's branch) or every
                         PR on the branch in any state (more than one, or a full
                         page of 100, refuses); any GitHub error or doubt ->
                         nothing changes
                         store: replace the record with one holding only the PR
                         in `reset`, state DISCOVERED, no delegation, and the
                         files to remove with the removal marked running
                         git: worktree remove --force, only while the path is a
                         worktree of the run's repository on the task's branch;
                         branch -D; delete the log
                         store: clear the list, or keep what failed for the next
                         start and mark the removal finished
foreman [-a|--auto|--no-auto] [-s github|local|all] [--mentions|--no-mentions]
                      -> the dashboard, until q or ctrl+c. A launch flag overrides
                         its setting for this launch and saves nothing. The source is
                         -s, else default_source, else github; auto mode starts off
                         until a choice is saved.
                         every 1s : app.Tasks re-reads the task files and, when open,
                                    reads the bytes the runner added to the selected
                                    task's log; no GitHub call
                         every `refresh` seconds (60 by default), and on r:
                           app.InboxView, the refresh below
                         p -> app.History in the background: the PR history
                           in place of the dashboard, until esc
                         enter on an inbox issue -> configured stage models,
                           optional context file, app.Start
                         legacy REVIEWED issues return to READY_FOR_HUMAN on refresh
                         enter on delegated work -> open that task's log below the lists
                         enter on a NEEDS_DECISION task -> the oldest unanswered
                           question below the lists; enter -> app.Respond with the
                           typed answer, then the next question; after the last,
                           the task's log. esc -> close; recorded answers stay
                         an open log whose task needs a decision -> the question
                         left/right, h/l -> focus the inbox/delegated work
                         esc -> close the log
                         s -> switch the open log and the task's state (render.Show)
                         R -> switch the open log between cleaned and raw lines
                         u, pgup, ctrl-u past the oldest loaded line -> read an
                           older chunk of the log file; g -> read back to its start
                         f on an open inbox issue marked Awaiting triage -> hand the
                           terminal to an interactive `foreman-triage` session for that
                           GitHub or local issue (Claude or Codex, per models.planning).
                           The dashboard leaves raw mode and the alternate screen, takes the session's
                           stdin back from its key reader, ignores SIGINT meant for the
                           session, and on exit restores the terminal and refreshes the
                           inbox
                         F -> open or resume the local issue chat in the dashboard
                           (models.planning). Enter sends, Tab reviews the draft, y
                           confirms, Esc returns to the inbox, Ctrl-D offers to discard
                         c -> cancel the selected task
                         ? -> the keys and the version; any key closes it
                         c on a running task     -> confirm, app.Cancel
                         x on a FAILED task      -> confirm, app.Reset
                         a -> toggle auto mode, saved in state.json (D144)
                         auto mode, after each successful refresh, finished start,
                           and 1s tick: app.Start with models.implementation.agent for assigned,
                           triaged, never delegated issues, oldest first, while fewer
                           than auto.max_concurrent runs are active (D144). A selected
                           source refresh in progress or failed blocks auto starts

app.InboxView         -> runner pid dead, or launcher dead before its runner started,
                           in a stage -> FAILED
                         runner pid dead in any other state -> clear the pid
                         readiness gate (gate.go), per task with a PR:
                           PR closed  -> stop the runner, PR_CLOSED
                           PR reopened -> READY_FOR_HUMAN or WAITING_FOR_CI with a clean
                             review of its head and requirements, else the stage it needs
                           review stage, no runner, clean review of an earlier head or
                             description (reopened, or a pre-stage file) -> spawn a
                             runner that reviews it
                           PR_CLOSED leaving for any reason -> recreate a worktree
                             cleanup removed, from the kept branch in the managed
                             checkout; a failed restore warns, and the PR's state
                             still applies
                         and then, per stopped task with a PR, including FAILED:
                           PR merged -> DONE
                           WAITING_FOR_CI, PR head or description changed -> the
                             review stage it needs, spawn a runner that reviews it
                           WAITING_FOR_CI: gh pr checks (read only)
                             pending              -> record, wait
                             finished             -> READY_FOR_HUMAN, ✓ CI or ✗ CI: <checks>
                           READY_FOR_HUMAN: refresh the CI result; flag new commits
                         and then, per legacy REVIEWED task with an open PR:
                           clear stored feedback and return to READY_FOR_HUMAN
                         and then, per READY_FOR_HUMAN task with an open PR:
                           mergeable CONFLICTING, (PR head, base head) never tried ->
                             record the pair, IMPLEMENTING, spawn a runner
                           UNKNOWN or MERGEABLE -> nothing
                         gh search, then a fetch of tracked items no search returned
                         issue closed, dead runner the gate could not read -> clear
                           the pid
                         cleanup.on_done, per task with a worktree and no live runner:
                           DONE, PR_CLOSED, or issue closed -> git worktree remove
                           (kept if dirty, retried next refresh); branch -D only if
                           its PR merged; with branch deletion on, a failed merge
                           check keeps the worktree for the next refresh
                         Reconcile, per item: issue closed, no runner -> DONE, including
                           FAILED and PR_CLOSED; a DONE task stays DONE if it reopens
                         learning on, per learnable task (a clean competing review, or
                         stalled at the self-review limit on a missed practice) no runner
                         drives (in no stage), at most one per repository:
                           evidence fingerprint differs from the stored evaluation, the
                           repository is not locked, no failed attempt on the same
                           evidence in the last hour -> spawn `foreman __learn`
                           (a merged or closed task never evaluated is skipped)

foreman -c            -> open the config in $VISUAL, $EDITOR, or vi, before the config
                         loads, so an invalid file can be fixed; check it after
```

Nothing runs in the background except the runner working on a task and a learner
evaluating a finished one. The readiness and liveness checks happen on each dashboard
refresh. Every task write goes through
`App.update`, which posts an alert to the Discord webhook when a task enters
NEEDS_DECISION, FAILED, READY_FOR_HUMAN, or REVIEWED, and marks a phase change on the
task's attempt.

## Design rules

These are the constraints the code is built around, with the reason for each and the
alternatives that were rejected. Change one only on purpose, and update this section in
the same commit. The commit message records why it changed.

### Processes

- **No daemon.** Nothing runs while the dashboard is closed except a task's own runner
  and nothing else. With a shared workspace store, the execution host (for example a VPS)
  keeps the dashboard open in tmux, and its refresh pulls from and pushes to the store;
  other devices only edit the store. The gate, liveness checks, and cleanup run on each dashboard
  refresh. Rejected: a daemon, a watcher, or a runner that waits for CI.
- **The dashboard is the only interface for tasks.** Bare `foreman` opens it;
  `-c` edits the config. The other verbs are
  `knowledge export` and `knowledge ingest`, which move a repository's knowledge,
  `storage check` and `storage move` (see Workspace store), the
  `issue` commands (`add`, `triage`, `list`, `show`, `export`, `import`), and
  `export markdown`; none needs stage files or an agent. The hidden verbs are `__run`
  and `__learn`. Task subcommands were
  dropped because they duplicated the dashboard, and a piped `foreman` still prints
  usage.
- **Launch flags override; files configure.** A dashboard launch flag overrides one
  setting for one launch and writes nothing: `-s github|local|all` over
  `default_source`, `--mentions`/`--no-mentions` over `mentions`, and
  `-a`/`--auto`/`--no-auto` over the choice the `a` key saves in `state.json`. Without a
  flag, the config key applies, then the built-in default (`github`, mentions shown).
  A missing saved auto choice means off, and `config.yaml` has no auto on/off key, so
  toggling never rewrites the config. `internal/cli` records only what was typed, and
  `cmd/foreman` resolves it against config, because the piped-usage path parses argv
  before any config loads. `-c` takes no launch flag. Command flags such as
  `knowledge export -o` and `knowledge ingest --repo --rebind --agent --dry-run` are
  operation inputs, not overrides; ingest without `--agent` uses `auto.agent`. Every
  other setting lives in `config.yaml` or `routing.yaml` and has no flag.
- **Unknown config keys are errors.** `config.Load` decodes with yaml's known-fields
  check, so a misspelled or retired key fails naming the key and line instead of
  silently keeping a default. The file must be one YAML document, so no key hides in a
  later one. An empty file, or an empty trailing document, still loads.
- **One detached runner per task.** `App.Start`, `App.Respond`, `App.Resume`, and the gate spawn
  `foreman __run owner/repo#N` with `Setsid`, so closing the terminal doesn't stop it.
  The runner inherits a locked file named for its PID in `log_dir`. A runner is alive
  when `kill(pid, 0)` succeeds and that file is locked; this guards against PID reuse
  without process-list access. Older runners without a lock still use `ps`. A dead
  runner is reaped only after the gate has read its PR, so a
  GitHub outage delays a FAILED verdict instead of risking a wrong one.
- **A launch claims the task before it spawns.** The write that moves a task into a
  runnable stage also stores `launch: {token, pid, since}`, with this foreman's pid, under the task
  lock. Any start while that pid runs gets "already starting" and changes nothing. The
  launch clears the pid when it records the runner, so a dashboard that outlives the
  launch holds nothing; from then on the live runner holds starts off. A failed spawn
  removes the claim. A claim is dead once its launcher's pid is gone and no live
  runner's lock file holds its token; `Spawn` writes the token there before it forks.
  The refresh then marks the task FAILED, a conflict repair NEEDS_DECISION, under the
  same PR rule as a dead runner, unless the gate restarts or moves the task itself. A
  live claim also keeps a leftover dead runner pid from failing the task. A start may
  replace a dead claim, and the token refuses a runner of the replaced or reaped one. A
  launcher pid reused by another process holds the claim until that process exits. The
  runner gets the token in `FOREMAN_LAUNCH`, and `RunTask` works the task only if the
  token matches. It then drops the claim and records its pid. Without the claim, two
  overlapping starts could each spawn a runner in one worktree.
- **The runner owns its log.** `Spawn` passes the log file itself as stdout and stderr,
  and the runner timestamps its own lines. A writer in the launcher needs a pipe, which
  dies when the dashboard exits and kills the runner on its next write.
- **Stopping is clean.** Agents run in their own process group, which gets SIGTERM on
  cancel with a 5-second `WaitDelay`. `App.Cancel` waits up to 30 seconds and never
  SIGKILLs the runner, because that would leave the agent running. Any SIGTERM, SIGINT,
  or SIGHUP counts as a cancel and records FAILED with outcome `cancelled`.
- **A captured command always returns.** `internal/subprocess` runs `git`, `ssh`, and
  `gh`. Cancelling sends SIGTERM, so git can remove what it half made, and a
  5-second `WaitDelay` then kills the command and closes output a leftover child still
  holds. A command that succeeded and left such a child counts as successful. These
  commands stay in Foreman's process group, so ssh can still prompt on the terminal.
  `gh repo clone` is the exception: it runs in its own session, so cancelling it stops
  its git as well, after WaitDelay by SIGKILL, and an ssh prompt there fails instead of
  waiting.
- **A removed task file cancels launch and stops its runner.** Launch stops before
  spawning if a preflight read finds no record. If it disappears after spawning,
  launch waits for the new runner to stop and reports a failed stop. Runner writes go
  through `existing`, which saves nothing once the file or its delegation is gone.
  Deleting the file is a way to drop a task.

### Runner

- **The runner is a step loop.** `RunTask` takes the task over from its launch claim, runs any pending conflict
  repair, reads waiting comments, and hands a `taskRun` to its loop.
  `firstStep` picks the first step from the record alone. Each step is one method that
  returns the next:

  | Step | Does | Next |
  |---|---|---|
  | `stepAnswer` | legacy PR feedback turn, disabled by the CLI | unused |
  | `stepPickUpReview` | re-verify the PR, record its head | PR not open: implement. Else review |
  | `stepImplement` | resume planner or implementer; then validate and publish the plan | planned: implement. Checkpoint: start a fresh implementer session. Commit or PR: review. Else done |
  | `stepReview` | conflict check, optional self-review, required adversarial review | findings: implement, then return to the finding reviewer. Clean: handoff or open PR |
  | `stepOpenPR` | adopt or open the PR for a cleanly reviewed local commit | done |
  | `stepHandover` | legacy comment handover, disabled by the CLI | unused |

  Every implementer turn goes through `runTurn` (turn, then the PR check) and
  `finishTurn` (one write through the uncancelled context, the cancel outcome, and
  usage). Each caller passes its own mapping: `applyTurn`, `applyFeedbackTurn`, or the
  conflict repair's. The code is in `internal/app/run.go` and `internal/app/turn.go`.
- **Each task runs as one GitHub account.** The first launch stores the login and
  noreply address (`<id>+<login>@users.noreply.github.com`) that `gh api user` reports
  as `account` and `account_email`. Restarts and resumes keep the pin. A task file
  from before pinning takes the active account at its next launch. `checkAccount`
  runs before every launch, implementer turn, checkpoint repair resume, and direct
  PR publication. It fails the task when gh is on
  another login, and sets `user.name` and `user.email` with `git config --worktree`
  (`extensions.worktreeConfig`). Then, for each SSH URL in
  `git remote get-url --push --all origin`, it runs `ssh -T` against the URL's host
  with the SSH command git push uses (`GIT_SSH_COMMAND`, `core.sshCommand`, `GIT_SSH`,
  then `ssh`), so `~/.ssh/config` and any `-i` pick the same key. It fails the task
  when GitHub's greeting names another login. A failed lookup also fails the task. The
  error names both accounts and the fix. Rejected: plain `git config`, which linked
  worktrees share with the main checkout; `GIT_AUTHOR_*` environment, which a commit
  made in the worktree outside the runner would not get; and asking the agent to
  check, which cannot be enforced. Published commits are never rewritten. HTTPS push
  URLs get the identity but no push check.
- **Idempotent steps.** Creating the worktree and the task file each check whether the
  thing already exists, and so does the agent's PR step (`gh pr view` before
  `gh pr create`). That lets a crashed runner be restarted from the
  task file.

### Local issues

- **One stable ID.** A local issue is `L-` and eight hex digits, assigned once and
  independent of the repository later chosen for it. The dashboard chat and
  `foreman issue add` share the issue creation path. With `--triage-file` the shell
  command confirms scope. Without it, `foreman issue triage ID` confirms it later.
  The issue and its confirmed triage save in one transaction.
- **Dashboard intake.** One unfinished chat per database holds its transcript, the
  planning target, the provider session ID, and any pending message. The terminal
  stays with the dashboard during provider turns. On a missing session or interrupted
  turn, Foreman can rebuild the context from the transcript. The agent proposes a
  draft and the user reviews and confirms it in Foreman. That confirmation saves the
  issue and clears the chat in the same transaction. Portable exports omit the chat.
- **Only confirmed local triage counts.** A local issue never takes the GitHub
  `triaged` label or tracker comments as scope: a user tag spelled `triaged` is
  filtered out of its labels. A start without a triage record returns
  `ErrAwaitingTriage` before any worktree is prepared. The skill reads a non-GitHub
  link with the access its agent session has, asks for pasted content when it
  cannot, confirms scope with the developer, and then calls `issue add`.
- **Discovery does not allocate a repository.** Open local issues enter the inbox
  with the stable ID as their identity and an empty repository. Reconciliation reuses
  an existing delegation's repository by ID. A repository hint saved with the issue
  becomes a GitHub link in its body, which repository selection already reads.
- **Resolve before preparing work.** Selecting an issue reads its description and
  confirmed triage for explicit GitHub repository links. A single allowed destination
  prefills a repository prompt. The developer confirms or edits it before agent
  routing or branch proposal. Missing or conflicting evidence requires an explicit
  repository. Repository filters are checked before a branch proposal prepares a
  checkout.
- **Auto mode uses the same resolver.** It starts only a triaged local issue with one
  allowed repository in the issue or triage links. Otherwise the issue waits for a
  manual choice. Existing quota and branch rules still apply.
- **Delegations keep their repository.** A start rejects a local ID already delegated
  to another repository. Task keys, branches, and runner arguments stay unchanged for
  existing delegations. A task that reaches DONE closes its local issue.
- **GitHub carries code, not context.** A local task's PR is opened on GitHub with the
  local ID in its title. The prompt tells the agent to keep the source link, private
  notes, and any `Closes #N` line out of the PR. Source links and notes stay local
  unless the developer exports them.

### Workspace store

- **One store per workspace.** `storage.backend` is `notion`, `obsidian`, or `sqlite`.
  Without a value it is the store the config names a target for (a Notion page, then a
  vault), else `sqlite` when the host already has a workspace (the `database` file, or
  Markdown tasks, triage, or learnings an earlier version kept) and `notion` otherwise, so an
  existing workspace stays put until the developer switches, and a first run that
  creates the database file does not flip a configured target to sqlite. `defaults/config.yaml`
  leaves it unset, so `make setup` never moves an existing workspace. `sqlite` means everything below is off and nothing touches Notion or a
  vault. `internal/config/storage.go` validates the target: a Notion page ID is
  normalized to 32 hex, and a missing or bad value stops Foreman with a message that
  names the key, `foreman storage check`, and `sqlite`.
- **The store holds the shared record, the host database holds the rest.** A task's
  shared record (`internal/workspace.Record`, `format: foreman-task/1`) is built from
  named fields: ID, source, repository, title, URL, exact status, stage start, last
  outcome, questions and answered decisions, confirmed triage, plan with its
  description fingerprint, review findings, checkpoint, branch, commits, PR. Credentials,
  provider sessions, launch claims, runner pids, worktree, checkout and log paths, the
  account pin, usage, and logs stay in the host SQLite file, which also keeps the
  working copy of each task for locked updates. A new task field is host-local until
  someone adds it to `Build`. Rejected: mirroring the whole task document, which would
  leak host state and make two writers fight over it.
- **One entry per issue.** A local issue can hold a task record in each repository it had
  work in. `task.LocalPrimary` picks the one every publish, pull, queued start, and move
  uses: the delegation, else the reset mark, else the newest import. `issue export`
  carries the same one. The others stay in the host database.
- **Backends are interchangeable behind `workspace.Backend`.** `internal/notion` (standard
  library `net/http` only, `Notion-Version: 2025-09-03`) and `internal/obsidian`
  implement it, and `internal/workspace/backendtest` is the contract both pass.
  `internal/app` sees only the `Workspace` port in `ports.go`: `Pull`, `Publish`,
  `Blocked`, `PublishKnowledge`, `Ack`. A nil `Workspace` is sqlite mode. A write that
  depends on what the store holds is one `Backend` call: `UpsertTask` clears a stale
  answer with the question it replaces, and `ConfirmScope` compares the shared scope as
  it writes.
- **A source inventory is read-only.** Notion and Obsidian expose `ReadSource` for
  inventory before a target change. It reads existing containers and preserves
  editable fields alongside the parsed records. A draft issue without an ID keeps
  its original reference. Notion reads page bodies without its refresh cache.
  Inventory fails on an unreadable entry, missing payload for an assigned ID, or
  duplicate or mismatched record identity. The storage command still uses the
  SQLite move described below.
- **Field ownership.** Foreman writes only its own fields (Notion: `Foreman ID`,
  `Status`, `Source`, `Question`, `Branch`, `PR`, `Commit`, `Updated by Foreman`, and the
  `Foreman record` toggle section; Obsidian: `foreman_*` keys, including `foreman_title`
  so a sanitized file name does not read back as a rename, and the region between
  `<!-- foreman:begin -->` and `<!-- foreman:end -->`. Both marker lines carry the
  same ID as `foreman_region` in frontmatter. A published legacy note must have one
  complete marker pair with a status or queue header before it can receive an ID.
  Foreman holds notes with missing or ambiguous boundaries, including keyed markers
  without their frontmatter ID. Marker text inside
  an owned region is escaped. Foreman reads its terminal YAML block independently
  of the readable Markdown and keeps an unreadable payload out of user fields).
  It writes user fields only to
  seed a new entry, to copy scope confirmed on the host, to clear `Queue` after a start,
  to clear an Obsidian answer after applying it or replacing its question, and to
  write a new entry's `Foreman ID`. Notion stores tags containing commas or using
  the Foreman alias prefix under safe option names, with the original names in the
  alias property. Unmarked legacy record sections remain readable. Foreman only
  replaces Notion sections whose ownership link identifies that page. Obsidian writes go through a temporary
  file and a rename, and a note that changed since it was read is read again and the
  change retried. Frontmatter is edited as a `yaml.Node`, so other keys, comments, and
  text survive. A note whose frontmatter does not parse is reported and left alone.
- **A description cannot become confirmed scope.** Where Foreman writes the
  `## Confirmed triage` heading, it adds a `<!-- foreman:triage ID -->` line under it,
  keyed by the note's `foreman_region`. The heading nearest above that line starts the
  scope. A note without the line needs exactly one such heading outside code blocks and
  HTML comments (a fence indented four spaces or more opens no block).
  A repeated line or heading, a line with no heading above, or an unclosed code block
  or comment around the heading makes the note ambiguous: no field is read from it, and it is
  logged until someone fixes it. Rejected: taking the first or last matching heading,
  since both a description and a triage text can quote it.
- **Notion limits are the client's job** (`internal/notion/client.go`). 30-second request
  timeout, 429 waits for `Retry-After` (a wait longer than the caller's deadline fails at once, and cancelling ends it), 429 and 5xx retry up to 5 times with backoff,
  rich text splits at 2000 characters, one block of Foreman's own text holds at most 60,000 characters (a longer line continues in blocks that start with an invisible word joiner, which the reader joins back onto it; where the reader would take a block for a continuation, a chunk that starts with the joiner, after any zero-width spaces, gets one more zero-width space in front, and text elsewhere is read as written), appends send at most 100 blocks and at most
  400 KB of JSON (Notion's limit is 500 KB). A 5xx answer to a create or an append is not
  retried, because Notion may have applied it; the caller looks the result up next time. The section is
  replaced by appending the new `Foreman record` toggle first and deleting the old one
  after, so a crash between the two leaves two sections, and a reader takes the last one
  whose payload parses. A section ends with an "End of Foreman record" block. A reader takes the newest complete
  section that parses and falls back to an unmarked one only when none does, so a cut-short
  newer section (which can parse, because the formats accept an early end) never wins, a
  section written before the marker still reads, and a publish that failed midway is not
  reported as a broken payload. The token comes only from `FOREMAN_NOTION_TOKEN`; the client
  redacts it from errors, and `config.yaml` has no token key. `FOREMAN_NOTION_API`
  moves the base URL and exists for tests only. Confirmed triage longer than one
  property holds (100 items of 2000 characters) is refused with an error, never cut,
  because the prefix would read back as an edit.
- **Shared text is scrubbed of host values.** `workspace.scrubHost` replaces the task's
  paths and account, any absolute path, and the account-check message before an outcome
  or a queue reason reaches the store.
- **Publishing reads saved state and calls no model.** Publish and pull share one host-local
  file lock per task or repository entry. The lock file lives beside the canonical SQLite
  database in its `.locks` directory. The owner keeps a close-on-exec descriptor for the
  operation. A forked child can briefly hold a copy until exec. The lock is released when
  the last descriptor closes, even if the PID is later reused. Keep the file in place so
  every opener locks the same inode. The `locks` row
  carries the PID for older readers. A row tagged `flock:` uses the file lock for liveness.
  An untagged row still uses the PID check. `Sync.Publish` skips the write when the digest
  equals `workspace_entries.published_digest`. `App.update` publishes after a committed
  update. A failure is logged to `<log_dir>/workspace.log` and the next refresh retries.
  Issue commands and dashboard intake publish before they return (`state.publishIssue`).
  Confirming scope on the host after an entry exists copies it to the visible fields unless the store's copy changed since the host last reconciled it. The backend makes that comparison as it writes: Obsidian inside the note edit, Notion on a page read immediately before the update. Notion has no conditional update, so an edit made between those two requests is lost. Each publish tries again while the host and the store differ. A note whose scope cannot be read, or a store that cannot hold it, keeps its scope and still takes the status and question. A new entry whose scope is too long is made without it; a move fails instead, because it must copy everything.
  A pull reads no edit from an entry a publish has not finished writing. Each
  unfinished create keeps the text it tried to write (`workspace_entries.attempts`).
  When a later publish completes the entry, a value that is one of those texts, or a
  prefix of a description among them, is Foreman's own and never replaces the host's.
  Any other value was typed in the store and is applied by the next pull, also when the
  host changed the same value. An entry with no recorded attempt cannot tell the two
  apart: its non-empty differing values are used, and the host's are written to the
  workspace log. Stage start time is kept per entry so the digest is stable between refreshes.
- **The refresh pulls first.** `App.refreshWorkspace` runs at the start of the inbox
  refresh. `Sync.Pull` gives a user-made entry a new `L-` ID (an entry whose payload names another task, such as a copied note, is never restored from it), saves `Confirmed triage`
  as triage while `Scope confirmed` is ticked (unticking removes nothing), rebuilds a
  missing task record by the `issue import` rules (idle, open PR becomes a reset mark),
  reports changed shared knowledge for host approval, and returns answers and queued entries. The store's issue
  fields and confirmed triage are applied only when they differ from the copy the host
  last reconciled (`fields_seen`, `triage_seen`), so a host-side `issue triage` or
  replacing import is not undone by the older text the store still shows. Emptying
  `Source URL` clears the issue's link once the host has such a copy to compare with. An answer goes through
  `App.Respond`, which resumes the same provider session. In Notion each question
  shows a reply code bound to its task and question key. A reply must include that
  code. Foreman checks it against the current page property and the pending
  question on the host, then checks the question again inside the response
  transaction. The reply remains visible so no delayed publish or acknowledgement
  erases a newly submitted reply. Notion reads answer and confirmation properties
  through a single task lookup without downloading task bodies. Obsidian tracks
  the last published question in `workspace_entries.question` and clears an answer
  in the same note write that changes the question, so a reply typed during a publish
  cannot reach the next question. A queued task starts oldest request first by
  `App.startQueued`. A request's age is when a pull first saw `Queue` ticked
  (`workspace_entries.queued_at`). Foreman waits for the latest shared issue fields
  and any new confirmed triage to validate and sync before starting the request.
  A local task that never started binds no repository: its queued start takes the
  issue's repository (the `Repository` field, without a closing period or `.git`), and
  without one chooses from the description and triage links. It uses GitHub's spelling
  of that name before filters, the checkout, and the task key, which are all
  case-sensitive. A reset task waits for a start from the dashboard, so
  queueing it holds the request and says so.
  Auto mode's rules apply (confirmed triage, one allowed repository, filters,
  quota, `auto.max_concurrent`, branch proposal) whether or
  not auto mode is on. A start that cannot happen leaves `Queue` ticked and publishes the
  reason through `Blocked`.
- **Automatic starts reserve a slot.** `App.ReserveSlot` reserves before a dashboard auto
  start or queued start resolves the repository, route, and branch. One SQLite writer
  transaction reaps abandoned reservations, counts active runs and starts under way, and
  records the admitted start. All processes on one host that share the database share this
  count. Count each active task row and each distinct reserved issue without an active task.
  The saved launch claim and active state belong to the same write, so a reservation and its
  matching task use one slot. A manual start is recorded and counts against future automatic
  admission even when it starts above the cap. An unset app limit of zero admits without a
  cap and still records the start. Release closes the reservation's host-local file lock.
  The next admission removes the row. Shared probes coexist, and admission skips a bounded
  number of free IDs whose files are still held. A crash releases the lock even when another
  process reuses the PID. No admission transaction covers routing, backend calls, worktree
  preparation, or spawning.
- **Moving is explicit and verified.** The `workspace` table holds the cutover marker
  (backend, target, time, counts). Every database-backed command
  holds a shared file lease for its full lifetime. A move requires the exclusive
  lease before opening the database, so processes already admitted cannot change
  what it copies. `workspace.Gate` runs in `openState`. Before the marker, a `notion` or `obsidian`
  config over a database with tasks, local issues, triage, or learnings is refused with
  a message naming `foreman storage move`; an empty database is marked at first setup;
  after the marker, a different backend or target is refused. An empty database is marked
  only after the backend's `Ensure` succeeds, in one transaction that rechecks the marker
  and the work, so a move that finished meanwhile is never overwritten and a mistyped
  page binds nothing. Moving back is not
  supported. `storage check` and `storage move` skip the gate, the stage files, and any
  agent. `Move.Run` takes the workspace move lock, rechecks the cutover marker, and refuses
  while the preflight finds a runner, launch claim, issue start lock, or learner lock. The
  move uses the same file-lock protocol as publication. The gate uses a shared probe for a
  tagged row and the PID check for an untagged row. The exclusive workspace lease covers
  the full command. The move runs the destination check and upserts tasks (every task, one
  per local issue, then every local issue without a task) and then knowledge, trashes
  duplicate entries (the oldest
  stays), reads every entry back and compares the parsed record, key fields, counts, and
  each repository's knowledge digest, and only then writes the marker in one
  transaction. A failure names the entries that differ and leaves the workspace on
  SQLite. Entries are found by Foreman ID, so a retry makes no duplicates, and each move first
  clears `workspace_entries` so a retry against another destination copies everything.
  A retry reseeds the SQLite-owned issue fields and confirmed triage. Notion copies
  imported descriptions into a linked section, so replacements can complete before
  the prior section is removed. Flat paragraphs from an older copy are retired only
  when they can be matched to that copy's record. A legacy partial copy without a
  record can continue from a verified prefix of the current SQLite description.
  Verification checks the title,
  repository, URL, tags, description, confirmed triage, and scope checkbox as seen by
  refresh. For ordinary publishing, an unfinished new entry is retried and its
  partial description completed. The move
  sets no `Queue` and starts nothing. A second run after the marker reports that the
  workspace already moved. GitHub-only triage (no task yet) stays in the host database.
- **Knowledge follows the store after host approval.** Shared entries hold the common
  snapshots, while each execution host keeps using its current local snapshot until a
  maintainer approves a new one. Refresh compares the store and host digests under the
  repository publish and learner locks. It records a snapshot that the host already has,
  but it never replaces different host knowledge. A changed shared snapshot stays in the
  store and the local refresh report names its repository and digest. `knowledge review`
  shows the complete host and shared snapshots with both digests. `knowledge approve`
  re-reads both under the same locks and applies the shared snapshot only when both digests
  match the review. Host-authored publication and `storage move` remain trusted paths.
  A shared entry that fails to parse is reported and neither adopted nor overwritten (a
  publish also leaves an entry alone that changed or stopped parsing since the host last
  saw it), and publishing for that repository pauses until it parses (`paused` in
  `workspace_entries.answer_digest`). Prompts still receive only the task repository's
  selection of at most 8 learnings and 2000 characters.

### Task files

- **SQLite is the source of truth for tasks, triage, local issues, and learnings** on the
  host that runs them. With a shared store, the store holds the shared record and the
  host database stays the working copy (see Workspace store).
  `database` in `config.yaml` (default `<data>/foreman.db`) is one file with a
  versioned schema (`internal/db`, table `schema_migrations`). Opening SQLite applies newer
  migrations in order, each in its own transaction, and refuses a file written by a newer
  Foreman. Stop older Foreman processes before applying a migration that changes host-wide
  coordination. An older process with an open connection can keep using its old rules. The
  SQLite database and its coordination files live on a local filesystem on one host. SQLite
  runs in WAL mode with a 15-second busy timeout. A writer takes the write lock at the
  beginning of its transaction. Dashboards and runners can safely serialize local writes
  while readers continue. GitHub still owns its issues; the database holds Foreman's state
  for them.
- **A task is one row per source-qualified issue.** The row key is
  `owner/repo#<number>` for GitHub and `owner/repo#local:<ID>` for local issues. The
  `document` column is the task's Markdown, frontmatter and notes body, so user
  frontmatter keys, their comments, and the user's notes survive every save: saves
  replace only the keys foreman owns (snake_case) through a `yaml.Node`, and the body
  is the user's. Foreman's only body edit is appending a line to `## Decisions` when
  an answer is recorded. Columns beside it (state, title, repository) are only what
  queries filter on.
- **`TaskStore.Update` is one write transaction.** It reads the row, applies `fn`, and
  writes the result, or rolls back. The inbox refresh merges in only fields that come
  from GitHub. Runner claims (`launch`) ride on the same transaction, so a claim taken
  in one process is seen by every other.
- **Markdown is an export, not a store.** `foreman export markdown DIR` copies every
  task's document to `DIR/<owner>-<repo>-<number>.md` (`-local-<ID>.md` for local
  issues) for an Obsidian vault. It is one way: edits to the copies stay in the vault
  and are never read back. A rendered `knowledge.md` per repository is likewise
  written under `knowledge_dir` after each change, for tools such as the triage skill
  that read guidance without Foreman.
- **The upgrade moves Markdown records once, and retires Linear.** The first start
  after the upgrade (`store.MigrateLegacy`) copies every task file in `tasks_dir`,
  every GitHub triage record in `triage_dir`, and every repository's learnings and
  evaluation attempts under `knowledge_dir` into the database, in one transaction.
  A task file is stored byte for byte, so user keys and notes are untouched. The
  transaction reads every copied row back and compares it to its source before it
  commits; the commit is the cutover. It refuses while any task file names a live
  runner, because an old runner could recreate a record or write the retired store.
  It takes the Markdown store's lock while it runs. After the commit it moves the
  copied task files into `tasks_dir/.pre-sqlite/`, which a vault ignores, and deletes
  every Linear task file and Linear triage record, active and completed, without
  importing them. Branches, worktrees, PRs, runner logs, and the Linear tickets are
  left alone. Deletion is a separate recorded step, so a crash between the commit and
  the cleanup is finished by the next run, and a rerun after either step changes
  nothing. A file that fails to decode aborts the import before anything is deleted.
- **Retired Linear settings fail loudly.** `linear_team`, `linear_teams`,
  `linear_projects`, and `default_source: linear` or `-s linear` are errors that say
  Linear support was removed and how to keep Linear work as local issues.
- **Every write goes through `App.update`**, which sends the alert when the state
  enters NEEDS_DECISION, FAILED, READY_FOR_HUMAN, or REVIEWED, and closes the local
  issue when a local task reaches DONE. Call sites never notify
  on their own. A test fails on any other `Store.Update` or `Store.Save` in `app`.
- **The state is the stage.** A delegated task in progress is in one of PLANNING,
  IMPLEMENTING, SELF_REVIEW, ADVERSARIAL_REVIEW, OPENING_PR, or WAITING_FOR_CI. Each
  step writes its stage before its agent turn, so the task file, the dashboard list,
  and the `s` pane show what runs, across refreshes and restarts. Any turn that can
  change the branch is IMPLEMENTING: code, review fixes, answers, and merges. Findings
  from either review go back to IMPLEMENTING. New review baselines start with
  self-review by default. Which step runs next comes from the record
  (`firstStep`, `Record.NextStage`), never from the state, so a stale state cannot
  skip a step. Task files that hold the old WORKING or REVIEWING load as the stage
  the record needs (`Record.UpgradeState`), and the next write saves it. Runners
  started before the upgrade are not supported; stop them before upgrading. Rejected:
  keeping WORKING and REVIEWING with a separate stage field, which could disagree.
- **Attempts record where the time went.** An attempt is one run of work that produces
  one PR. `App.Start` opens one unless it keeps the PR or the current attempt has no PR
  yet, and stores the task log's size
  as the attempt's first byte; the runner stamps the first agent turn. `App.update`
  calls `Record.Track`, which maps the state to its phase (`PhaseOf`: planning,
  implementing with review fixes, self-review, adversarial review, opening PR, CI
  wait, paused, ended) and adds a mark when it changes, so the runner and the
  dashboard refresh both record boundaries. Attempts recorded before the stages have
  a `review` phase that holds review rounds and fixes together; history shows it as
  "legacy review and fixes" and the separate reviews as unavailable, with any stage
  time the attempt recorded after the upgrade beside it. Track also
  stamps the first READY_FOR_HUMAN as the handoff and the merge or close as the end.
  The marks tile the time, so the phase totals add up to the first turn to the first
  handoff. Rejected: a timestamp at each of the forty-odd state assignments, where one
  missed site would break the totals silently. Tasks from before attempts have none
  and are not given one, since their start cannot be known.
- **States mean one thing each.** FAILED is stopped and restartable, including a
  cancelled run; a separate CANCELLED state was rejected. A PR closed without merging
  is `PR_CLOSED`, not FAILED: it is how the developer calls off work, so it sends no
  alert, keeps the branch, and returns to READY_FOR_HUMAN, WAITING_FOR_CI, or the
  stage it needs if the PR is reopened. A closed issue takes precedence and makes the task DONE. The runner can't write to a `PR_CLOSED` task, so the stop that
  follows is never saved as a failure.
- **A reset discards the run, never the PR link.** `App.Reset` deletes only the run the
  developer confirmed: its start time, worktree, branch, and runner log must still match
  the task's run. It resolves the run's PR before anything is deleted, because a runner can die after opening a PR and before
  recording it. It then saves a record with no delegation and a `reset` block (the PR,
  its URL, head branch, and state), and only then removes the worktree with its
  uncommitted work, the local branch, and the runner log. The record lists those
  files with the removal marked running, and a start refuses the issue until it
  finishes, because the start would make a worktree at the same path. The mark
  records the owning process; once that process has exited, the mark no longer
  blocks, however long the owner ran. A start also refuses when a reset lands between its read and its write.
  The branch is deleted in the checkout the task's worktree was made from, which the
  delegation stores as `repo_dir`; for an older task without it, the worktree names its
  repository once its remote shows the task's repository. With neither, the reset deletes nothing, because a branch of that name in
  any checkout may be other work; that task can still restart. A forced removal takes
  the worktree only while it belongs to that checkout's repository and holds the task's
  branch, so another worktree made at the path is kept. A
  failed removal names what is left and keeps only that listed; a worktree removed
  while its branch was kept leaves only the branch. A start never deletes a listed
  worktree or branch, because nothing proves it is still the reset run's: it refuses
  while either is still there, for the developer to remove by hand, and drops the ones
  already gone. Only a listed runner log is removed again. Nothing else is removed without the confirmation: a start that continues an
  open PR refuses when something already exists at the worktree path it needs. Before it removes anything, a start claims the reset record under
  the task lock with a random owner token, and only that owner can save the run, so a
  second start cannot clear the path under the first one's new worktree. A start that
  gives up releases its claim. The PR link is saved before any of this. Nothing on GitHub changes. Deleting the file
  outright was rejected: auto mode would see a new issue and start it, and the PR link
  would be lost. Auto mode refuses a record with `reset`, and INBOX offers it for a
  manual start even when only tracking finds it. The next start reads the PR again. If
  it is open on the recorded branch, the worktree is made from `origin/<branch>`; a
  local branch of that name is fast-forwarded to it, or refused if it has commits the
  PR lacks. The branch name
  proposal is skipped, and the run continues that PR. If it is closed or
  merged, the start proposes a new branch and refuses the old one, whose commits are
  still on GitHub. Either way the delegation stores `prior_pr` for reconciliation.
  When the issue has a complete plan, Foreman reuses a matching clean check or
  checks it before adopting it for the new implementation session, which receives
  that plan as its task context. The `reset`
  block is cleared. The reset record keeps no plan links, attempts, decisions, or
  session. With an open PR and an absent or partial plan, the run plans before reviewing
  that PR. A new run saves its plan locally. Existing tracker-backed runs read
  their planning comments.
- **Names are chosen once, before worktree creation.** GitHub tasks default to
  `<type>/<issue>-<slug>`. The type comes from the title prefix, the labels, or
  `feat`, and the slug is capped at five words and 40 characters. Local tasks
  default to `<type>/local-<id>-<title-slug>`. The manual prompt allows editing before confirming,
  and auto mode waits for a choice if the proposal is invalid or reserved by a
  prior PR. Foreman validates the chosen name before creating the worktree.
  A new branch starts from the fetched remote base. Its worktree is
  `<worktrees_dir>/<owner>-<repo>/<branch>`, with each branch slash as a directory
  separator. Restarts keep the stored branch and worktree path, including paths
  from the older flat convention.

### Agents

- **Task roles use configured model targets.** `config.yaml` selects a provider and
  model for planning, implementation, and adversarial review. Self-review uses the
  implementation target. The task stores the resolved targets so retries and config
  edits cannot switch a retained role's provider or model.
- **Headless turns with a structured outcome.** Each turn ends in a final message that
  matches `internal/agent/outcome.schema.json`: `planned`, `checkpoint`, `pr_opened`,
  `review_ready`, `blocked` with questions, or `failed`. `agent.ParseOutcome` is the
  only way an implementer's output
  enters the program, and it rejects questions with fewer than two options or duplicate
  labels. Reviewers have their own schema and parser, `agent.ParseReview`.
  Claude may omit `findings` and `limitations` when they are empty; `ParseReview` treats
  omitted arrays as empty. Codex keeps the complete required-property schema for strict
  output mode. Dashboard intake parses its own reply and optional draft through
  `agent.ParseIntakeReply`.
  Rejected: interactive sessions with terminal scraping.
- **Permissions.** The dangerous bypass flags are never used. Claude runs with
  `acceptEdits` and the fixed `Bash,WebFetch,WebSearch` tool list; the list is not
  configurable, because removing `Bash` broke every task. Codex implementation turns
  use a `foreman-git` permission profile with worktree writes and network access. The
  profile grants the linked worktree's Git directory and the clone's shared Git
  directory for add, commit, fetch, and push. Permission roots are directories,
  including when Git's top-level files already exist. All Codex turns explicitly
  set `approval_policy="never"`. Reviews stay read-only, with Git diff and file
  reads available without human approval.
- **Foreman publishes the reviewed local commit.** If the implementer confirms that
  the change needs no screenshots and has received every answer, Foreman verifies
  the worktree is clean, pushes the reviewed SHA without force, and opens the PR with
  the reviewed title and body. A retry adopts a matching open PR. The implementer
  handles publication if screenshots are required or their status is unknown, or if
  it has an unread answer. When review starts after opening the PR, the implementer
  also publishes. Foreman verifies the repo, branch, base, state, and head of the PR.
  A PR the developer retargets keeps its new base.
- **Retain the active implementation session.** The implementer continues through
  tested commits in the same call. It reports a checkpoint when it needs to end
  the call and hand off unfinished implementation. Foreman verifies the commit
  and saves it with the next objective and reported validation. The next call
  starts a fresh session with the checked plan, commit, and next objective.
  An interruption or failed checkpoint validation retains the active session.
  Each new review correction starts a fresh session with the checked plan,
  reviewed commit, findings, and developer decisions. An interrupted correction
  or a developer answer to that correction resumes the same session. Other
  implementation follow-ups resume the active session when present. A missing
  or uncertain session pauses the role with progress preserved. Other provider
  errors stop the turn.
- **Planning is its own retained role.** The planner receives the issue description and
  confirmed triage decisions, writes Requirements and Implementation plan, and checks both against
  that scope before returning `planned`. The plan specifies the starting conditions,
  action, and observable result for each behavior change. It covers relevant failure
  and recovery cases and names the checks that must pass before review. Foreman keeps
  document shape validation, source fingerprints, and idempotent comment publication in
  Go. The implementer receives the checked documents in its retained session. It follows
  the implementation plan in order and tests each behavior change first. If the plan is
  incomplete, conflicts with the code, or cannot be followed, it reports `blocked`
  instead of revising the plan, adding scope, changing expected behavior, or skipping
  work. A changed confirmed scope returns to the planner and implementer before review.
- **Only learning sits outside the four roles.** Automatic diagnostic calls do not run
  in the task lifecycle. Learning is a detached side job that starts after a clean
  review or on changed evidence; it reads the task and never changes it. Standalone
  knowledge commands remain separate operations.
- **Stage model policy is explicit:** `models.planning`, `models.implementation`,
  and `models.adversarial_review` each store an agent, model, and reasoning effort. All three
  default to medium for Claude and Codex. Self-review shares the implementation target. Fixes, merges,
  final checks, and PR creation use that same target. Each task snapshots the resolved
  policy before its first call, and each task turn logs an `agent:model:step` line.
  Learning uses the task's saved planning target. Standalone knowledge ingest uses
  the current planning target. Foreman looks up `claude` and `codex` on `PATH`.

### Profiles and quota

- **Model choice is deterministic.** Configured targets assign the provider and model
  for each role. No model call selects a provider or routes in prose. A task keeps its
  saved targets across retries. A retry with the same saved route keeps its original
  route log entry.
- **Check provider quota before each role call.** Confirmed exhaustion or absent setup
  pauses the role with its session and progress preserved. Unknown quota does not
  change the task's saved model policy. Quota never skips review or transfers a role silently.
- **Dollar budgets cap Claude only.** Codex reports no cost and its tokens arrive only
  when a turn ends, so foreman records Codex tokens and never invents a price. The
  Codex log states that the per-call dollar setting is unsupported. Each runner call
  (including planning, self-review, and adversarial review)
  saves its stage, model, times, reported usage, and error before processing its outcome.
  Totals include failed calls when usage was reported. For a retained Claude session,
  each call adds the increase in the reported session cost. Claude input includes
  cache creation and cache reads. Cached input is also shown separately. Codex reasoning is
  a detail of output, so input plus output is the token total. Older totals cannot be
  reconstructed from missing usage. Calls with no final provider usage keep what is
  known; Foreman does not estimate missing tokens or cost.
- **Runner limits apply across restarts.** `budgets.task_tokens` (2,000,000) caps reported
  task input plus output; `budgets.planning_tokens` (400,000) covers planning turns. Limits are checked before each call and
  can be exceeded by the last call. Cached input counts. Reaching a limit fails the
  task with the setting to change. `budgets.call_timeout_seconds` (1,800) cancels a
  call and its process group. Zero disables each limit; negative values are invalid.
  These limits use the current config. Knowledge export and ingest are separate commands.
- **Validation is self-reported.** Foreman records what the agent ran and doesn't re-run
  it, because that would run untrusted commands outside the sandbox. CI is the
  independent check. Each check carries a scope, `focused` or `full` (absent reads as
  focused). The implementer uses the repository's validation recipe in
  `.foreman/implement.md` where applicable and documented checks where the recipe
  leaves a gap. The recipe gives commands and setup. Foreman decides which
  turn requires the full suite. For local review, a `baseline_failure` report names
  the exact tested head, unchanged review base, and evidence for each failed full
  check. Focused checks must pass. Foreman compares the reported commits with Git
  and keeps the failed result uncovered.
- **Handoff needs a covering full-suite result or an explicit baseline exception.** `full_suite_gate` is
  copied onto every task when it starts (the CLI always enables it); a restart keeps
  it, and a task file without it keeps the workflow it started with. A `pr_opened` or
  `review_ready` turn reports `fullSuite`: `run` with the revision the suite ran on and,
  for each path changed since, documentation-only evidence; `unavailable` with an
  explanation; `baseline_failure` as described above; or null. A clean local review
  with a current baseline failure pauses for a maintainer decision. The maintainer
  can request another full check or approve publishing the reviewed head with the
  failed check disclosed in the PR. Approval belongs to the saved result and is
  invalid before publication if the head or base changes. The failure stays
  visible and CI follows its usual gate. Foreman verifies a `run` report against Git alone and stores
  it as `full_result` with the head it was checked against. It covers that head when
  the revision is a commit SHA (a ref such as HEAD or a branch moves, so it is refused)
  and is the head or its ancestor, at least one `full` check ran and every one
  passed, and every path `git diff --name-only <revision> <head>` lists (both sides of
  a rename) has an exact entry with nonempty evidence. A turn that reuses an earlier
  run lists only the checks it ran; when it names no full check, Foreman takes the
  full checks it recorded for a run on that revision, and a revision it has no
  passing run for covers nothing. Foreman cannot judge whether
  evidence is sound. The implementer or clean adversarial reviewer can supply evidence
  for reuse. Each path needs repository-specific evidence that it cannot affect
  behavior or the supported suite. A name, extension, or directory alone is insufficient.
  Absent or ambiguous evidence makes the path a validation input.
- **A stored result stops covering a head when the head moves.** A turn that reports
  no result keeps the old one, which then covers nothing until a new report passes the
  check. A merge of the base branch is judged by the same rule as any change, through
  the paths it brings in. A merge that brings in a behavior or validation input, or a
  path of uncertain effect, leaves the earlier result stale; a merge that brings in
  only paths verified documentation-only keeps it reusable.
- **The first change sent to review needs a full-suite report; fixes do not.** An
  initial `review_ready` can satisfy the review gate with a verified baseline failure.
  An initial `review_ready` or `pr_opened` without a covering or eligible report is resumed once in the same
  session to supply it, and a second miss fails the task. A retry that reports
  `failed` stops with the implementer's diagnostic. Review fixes, answers,
  merges, and conflict repairs run focused checks only, and their prompt, resumed or
  rebuilt after a lost session, says not to rerun the full suite; a report they send
  is recorded. The one rerun a changed input needs belongs to the final check after
  the review is clean.
  Checkpoints need no full result.
- **Handoff checks validation for the current head.** Opening the
  reviewed PR, moving to WAITING_FOR_CI after a clean competing review, and every move
  to READY_FOR_HUMAN (the gate's, a reopened PR's, a REVIEWED task's whose comments are
  cleared or answered, and an answer turn's that pushed nothing) each require a stored result that covers the head or a maintainer-approved baseline
  failure for that head. A current baseline failure with clean local review first
  asks for a decision. Without either result, the task goes to IMPLEMENTING for a final-check implementer turn. The gate
  launches the runner, claiming the launch in the write that changes the state. The
  gate also restarts, once, a task asking for this check that has no runner and no
  live launch. A clean adversarial review can reuse an earlier passing
  result before this turn when Git confirms that its documentation-only evidence
  covers every changed path. The prompt names the head, why the result does not cover it,
  and the paths changed since the last full run. The agent reports the earlier run
  with evidence for every path, or runs the suite; a failure is fixed in the same
  turn. A turn that keeps the head and covers it hands off without another review; a
  new commit goes through review again. The turn gets the same one-resume rule. Three
  final checks per handoff, then the task fails with the reason. A final-check turn
  that reports `failed` or `blocked` stops immediately, preserving its failure
  summary or pending decision. A pending local PR opening cannot restart that turn.
- **An `unavailable` suite permits handoff with its explanation.** It covers any
  head, because the repository has no suite to rerun. The dashboard's task pane, which
  shows each check's scope and the full-suite state, and the PR-opening turn carry the
  explanation; the agent still reports the relevant checks it ran.

### Stage instructions

- **The developer's workflow lives in stage files**, not in Go. `plan`, `implement`, `self-review`, `review`, and `pr` each resolve `stages/<stage>.md` next to the config file, then the
  committed `.foreman/<stage>.md` in the task's worktree. Foreman never parses them and
  never reads CLAUDE.md or AGENTS.md.
- **Repository PR conventions take precedence.** Resolving `pr` also reads the first
  nonblank `pull_request_template.md` or `PULL_REQUEST_TEMPLATE.md` in `.github/`,
  the worktree root, then `docs/`. An unreadable template fails resolution. The
  template is supplied verbatim after the PR stage guidance in implementation and
  correction prompts. The agent preserves its sections, fills requested evidence,
  reports missing verification, and checks its proposal against the template before
  returning it. Global and repository `pr.md` guidance is fallback only where the
  template and repository rules leave a choice. Without a template, the existing
  global-then-repository guidance is unchanged. The agent still reads `AGENTS.md`
  and selects any named template when the repository uses multiple templates.
  Foreman does not parse Markdown or judge template compliance.
- **The five global files are required.** The dashboard and the runner fail naming the
  missing files; `foreman -c` and a piped `foreman` don't check them. `make config` (`scripts/install-stages.sh`) installs the defaults from
  `defaults/stages/` and never overwrites an installed file. It names each installed
  file that differs from its default and prints the `cp` command that replaces it.
- **The shipping config is an installed file.** `defaults/config.yaml` carries the
  selected model and budget settings into `make config` and release archives. Install
  it only when `config.yaml` is absent, without replacing a user's file. The Go
  defaults still resolve omitted keys and support running without an installed file.
- **Prompts hold protocol, not workflow:** the role, the issue, paths and branch, push
  and `gh pr` commands, `Closes #N`, the question format, the JSON outcome, and
  precedence (task context and decisions beat stage files). Two rules are built in, so
  every repo gets them with or without stage files: the test-first `## Tests` section,
  and the `## Working silently` section. A planning turn gets a short form of the test
  rule instead: the plan describes the behavior to verify, not every test name, and the
  implementer writes those tests first.
- **Agents work silently.** Text between tool calls is billed as output tokens, and
  nobody reads a session live. Neither CLI has a flag to stop it, so the implementation
  and review prompts both carry `silentWorkSection`, which asks for no progress text and
  keeps the final outcome, questions, planning documents, PR text, and findings in full.
  Resumed turns keep it because they continue the same session. The log still gets
  every event: filtering it would save no tokens and would lose diagnostics.
- **pr.md goes into the implementation turn,** because the agent opens the PR there.
  The review prompt never gets it.

### Review

- **Each task uses four roles.** The planner has one retained session. It receives
  confirmed triage and returns Requirements and Implementation plan after checking both against
  that scope. The implementer replaces its active session when it starts a new
  review correction. Both reviewers use a fresh read-only session for each pass.
  Foreman records the planner and
  implementer sessions and each pending action. Retried reviews use the saved
  diff range when it still matches the current revisions.
- **Session uncertainty pauses safely.** If a session is missing, its launch is
  uncertain, or its provider is unavailable, Foreman preserves progress and explains
  the reason. Work resumes when the session is available or the user explicitly
  replaces that role. Older task records remain readable; ambiguous recovery asks for
  a dashboard decision.
- **Both reviewers start broad, then check the fix.** The first pass reads the full
  pinned `base...head` diff. After a fix, Foreman uses `reviewedHead..fixedHead` only
  when Git verifies the earlier head is an ancestor and the base remains valid.
  Retargets, rewritten history, and empty or missing ranges start a new full baseline. The
  first pass in each review reads the full assigned diff. Later passes inspect only
  paths and surrounding code flagged as risky on the first pass, while the final verdict
  still covers the full assigned diff. Go supplies the verified diff command, pass
  count, and review facts; the role's stage file supplies review guidance.
  Reviewers can read relevant code. The plan, implementation transcript, and earlier
  reviews stay outside their context.
- **Findings return to their reviewer.** The correction session accounts for every
  self-review finding as fixed or rejected with evidence tied to its round. The
  self-reviewer checks the fix range. After an adversarial finding, the implementer
  verifies that every finding is resolved before Foreman sends the fix diff directly
  to a fresh adversarial reviewer.
  A changed plan or invalidated base restarts review on the new baseline. A new
  task captures `skip_self_review` from config and keeps it across restarts. When
  enabled, the task starts each baseline with adversarial review. Only an explicit
  clean adversarial verdict advances the task.
- **No findings are waived.** Quota and fix limits pause work; they cannot skip a
  review or accept unresolved adversarial findings. If final validation changes code,
  the changed revision returns to the review that covers it. `review_rounds` (1) sets
  passes over a review diff and `fix_rounds` (3) sets reviewed fix attempts before a
  pause for the developer. If the developer chooses to stop, the runner writes a
  private Markdown handoff from the task record beside the runner log and logs its
  path. The handoff records the worktree, revision, plan, and unresolved findings for
  manual continuation. A write error is logged and the stop still takes effect.
  There are no automatic learning or diagnostic model calls during a task.
- **Quota and model choice are deterministic.** Foreman reads the saved task policy
  for each role. It does not ask an agent to choose a provider or model. Quota checks
  may pause a role; they never waive review.
- **Both reviewers are read-only.** Claude gets `Read, Grep, Glob` and read-only git.
  Codex uses its read-only permission profile. Reviewers report concrete defects and
  explicit limitations. A review that cannot inspect its assigned diff cannot advance.
- **Confirmed scope and publication remain verified.** The planner validates the
  documents against triage. Go checks the scope and issue description fingerprints
  and saves the local plan in the locked task record. Existing tracker-backed runs
  keep their comment publication path. Foreman checks the PR description separately.
  Screenshots requested or captured are attached in a marked PR comment after the PR
  exists, with retries checking for an existing comment first. Existing PR creation,
  branch verification, and repository PR conventions remain unchanged.
- **A code review covers a revision.** Foreman verifies review coverage before
  handoff. Changed heads and retargeted PRs need adversarial review and follow the
  task's self-review setting.
  A changed checked scope or plan returns to the planner and implementer before
  review. Foreman flags new commits on a `READY_FOR_HUMAN` PR for the developer. A
  crash resumes the saved role and action.
- **Conflicts are checked before every review** with `git merge-tree` on
  `origin/<branch>` and `origin/<base>`, which writes nothing (needs git 2.38+).
  The implementer merges the base, never rebases or force-pushes. After two turns that
  still conflict, the developer is asked.

### CI and handover

- **CI belongs to the repo owners.** Foreman reads `gh pr checks --json` and never runs,
  configures, or fixes CI. Every check gates, not just required ones; failing beats
  pending beats passing, and no checks passes as `✓ CI (no checks)`. A clean review
  with finished CI hands over even when CI failed, with the failing checks listed.
- **PR feedback replies are disabled.** Foreman leaves PR conversation comments and
  review summaries for the developer to handle on GitHub. The runner does not start
  a reply turn at handover or on restart, and the dashboard does not turn new PR
  comments into REVIEWED tasks. A legacy REVIEWED task returns to READY_FOR_HUMAN on
  refresh; a restarted task whose only pending work is old feedback returns to
  WAITING_FOR_CI until CI finishes, without an agent turn. Reviews still read PR comments
  as history.
- **A handed-over PR that conflicts is repaired once per (PR head, base head) pair.**
  If quota blocks the model call, the task stays ready for human review and the pair
  remains eligible for repair. A repair is accepted only if the head moved, contains
  the base head, and every reported check passed. Other repair failures ask the
  developer.
- **Cleanup never loses work.** `git worktree remove` without `--force`, so a dirty
  worktree stays. The local branch is deleted (`-D`, for squash merges) only when its PR
  merged. If branch deletion fails after worktree removal, cleanup keeps the task pending
  and retries deletion from its recorded repository checkout. A missing local branch
  counts as deleted; an unknown or unusable checkout leaves cleanup pending and reports
  that the worktree is gone but branch status is unknown. A branch checked out in
  another worktree stays there until Git allows its deletion. The current
  `cleanup.delete_merged_branches` setting controls each retry. Unless `cleanup.on_done`
  is off, each refresh cleans the worktrees of DONE
  and PR_CLOSED tasks once their runner has stopped. A PR_CLOSED task whose PR reopens or
  merges gets its worktree back from the kept branch first, so a reopened PR can resume
  and a merged one has its branch deleted by the next cleanup. A runner launched for a
  task whose worktree was removed recreates it too. There is no manual cleanup: a FAILED worktree is the developer's to remove.

### Inbox

- **Four searches,** open items only: assigned issues, mentioning issues, mentioning
  PRs, and review requests, each up to gh's maximum of 1000. A search that hits 1000 is
  reported as truncated, and lost reasons ("no longer assigned to you") are judged only
  when every search was complete.
- **INBOX is work to start:** issues never delegated, plus delegated ones in FAILED,
  and reset ones.
  Work an agent holds stays in DELEGATED WORK, so an issue is never delegated
  twice. `mentions: false` hides mention-only items but never a delegated task that
  needs the developer.
- **Every new run requires confirmed triage.** For a GitHub issue the standalone
  skill records decisions on the issue and applies its `triaged` label; Foreman
  also reads a confirmed triage record in the database keyed by repository and
  issue number. At the first start, Foreman prefers a valid record when present and
  otherwise uses tracker triage. The run keeps that source across restarts. A local
  issue has only the database record, saved by `foreman issue add --triage-file` or
  `foreman issue triage`. New runs save planning documents locally.
  Auto mode checks triage after a successful refresh. Manual and auto
  starts reread readiness before preparing an implementation worktree. An
  issue lock (a pid-stamped row, taken over once its process is gone) protects
  concurrent starts across repository choices.
  Dashboard start and routing requests carry the source-qualified issue key.
  Local tasks use the display identifier and title for the default branch name;
  GitHub tasks use their numeric issue name.
- **Runner issue source.** A runner reads the issue through the source stored on
  the task. A local task still opens its PR on GitHub; the implementation prompt
  requires its local ID in the PR title and keeps the source link, notes, and any
  GitHub closing keyword out of it. GitHub tasks retain their closing keyword.
- **Repository and source filters.** A nonempty `include_repositories` shows only those
  repositories and overrides `exclude_repositories`; otherwise the exclude list hides
  its repositories. New local issues have no repository until delegation, so
  repository filters do not hide them. The resolved source (`-s`, else
  `default_source`) limits inbox discovery to `github` or `local`; `all` becomes the
  empty source, which selects both. Local discovery reads the database and needs no
  credentials or network. A failed source leaves successful results and a warning, while
  auto mode waits for all selected sources to refresh successfully. The inbox groups
  selectable issues under GITHUB and LOCAL. `App.InboxSources` drops filtered items before
  `Reconcile`, so the configured view writes no records for them and reports no waiting
  task from them. Tracked lookups skip items outside the repository filter. Within the
  repository view, delegated tasks refresh through their stored source even when the inbox
  selects another source, and the selected source still controls which issues appear in
  INBOX. DELEGATED WORK lists the stored tasks from the selected source, and a record
  with no source counts as GitHub. Refresh and runners still cover every task, and runs
  from a hidden source count toward auto.max_concurrent. A closed local issue
  maps to closed; a stopped task becomes DONE on refresh. A merged GitHub PR also completes a task.
- **Lookup failures warn and retry** next refresh without blocking other items. A 404
  or 410 on an undelegated item is reported once and then no longer checked.
- **Delegation doesn't need a checkout:** foreman keeps a clone under
  `repositories_dir` and creates worktrees from it. A clone is made in a temporary
  directory beside its final path and renamed into place once it holds commits, so an
  unfinished clone is never used. An existing checkout without any ref is refused, and
  Foreman never deletes one.

### Dashboard

- **Built on `golang.org/x/term` alone.** `Model.Key` is a pure transition and `Frame` a
  pure function of the model, so nearly all of the UI is unit tested; only `Run` touches
  the terminal. Tests run the real `Run` on pipes by replacing the two functions that set the
  terminal's mode. Bubble Tea was rejected as ten modules in a project with one dependency.
- **An open log can pause redraws.** `Space` toggles a model flag in the task log or PR
  history detail. The terminal loop draws the paused frame once, then processes input,
  refreshes, and log reads without writing another frame or resize clear until a key
  resumes it. A non-`Space` key resumes and takes its usual action.
- **It never blocks or misdraws:** the terminal check runs before config loads, so a
  piped `foreman` prints usage and exits 0; control characters in dynamic text become
  spaces; widths are counted in terminal columns; GitHub refreshes run off the input
  goroutine; quitting waits for a `Start`, `Cancel`, `Reset`, `Resume`, `Respond`, or an intake save or
  discard in flight, for at most 30 seconds. After that, or on Ctrl-C while it waits, it
  cancels them and gives them 20 seconds to return, so their child processes stop with the dashboard.
  A second `q` changes nothing. A cancelled command that has claimed nothing saves nothing.
  A refresh also launches runners, so every exit calls `App.StopLaunches`, which refuses
  new launches and waits for each one between its saved claim and its spawned runner, and for a reset
  between its saved record and its recorded cleanup. Nothing shortens that wait but its own limits.
  A quit calls `App.HurryLaunches` before it waits for those commands.
  A saved claim outlives the caller's cancellation, so a signal does not abandon it.
  Preparing the worktree and checking the account have five minutes, cut to 30 seconds
  once the caller is cancelled or the process is quitting. A launch that runs out of
  time fails the task with the reason, which leaves it to be restarted. A reset's removal
  has the same limits, and one that runs out of time records what it could not remove.
- **Reset is offered only where it can act.** `x` and its footer hint appear for a
  FAILED selection; on a narrow footer the hint stays and later hints drop. The
  confirmation replaces the panes with the task file's path, the runner log's path,
  the worktree's path with its uncommitted or untracked work, and the local branch's
  name, wrapping paths at any column. It shows the run copied when `x` was pressed,
  and `y` resets that run, so a refresh cannot swap in another run. When the list does not fit the terminal, it
  says so and `y` does nothing; below the dashboard's minimum size `y` does nothing
  either. App.Reset checks for a live runner,
  because a FAILED task's pid stays recorded until a refresh sees it gone.
- **Decisions are answered in the lower pane through `app.Respond`,** which resolves an
  option label, free text, or an empty answer (the recommendation). The
  prompt is its own mode: every rune is answer text, so an answer can start with `q`
  or `j`. It reads the question from the task record on each frame, so it always shows
  the oldest unanswered one. It takes half of the body, because a question is read in
  full before it is answered, and the answer line is always its last row. Opening it
  pins the cursor to the task, so a new delegation cannot move it mid-answer.
- **Manual branch proposals use a focused prompt.** The model keeps the complete
  rationale, uncertainty, scroll position, and rune-index branch cursor separately.
  The frame wraps the rationale across the available columns and shows its line range
  above a fixed branch field and action hint. Up/Down and PageUp/PageDown scroll the
  rationale. Left/Right, Home/End, Backspace/Delete, and typed runes edit the name at
  the cursor; the field windows long names by terminal columns. Enter still trims and
  validates the name, and Esc cancels.
- **The log pane pages by byte offset.** Opening a log reads its last 128 KiB
  (`logChunk`); each tick reads only the bytes past the loaded end, so lines loaded
  by scrolling back stay. Scrolling past the oldest loaded line reads the chunk before
  it through `logs.Back` and `logs.Lines`, and `g` repeats that to the file start. A
  chunk is cut at a file line before cleaning, because cleaning can drop or expand a
  line. `R` shows raw lines and returns to the tail, since raw and cleaned lines do not
  line up. The scroll offset counts from the tail and grows with new lines, so a reader
  scrolled back keeps the same lines on screen.
  The runner's final log line includes the saved task state and last outcome summary,
  including failures recorded without a returned execution error.

- **The PR history is its own full-screen view.** `p` opens a narrow PR list beside
  the selected PR's vertical phase times, with a short full-width log below. Enter
  focuses the log, Tab switches focus, and Esc returns to the list before closing
  history.
  The lower log uses the dashboard's open-log height and scroll keys.

  `App.History` builds the rows when it opens and on `r`, and follows `v`. It reads
  recorded attempts, then older PRs from the task files and from the
  `foreman: verified PR` lines of every log in `log_dir`, which also finds attempts a
  restart replaced. Each PR is read with `gh pr view` through four workers; open PRs
  are dropped, and one gh cannot read stays last as `unknown`. Older PRs have no
  handoff time, so their timing is `unavailable`. A PR's log range starts at the last
  runner start before its verified line and ends at the first start after it, so a
  failed runner in between belongs to neither. When no start separates two PRs, both
  show the whole issue log, labeled. The
  history log reuses the log pane's paging inside the attempt's byte range, and
  rereads it when a reload changes the range.

### Learning

- **Learning is explicit and separate from delegated tasks.** The `knowledge` commands
  export, ingest, review, and approve repository knowledge; the task runner does not
  evaluate finished tasks. Review and approval apply only in shared-store mode.
  The store is the database: `learnings` holds each repository's learnings document
  (id, kind, text, status, evidence entries, and history), and `evaluations` and
  `attempts` hold one row per task. `knowledge.md`, the active learnings rendered for
  people and for tools such as the triage skill, is written under
  `<knowledge_dir>/<owner>/<repo>/` after each change and never read back. `Apply`
  saves the learnings and the evaluation in one transaction. Repository names come
  from a validated `owner/repo`, so one repository cannot reach another's rows. An
  evaluation lock is a row stamped with its holder's pid, taken over once that
  process is gone.
- **The agent judges; Go keeps the books.** One evaluator turn reads the evidence and
  the repository's current learnings and returns proposals and revisions. Go decides
  what is stored, so the rules below are tested and a model cannot argue past them.
  Rejected: letting the agent edit `knowledge.md`, which nobody could audit.
- **Promotion rules** (`knowledge.Store.apply`):
  - A `one_off` proposal stays in the task's evaluation only.
  - A `reusable` proposal backed by a maintainer (a recorded decision or a developer's
    PR comment) is active at once. An `observed` one is a candidate until evidence
    from two tasks backs it.
  - The prompt numbers the task's answered decisions (D1...) and human PR comments
    (C1...). A fix-limit decision without a context conflict is left out, because its
    answer (another round or stop) says nothing a learning could cite. A `source: maintainer` item must cite some of them in `cites`, and
    nothing else (`Evaluation.MaintainerRefs`). Otherwise Go treats it as observed
    and logs it, so a model cannot invent a correction. The evaluator still judges
    whether the cited item says what it claims; the citations, kept in the evidence,
    make that judgment auditable.
  - A maintainer revision or retirement applies at once. An observed one applies only
    when its task started after the learning's latest evidence from other tasks; a
    learning with no other task's evidence cannot be retired by observation.
  - Observed work cannot revive a retired learning; a maintainer proposal can.
  - Re-evaluating a task first removes that task's earlier evidence and withdraws
    its earlier retire, restore, confirm (maintainer support of a live learning), or
    rewrite entries, so the new evaluation replaces them. Go then replays the entries
    still in force. The learning is retired when the last retire, restore, or
    confirm is a retire; otherwise its evidence sets its status. The text becomes
    the newest rewrite still in force, from each rewrite's stored `to` text, or the
    original text when none is left.
- **Learnings are generic.** `knowledge.Sanitize` rejects text with issue, PR, or
  commit references (including Linear or Jira keys such as `ABC-12`, but not names
  such as `UTF-8` or `SHA-256`), URLs, emails, absolute paths, tokens or keys, or more than 300 characters,
  and logs the item number and reason, never the text. `knowledge.md` carries no ids,
  issue or PR numbers, or evidence. Repository-relative paths and plain numbers
  stay, because "keep functions under 80 lines" or "internal/app depends only on its
  ports" is the kind of guidance a repository needs. Evidence notes in the YAML are
  redacted the same way.
- **The evaluator has no tools.** Claude runs with `--tools ""`, safe and
  restricted modes, and strict MCP config (with no MCP servers supplied); its
  `StructuredOutput` schema response is allowed because it only returns the answer.
  Codex has no switch that removes every tool, so its turn runs read-only with
  `--ignore-user-config`
  (no user MCP servers or plugins), `--ignore-rules`, web search off, and the shell,
  code mode, subagent, app, browser, and image features off. Either way, a turn that
  records any other tool call is discarded as a failed evaluation. Codex counts every
  completed item other than a message, reasoning, a todo list, or an error as a tool
  call, so a new tool type cannot slip through.
- **The evaluator reads every human comment on the PR**, not only those the task
  file recorded, and leaves out logins ending in `[bot]`, because the gate stops recording when the PR merges or closes. The
  merge changes the fingerprint, so the evaluation after it sees comments posted just
  before it. A comment posted after that evaluation starts nothing.
- **Self-review rounds are labelled as the implementer's own review.** The prompt
  says their findings are not the developer's word, and that a mistake specific to the
  task is `one_off`. Self-review findings alone can only make a candidate; promotion
  still needs a second task or a maintainer citation.
- **Time and cost are context, not a score.** The evaluator prompt says so, and says
  CI is not evidence. A long or expensive task is not a failure by itself.
- **Repository knowledge informs standalone triage.** The standalone skill can research
  relevant knowledge before saving confirmed decisions. Planning, implementation,
  correction, and review prompts omit repository knowledge.
- **Knowledge moves between machines as one Markdown file.** `foreman knowledge
  export owner/repo` writes the rendered active guidance, then a fenced YAML payload
  after a `<!-- foreman-knowledge-payload -->` line: `format: foreman-knowledge/1`,
  the source `repo`, `next_id`, every learning with evidence and history, and every
  evaluation. `knowledge.Parse` rejects another format, unknown fields, an invalid
  repository or task id, unknown kinds, statuses, sources, or actions, duplicate ids,
  and learning text `Sanitize` would change, so an ingest stores only records the
  learner could have written. Attempts and the lock stay on their machine.
- **Ingest identity.** `foreman knowledge ingest FILE` stores the export under its
  own repository. `--repo` naming another one fails unless `--rebind` is given, which
  changes only where the records are stored.
- **Tasks match by identity, not id** (`knowledge.Prepare`). A task is its id, less
  any `.i<8 hex>` suffix an ingest added, plus its start time. The same task on both
  sides keeps one evaluation: the export's when it judged different evidence later,
  else the local one. The other side's evidence and history from that task are
  dropped, so no task backs a learning twice. A different task under a taken id is
  renamed `<id>.i<first 8 hex of sha256(id, start)>`, so a repeat ingest picks the
  same id and the suffix is recognized on the way back. Evidence and history are
  deduplicated by content. An export whose evaluations and learning entries the
  store already holds is a no-op with no agent call.
- **The agent groups; Go merges.** With learnings on both sides, one tool-less turn
  (`agent.Mergers`, `merge.schema.json`, the evaluator's restrictions) returns
  groups of `local:`/`import:` refs, each with a kind, text, and an optional
  conflict note. The prompt asks for equivalent guidance and for contradicting
  guidance on the same point to share a group, the latter with a conflict note,
  because Go compares corrections only within a group and cannot tell from text
  alone that two learnings contradict. `ParseMerge` rejects unknown, missing, or repeated refs, unknown
  kinds, and text `Sanitize` rejects. `Merge.Apply` unions each group's evidence and
  history and derives status by the promotion rules. A group keeps its first local
  member's id; others get ids from `next_id`. Evaluations' `supports` and revision
  ids are remapped, and a revision of a learning the merge dropped loses its id.
  With learnings on one side only, every learning is its own group and no agent
  runs. Rejected: letting the agent write merged records, which could invent
  evidence or status.
- **Merge conflicts.** In a group with any maintainer correction, the corrections
  decide the status, even when every member was retired by observation; with none,
  history and evidence replay by the promotion rules. When members disagree on
  retirement, or the agent flags a conflict, the winning correction's text is kept
  too; otherwise the agent's text is. That text is the learning's text when the
  correction was recorded, rebuilt from the rewrites in force by then, so a later
  observed rewrite never replaces what the maintainer backed. When the merge keeps
  that text, it adds a rewrite entry under the winning correction's task with an
  `ingest:` reason, and later merges read that correction's text from it rather
  than from other members' rewrites. That entry is a decision, not the task's own
  rewrite, so re-evaluating the task does not withdraw it; a newer rewrite or a
  later merge replaces it. A correction the same task records after the entry
  supersedes it, and its own text applies. Without a flag, corrections differ only by
  retirement, since the agent judged their texts the same guidance. A member's stance is its latest
  correction: maintainer evidence, a restore, or a confirm keeps it, and a
  retirement whose evaluation has a maintainer revision retires it. An observed
  retirement is not a correction, so it never stands in for the maintainer's
  stance, and an entry a re-evaluation withdrew (`revert-restore`, `revert-retire`)
  no longer counts. One side with a correction wins over observed work. Corrections are timed
  by the evaluation that recorded them (`Evaluation.At`, or the history entry's
  time), not by the task's start. Between corrections that disagree, the later one
  wins when it is at least a minute after the other; a closer or missing time is
  unresolved. An unresolved conflict returns `knowledge.ConflictError`
  listing both sides, the CLI exits 1, and nothing is written. A retire or restore
  entry is added under the winner's task when the replayed history would say
  otherwise. That entry is timed one second after the group's
  latest history entry, so a later merge, which orders history by time, replays the
  same decision. Its `ingest:` reason marks it as a decision, so it never counts as
  a correction itself.
- **Ingest saves all or nothing.** `App.IngestKnowledge` takes the repository lock
  without waiting, hashes the stored learnings and evaluations, merges, and hashes
  again before it saves; a change means another writer ran, and it fails with
  `ErrKnowledgeChanged`. `SQLStore.Replace` writes the learnings and every evaluation
  in one transaction and then renders `knowledge.md`, so a crash never leaves a
  half-applied ingest and a reader sees the whole old state or the whole new one.
  `App.ExportKnowledge` takes the lock, so an export never mixes the two. A failed
  agent turn, invalid output, a conflict, the lock held, or `--dry-run` writes nothing.
- **Learning is a side job.** `learning.enabled: false` stops new evaluations, even
  from a learner spawned before the change, because `App.Learn` checks it too;
  triage can still read knowledge already stored.
  `learning.budget_usd` (default
  0.50) caps one Claude evaluation. Codex reports no cost, so its evaluations have no
  cap, like its other turns. Evaluation errors go to `learning.log` and never
  change a task, an alert, or an exit code.

### Portable work

- **One versioned file moves local work between databases.** `foreman issue export
  [ID] [-o FILE]` writes one local issue, or all local work, as YAML with
  `format: foreman-work/1`. Each issue carries its stable ID, title, description,
  source URL, status, repository hint, private notes, tags, timestamps, and confirmed
  triage. Its work, once a run has started, carries the repository, requirements, the
  checked implementation plan with its description fingerprint, answered decisions,
  review findings, the last checkpoint, and branch, commit, and PR references. Those
  references describe prior work and reconnect to it only where the resources exist.
  The file never carries credentials, provider session IDs, raw logs, runner state, the
  account, or machine paths: `workOf` builds it from named fields, so a new field is
  excluded until someone adds it.
- **Learnings are opt in and full exports only.** `--learnings` adds each repository's
  curated learnings with identity, status, evidence, and revision history, including
  superseded and retired entries, so an import keeps which guidance is active. Pending
  proposals (candidate learnings) and raw evaluations stay out, and `Parse` rejects a
  file that carries them.
- **An import is previewed, then atomic.** `Parse` validates the whole file first: the
  format, unknown fields, one document, ID, URL, branch, commit, and review shapes,
  and learnings as an ingest would. `--dry-run` lists what would be created, what is
  unchanged, and each conflict. A record that exists with different content is a
  conflict, and the default policy changes nothing at all. `--on-conflict skip` keeps
  this database's version and `replace` takes the file's, refusing to replace work
  whose agent is still running. All writes share one transaction. Importing the same
  file again finds every record unchanged and writes nothing.
- **An import restores records and starts nothing.** It creates no delegation, session,
  worktree, or runner and calls no tracker. A run in progress comes back idle: its PR
  and branch become a reset mark, so the next manual start reads that PR and continues it
  when it is still open on that branch, and the saved plan seeds the new run and is
  replaced when the issue changed since. A finished run comes back DONE.

### Notifications

- **Alerts go to a Discord webhook** (`notifications.webhook_url`). The URL is a secret:
  foreman never prints it, and errors never contain it. Delivery
  errors go to `<log_dir>/notifications.log` and never change a task or an exit code.
  An alert for a failed or cancelled run includes the previous workflow phase when
  known and points to local details. Discord renders known failure reasons from
  fixed text. The task record keeps the full outcome summary for local diagnosis.
  Native desktop notifications were dropped because they never reach a phone.

### Tooling

- **Go, standard library first.** The workspace store added no dependency: the Notion
  client is `net/http`, and Obsidian notes use the existing `yaml.Node`. The dependencies are `go.yaml.in/yaml/v3` (task
  documents keep comments and key order), `golang.org/x/term` (raw mode and terminal
  size), `golang.org/x/sys/unix` (polling stdin, so a triage session can take the
  terminal without a dashboard read stealing its keys), and `modernc.org/sqlite` (the
  database). The SQLite driver is pure Go, so the static, cgo-free release builds
  below keep working; `mattn/go-sqlite3` was rejected because it needs cgo. Add
  another only with the user's approval, and list it here.
- **`FOREMAN_NOTION_TOKEN`** is the Notion integration token, read from the environment
  only. **`FOREMAN_NOTION_API`** overrides the API base URL for tests only;
  `scripts/e2e.sh` points it at `scripts/notion-stub.py` (python3, standard library), and
  `scripts/probe-notion.sh` re-verifies the real API when a token is available. The
  e2e sandboxes set `storage.backend: sqlite`, and the `obsidian` and `notion` scenarios
  switch it after seeding.
- **Releases** are `scripts/release.sh` run by a tag workflow: static binaries for
  darwin and linux on arm64 and amd64, no Windows (the runner needs `setsid`), not
  signed. Local builds report `0.1.0-dev (<revision>)`, with `-dirty`
  when the tree had changes.
- **`quota-axi` is optional** (https://github.com/kunchenguid/quota-axi), found on
  `PATH`. Foreman runs `quota-axi --provider claude,codex --json` with a 10 second
  limit before routing and each model call and reads `providers[].notSetUp` and
  `providers[].quotaSemantics.effectiveAvailability`.
  A report printed with exit code 1 (one provider failed) is still read; a missing
  binary, a timeout, or no report makes quota unknown.
- **`FOREMAN_CONFIG`** points at another config file; `scripts/e2e.sh` uses it to run
  the built binary against a local origin, a stand-in `gh`, and stub agents.
  `scripts/tui-drive.py` (python3, standard library) runs the dashboard in a
  pseudo-terminal and plays keys against it, so the e2e scenarios start, answer, cancel,
  and resume work the way the developer does.
