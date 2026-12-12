package agent

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/task"
)

const blockedWire = `{"status":"blocked","summary":"s","prNumber":null,"prUrl":null,"validation":[],
"questions":[{"issue":"Should retries apply to 4xx?","context":"Retries 5xx only.",
"options":[{"label":"A","description":"5xx only"},{"label":"B","description":"4xx + 5xx"}],
"recommendation":"A","impactIfWrong":"Repeated client errors."},
{"issue":"Cap the retry count?","context":"No cap today.",
"options":[{"label":"A","description":"3 tries"},{"label":"B","description":"no cap"}],
"recommendation":"A","impactIfWrong":"Unbounded retries."}]}`

func TestParseOutcomeBlocked(t *testing.T) {
	got, err := ParseOutcome([]byte(blockedWire))
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != Blocked || len(got.Questions) != 2 || got.Questions[0].Recommendation != "A" || got.Questions[1].Issue != "Cap the retry count?" {
		t.Fatalf("got %+v", got)
	}
}

func TestParseOutcomePROpened(t *testing.T) {
	_, err := ParseOutcome([]byte(`{"status":"pr_opened","summary":"s","prNumber":912,"prUrl":"u","validation":[],"questions":[]}`))
	if err == nil || !strings.Contains(err.Error(), "validation") {
		t.Fatalf("empty validation err = %v", err)
	}
	got, err := ParseOutcome([]byte(`{"status":"pr_opened","summary":"s","prNumber":null,"prUrl":null,"validation":[{"command":"go test ./...","passed":true}],"questions":[]}`))
	if err != nil || got.PRNumber != 0 || len(got.Validation) != 1 {
		t.Fatalf("missing number must parse as 0 for branch lookup: %+v %v", got, err)
	}
}

func TestParseOutcomePlanned(t *testing.T) {
	got, err := ParseOutcome([]byte(`{"status":"planned","summary":"s","prNumber":null,"prUrl":null,"validation":[],"questions":[],
"documents":{"prd":"p","plan":"### Task 1"}}`))
	if err != nil || got.Status != Planned || got.Documents[task.PRD] != "p" || got.Documents[task.ImplementationPlan] != "### Task 1" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := ParseOutcome([]byte(`{"status":"planned","summary":"s","documents":null}`)); err == nil || !strings.Contains(err.Error(), "no documents") {
		t.Errorf("planned without documents err = %v", err)
	}
}

