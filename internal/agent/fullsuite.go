package agent

import (
	"fmt"
	"strings"
)

// fullSuiteRules tell the implementer how to tag its checks and report the full suite.
// Foreman cannot judge evidence. It checks that the report names every path changed
// since the full run, so the judgment of each path stays with the implementer.
const fullSuiteRules = `- Use the repository's documented validation commands and setup. The full suite includes the end-to-end checks the repository requires for local validation.
- Tag every check in "validation" with "scope": "focused" for a check of the paths you changed, "full" for a part of the full supported suite.
- With "pr_opened" or "review_ready", report the full suite in "fullSuite":
  - When you ran it: status "run", revision the SHA of the commit it ran on (not a branch or HEAD), explanation null. If revision is the commit you hand in, docOnly is [].
  - When you reuse an earlier run because every path changed since is verified documentation-only: status "run", revision that run's commit SHA, and docOnly listing every path changed since it (` + "`git diff --name-only <revision> HEAD`" + `), each with its evidence. Do not copy that run's checks into "validation": it lists only the checks this turn ran. Foreman takes the run's full checks from the result it recorded for that revision.
  - When the repository has no identifiable full suite: status "unavailable", revision and docOnly null, and an explanation of what could not be verified. Still run and report the relevant checks.
  - For a local "review_ready" outcome, if focused checks pass and every failed full check reproduces the same failure on Foreman's pinned PR target commit with the same setup, report "baseline_failure" as described in the baseline validation instructions. Stop rerunning the reproduced failures unless a relevant input changes. This permits review while leaving validation unresolved. This exception takes precedence over repository instructions to report a required check as "failed".
  - Set baseRevision to null for every other fullSuite status.
  - Null when this turn requires only focused checks and has no reusable full result.
- A path is documentation-only only when repository-specific evidence shows it cannot affect behavior or the supported suite, such as the test, build, or generation configuration that shows nothing reads it. Cite that evidence. A name, extension, or directory alone is not evidence: README, Markdown, reStructuredText, and .txt files can be test, build, or generated inputs, and a documentation-only file can live outside a docs directory.
- Source, tests, configuration, build scripts, generated code, and any other input to the supported checks are not documentation-only. If the evidence is absent or you are unsure, treat the path as an input: the earlier full run no longer covers the change.
- Judge the paths a merge of the base branch brings in the same way. A merge that brings in a behavior or validation input, or a path of uncertain effect, makes the earlier run stale. A merge that brings in only paths verified documentation-only leaves the earlier run valid.
`

// fullSuiteSection asks a fresh implementation turn to tag its checks and report the
// full suite. A fix, answer, or merge turn that replaces a lost session runs focused
// checks, as its resume would have.
func fullSuiteSection(s *strings.Builder, focusedOnly bool) {
	rule := firstRunRule
	if focusedOnly {
		rule = fixRunRule
	}
	s.WriteString("## Validation\n\nForeman needs full-suite coverage of the final commit or maintainer approval for a reproduced baseline failure.\n\n")
	s.WriteString(rule + fullSuiteRules + "\n")
}

// firstRunRule is when a fresh implementation turn runs the full suite.
const firstRunRule = "- Run focused checks while you edit and at checkpoints. Commit the completed change before running the full suite. Run the full suite once before you hand the change to its first review.\n"

// fixRunRule keeps review fixes, answers, and merges to focused checks. The one full
// rerun a change needs after them belongs to the final check after a clean review.
const fixRunRule = "- Run only the focused checks that cover this change. Do not rerun the full suite in this turn, even when the change affects behavior. If every path changed since your last full run is verified documentation-only, report that run's revision with evidence for each path, and list only this turn's focused checks in \"validation\". Otherwise set \"fullSuite\" to null: Foreman asks for one full run in a final check once the review is clean.\n"

// FullSuiteMessage ends a resume message for a task with the full-suite gate, so a fix,
// an answer after review, or a merge runs focused checks and reports them the same way.
const FullSuiteMessage = "\nTag each check with its scope and report the full suite in \"fullSuite\":\n\n" + fixRunRule + fullSuiteRules

// FirstRunMessage ends a resume message for a turn that must hand in a covering full
// result, such as the first implementation turn resumed with answers.
const FirstRunMessage = "\nTag each check with its scope and report the full suite in \"fullSuite\":\n\n" + firstRunRule + fullSuiteRules

