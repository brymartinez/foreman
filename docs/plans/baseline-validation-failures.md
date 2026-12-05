# Baseline validation failures

Allow implementation to proceed to review when a required full-suite failure also reproduces on the unchanged base with the same setup. Keep the failed check visible and ask the maintainer what to do before opening a PR if validation is still unresolved.

1. Extend the implementer report to record the failed check, the tested commit, the unchanged base commit, and evidence that the same failure reproduced with the same setup. Tell the implementer to stop rerunning a reproduced failure until an input changes. Require focused checks to pass and evidence for each failed full check before allowing review.
2. Keep the full-suite result uncovered. Bind the evidence to the tested head and base so later code or base changes cannot silently reuse the exception. Preserve the existing failure path for new and unexplained failures.
3. After clean review, use `NEEDS_DECISION` for a still-applicable baseline failure. Let the maintainer ask for fresh validation or explicitly approve opening the reviewed commit with the failed local check disclosed in the PR. Bind that approval to the reviewed head, base, and recorded failure. Leave CI on the normal path.
4. Add focused tests for review entry, the stop before publication, approval and retry, stale evidence, and ordinary validation failures. Update the implementation prompt, README, and architecture rules. Run the affected Go package tests and vet without the local E2E suite.