func TestParseOutcomeRequiresAnIssueBriefForConfirmation(t *testing.T) {
	const wire = `{"status":"confirmed_plan","summary":"Confirmed","confirmedPlan":{"plan":"Add retries.","acceptance":"Retry 5xx only.","decisions":"Leave 4xx alone."`
	const brief = "Failed requests need retries. Retry 5xx only. This replaces the request to retry every failure."
	got, err := ParseOutcome([]byte(wire + `,"issueBrief":"` + brief + `"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.ConfirmedPlan == nil || got.ConfirmedPlan.IssueBrief != brief || got.ConfirmedPlan.Decisions != "Leave 4xx alone." {
		t.Fatalf("confirmation = %+v", got.ConfirmedPlan)
	}
	for _, field := range []string{"", `,"issueBrief":""`, `,"issueBrief":" \n "`} {
		if _, err := ParseOutcome([]byte(wire + field + "}}")); err == nil || !strings.Contains(err.Error(), "issue brief") {
			t.Errorf("confirmation with field %q returned %v", field, err)
		}
	}
}

// A document already on the issue may come back empty to keep its comment. The runner
// knows which documents exist, so it rejects an empty one that has no comment.
func TestParseOutcomePlannedKeepsAnEmptyDocumentForTheRunner(t *testing.T) {
	got, err := ParseOutcome([]byte(`{"status":"planned","summary":"s","documents":{"prd":" ","plan":"p"}}`))
	if err != nil || got.Documents[task.PRD] != " " || got.Documents[task.ImplementationPlan] != "p" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestParseOutcomeCheckpointRequiresNextObjectiveAndPassingValidation(t *testing.T) {
	valid := `{"status":"checkpoint","summary":"committed the first part","nextObjective":"Add the log pager","prNumber":null,"prUrl":null,"validation":[{"command":"go test ./...","passed":true}],"questions":[],"documents":null}`
	got, err := ParseOutcome([]byte(valid))
	if err != nil || got.Status != Checkpoint || got.NextObjective != "Add the log pager" || len(got.Validation) != 1 {
		t.Fatalf("checkpoint = %+v, %v", got, err)
	}
	for name, wire := range map[string]string{
		"missing next objective": strings.Replace(valid, `"Add the log pager"`, "null", 1),
		"failed validation":      strings.Replace(valid, `"passed":true`, `"passed":false`, 1),
		"no validation":          strings.Replace(valid, `[{"command":"go test ./...","passed":true}]`, `[]`, 1),
	} {
		if _, err := ParseOutcome([]byte(wire)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestParseOutcomeCheckpointPreservesLongNextObjective(t *testing.T) {
	next := strings.Repeat("Continue the next planned task. ", 30)
	raw, err := json.Marshal(map[string]any{
		"status": "checkpoint", "summary": "committed the first part", "nextObjective": next,
		"validation": []task.Check{{Command: "go test ./...", Passed: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseOutcome(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.NextObjective != strings.TrimSpace(next) {
		t.Fatalf("checkpoint objective was truncated: %q", got.NextObjective)
	}
}

func TestParseOutcomePreservesFailedCheckpointChecksForRepair(t *testing.T) {
	raw := []byte(`{"status":"checkpoint","summary":"committed","nextObjective":"Continue work","prNumber":null,"prUrl":null,"validation":[{"command":"pnpm test","passed":true},{"command":"pnpm lint","passed":false}],"questions":[],"documents":null}`)
	got, err := ParseOutcome(raw)
	var failed *CheckpointValidationError
	if !errors.As(err, &failed) || len(failed.Failed) != 1 || failed.Failed[0] != "pnpm lint" {
		t.Fatalf("failed checks = %+v, err = %v", failed, err)
	}
	if got.Status != Checkpoint || len(got.Validation) != 2 || got.NextObjective != "Continue work" {
		t.Fatalf("repairable checkpoint lost: %+v", got)
	}
}

func TestImplementationPromptContinuesThroughRoutineCommits(t *testing.T) {
	b := localBrief()
	b.PlanText = "1. Add the page.\n2. Add the log pager."
	p := ImplementationPrompt(b)
	for _, want := range []string{
		"Keep working through the plan in this call",
		"Commit tested parts as you go",
		`status "checkpoint" only when you need to end this call and hand off unfinished work`,
		`"checkpoint" for a deliberate handoff after committing a tested part`,
		"it starts a fresh session",
		`When the whole change is ready, report "review_ready"`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("implementation prompt lacks %q", want)
		}
	}
}

func TestImplementationPromptOffersCheckpointsOnlyBeforeAPullRequest(t *testing.T) {
	b := TaskBrief{Key: task.Key{Repo: "a/b", Number: 7}, IssueBody: "A detailed issue body", Branch: "feat/7", BaseBranch: "main", Worktree: "/wt"}
	if p := ImplementationPrompt(b); !strings.Contains(p, `status "checkpoint"`) {
		t.Fatal("initial implementation prompt lacks checkpoint guidance")
	}
	b.CheckpointHead, b.NextObjective = "abc123", "Add the log pager"
	if p := ImplementationPrompt(b); !strings.Contains(p, "Add the log pager") || strings.Contains(p, "A detailed issue body") {
		t.Fatal("checkpoint continuation did not use the small handoff")
	}
	b.PR = 912
	if p := ImplementationPrompt(b); strings.Contains(p, `status "checkpoint"`) {
		t.Fatal("PR feedback prompt offered checkpoints")
	}
	b.PR, b.Planning = 0, true
	if p := ImplementationPrompt(b); strings.Contains(p, `status "checkpoint"`) {
		t.Fatal("planning prompt offered checkpoints")
	}
}

func TestParseOutcomeRejectsSingleOptionQuestion(t *testing.T) {
	wire := `{"status":"blocked","summary":"s","prNumber":null,"prUrl":null,"validation":[],
"questions":[{"issue":"q","context":"c","options":[{"label":"A","description":"only"}],"recommendation":"A","impactIfWrong":"i"}]}`
	if _, err := ParseOutcome([]byte(wire)); err == nil || !strings.Contains(err.Error(), "two options") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseOutcomeRejectsUnknownStatus(t *testing.T) {
	if _, err := ParseOutcome([]byte(`{"status":"thinking","summary":"s"}`)); err == nil {
		t.Fatal("accepted unknown status")
	}
}

// Codex --output-schema is strict: every object must require all its properties and forbid extras.
func TestSchemasAreStrictModeCompatible(t *testing.T) {
	for name, schema := range map[string][]byte{"outcome": OutcomeSchema, "review": ReviewSchema, "selection": SelectionSchema} {
		t.Run(name, func(t *testing.T) { checkStrict(t, schema) })
	}
}

func checkStrict(t *testing.T, schema []byte) {
	var root any
	if err := json.Unmarshal(schema, &root); err != nil {
		t.Fatal(err)
	}
	var visit func(path string, n any)
	visit = func(path string, n any) {
		switch v := n.(type) {
		case map[string]any:
			if props, ok := v["properties"].(map[string]any); ok {
				if v["additionalProperties"] != false {
					t.Errorf("%s: additionalProperties must be false", path)
				}
				var req []string
				for _, r := range v["required"].([]any) {
					req = append(req, r.(string))
				}
				for k := range props {
					if !slices.Contains(req, k) {
						t.Errorf("%s: property %q not required", path, k)
					}
				}
			}
			for k, c := range v {
				visit(path+"."+k, c)
			}
		case []any:
			for _, c := range v {
				visit(path+"[]", c)
			}
		}
	}
	visit("$", root)
}

func TestReviewerIsTheOtherAgent(t *testing.T) {
	if task.Claude.Reviewer() != task.Codex || task.Codex.Reviewer() != task.Claude {
		t.Fatal("reviewer must be the competing agent")
	}
}

func TestParseReview(t *testing.T) {
	clean, err := ParseReview([]byte(`{"verdict":"clean","summary":"ok","findings":[]}`))
	if err != nil || !clean.Clean {
		t.Fatalf("clean: %+v %v", clean, err)
	}
	cr, err := ParseReview([]byte(`{"verdict":"changes_requested","summary":"s","findings":[{"category":"defect","severity":"blocking","file":"a.go","line":12,"summary":"nil deref","detail":"d"},{"category":"defect","severity":"should_fix","file":null,"line":null,"summary":"missing test","detail":""}]}`))
	if err != nil || cr.Clean || len(cr.Findings) != 2 || cr.Findings[0].Line != 12 || cr.Findings[1].File != "" {
		t.Fatalf("changes: %+v %v", cr, err)
	}
	for _, bad := range []string{
		`{"verdict":"clean","summary":"s","findings":[{"category":"defect","severity":"blocking","file":null,"line":null,"summary":"x","detail":""}]}`,
		`{"verdict":"changes_requested","summary":"s","findings":[]}`,
		`{"verdict":"lgtm","summary":"s","findings":[]}`,
		`{"verdict":"changes_requested","summary":"s","findings":[{"category":"defect","severity":"nit","file":null,"line":null,"summary":"x","detail":""}]}`,
	} {
		if _, err := ParseReview([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestParseOutcomeRejectsBlockedWithoutQuestions(t *testing.T) {
	wire := `{"status":"blocked","summary":"s","prNumber":null,"prUrl":null,"validation":[],"questions":[]}`
	if _, err := ParseOutcome([]byte(wire)); err == nil || !strings.Contains(err.Error(), "no questions") {
		t.Fatalf("err = %v", err)
	}
}

func TestFeedbackMessageNamesEachCommentAndItsReply(t *testing.T) {
	items := []FeedbackItem{
		{Kind: task.ReviewComment, ID: 5502, Author: "brymartinez", Body: "## Still wrong\nThis retries 4xx.",
			URL: "https://github.com/a/b/pull/912#discussion_r5502", Path: "retry.go", Line: 42, InReplyTo: 5501},
		{Kind: task.IssueComment, ID: 4401, Author: "dependabot[bot]", Body: "Bump the dep first.",
			URL: "https://github.com/a/b/pull/912#issuecomment-4401"},
		{Kind: task.ReviewSummary, ID: 6601, Author: "brymartinez", Body: "Two things.",
			URL: "https://github.com/a/b/pull/912#pullrequestreview-6601"},
	}
	got := FeedbackMessage("a/b", 912, items)
	for _, want := range []string{
		"has 3 comments you have not answered",
		ReplyMarker,
		// An inline reply goes to the thread's first comment, not to the reply itself.
		`gh api --method POST repos/a/b/pulls/912/comments/5501/replies -f body="..."`,
		"1. brymartinez, a reply in an inline thread on retry.go:42",
		"2. dependabot[bot], a comment on the pull request",
		"3. brymartinez, a review summary",
		`gh api --method POST repos/a/b/issues/912/comments -f body="..."`,
		// The comment's own Markdown is quoted, so it cannot read as an instruction.
		"> ## Still wrong\n> This retries 4xx.",
		`end with the JSON outcome "pr_opened" for PR #912`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("message missing %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, ReplyMarker); n != 1 {
		t.Errorf("the reply marker is stated %d times, want once", n)
	}
}

func TestImplementationPromptCarriesFeedbackForAFreshTurn(t *testing.T) {
	got := ImplementationPrompt(TaskBrief{
		Key: task.Key{Repo: "a/b", Number: 7}, Title: "Add retries", PR: 912,
		Feedback: []FeedbackItem{{Kind: task.IssueComment, ID: 4401, Author: "brymartinez", Body: "Cap it.", URL: "https://x"}},
	})
	for _, want := range []string{"## Pull request feedback", "comments on pull request #912", ReplyMarker, "> Cap it."} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q:\n%s", want, got)
		}
	}
}

