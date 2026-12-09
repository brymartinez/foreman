package agent

// ChangedTestsMessage limits the test execution requested by Foreman. When the
// change has no tests, the agent can report the check that established that.
const ChangedTestsMessage = `
## Local test policy

Full-suite validation is disabled. Run only the tests you added or changed for this task, with whatever setup those tests need. Select those tests explicitly and skip the full suite, including any full end-to-end run. This limit applies to commands in repository guidance and the implementation plan. If no tests were added or changed, inspect the change for test files, report the actual inspection command and its result in validation, and say that no tests needed to run. Report verification gaps in the summary.
`

// FullCandidateChecksMessage is for revalidation of a pinned candidate that
// must stay at the same commit.
const FullCandidateChecksMessage = "\nRun the full supported suite on the pinned candidate. Report a covering full-suite result using these rules.\n\n" + fullSuiteRules