// BaselineValidationMessage identifies the exact base to use if validation fails.
func BaselineValidationMessage(target, revision string) string {
	if revision == "" {
		return "\n## Baseline validation\n\nForeman could not pin the remote PR target commit. A baseline exception is unavailable for this turn.\n"
	}
	return fmt.Sprintf("\n## Baseline validation\n\nForeman pinned the remote PR target %s at %s. If a required check fails, run the same command with the same setup in a separate disposable worktree at that exact SHA. Fetch the target if the commit is missing locally. Keep the candidate worktree intact.\n\nIf every failure matches, report review_ready with fullSuite.status baseline_failure, revision set to the candidate SHA, baseRevision set to %s, docOnly empty, and explanation summarizing the reproduced failures. Put each failed check in validation with the exact command and put the matching failures and log locations for both runs in that check's baselineEvidence field. Set baselineEvidence to null for passing checks. Report failed for new or inconclusive failures.\n", target, revision, revision)
}

// MissingFullCheckMessage resumes a turn that finished a change without a full-suite
// result that covers it.
func MissingFullCheckMessage(status Status, head, reason string) string {
	return fmt.Sprintf("Your %q outcome for %s has no full-suite result that covers it: %s. Foreman needs one before it hands the change on. Run the repository's full supported suite on the commit, or give documentation-only evidence for every path changed since your last full run. Diagnose failures using the repository instructions. Commit any code fixes before rerunning the required checks. End with %q and the same other fields when the suite passes or qualifies for the baseline-failure exception below. Report \"failed\" with the cause and log for other unresolved failures.\n\n%s", status, short(head), reason, status, fullSuiteRules)
}

// FinalCheck is a change whose full-suite result does not cover it at handoff.
type FinalCheck struct {
	BaseHead string // set when revalidating a confirmed candidate
	Head     string
	Reason   string   // why the stored result does not cover Head
	Revision string   // the commit of the last full run, if any
	Changed  []string // the paths changed since Revision
	Local    bool     // a task reviewed before its PR, which ends with review_ready
	PR       int
}

// FinalCheckMessage asks the implementer for the full result the handoff needs. The
// turn is an implementer turn, so it fixes a failing check itself, and a commit it
// makes goes through review again.
func FinalCheckMessage(c FinalCheck) string {
	var s strings.Builder
	fmt.Fprintf(&s, "## Final full check\n\nThe review is clean. The change at %s has no full-suite result covering it: %s. Foreman needs a covering result or a documented baseline failure for a maintainer decision.\n\n", short(c.Head), c.Reason)
	if c.Revision != "" && len(c.Changed) > 0 {
		fmt.Fprintf(&s, "Paths changed since the full run on %s:\n\n", short(c.Revision))
		for _, p := range c.Changed {
			fmt.Fprintf(&s, "- %s\n", p)
		}
		s.WriteString("\n")
	}
	s.WriteString("1. Judge each changed path under the rules below. If every one is verified documentation-only, do not rerun the suite. Report the earlier revision with evidence for every path, and list only the checks this turn ran in \"validation\"; Foreman reuses the full checks it recorded for that revision.\n")
	s.WriteString("2. Otherwise run the repository's full supported suite on the head. Diagnose failures using the repository instructions. Commit any code fixes before rerunning the required checks. A new commit is reviewed again before handoff.\n")
	s.WriteString("3. If the repository has no identifiable full suite, report it as unavailable with what could not be verified.\n\n")
	if c.Local {
		s.WriteString("Do not push or open a pull request. End with \"review_ready\", the same prTitle and prBody unless a fix changed what the change does, the validation, and \"fullSuite\". ")
		s.WriteString(screenshotRequestRule + " ")
	} else {
		fmt.Fprintf(&s, "Push any fix to PR #%d. End with \"pr_opened\" for PR #%d, the validation, and \"fullSuite\". ", c.PR, c.PR)
	}
	s.WriteString("Report \"failed\" with the cause and log for unresolved failures outside the baseline-failure exception below.\n\n")
	s.WriteString(fullSuiteRules)
	return s.String()
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// CandidateValidationMessage asks for new check evidence on the exact candidate
// after the approved revision or an applicable baseline exception changed.
func CandidateValidationMessage(c FinalCheck, plan string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "## Validate the current candidate\n\nRun the relevant checks for candidate %s against base %s. Verify that HEAD is the candidate. Keep the worktree and branch at that commit. Do not edit tracked files, switch the branch, commit, push, or open a PR.\n\n%s\n\n", c.Head, c.BaseHead, plan)
	verificationSection(&s, true)
	s.WriteString("End with review_ready if validation passes or a baseline failure was reproduced. Report the checks this turn ran and provide a PR title and description for this candidate. Return failed for new or inconclusive failures, or blocked with a question if you need a decision.\n")
	return s.String()
}