func TestMergeMessage(t *testing.T) {
	got := MergeMessage("feat/7-retries", "main", []string{"go.mod", "retry.go"})
	for _, want := range []string{"- go.mod\n", "- retry.go\n", "`git merge origin/main` on feat/7-retries", "Never rebase", "never force-push",
		"do not run `git merge --abort`", "Leave the merge in progress", `end with "blocked"`, "I resolved the files; verify, commit, push", "pr_opened"} {
		if !strings.Contains(got, want) {
			t.Errorf("merge message missing %q:\n%s", want, got)
		}
	}
}

func TestImplementationPromptMergeSection(t *testing.T) {
	b := TaskBrief{Key: task.Key{Repo: "a/b", Number: 7}, Branch: "feat/7-retries", BaseBranch: "main"}
	if got := ImplementationPrompt(b); strings.Contains(got, "## Merge conflicts") {
		t.Errorf("merge section without a merge:\n%s", got)
	}
	b.Merge = &MergeBrief{Base: "main", Files: []string{"retry.go"}}
	got := ImplementationPrompt(b)
	for _, want := range []string{"## Merge conflicts", "- retry.go\n", "`git merge origin/main`", "Never rebase"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q:\n%s", want, got)
		}
	}
}

func TestParseOutcomeReviewReadyNeedsAProposedPRAndPassingValidation(t *testing.T) {
	valid := `{"status":"review_ready","summary":"committed the change","nextObjective":null,"prNumber":null,"prUrl":null,"validation":[{"command":"go test ./...","passed":true}],"questions":[],"documents":null,"prTitle":" feat: retry 5xx ","prBody":"## Problem\n\nRetries.\n\nCloses #7\n"}`
	got, err := ParseOutcome([]byte(valid))
	if err != nil || got.Status != ReviewReady || got.PRTitle != "feat: retry 5xx" || got.PRBody != "## Problem\n\nRetries.\n\nCloses #7" || len(got.Validation) != 1 {
		t.Fatalf("review_ready = %+v, %v", got, err)
	}
	for name, wire := range map[string]string{
		"missing title":     strings.Replace(valid, `" feat: retry 5xx "`, "null", 1),
		"blank description": strings.Replace(valid, `"## Problem\n\nRetries.\n\nCloses #7\n"`, `"  "`, 1),
		"failed validation": strings.Replace(valid, `"passed":true`, `"passed":false`, 1),
		"no validation":     strings.Replace(valid, `[{"command":"go test ./...","passed":true}]`, `[]`, 1),
		"a PR number":       strings.Replace(valid, `"prNumber":null`, `"prNumber":12`, 1),
		"a PR URL":          strings.Replace(valid, `"prUrl":null`, `"prUrl":"u"`, 1),
	} {
		if _, err := ParseOutcome([]byte(wire)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestParseOutcomeIgnoresHistoricalClaims(t *testing.T) {
	got, err := ParseOutcome([]byte(`{"status":"pr_opened","summary":"s","prNumber":912,"prUrl":"u","validation":[{"command":"go test ./...","passed":true}],"claims":[{"criteria":["AC1"]}]}`))
	if err != nil || got.Status != PROpened || got.PRNumber != 912 || len(got.Validation) != 1 {
		t.Fatalf("outcome = %+v, err = %v", got, err)
	}
}

func TestParseOutcomeReadsCheckScopes(t *testing.T) {
	got, err := ParseOutcome([]byte(`{"status":"pr_opened","summary":"s","prNumber":912,"prUrl":"u","questions":[],
"validation":[{"command":"go test ./internal/app","passed":true,"scope":"focused"},{"command":"go test ./...","passed":true,"scope":"full"},{"command":"go vet ./...","passed":true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []task.CheckScope{task.FocusedCheck, task.FullCheck, task.FocusedCheck}
	for i, c := range got.Validation {
		if c.Scope != want[i] {
			t.Errorf("check %d scope = %q, want %q", i, c.Scope, want[i])
		}
	}
	_, err = ParseOutcome([]byte(`{"status":"pr_opened","summary":"s","prNumber":912,"prUrl":"u","questions":[],"validation":[{"command":"go test ./...","passed":true,"scope":"everything"}]}`))
	if err == nil || !strings.Contains(err.Error(), "everything") {
		t.Fatalf("unknown scope err = %v", err)
	}
}

func TestParseOutcomeReadsAFullSuiteReport(t *testing.T) {
	const prefix = `{"status":"review_ready","summary":"s","prTitle":"feat: x","prBody":"Closes #7","validation":[{"command":"go test ./...","passed":true,"scope":"full"}],"fullSuite":`
	got, err := ParseOutcome([]byte(prefix + `{"status":"run","revision":" abc123 ","docOnly":[{"path":"docs/guide.md","evidence":"no test or build reads docs/"}],"explanation":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	if f := got.FullSuite; f == nil || f.Status != FullSuiteRun || f.Revision != "abc123" || len(f.DocOnly) != 1 || f.DocOnly[0].Path != "docs/guide.md" {
		t.Fatalf("full suite = %+v", got.FullSuite)
	}
	got, err = ParseOutcome([]byte(prefix + `{"status":"unavailable","revision":null,"docOnly":null,"explanation":"the repository documents no test command"}}`))
	if err != nil || got.FullSuite == nil || got.FullSuite.Status != FullSuiteUnavailable || got.FullSuite.Explanation != "the repository documents no test command" {
		t.Fatalf("unavailable = %+v, %v", got.FullSuite, err)
	}
	for _, absent := range []string{`null}`, `null,"x":0}`} {
		if got, err := ParseOutcome([]byte(prefix + absent)); err != nil || got.FullSuite != nil {
			t.Errorf("absent report = %+v, %v", got.FullSuite, err)
		}
	}
	for name, report := range map[string]string{
		"a run without a revision":          `{"status":"run","revision":" ","docOnly":[],"explanation":null}`,
		"an unavailable suite unexplained":  `{"status":"unavailable","revision":null,"docOnly":null,"explanation":" "}`,
		"a documentation-only path unnamed": `{"status":"run","revision":"abc","docOnly":[{"path":"","evidence":"e"}],"explanation":null}`,
		"an unknown status":                 `{"status":"skipped","revision":"abc","docOnly":[],"explanation":null}`,
	} {
		if _, err := ParseOutcome([]byte(prefix + report + `}`)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Evidence is the implementer's judgment. An empty entry leaves its path uncovered for
// the runner to report, rather than failing the turn's output.
func TestParseOutcomeKeepsEmptyEvidenceForTheRunnerToJudge(t *testing.T) {
	got, err := ParseOutcome([]byte(`{"status":"pr_opened","summary":"s","prNumber":9,"prUrl":"u","validation":[{"command":"go test ./...","passed":true,"scope":"full"}],
"fullSuite":{"status":"run","revision":"abc","docOnly":[{"path":"README.md","evidence":" "}],"explanation":null}}`))
	if err != nil || got.FullSuite == nil || len(got.FullSuite.DocOnly) != 1 {
		t.Fatalf("got %+v, %v", got.FullSuite, err)
	}
}

func TestParseOutcomeIgnoresAFullSuiteReportOnACheckpoint(t *testing.T) {
	got, err := ParseOutcome([]byte(`{"status":"checkpoint","summary":"s","nextObjective":"next part","validation":[{"command":"go test ./internal/app","passed":true,"scope":"focused"}],
"fullSuite":{"status":"bogus","revision":null,"docOnly":null,"explanation":null}}`))
	if err != nil || got.FullSuite != nil {
		t.Fatalf("checkpoint = %+v, %v", got.FullSuite, err)
	}
}

func TestOutcomeSchemaRequiresANullableFullSuiteAndCheckScopes(t *testing.T) {
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type     json.RawMessage `json:"type"`
			Required []string        `json:"required"`
			Items    struct {
				Required []string `json:"required"`
			} `json:"items"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(OutcomeSchema), &schema); err != nil {
		t.Fatal(err)
	}
	full, ok := schema.Properties["fullSuite"]
	var types []string
	_ = json.Unmarshal(full.Type, &types)
	if !ok || !slices.Contains(schema.Required, "fullSuite") || !slices.Equal(types, []string{"object", "null"}) {
		t.Fatalf("fullSuite schema = %+v, required %v", full, schema.Required)
	}
	for _, field := range []string{"status", "revision", "docOnly", "explanation"} {
		if !slices.Contains(full.Required, field) {
			t.Errorf("fullSuite does not require %s", field)
		}
	}
	for _, field := range []string{"scope", "baselineEvidence"} {
		if !slices.Contains(schema.Properties["validation"].Items.Required, field) {
			t.Errorf("a check does not require %s", field)
		}
	}
}

func TestParseOutcomeReviewAssessmentRequiresNumberedReasons(t *testing.T) {
	base := `{"status":"pr_opened","summary":"The existing guard disproves the finding","validation":[{"command":"go test ./...","passed":true}],"reviewAssessment":%s}`
	for _, raw := range []string{
		`{"round":0,"rejected":[{"finding":1,"reason":"guard exists"}]}`,
		`{"round":1,"rejected":[{"finding":0,"reason":"guard exists"}]}`,
		`{"round":1,"rejected":[{"finding":1,"reason":" "}]}`,
		`{"round":1,"rejected":[{"finding":1,"reason":"guard exists"},{"finding":1,"reason":"duplicate"}]}`,
	} {
		if _, err := ParseOutcome([]byte(strings.Replace(base, "%s", raw, 1))); err == nil {
			t.Fatalf("invalid assessment accepted: %s", raw)
		}
	}
	raw := `{"round":3,"rejected":[{"finding":1,"reason":"The caller checks this input in retry.go:20"}]}`
	got, err := ParseOutcome([]byte(strings.Replace(base, "%s", raw, 1)))
	if err != nil || got.ReviewAssessment == nil || got.ReviewAssessment.Round != 3 {
		t.Fatalf("assessment lost: %+v %v", got, err)
	}
}

func TestParseOutcomeAcceptsAllFindingsFixedAssessment(t *testing.T) {
	raw := []byte(`{"status":"review_ready","summary":"Finding 1 is valid and fixed","reviewAssessment":{"round":6,"rejected":[]},"prTitle":"fix: preserve saved figures","prBody":"Preserve saved figures on polls.","validation":[{"command":"focused checks","passed":true,"scope":"focused"}]}`)
	got, err := ParseOutcome(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ReviewReady || got.ReviewAssessment == nil || got.ReviewAssessment.Round != 6 || len(got.ReviewAssessment.Rejected) != 0 {
		t.Fatalf("all-fixed assessment lost: %+v", got)
	}
}

func TestReviewReadyAllowsOnlyReportedBaselineFailures(t *testing.T) {
	const payload = `{"status":"review_ready","summary":"s","prTitle":"feat: x","prBody":"Closes #7",
	"validation":[{"command":"go test ./...","passed":false,"scope":"full","baselineEvidence":"The candidate and base logs show the same failure"}],
	"fullSuite":{"status":"baseline_failure","revision":"1234567","baseRevision":"7654321",
	"docOnly":[],"explanation":"go test ./... failed identically on the unchanged base"}}`
	got, err := ParseOutcome([]byte(payload))
	if err != nil || got.FullSuite == nil || got.FullSuite.BaseRevision != "7654321" || got.Validation[0].Passed ||
		got.Validation[0].BaselineEvidence != "The candidate and base logs show the same failure" {
		t.Fatalf("baseline failure = %+v, %v", got, err)
	}
	for name, input := range map[string]string{
		"missing base":     strings.Replace(payload, `"baseRevision":"7654321"`, `"baseRevision":null`, 1),
		"ordinary failure": strings.Replace(payload, `"status":"baseline_failure"`, `"status":"run"`, 1),
	} {
		if _, err := ParseOutcome([]byte(input)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestParsePreparedPlan(t *testing.T) {
	out, err := ParseOutcome([]byte(`{"status":"planned","summary":"ready","preparedPlan":{
		"steps":["Update retry handling","Add coverage"],
		"criteria":[{"requirement":"Retry 5xx","verification":"Run TestRetry"}]
	}}`))
	if err != nil || out.PreparedPlan == nil || out.PreparedPlan.Criteria[0].ID != "AC-1" {
		t.Fatalf("prepared plan = %+v, %v", out, err)
	}
	_, err = ParseOutcome([]byte(`{"status":"planned","summary":"ready","preparedPlan":{
		"steps":["Update retry handling"],"criteria":[{"requirement":"Retry 5xx"}]
	}}`))
	if err == nil {
		t.Fatal("accepted a criterion without a verification method")
	}
}
