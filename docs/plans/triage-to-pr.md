# Go Foreman workflow

The target flow starts with a confirmed issue brief and ends with a pull
request for the commit that passed final review. Build the stages below in
order. Each stage depends on the one before it.

## 1. Save a confirmed issue brief

Today the dashboard interview saves decisions alongside the plan. The
implementer receives the plan and acceptance criteria. Add a complete issue
brief that a later planner can read without the interview transcript.

- [x] Ask the triage agent to restate the problem, agreed scope, constraints,
  and decisions, including any decision that replaces an earlier requirement.
  Show the brief and plan together for the existing confirmation.
- [x] Store the brief with the confirmed plan and its issue fingerprint.
  Keep the existing decisions field for the interview record. Read older
  plans that have no brief. Update the triage prompt, outcome contract,
  task persistence, and architecture docs as needed.
- [x] Check that confirmation saves the brief and starts the current
  implementation flow once. Check that the brief survives a reload and
  that older saved plans still load and run.

## 2. Run a separate planning agent

The triage agent currently writes the plan. Give planning its own turn and
use the issue brief as its agreed scope.

- [x] Save triage before planning. Start a planning agent with the confirmed
  brief and repository context. Save its ordered implementation steps and
  acceptance criteria. Give each criterion an ID and a way to verify it.
- [x] Check that retries reuse saved triage and that implementation starts
  only once a current plan and its criteria have been accepted. Keep the
  existing confirmation before implementation starts.

## 3. Require evidence for each acceptance criterion

Foreman checks the validation that the implementer reports. It needs to
check that the report covers every criterion in the plan.

- [x] Send the accepted plan to the implementer. Record the result and
  evidence for each criterion against the candidate commit. Send missing
  or failed criteria back for correction. Keep explicit pauses for product
  decisions and hard blockers.
- [x] Check that a passing test report with a missing criterion stays in
  implementation. Check that complete evidence advances the candidate and
  that evidence from an older candidate cannot clear a changed criterion.

## 4. Require final adversarial review before opening the PR

The existing review loop checks the full diff first, then usually checks
the fix diff and open blockers. Use that loop for standard review.

- [x] After standard review clears, start a fresh read-only adversarial
  review of the full diff for the final candidate. Focus on significant bugs,
  including regressions, edge cases, and failure paths. Route blockers to the
  implementer and require review of the corrected candidate before opening
  the PR.
- [x] Check that standard approval alone cannot open a PR. Check that final
  blockers trigger corrections, that a moved head or base invalidates final
  approval, and that publication uses the approved commit.

Update the architecture and operator docs as each stage changes behavior.
Run focused Go tests for each stage and the Go suite before handoff.
