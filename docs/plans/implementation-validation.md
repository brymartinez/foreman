# Make implementation validation predictable across repositories

Use the existing repository implementation stage for test commands and setup. Keep stage transitions, result storage, and commit coverage in Foreman. Keep repository commands inside the implementer’s sandbox.

## 1. Give the implementer one validation policy

- [x] Keep the existing test-first requirement in `internal/agent/prompt.go`. Remove its duplicate from `defaults/stages/implement.md`. Keep test selection and failure diagnosis guidance in the stage file.
- [x] Let `internal/app/run.go` select when the full suite is due. Keep the validation response and scope rules in `internal/agent/fullsuite.go`. Remove the repeated scheduling rules from the default stage file. Preserve the current gate on the first implementation and the existing coverage check at handoff.
- [x] Tell the implementer to use an explicit validation recipe from `.foreman/implement.md` when it applies to the change. Fall back to the repository’s documented checks when the recipe is absent or leaves a gap. Keep command selection out of the generated prompt and checked task plan when the recipe already covers it.
- [x] Put the failure procedure in the default implementation stage. Inspect the failed command’s output, then run the smallest check that can distinguish a regression from a fixture, resource, or dependency failure. If a checked-out base can safely reproduce the failure with the same setup, record the base SHA and result. Retry the affected full check after a fix or a specific setup change. If a required check still fails, report it as failed and preserve the log. A baseline failure explains the block and leaves the gate unsatisfied.
- [x] Update the README and the relevant architecture rules in place. Document how to merge the new defaults into a customized installed stage file. The installer preserves existing files.
- [x] Test prompts with and without a repository stage. Cover initial implementation, resume, correction, and final-check prompt assembly. Run `go test ./internal/agent ./internal/app ./internal/stages`.

## 2. Pilot the recipe in two repositories

- [ ] Agree on the pilot repositories with their maintainers. Use Marketing as the monorepo example and a repository with a single entry point, such as a Go project. Make the recipe an ordinary repository change subject to its own review.
- [ ] In Marketing, record the package directory, the supported local rules and workflows entry point, the typecheck, lint, and build commands, and the contracts coverage assigned to CI. Confirm the lockfile install, database fixture setup, and build heap setting against the branch used for the pilot. Use disposable fixtures and a task-specific log directory. Use the repository’s real-app setup when the work needs screenshots.
- [ ] In the single-package pilot, name the existing project check from the repository root. Document prerequisites only where the check needs them. Use a short recipe so simple repositories can adopt the same mechanism.
- [ ] Prefer an existing script as the validation entry point. If background execution is necessary, wait on the task that owns the command or use one agreed completion file. Capture the underlying process exit code before printing summaries. Keep the full output in the task’s validation artifacts. Exercise success, failure, and interrupted execution with harmless local commands.

## 3. Record what the validation cost

- [ ] Reuse `task.ModelCall` for implementation call duration. Add an optional `validationAttempts` list to the existing structured outcome. Each entry names the command, revision when known, elapsed time, log reference, and either an exit code or an interruption. Parse it through `agent.ParseOutcome` and persist it with the turn in the task record. Preserve older reports. Keep `validation` and `fullSuite` as the inputs to commit coverage, with only each required command’s final result for the reported run.
- [ ] Show the initial implementation wall time, reported validation time, and failed or repeated commands in the task record. Report validation time as elapsed per command and avoid subtracting its sum from total time when commands overlap. Keep absent measurements absent. Preserve the distinction between agent-reported execution and Foreman-verified Git facts.
- [ ] Test parsing, serialization, legacy records, and coverage with a failed attempt followed by a passing run. Compare matched pilot runs on the same base with the same model and setup. Record the first implementation commit, verified handoff, check outcomes, and retries. Compare finished runs that reached the same validation bar.

## Later option if the pilots need it

Consider a typed validation profile and a runner that can execute it inside a verified sandbox. A profile would declare check IDs, argument lists, repository-relative directories, and timeouts. Its identity would be pinned to each task. A sandboxed runner would produce results keyed to the profile and commit, and the existing coverage gate would consume them. Keep Markdown for setup explanation and failure diagnosis. Establish how the runner isolates task worktrees, handles cancellation, and preserves task-scoped logs before adopting this design.
