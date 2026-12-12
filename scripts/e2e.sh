#!/usr/bin/env bash
# End-to-end checks for the built binary. Everything runs in a temporary directory
# against a local bare git origin, a stand-in gh, and stub agents, so no real
# repository, GitHub account, or model is touched. The dashboard is driven in a
# pseudo-terminal by scripts/tui-drive.py, which needs python3.
#
#   scripts/e2e.sh            run the current workflow scenarios
#   scripts/e2e.sh simplified run the normal PR and manual handoff only
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/foreman-e2e.XXXXXX")
listeners=
trap '[ -z "$listeners" ] || { kill $listeners 2>/dev/null; wait $listeners 2>/dev/null || true; }; if [ -n "${E2E_KEEP:-}" ]; then echo "kept $work"; else for i in 1 2 3 4 5; do rm -rf "$work" 2>/dev/null && break; sleep 0.1; done; fi' EXIT
failures=0

go build -o "$work/foreman" "$root/cmd/foreman"

pass() { printf '  ok   %s\n' "$1"; }
fail() { printf '  FAIL %s\n' "$1"; failures=$((failures + 1)); }
# Tasks live in the SQLite database. sync_tasks refreshes tasks/ with the one-way
# Markdown export, so the checks below can read a task as text. A sandbox with no
# database yet has nothing to export.
sync_tasks() {
	[ -n "${sandbox:-}" ] && [ -e "$sandbox/foreman.db" ] && [ -d "$sandbox/tasks" ] || return 0
	(cd "${FOREMAN_CWD:-$sandbox}" && "$work/foreman" export markdown "$sandbox/tasks" >/dev/null 2>&1) || true
}
check() { # check <description> <command...>
	local what=$1
	shift
	sync_tasks
	if "$@" >/dev/null 2>&1; then pass "$what"; else fail "$what"; fi
}
contains() { grep -qF -- "$2" "$1"; }
eventually() { # eventually <seconds> <command...>
	local end=$((SECONDS + $1))
	shift
	sync_tasks
	until "$@"; do
		[ $SECONDS -lt $end ] || return 1
		sleep 0.1
		sync_tasks
	done
}

foreman() { (cd "${FOREMAN_CWD:-$sandbox}" && "$work/foreman" "$@"); }

# dash [flags --] [steps...] opens the dashboard in a pseudo-terminal and plays the
# steps through scripts/tui-drive.py. Auto mode is off unless a flag says otherwise,
# and HOME points into the sandbox, so the saved auto choice stays there.
dash() {
	local flags=()
	while [ $# -gt 0 ] && [ "$1" != -- ]; do flags+=("$1"); shift; done
	[ ${#flags[@]} -gt 0 ] || flags=(--no-auto)
	local rc=0
	(cd "${FOREMAN_CWD:-$sandbox}" && HOME="$sandbox/home" python3 "$root/scripts/tui-drive.py" "$work/foreman" "${flags[@]}" "$@") || rc=$?
	sync_tasks
	return $rc
}

# check runs commands through bash -c too, so they can use dash.
export -f dash sync_tasks
export root work

# screen runs one GitHub refresh in the dashboard and prints what it shows.
screen() { dash -- refreshed print 2>/dev/null; }

# wait_status <text> [seconds] refreshes the dashboard until it shows text.
wait_status() {
	local want=$1 end=$((SECONDS + ${2:-20}))
	while :; do
		if screen | grep -F -- "$want" >/dev/null; then return 0; fi
		[ $SECONDS -lt $end ] || return 1
		sleep 0.1
	done
}

# assign <n>... adds issues to the assigned search, so the inbox offers them.
assign() {
	local n hits=
	printf '%s\n' "$@" >>"$state/assigned"
	for n in $(sort -un "$state/assigned"); do
		hits="$hits${hits:+,}$(hit acme/widgets "$n" "$(cat "$state/title-$n")")"
	done
	echo "[$hits]" >"$state/search-issues-assignee.json"
}

# start <n> delegates acme/widgets#n to Claude the way the developer does: select it
# in the inbox, press enter, pick Claude, and skip the context file.
start() {
	assign "$1"
	dash -- refreshed "pick=acme/widgets#$1" 'keys=\r1\r' confirm-branch "wait=Started acme/widgets#$1"
}

runner_pid() { sync_tasks; sed -n 's/^runner_pid: *//p' "$sandbox/tasks/acme-widgets-$1.md"; }
pid_gone() { ! kill -0 "$1" 2>/dev/null; }
agent_gone() { ! kill -0 -- "-$(cat "$state/$1-agent.pid")" 2>/dev/null; }
processes_gone() { pid_gone "$1" && agent_gone "$2"; }
stop_agent() { kill -TERM -- "-$(cat "$state/$1-agent.pid")" 2>/dev/null || true; }

# task <n> [keys] opens task #n's lower pane, presses keys there, and prints the screen.
task() {
	dash -- refreshed keys=l "pick=acme/widgets#$1" 'keys=\r'"${2:-}" sleep=0.3 print 2>/dev/null
}

# setup creates a fresh sandbox: origin, a checkout, stub tools, and config.
setup() {
	sandbox="$work/$1"
	state="$sandbox/state"
	mkdir -p "$sandbox/bin" "$state"
	git init -q --bare -b main "$sandbox/origin.git"
	git clone -q "$sandbox/origin.git" "$sandbox/checkout" 2>/dev/null
	(
		cd "$sandbox/checkout"
		git config user.email e2e@example.com
		git config user.name e2e
		echo "package widgets" >widgets.go
		git add . && git commit -qm init && git push -q origin main
	)
	export sandbox FOREMAN_CWD="$sandbox/checkout"

	cat >"$sandbox/config.yaml" <<EOF
database: $sandbox/foreman.db
triage_dir: $sandbox/triage
tasks_dir: $sandbox/tasks
worktrees_dir: $sandbox/worktrees
repositories_dir: $sandbox/repositories
log_dir: $sandbox/logs
knowledge_dir: $sandbox/knowledge
storage:
  backend: sqlite
models:
  planning:
    agent: claude
    model: sonnet
    reasoning_effort: medium
  implementation:
    agent: claude
    model: opus
    reasoning_effort: medium
  adversarial_review:
    agent: codex
    model: gpt-6-sol
    reasoning_effort: medium
notifications:
  enabled: false
EOF
	mkdir -p "$sandbox/tasks"
	export FOREMAN_CONFIG="$sandbox/config.yaml" E2E_STATE="$state" E2E_ORIGIN="$sandbox/origin.git"
	export PATH="$sandbox/bin:$PATH"

	unset FOREMAN_TASKS_DIR

	issue 42 "Add retries"
	echo '[]' >"$state/search-issues-assignee.json"
	echo '[]' >"$state/search-issues-mentions.json"
	echo '[]' >"$state/search-prs-review-requested.json"
	echo '[]' >"$state/search-prs-mentions.json"

	cat >"$sandbox/bin/gh" <<'EOF'
#!/usr/bin/env bash
# Stand-in gh: serves JSON from $E2E_STATE and records every call.
echo "gh $*" >>"$E2E_STATE/gh.log"
s=$E2E_STATE
case "$1 $2" in
"repo view")
	case "$PWD" in *acme-linear*) repo=acme/linear ;; *) repo=acme/widgets ;; esac
	printf '{"nameWithOwner":"%s","defaultBranchRef":{"name":"main"}}\n' "$repo" ;;
"repo clone") git clone -q "${E2E_CLONE_URL:-$E2E_ORIGIN}" "$4" ;;
"api user") cat "$s/gh-user.json" 2>/dev/null || echo '{"login":"octo-work","id":42}' ;;
"issue view") cat "$s/issue-$3.json" ;;
"pr view") cat "$s/pr-$3.json" ;;
"pr list") cat "$s/pr-list.json" 2>/dev/null || echo '[]' ;;
"pr checks")
	if [ -f "$s/checks.json" ]; then cat "$s/checks.json"; else echo "no checks reported on the 'x' branch" >&2; exit 1; fi ;;
"search issues" | "search prs")
	kind=$2
	for a in "$@"; do case $a in --assignee=*) f=assignee ;; --mentions=*) f=mentions ;; --review-requested=*) f=review-requested ;; esac; done
	cat "$s/search-$kind-$f.json" ;;
"api --method")
	# Issue comments: POST creates, PATCH edits. The body is stored for later reads.
	if [ "$3" = PATCH ]; then id=${4##*/}; else id=$(($(cat "$s/comment-seq" 2>/dev/null || echo 3000) + 1)); echo "$id" >"$s/comment-seq"; fi
	n=$(echo "$4" | sed -n 's#.*/issues/\([0-9]*\)/comments#\1#p')
	repo=$(echo "$4" | sed -n 's#repos/\([^/]*/[^/]*\)/issues/[0-9]*/comments#\1#p')
	printf '%s' "${6#body=}" >"$s/comment-$id.md"
	body=$(sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' "$s/comment-$id.md" | awk '{printf "%s\\n", $0}')
	# A reply in an inline thread answers that thread and nothing else.
	case "$4" in
	*/replies)
		printf '{"id":%s,"html_url":"https://github.com/acme/widgets/pull/0#discussion_r%s","body":"%s"}\n' "$id" "$id" "$body"
		exit 0 ;;
	esac
	# Posted issue and pull request comments join the next conversation read.
	conv="$s/conv-repos-$(echo "$repo" | tr '/' '-')-issues-$n-comments.json"
	if [ -f "$conv" ]; then url="https://github.com/$repo/pull/$n#issuecomment-$id"; else url="https://github.com/$repo/issues/$n#issuecomment-$id"; fi
	entry=$(printf '{"id":%s,"html_url":"%s","body":"%s","updated_at":"2026-10-01T10:00:00Z","user":{"login":"brymartinez"}}' "$id" "$url" "$body")
	cur=$(cat "$conv" 2>/dev/null || echo '[[]]')
	if [ "$cur" = "[[]]" ]; then printf '[[%s]]\n' "$entry" >"$conv"; else printf '%s,%s]]\n' "${cur%]]}" "$entry" >"$conv"; fi
	printf '{"id":%s,"html_url":"https://github.com/%s/issues/%s#issuecomment-%s","body":"%s"}\n' "$id" "$repo" "${n:-0}" "$id" "$body" | tee "$s/api-$id.json" ;;
"api repos/"*)
	# A pull request's conversation: the comments, the inline comments, and the reviews.
	case "$2" in
	*/git/ref/heads/*)
		git --git-dir="$E2E_ORIGIN" rev-parse "${2#*/git/ref/heads/}"
		exit 0 ;;
	*/issues/*/comments | */pulls/*/comments | */pulls/*/reviews)
		f="$s/conv-$(echo "$2" | tr '/' '-').json"
		if [ -f "$f" ]; then cat "$f"; else echo '[[]]'; fi
		exit 0 ;;
	esac
	n=${2##*/}
	if [ -f "$s/gone-$n" ]; then
		echo '{"message":"Not Found","status":"404"}'
		echo "gh: Not Found (HTTP 404)" >&2
		exit 1
	fi
	cat "$s/api-$n.json" ;;
*) echo "stand-in gh: unhandled $*" >&2; exit 2 ;;
esac
EOF

	# Stand-in ssh: ssh -T greets as $E2E_STATE/ssh-user, as GitHub does. Any other
	# call is git's transport, so the remote command runs locally on the origin.
	cat >"$sandbox/bin/ssh" <<'EOF'
#!/usr/bin/env bash
echo "ssh $*" >>"$E2E_STATE/ssh.log"
if [ "$1" = -T ]; then
	echo "Hi $(cat "$E2E_STATE/ssh-user" 2>/dev/null || echo octo-work)! You've successfully authenticated, but GitHub does not provide shell access." >&2
	exit 1
fi
exec sh -c "${@: -1}"
EOF

	# Implementer: commits a change, records an open PR for its branch, and reports it.
	cat >"$sandbox/bin/claude" <<'EOF'
#!/usr/bin/env bash
# full is the validation of a full run on HEAD and its report, for a finished change.
full() {
	printf '"validation":[{"command":"go test ./...","passed":true,"scope":"full"}],"fullSuite":{"status":"run","revision":"%s","docOnly":[],"explanation":null}' "$(git rev-parse HEAD)"
	criterion_evidence
}
criterion_evidence() {
	if [[ "$prompt" == *"criterionEvidence.revision"* ]]; then
		printf ',"criterionEvidence":{"revision":"%s","results":[{"id":"AC-1","passed":true,"evidence":"5xx retry check passed"},{"id":"AC-2","passed":true,"evidence":"Other responses check passed"}]}' "$(git rev-parse HEAD)"
	fi
}
for arg in "$@"; do case "$arg" in sonnet|opus) echo "claude model=$arg" >>"$E2E_STATE/models.log" ;; esac; done
prompt=$2
if [[ "${@: -1}" == *"You are the interactive triage agent"* ]]; then
  path=$(printf '%s\n' "${@: -1}" | sed -n 's/.*next to "\([^"]*\)".*/\1/p')
  [ -n "$path" ] || exit 1
  echo '{"status":"confirmed_plan","summary":"Confirmed","confirmedPlan":{"issueBrief":"Failed requests need retries. Add retries for 5xx responses and keep other calls unchanged.","plan":"Add retry handling.","acceptance":"Retry 5xx only.\nKeep other calls unchanged.","decisions":"Keep other calls unchanged."}}' >"$path.tmp"
  mv "$path.tmp" "$path"
  echo "claude triage" >>"$E2E_STATE/agents.log"
  exit 0
fi
if [[ "$prompt" == *"You are the self-reviewer"* || "$prompt" == *"You are the adversarial reviewer"* || "$prompt" == *"You are reviewing this change"* ]]; then
  role=self-review
  [[ "$prompt" == *"adversarial reviewer"* ]] && role=adversarial-review
  echo "claude $role" >>"$E2E_STATE/agents.log"
  if [[ " $* " == *" --resume "* ]]; then echo "resume $role" >>"$E2E_STATE/review-sessions.log"; else echo "start $role" >>"$E2E_STATE/review-sessions.log"; fi
  if [[ "$role" == self-review ]]; then
    printf '%s' "$prompt" >"$E2E_STATE/self-review-prompt.txt"
    if [ -f "$E2E_STATE/self-findings-once" ]; then
      cp "$E2E_STATE/self-review-prompt.txt" "$E2E_STATE/first-self-review-prompt.txt"
      rm "$E2E_STATE/self-findings-once"
      echo '{"type":"result","session_id":"sr1","subtype":"success","structured_output":{"verdict":"changes_requested","summary":"Check the retry guard","findings":[{"category":"defect","severity":"should_fix","file":"widgets.go","line":1,"summary":"Retry guard may be missing","detail":"Check the caller"}],"limitations":[]}}'
      exit 0
    fi
  else
    printf '%s' "$prompt" >"$E2E_STATE/review-prompt.txt"
  fi
  echo '{"type":"result","session_id":"r1","subtype":"success","total_cost_usd":0.05,"structured_output":{"verdict":"clean","summary":"looks right","findings":[],"limitations":[]}}'
  exit 0
fi

if [[ -f "$E2E_STATE/correction-committed" && "$2" != *"Push it and open the pull request now"* && "$2" != *"Open the pull request now"* && "$2" != *"## Final full check"* ]]; then
	echo "claude reuse-correction" >>"$E2E_STATE/agents.log"
	echo '{"type":"result","session_id":"s1","subtype":"success","structured_output":{"status":"review_ready","summary":"The old finding is already fixed in this commit","reviewAssessment":{"round":1,"rejected":[{"finding":1,"reason":"Already fixed in the committed correction; no further edit is needed."}]},"nextObjective":null,"prNumber":null,"prUrl":null,'"$(full)"',"questions":[],"documents":null,"prTitle":"feat: add retries","prBody":"Retry 5xx and 429.\n\nCloses #42"}}'
	exit 0
fi
# The learner's evaluation turn answers with the JSON the scenario prepared for the task's
# title, or with no proposals.
if [[ "$*" == *"You evaluate one finished task"* ]]; then
	echo "claude evaluate" >>"$E2E_STATE/evaluations.log"
	title=$(printf '%s\n' "$*" | sed -n 's/^Title: //p' | head -n 1)
	if [ -f "$E2E_STATE/evaluation-$title.json" ]; then out=$(cat "$E2E_STATE/evaluation-$title.json"); else out='{"assessment":"went fine","signals":[],"proposals":[],"revisions":[]}'; fi
	printf '{"type":"result","session_id":"e1","subtype":"success","total_cost_usd":0.01,"structured_output":%s}\n' "$out"
	exit 0
fi
# Planner and implementer prompts are dispatched to retained task sessions.
planning=
if [[ "$prompt" == *"Prepare the implementation plan for"* ]]; then
	echo "claude planner" >>"$E2E_STATE/agents.log"
	printf '%s' "$prompt" >"$E2E_STATE/prompt.txt"
	planning=confirmed
elif [[ "$2" == *"You are the planner"* || "$2" == *"## Plan first"* ]]; then
	echo "claude planner" >>"$E2E_STATE/agents.log"
	if [[ " $* " == *" --resume "* ]]; then echo "planner resume" >>"$E2E_STATE/role-sessions.log"; else echo "planner start" >>"$E2E_STATE/role-sessions.log"; fi
	printf '%s' "$2" >"$E2E_STATE/prompt.txt"
	planning=1
elif [[ "$2" == "The previous turn for this action was interrupted"* && "$2" == *"You are the implementation agent"* && "$2" != *"You are correcting the latest review"* ]]; then
	# A restarted implementation turn does the same work as the first one. The shipped
	# implement stage text mentions review findings, so it must not look like a fix.
	echo "claude implement" >>"$E2E_STATE/agents.log"
	printf '%s' "$*" >"$E2E_STATE/plan-posted-prompt.txt"
elif [[ " $* " == *" --resume "* || "$2" == *"You are correcting the latest review"* || "$2" == *"## Final full check"* || "$2" == *"Push it and open the pull request now"* || "$2" == *"Open the pull request now"* ]]; then
	if [[ "$2" == *"foreman posted your documents"* ]]; then
		echo "claude implement" >>"$E2E_STATE/agents.log"
		printf '%s' "$2" >"$E2E_STATE/plan-posted-prompt.txt"
	else
		if [[ " $* " == *" --resume "* ]]; then
			echo "claude resume" >>"$E2E_STATE/agents.log"
		elif [[ "$2" == *"You are correcting the latest review"* ]]; then
			echo "claude correction start" >>"$E2E_STATE/agents.log"
		fi
		printf '%s' "$2" >"$E2E_STATE/resume-prompt.txt"
		[[ "$2" == *"You are the planner"* || "$2" == *"planned, blocked, or failed"* ]] && planning=1
		# The final check before handoff: run the full suite on the reviewed commit.
		if [[ "$2" == *"## Final full check"* ]]; then
			echo "claude final-check" >>"$E2E_STATE/agents.log"
			printf '%s' "$2" >"$E2E_STATE/final-check-prompt.txt"
			if [ -f "$E2E_STATE/fail-final-check" ]; then
				echo '{"type":"result","session_id":"s1","subtype":"success","structured_output":{"status":"failed","summary":"Chromium cannot start: MachPort registration denied","questions":[]}}'
				exit 0
			fi
			# On a PR, take the branch as pushed, run the suite on it, and report the PR.
			if [[ "$2" == *'"pr_opened" for PR #'* ]]; then
				b=$(git branch --show-current); i=${b#*/}; pr=$((900 + ${i%%-*}))
				git fetch -q origin "$b" && git merge -q --ff-only FETCH_HEAD
				printf '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"pr_opened","summary":"ran the full suite","prNumber":%s,"prUrl":"https://github.com/acme/widgets/pull/%s",'"$(full)"',"questions":[]}}\n' "$pr" "$pr"
				exit 0
			fi
			echo '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"review_ready","summary":"ran the full suite","nextObjective":null,"prNumber":null,"prUrl":null,'"$(full)"',"questions":[],"documents":null,"prTitle":"feat: add retries","prBody":"Retry 5xx and 429.\n\nCloses #42"}}'
			exit 0
		fi
		if [[ -f "$E2E_STATE/reject-self" && "$2" == *"For rejected self-review findings"* ]]; then
			echo "claude assess-self" >>"$E2E_STATE/agents.log"
			echo '{"type":"result","session_id":"s1","subtype":"success","structured_output":{"status":"review_ready","summary":"The caller already guards retries","reviewAssessment":{"round":1,"rejected":[{"finding":1,"reason":"The caller in widgets.go already guards retries."}]},"nextObjective":null,"prNumber":null,"prUrl":null,'"$(full)"',"questions":[],"documents":null,"prTitle":"feat: add retries","prBody":"Retry 5xx only.\n\nCloses #42"}}'
			exit 0
		fi
		# review_before_pr: fix findings locally, or push the reviewed commit and open the PR.
		if [[ "$2" == *"of your local change by"* || "$2" == *"You are correcting the latest review"* || "$2" == *"review finding"* || "$2" == *"review findings"* ]]; then
			echo "claude local-fix" >>"$E2E_STATE/agents.log"
			echo "// retry 429" >>widgets.go
			assessment='"reviewAssessment":null'
			if [[ "$2" == *"For rejected self-review findings"* ]]; then
				round=$(printf '%s\n' "$2" | sed -n 's/.*For rejected self-review findings, set reviewAssessment to {"round": \([0-9][0-9]*\),.*/\1/p')
				assessment=$(printf '"reviewAssessment":{"round":%s,"rejected":[]}' "$round")
			fi
			git commit -qam "fix: retry 429"
			if [ -f "$E2E_STATE/fail-correction-output-once" ]; then
				rm "$E2E_STATE/fail-correction-output-once"
				touch "$E2E_STATE/correction-committed"
				echo '{"type":"result","session_id":"s1","subtype":"success","structured_output":{"status":"review_ready","summary":"Committed the correction but returned an invalid assessment","reviewAssessment":{"round":0,"rejected":[]}}}'
				exit 0
			fi
			if [[ "$2" == *"## Recurring blockers and their original cases"* && -f "$E2E_STATE/priority-blocker" ]]; then
				assessment+=',"blockerEvidence":[{"id":"R1-B1","original":"404 check passed","recurrence":"Retry guard trace recorded"}]'
			fi
			# focused-fixes: the fix runs focused checks only and reports no full result.
			v=$(full)
			[ ! -f "$E2E_STATE/focused-fixes" ] || v='"validation":[{"command":"go test ./widgets","passed":true,"scope":"focused"}],"fullSuite":null'"$(criterion_evidence)"
			echo '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"review_ready","summary":"retried 429",'"$assessment"',"nextObjective":null,"prNumber":null,"prUrl":null,'"$v"',"questions":[],"documents":null,"prTitle":"feat: add retries","prBody":"Retry 5xx and 429.\n\nCloses #42"}}'
			exit 0
		fi
		if [[ "$prompt" == *"Push it and open the pull request now"* || "$prompt" == *"Open the pull request now"* ]]; then
			echo "claude open-pr" >>"$E2E_STATE/agents.log"
			b=$(git branch --show-current); i=${b#*/}; pr=$((900 + ${i%%-*}))
			head=$(git rev-parse HEAD)
			if [[ "$prompt" == *"Foreman pushed the reviewed commit."* ]]; then
				[ "$(git --git-dir="$E2E_ORIGIN" rev-parse "refs/heads/$b")" = "$head" ] || exit 1
			else
				git push -q origin "$b" || exit 1
				echo "push $b $head" >>"$E2E_STATE/pushes.log"
			fi
			file=$(printf '%s' "$2" | sed -n 's/.*--body-file \([^`]*\)`.*/\1/p' | head -n 1)
			body=$(sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' "$file" | awk '{printf "%s\\n", $0}')
			printf '{"number":%s,"url":"https://github.com/acme/widgets/pull/%s","state":"OPEN","headRefName":"%s","headRefOid":"%s","baseRefName":"main","isCrossRepository":false,"title":"feat: add retries","body":"%s"}\n' "$pr" "$pr" "$b" "$(git rev-parse HEAD)" "$body" >"$E2E_STATE/pr-$pr.json"
			printf '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"pr_opened","summary":"opened the PR","prNumber":%s,"prUrl":"https://github.com/acme/widgets/pull/%s",'"$(full)"',"questions":[]}}\n' "$pr" "$pr"
			exit 0
		fi
		# A merge conflict: merge main, keep both sides, push, and report the PR.
		if [[ "$2" == *"conflicts with the latest origin/main"* ]]; then
			echo "claude merge" >>"$E2E_STATE/agents.log"
			b=$(git branch --show-current); i=${b#*/}; pr=$((900 + ${i%%-*}))
			git fetch -q origin main
			git -c user.email=e2e@example.com -c user.name=e2e merge -q origin/main >/dev/null 2>&1 || true
			git show origin/main:widgets.go >widgets.go
			echo "// retries" >>widgets.go
			git add widgets.go
			git -c user.email=e2e@example.com -c user.name=e2e commit -q --no-edit
			git push -q origin "$b"
			printf '{"number":%s,"url":"https://github.com/acme/widgets/pull/%s","state":"OPEN","headRefName":"%s","headRefOid":"%s","baseRefName":"main","isCrossRepository":false,"body":"Retry 5xx only.\\n\\nCloses #42"}\n' "$pr" "$pr" "$b" "$(git rev-parse HEAD)" >"$E2E_STATE/pr-$pr.json"
			printf '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"pr_opened","summary":"merged main","prNumber":%s,"prUrl":"https://github.com/acme/widgets/pull/%s",'"$(full)"',"questions":[]}}\n' "$pr" "$pr"
			exit 0
		fi
		# Repairing a merge conflict: merge the base, or fail when told to.
		if [[ "$2" == *"now has merge conflicts"* ]]; then
			echo "claude conflict" >>"$E2E_STATE/agents.log"
			if [ -f "$E2E_STATE/conflict-fail" ]; then
				echo '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"failed","summary":"the merge breaks the tests","prNumber":null,"prUrl":null,"validation":[],"questions":[]}}'
				exit 0
			fi
			git fetch -q origin main
			git -c user.email=e2e@example.com -c user.name=e2e merge -q --no-edit origin/main
			b=$(git branch --show-current); i=${b#*/}; pr=$((900 + ${i%%-*}))
			git push -q origin "$b"
			printf '{"number":%s,"url":"https://github.com/acme/widgets/pull/%s","state":"OPEN","headRefName":"%s","headRefOid":"%s","baseRefName":"main","isCrossRepository":false,"mergeable":"MERGEABLE","body":"Retry 5xx only.\\n\\nCloses #42"}\n' "$pr" "$pr" "$b" "$(git rev-parse HEAD)" >"$E2E_STATE/pr-$pr.json"
			printf '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"pr_opened","summary":"merged main","prNumber":%s,"prUrl":"https://github.com/acme/widgets/pull/%s",'"$(full)"',"questions":[]}}\n' "$pr" "$pr"
			exit 0
		fi
		# Answering PR feedback: reply where the comment is and change no code.
		if [[ "$2" == *"you have not answered"* ]]; then
			echo "claude feedback" >>"$E2E_STATE/agents.log"
			printf '%s' "$2" >>"$E2E_STATE/feedback-prompt.txt"
			b=$(git branch --show-current); i=${b#*/}; pr=$((900 + ${i%%-*}))
			gh api --method POST "repos/acme/widgets/issues/$pr/comments" -f body="<!-- foreman:reply --> Capped at three." >/dev/null
			printf '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"pr_opened","summary":"answered the comment","prNumber":%s,"prUrl":"https://github.com/acme/widgets/pull/%s",'"$(full)"',"questions":[]}}\n' "$pr" "$pr"
			exit 0
		fi
	fi

elif [[ "$*" == *"You are the planner"* || "$*" == *"## Plan first"* ]]; then
	echo "claude planner" >>"$E2E_STATE/agents.log"
	if [[ " $* " == *" --resume "* ]]; then echo "planner resume" >>"$E2E_STATE/role-sessions.log"; else echo "planner start" >>"$E2E_STATE/role-sessions.log"; fi
	printf '%s' "$*" >"$E2E_STATE/prompt.txt"
	planning=1
else
	echo "claude implement" >>"$E2E_STATE/agents.log"
	printf '%s' "$*" >"$E2E_STATE/plan-posted-prompt.txt"
fi
if [ -f "$E2E_STATE/block-once" ]; then
	rm "$E2E_STATE/block-once"
	q() { printf '{"issue":"%s","context":"c","options":[{"label":"A","description":"%s"},{"label":"B","description":"%s"}],"recommendation":"A","impactIfWrong":"i"}' "$1" "$2" "$3"; }
	printf '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.01,"structured_output":{"status":"blocked","summary":"two decisions","prNumber":null,"prUrl":null,"validation":[],"questions":[%s,%s]}}\n' \
		"$(q 'Retry 4xx?' '5xx only' '4xx and 5xx')" "$(q 'Cap retries?' '3 tries' 'no cap')"
	exit 0
fi
if [ "$planning" = confirmed ]; then
	echo '{"type":"result","session_id":"p1","subtype":"success","total_cost_usd":0.02,"structured_output":{"status":"planned","summary":"prepared retry plan","validation":[],"questions":[],"documents":null,"preparedPlan":{"steps":["Add retry handling and verify which responses retry."],"criteria":[{"sourceId":"R1","requirement":"Retry 5xx only.","verification":"Check retries on 5xx responses."},{"sourceId":"R2","requirement":"Keep other calls unchanged.","verification":"Check that other responses behave as before."}]}}}'
	exit 0
fi
if [ -n "$planning" ]; then
	echo '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.02,"structured_output":{"status":"planned","summary":"two documents","prNumber":null,"prUrl":null,"validation":[],"questions":[],"documents":{"prd":"R1. Retry 5xx responses.","plan":"### Task 1: retries (R1)"}}}'
	exit 0
fi
echo "$$" >"$E2E_STATE/implement-agent.pid"
sleep "${E2E_AGENT_SLEEP:-1}"
branch=$(git branch --show-current)
echo "// retries" >>widgets.go
if [ -f "$E2E_STATE/large-diff" ]; then
	mkdir -p api data ui
	for file in api/route.go data/save.go ui/view.go; do
		awk 'BEGIN {print "package widgets"; for (i=1;i<=900;i++) print "// review line " i}' >"$file"
	done
	git add api data ui
fi
# No -c identity: foreman sets the commit author in the worktree's own config.
git commit -qam "feat: retries"
# review_before_pr: commit only, and propose the PR for review.
if [[ "$*" == *"## Proposing the pull request"* ]]; then
	echo "claude review-ready" >>"$E2E_STATE/agents.log"
	echo '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.25,"structured_output":{"status":"review_ready","summary":"added retries","nextObjective":null,"prNumber":null,"prUrl":null,'"$(full)"',"questions":[],"documents":null,"prTitle":"feat: add retries","prBody":"Retry 5xx only.\n\nCloses #42"}}'
	exit 0
fi
git push -q origin "$branch"
# main-moves is a command that changes main while this turn runs: a change to
# widgets.go conflicts with the branch, and a new file merges cleanly.
if [ -f "$E2E_STATE/main-moves" ]; then
	m=$(mktemp -d)
	git clone -q "$E2E_ORIGIN" "$m"
	(cd "$m" && eval "$(cat "$E2E_STATE/main-moves")" && git add . && git -c user.email=e2e@example.com -c user.name=e2e commit -qm "main moves" && git push -q origin main)
	rm -rf "$m" "$E2E_STATE/main-moves"
fi
issue=${branch#*/}
if [[ "$PWD" == *acme-linear* ]]; then
	pr=947
	pr_repo=acme/linear
	body='Add search for LIN-7.\n\nhttps://linear.app/acme/issue/LIN-7/add-search'
else
	pr=$((900 + ${issue%%-*}))
	pr_repo=acme/widgets
	body='Retry 5xx only.\n\nCloses #42'
fi
printf '{"number":%s,"url":"https://github.com/%s/pull/%s","state":"OPEN","headRefName":"%s","headRefOid":"%s","baseRefName":"main","isCrossRepository":false,"body":"%s"}\n' "$pr" "$pr_repo" "$pr" "$branch" "$(git rev-parse HEAD)" "$body" >"$E2E_STATE/pr-$pr.json"
echo "claude stderr progress" >&2
echo '{"type":"system","subtype":"init","session_id":"s1"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./...","description":"Run the tests"}}]}}'
printf '{"type":"result","session_id":"s1","subtype":"success","total_cost_usd":0.25,"structured_output":{"status":"pr_opened","summary":"added retries","prNumber":%s,"prUrl":"https://github.com/acme/widgets/pull/%s",'"$(full)"',"questions":[]}}\n' "$pr" "$pr"
EOF

	# Reviewer on the codex JSONL protocol.
	cat >"$sandbox/bin/codex" <<'EOF'
#!/usr/bin/env bash
for arg in "$@"; do case "$arg" in gpt-6-luna|gpt-6-sol) echo "codex model=$arg" >>"$E2E_STATE/models.log" ;; model_reasoning_effort=*) echo "codex $arg" >>"$E2E_STATE/models.log" ;; esac; done
prompt=${@: -1}
if [[ "$prompt" == *"You evaluate one finished task"* ]]; then
	echo "codex evaluate" >>"$E2E_STATE/evaluations.log"
	last=
	while [ $# -gt 0 ]; do [ "$1" = -o ] && last=$2; shift; done
	echo '{"type":"thread.started","thread_id":"e1"}'
	echo '{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"output_tokens":5,"reasoning_output_tokens":0}}'
	echo '{"assessment":"went fine","signals":[],"proposals":[],"revisions":[]}' >"$last"
	exit 0
fi
review_role=
[[ "$prompt" == *"You are the self-reviewer"* ]] && review_role=self-review
[[ "$prompt" == *"You are the adversarial reviewer"* || "$prompt" == *"You are the competing reviewer"* || "$prompt" == *"You are reviewing this change"* || "$prompt" == *"You are reviewing this revision"* ]] && review_role=adversarial-review
[[ "$prompt" == *"This is the final adversarial review."* ]] && review_role=final-review
if [ -n "$review_role" ]; then
  echo "codex review" >>"$E2E_STATE/agents.log"
  if [ -f "$E2E_STATE/codex-exhausted" ]; then
    echo '{"type":"turn.failed","error":{"message":"Usage limit reached."}}'
    exit 1
  fi
  if [ "$review_role" = self-review ] && [ -f "$E2E_STATE/self-review-prompt.txt" ] && [ ! -f "$E2E_STATE/first-self-review-prompt.txt" ]; then cp "$E2E_STATE/self-review-prompt.txt" "$E2E_STATE/first-self-review-prompt.txt"; fi
  printf '%s' "$prompt" >"$E2E_STATE/$review_role-prompt.txt"
  [ "$review_role" != adversarial-review ] || cp "$E2E_STATE/$review_role-prompt.txt" "$E2E_STATE/review-prompt.txt"
  if [[ " $* " == *"exec resume"* ]]; then echo "resume $review_role cwd=$PWD" >>"$E2E_STATE/review-sessions.log"; else echo "start $review_role cwd=$PWD" >>"$E2E_STATE/review-sessions.log"; fi
else
  echo "codex implement" >>"$E2E_STATE/agents.log"
fi
wt=
prev=
for arg in "$@"; do [ "$prev" = -C ] && wt=$arg; prev=$arg; done
[[ -n "$review_role" ]] || wt=
if [ -n "$review_role" ]; then
	wt=${wt:-$PWD}
	b=$(git -C "$wt" branch --show-current)
	if git --git-dir="$E2E_ORIGIN" show-ref --verify --quiet "refs/heads/$b"; then echo pushed; else echo local; fi >>"$E2E_STATE/review-origin.log"
fi
last=
while [ $# -gt 0 ]; do [ "$1" = -o ] && last=$2; shift; done
echo '{"type":"thread.started","thread_id":"t1"}'
echo "$$" >"$E2E_STATE/review-agent.pid"
sleep "${E2E_REVIEW_SLEEP:-0}"
echo '{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20,"reasoning_output_tokens":5}}'
if [ -f "$E2E_STATE/priority-blocker" ]; then
  blocker_id=null
  [[ "$prompt" != *"R1-B1"* ]] || blocker_id='"R1-B1"'
  printf '{"verdict":"changes_requested","summary":"Retry guard still missing","findings":[{"category":"defect","severity":"P2","file":"widgets.go","line":2,"summary":"Retried non-5xx responses","detail":"A 404 must return without retrying.","blockerId":%s}],"resolvedBlockers":[],"limitations":[]}\n' "$blocker_id" >"$last"
  exit 0
fi
if { [ "$review_role" = adversarial-review ] && [ -f "$E2E_STATE/findings-once" ]; } || { [ "$review_role" = self-review ] && [ -f "$E2E_STATE/self-findings-once" ]; }; then
	rm -f "$E2E_STATE/findings-once" "$E2E_STATE/self-findings-once"
	echo '{"verdict":"changes_requested","summary":"429 is missing","findings":[{"category":"defect","severity":"blocking","file":"widgets.go","line":1,"summary":"429 is not retried","detail":"retry 429 too"}]}' >"$last"
	exit 0
fi
echo '{"verdict":"clean","summary":"looks right","findings":[],"resolvedBlockers":[],"limitations":[]}' >"$last"
EOF

	chmod +x "$sandbox/bin/"*
}

# webhook starts a stand-in Discord webhook and points webhook_url at it. It
# appends each delivered body to $state/notifications.log and answers with the
# status in $state/webhook-status, 204 by default.
webhook() {
	python3 - "$state" <<'PY' &
import http.server, os, sys
state = sys.argv[1]
class Hook(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        try:
            status = int(open(os.path.join(state, "webhook-status")).read())
        except (OSError, ValueError):
            status = 204
        if status < 300:
            with open(os.path.join(state, "notifications.log"), "ab") as f:
                f.write(body + b"\n")
        self.send_response(status)
        self.end_headers()
    def log_message(self, *args):
        pass
srv = http.server.HTTPServer(("127.0.0.1", 0), Hook)
with open(os.path.join(state, "webhook-port.tmp"), "w") as f:
    f.write(str(srv.server_port))
os.rename(os.path.join(state, "webhook-port.tmp"), os.path.join(state, "webhook-port"))
srv.serve_forever()
PY
	listeners="$listeners $!"
	local i=0
	while [ ! -f "$state/webhook-port" ] && [ $i -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
	notifications_config "  webhook_url: http://127.0.0.1:$(cat "$state/webhook-port")/api/webhooks/1/e2e-secret"
}

# notifications_config <yaml line> replaces the notifications block, which setup
# writes last in the config.
notifications_config() {
	sed -i.bak '/^notifications:/,$d' "$sandbox/config.yaml"
	printf 'notifications:\n%s\n' "$1" >>"$sandbox/config.yaml"
	chmod 600 "$sandbox/config.yaml"
}

# confirm_triage <triage id> stores a confirmed triage record in the database, the way
# `foreman` would after a skill session. GitHub issues have no CLI for it, because the
# standalone skill publishes to the issue itself; e2e writes the row directly. Opening
# the database first through `foreman issue list` creates and migrates it.
confirm_triage() {
	foreman issue list >/dev/null 2>&1 || true
	sqlite3 -cmd ".timeout 5000" "$sandbox/foreman.db" \
		"INSERT OR REPLACE INTO triage (id, decisions, confirmed_at) VALUES ('$1', 'Proceed with the issue as described.', '2026-09-25T10:00:00Z')"
}

# Tasks live in the database, so a scenario that needs a task in a state the stubs cannot
# reach edits the row the way an earlier version edited the file.
#   set_state <task id> <STATE> rewrites the stored state and the document's state line.
#   seed_task <task id> <file> stores a Markdown task document as a new row.
set_state() {
	local cur
	cur=$(sqlite3 "$sandbox/foreman.db" "SELECT state FROM tasks WHERE id = '$1'")
	sqlite3 -cmd ".timeout 5000" "$sandbox/foreman.db" \
		"UPDATE tasks SET state = '$2', document = replace(document, char(10) || 'state: $cur' || char(10), char(10) || 'state: $2' || char(10)) WHERE id = '$1'"
}
seed_task() { # seed_task <owner/repo#number> <file>
	local id=$1 repo number
	repo=${id%#*}
	number=${id#*#}
	foreman issue list >/dev/null 2>&1 || true
	sqlite3 -cmd ".timeout 5000" "$sandbox/foreman.db" \
		"INSERT INTO tasks (id, source, repo, number, external_id, state, title, document, updated_at) VALUES ('$id', 'github', '$repo', $number, '', 'FAILED', 'Add retries', CAST(readfile('$2') AS TEXT), '2026-10-01T10:00:00Z')"
}

issue() { # issue <number> <title> [labels-json]
	echo "$2" >"$state/title-$1"
	confirm_triage "github/acme/widgets/$1"
	local labels=${3:-'[{"name":"triaged"}]'}
	printf '%s\n' "$labels" >"$state/labels-$1.json"
	printf '{"number":%s,"title":"%s","body":"do it","labels":%s,"url":"https://github.com/acme/widgets/issues/%s","state":"OPEN","updatedAt":"2026-09-25T10:00:00Z"}\n' \
		"$1" "$2" "$labels" "$1" >"$state/issue-$1.json"
	printf '{"number":%s,"title":"%s","html_url":"https://github.com/acme/widgets/issues/%s","state":"open","updated_at":"2026-09-25T10:00:00Z"}\n' \
		"$1" "$2" "$1" >"$state/api-$1.json"
}

complete_review_diff() {
	contains "$1" "\`git diff --no-ext-diff --no-textconv --ignore-submodules=none $2...$3 --\`"
}

complete_review_delta() {
	contains "$1" "\`git diff --no-ext-diff --no-textconv --ignore-submodules=none $2..$3 --\`"
}

no_review_context() {
	test -f "$1" && ! grep -qE 'Retry 5xx|Task 1: retries|do it|go test \./\.\.\.' "$1"
}

scenario_runner() {
	echo "runner: a detached runner outlives the dashboard that started it"
	setup runner
	check "the dashboard delegates #42" start 42
	check "the runner reaches a clean review" wait_status "review ✓"
	local log
	log=$(ls "$sandbox"/logs/acme-widgets-42.log)
	check "log has the runner's finish line" eventually 5 grep -qF "finished" "$log"
	check "log lines are timestamped" grep -qE '^[0-9]{4}-[0-9]{2}-[0-9]{2}T' "$log"
	check "agent stderr reached the log" contains "$log" "claude stderr progress"
	check "no line is stamped twice" bash -c "! grep -qE '^[^ ]+ [0-9]{4}-[0-9]{2}-[0-9]{2}T' '$log'"
	check "planning carries the plan stage file" contains "$state/prompt.txt" "You are the planning agent."
	check "the first turn plans" contains "$state/prompt.txt" "You are the planner"
	check "the documents stay off the issue" bash -c "! grep -qF 'api --method POST repos/acme/widgets/issues/42/comments' '$state/gh.log'"
	check "the checked documents are stored locally" contains "$sandbox/tasks/acme-widgets-42.md" "local_plan:"
	check "a fresh session implements the local plan" contains "$state/plan-posted-prompt.txt" "### Task 1: retries"
	check "planning uses its Claude model" contains "$state/models.log" "claude model=sonnet"
	check "implementation uses its Claude model" contains "$state/models.log" "claude model=opus"
	check "review uses its Codex model" contains "$state/models.log" "codex model=gpt-6-sol"
	check "review uses medium Codex effort" contains "$state/models.log" 'codex model_reasoning_effort="medium"'
	check "Codex recognizes the adversarial role prompt" contains "$state/adversarial-review-prompt.txt" "You are the competing reviewer"
	check "Codex starts a fresh adversarial session" contains "$state/review-sessions.log" "start adversarial-review cwd="
	check "self-review precedes adversarial review" bash -c "grep -E '^(claude self-review|codex review)$' '$state/agents.log' | tail -2 | tr '\n' ' ' | grep -qx 'claude self-review codex review '"
	local base head
	base=$(git --git-dir="$sandbox/origin.git" rev-parse main)
	head=$(jq -r '.headRefOid' "$state/pr-942.json")
	check "self-review reads the complete published diff" complete_review_diff "$state/self-review-prompt.txt" "$base" "$head"
	check "adversarial review reads the complete published diff" complete_review_diff "$state/adversarial-review-prompt.txt" "$base" "$head"
	check "self-review omits task context" no_review_context "$state/self-review-prompt.txt"
	check "adversarial review omits task context" no_review_context "$state/adversarial-review-prompt.txt"
	check "the task records self-review usage" contains "$sandbox/tasks/acme-widgets-42.md" "step: self_review"
	task 42 sd >"$sandbox/show.txt"
	check "the show pane lists the plan" contains "$sandbox/show.txt" "Requirements and Implementation plan saved in the local task file"
}

scenario_review_before_pr() {
	echo "review_before_pr: the PR opens only after a clean review of the local branch"
	setup review_before_pr
	echo "review_before_pr: true" >>"$sandbox/config.yaml"
	touch "$state/findings-once"
	check "the dashboard delegates #42" start 42
	check "the runner reaches a clean review" wait_status "review ✓"
	local task_file="$sandbox/tasks/acme-widgets-42.md" base head first tree
	tree=$(sed -n 's/^worktree: //p' "$task_file")
	check "the implementer proposed the PR without pushing" contains "$state/agents.log" "claude review-ready"
	check "the findings were fixed locally" contains "$state/agents.log" "claude local-fix"
	check "self-review ran once" test "$(grep -c '^claude self-review$' "$state/agents.log")" = 1
	check "the adversarial reviewer received the correction directly" test "$(grep -c '^codex review$' "$state/agents.log")" = 2
	check "no review saw the branch on origin" bash -c "test \"\$(sort -u '$state/review-origin.log')\" = local"
	check "the branch was pushed once" test "$(wc -l <"$state/pushes.log" | tr -d ' ')" = 1
	base=$(git --git-dir="$sandbox/origin.git" rev-parse main)
	head=$(git --git-dir="$sandbox/origin.git" rev-parse "$(sed -n 's/^branch: *//p' "$task_file")")
	first=$(git --git-dir="$sandbox/origin.git" rev-parse "$head^")
	check "self-review reads its full initial baseline" complete_review_diff "$state/self-review-prompt.txt" "$base" "$first"
	check "the adversarial reviewer reads only the fix diff" complete_review_delta "$state/adversarial-review-prompt.txt" "$first" "$head"
	check "both adversarial passes start fresh" test "$(grep -c '^start adversarial-review ' "$state/review-sessions.log")" = 2
	check "self-review omits task context" no_review_context "$state/self-review-prompt.txt"
	check "adversarial review omits task context" no_review_context "$state/adversarial-review-prompt.txt"
	check "adversarial review omits its earlier finding" bash -c "! grep -qF 'retry 429 too' '$state/adversarial-review-prompt.txt'"
	check "the task records the pushed commit as the PR head" contains "$task_file" "pr_head: $head"
	check "the last review covered the pushed commit" contains "$task_file" "head: $head"
	check "the PR has the proposed description" contains "$state/pr-942.json" "Retry 5xx and 429."
}

scenario_retry_committed_correction() {
	echo "retry_committed_correction: retry reviews existing work after a committed correction returned invalid output"
	setup retry_committed_correction
	echo "review_before_pr: true" >>"$sandbox/config.yaml"
	touch "$state/self-findings-once" "$state/fail-correction-output-once"
	check "the first run starts" start 42
	local task_file="$sandbox/tasks/acme-widgets-42.md" log="$sandbox/logs/acme-widgets-42.log" tree head
	check "the first run records its output failure" eventually 10 grep -q '^state: FAILED' "$task_file"
	check "the failure occurred after the correction was committed" contains "$state/agents.log" "claude local-fix"
	tree=$(sed -n 's/^worktree: //p' "$task_file")
	head=$(git -C "$tree" rev-parse HEAD)
	check "the retry starts with the existing branch" start 42
	check "the retry reaches a clean review" wait_status "review ✓"
	if grep -q "^state: FAILED" "$task_file"; then tail -1 "$log"; fi
	check "the retry keeps the completed commit" test "$(git -C "$tree" rev-parse HEAD)" = "$head"
	check "the implementer reused the correction" contains "$state/agents.log" "claude reuse-correction"
	check "both the old and corrected commits were independently reviewed" test "$(grep -c '^claude self-review$' "$state/agents.log")" = 2
	check "adversarial review ran once" test "$(grep -c '^codex review$' "$state/agents.log")" = 1
	check "the original finding's rejection reason is retained" contains "$task_file" "Already fixed in the committed correction"
	check "the recorded review covers the unchanged retry commit" grep -qE "^[[:space:]]+head: $head$" "$task_file"
	check "the PR opened" contains "$state/agents.log" "claude open-pr"
}

scenario_complete_diff_review() {
	echo "complete_diff_review: both reviewers cover a large branch in one call per round"
	setup complete_diff_review
	echo "review_before_pr: true" >>"$sandbox/config.yaml"
	touch "$state/large-diff" "$state/self-findings-once" "$state/focused-fixes"
	check "the task starts" start 42
	check "the task reaches a clean review" wait_status "review ✓"
	local base first head
	base=$(git --git-dir="$sandbox/origin.git" rev-parse main)
	head=$(jq -r '.headRefOid' "$state/pr-942.json")
	first=$(git --git-dir="$sandbox/origin.git" rev-parse "$head^")
	check "self-review ran once before the correction and once after" test "$(grep -c '^claude self-review$' "$state/agents.log")" = 2
	check "the first self-review reads the complete large diff" complete_review_diff "$state/first-self-review-prompt.txt" "$base" "$first"
	check "self-review follow-up reads only the verified fix range" complete_review_delta "$state/self-review-prompt.txt" "$first" "$head"
	check "self-review omits its earlier finding" bash -c "! grep -qF 'Retry guard may be missing' '$state/self-review-prompt.txt'"
	check "one competing review ran" test "$(grep -c '^codex review$' "$state/agents.log")" = 1
	check "first adversarial review reads the full diff after self-review fixes" complete_review_diff "$state/adversarial-review-prompt.txt" "$base" "$head"
	check "one final full check ran" test "$(grep -c '^claude final-check$' "$state/agents.log")" = 1
}

scenario_quota_pause() {
 echo "quota_pause: exhausted adversarial provider pauses without waiving its review"
 setup quota_pause
 echo "review_before_pr: true" >>"$sandbox/config.yaml"
 touch "$state/codex-exhausted"
 check "the task starts with available Claude" start 42
 local file="$sandbox/tasks/acme-widgets-42.md"
 check "the role pauses for quota exhaustion" eventually 15 grep -Eq '^state: PAUSED$' "$file"
 check "the pending adversarial action is retained" contains "$file" "kind: adversarial_review"
 check "quota does not create a skipped verdict" bash -c "! grep -q 'verdict: skipped' '$file'"
 check "the PR does not open before a clean adversarial review" bash -c "! grep -q '^claude open-pr$' '$state/agents.log'"
 check "self-review ran before the pause" contains "$state/agents.log" "claude self-review"
 check "the quota reason is recorded" contains "$file" "codex quota exhausted"
 check "the retry is saved" contains "$file" "retry_at:"
}

scenario_self_assessment() {
	echo "self_assessment: a fresh correction rejects a finding before adversarial review"
	setup self_assessment
	echo "review_before_pr: true" >>"$sandbox/config.yaml"
	touch "$state/self-findings-once" "$state/reject-self"
	check "the dashboard delegates #42" start 42
	check "the runner reaches a clean adversarial review" wait_status "review ✓"
	local task_file="$sandbox/tasks/acme-widgets-42.md"
	check "the implementer starts a fresh correction" contains "$state/agents.log" "claude correction start"
	check "the implementer assesses the findings" contains "$state/agents.log" "claude assess-self"
	check "one independent self-review ran" test "$(grep -c '^claude self-review$' "$state/agents.log")" = 1
	check "one adversarial review ran" test "$(grep -c '^codex review$' "$state/agents.log")" = 1
	check "self-review omits task context" no_review_context "$state/self-review-prompt.txt"
	check "adversarial review omits task context" no_review_context "$state/adversarial-review-prompt.txt"
	check "adversarial review omits rejection evidence" bash -c "! grep -qF 'caller in widgets.go already guards' '$state/adversarial-review-prompt.txt'"
	check "the task preserves rejected finding reasons" contains "$task_file" "rejected_findings:"
	check "the original reviewer verdict remains unchanged" contains "$task_file" "verdict: changes_requested"
	check "no unnecessary correction commit ran" bash -c "! grep -qF 'claude local-fix' '$state/agents.log'"
	check "the PR opened after the adversarial review" contains "$state/agents.log" "claude open-pr"
}

scenario_full_check() {
	echo "full_check: a review fix runs focused checks, and one final full run covers the commit before the PR opens"
	setup full_check
	echo "review_before_pr: true" >>"$sandbox/config.yaml"
	touch "$state/findings-once" "$state/focused-fixes"
	check "the dashboard delegates #42" start 42
	check "the runner reaches a clean review" wait_status "review ✓"
	local task_file="$sandbox/tasks/acme-widgets-42.md" head
	check "the findings were fixed locally, with focused checks" contains "$state/agents.log" "claude local-fix"
	check "one final check ran" test "$(grep -c '^claude final-check' "$state/agents.log")" = 1
	check "the final check named the stale result" contains "$state/final-check-prompt.txt" "and the change moved to"
	check "the final check kept the head, so no third review ran" test "$(grep -c '^codex review' "$state/agents.log")" = 2
	check "the PR opened after the final check" bash -c "grep -E '^claude (final-check|open-pr)' '$state/agents.log' | tr '\n' ' ' | grep -qx 'claude final-check claude open-pr '"
	head=$(git --git-dir="$sandbox/origin.git" rev-parse "$(sed -n 's/^branch: *//p' "$task_file")")
	check "the full result covers the pushed commit" bash -c "grep -A1 '^full_result:' '$task_file' | grep -qF 'head: $head'"
	task 42 sd >"$sandbox/show.txt"
	check "show reports the covering full result" contains "$sandbox/show.txt" "Full suite: covers ${head:0:7}"
}

scenario_final_check_stop() {
	echo "final_check_stop: an explicit final-check failure stops once and preserves its cause"
	setup final_check_stop
	echo "review_before_pr: true" >>"$sandbox/config.yaml"
	touch "$state/findings-once" "$state/focused-fixes" "$state/fail-final-check"
	check "the task starts" start 42
	check "the task stops as failed" wait_status "FAILED"
	local task_file="$sandbox/tasks/acme-widgets-42.md"
	check "only one final check ran" test "$(grep -c '^claude final-check$' "$state/agents.log")" = 1
	check "the original failure is retained" contains "$task_file" "Chromium cannot start: MachPort registration denied"
	check "the check counter stops at one" grep -q '^final_checks: 1$' "$task_file"
	check "the generic retry-limit error did not replace the cause" bash -c "! grep -qF '3 final checks left' '$task_file'"
	check "the PR opening did not run" bash -c "! grep -q '^claude open-pr$' '$state/agents.log'"
	check "the proposed work is retained" grep -q '^local_head:' "$task_file"
}

scenario_planning_advice() {
 echo "planning_advice: clear requirements pass with local writing advice"
 setup planning_advice
 touch "$state/writing-advice"
 start 42 >/dev/null
 check "writing advice does not block the run" wait_status "review ✓"
 check "one planning turn ran" test "$(grep -c '^claude planner$' "$state/agents.log")" = 1
 check "writing advice is saved locally" contains "$sandbox/tasks/acme-widgets-42.md" 'planning_advice:'
 check "the note is saved" contains "$sandbox/tasks/acme-widgets-42.md" 'Shorten R1'
 check "advice is absent from tracker comments" bash -c "! grep -qF 'Shorten R1' '$state'/comment-*.md"
}

scenario_plan_reuse() {
	echo "plan_reuse: a new run uses local scope and plans even when tracker documents exist"
	setup plan_reuse
	local comments='' entry i=0 doc title
	for doc in prd:Requirements "plan:Work plan"; do
		i=$((i + 1)); title=${doc#*:}
		entry=$(printf '{"id":%s,"html_url":"https://github.com/acme/widgets/issues/42#issuecomment-%s","body":"<!-- foreman:%s -->\\n## %s\\n\\nPosted earlier.","updated_at":"2026-09-20T10:00:00Z","user":{"login":"brymartinez"}}' "$((2000 + i))" "$((2000 + i))" "${doc%%:*}" "$title")
		comments="$comments${comments:+,}$entry"
		printf '%s\n' "$entry" >"$state/api-$((2000 + i)).json"
	done
	printf '[[{"id":1999,"html_url":"https://github.com/acme/widgets/issues/42#issuecomment-1999","body":"Thanks, looking.","updated_at":"2026-09-20T09:00:00Z","user":{"login":"brymartinez"}},%s]]\n' "$comments" >"$state/conv-repos-acme-widgets-issues-42-comments.json"
	check "the dashboard delegates #42" start 42
	check "the runner reaches a clean review" wait_status "review ✓"
	check "the planner uses confirmed local triage" contains "$state/prompt.txt" "Proceed with the issue as described."
	check "the planner role runs once" test "$(grep -c '^claude planner$' "$state/agents.log")" = 1
	check "nothing is posted on the issue" bash -c "! grep -qF 'api --method POST repos/acme/widgets/issues/42/comments' '$state/gh.log'"
	check "the planner does not adopt the old comments" bash -c "! grep -qF 'Posted earlier.' '$state/prompt.txt'"
	check "the task stores the new checked plan" contains "$sandbox/tasks/acme-widgets-42.md" "local_plan:"
}

scenario_notify() {
	echo "notify: the developer hears about ready work and stopped runners on Discord"
	setup notify
	webhook
	echo '[{"name":"test","bucket":"pending","link":"https://ci/1"}]' >"$state/checks.json"
	start 42 >/dev/null
	check "the runner reaches a clean review" wait_status "CI pending"
	check "a clean review with pending CI stays quiet" bash -c "[ ! -s '$state/notifications.log' ]"
	echo '[{"name":"test","bucket":"pass","link":"https://ci/1"}]' >"$state/checks.json"
	screen >/dev/null
	screen >/dev/null
	check "ready work notifies once" bash -c "[ \$(grep -c 'Ready for human review' '$state/notifications.log') = 1 ]"
	check "the post carries the state, the task, and the PR link" contains "$state/notifications.log" 'acme/widgets#42 (READY_FOR_HUMAN)\nhttps://github.com/acme/widgets/pull/'
	check "the post cannot mention anyone" contains "$state/notifications.log" '"allowed_mentions":{"parse":[]}'

	issue 43 "Fix pagination"
	E2E_AGENT_SLEEP=30.017 start 43 >/dev/null
	sleep 0.5
	kill -TERM "$(runner_pid 43)"
	check "a stopped runner records FAILED promptly" wait_status "FAILED" 5
	check "and notifies" grep -q 'Run cancelled.*acme/widgets#43' "$state/notifications.log"
	check "and leaves no agent behind" agent_gone implement

	issue 44 "Fix sorting"
	E2E_AGENT_SLEEP=30.017 start 44 >/dev/null
	sleep 0.5
	kill -KILL "$(runner_pid 44)"
	screen >/dev/null
	check "a killed runner is reaped and notifies" grep -q 'Run failed.*acme/widgets#44' "$state/notifications.log"
	stop_agent implement

	echo 500 >"$state/webhook-status"
	issue 45 "Fix caching"
	start 45 >/dev/null
	local i=0
	while ! grep -qF 'acme/widgets#45' "$sandbox/logs/notifications.log" 2>/dev/null && [ $i -lt 50 ]; do
		screen >/dev/null
		sleep 0.2
		i=$((i + 1))
	done
	check "a failing webhook leaves the task ready" grep -q '^state: READY_FOR_HUMAN' "$sandbox/tasks/acme-widgets-45.md"
	check "and logs the delivery error" grep -q 'acme/widgets#45 Ready for human review: Discord returned 500' "$sandbox/logs/notifications.log"
	check "no log holds the webhook URL" bash -c "! grep -rqF e2e-secret '$sandbox/logs'"

	chmod 644 "$sandbox/config.yaml"
	check "a config readable by others warns" bash -c "dash -- refreshed 2>'$sandbox/perm-err.txt' && grep -qF 'chmod 600 $sandbox/config.yaml' '$sandbox/perm-err.txt'"
	notifications_config "  enabled: true"
	check "a missing webhook URL warns and the dashboard still opens" bash -c "dash -- refreshed 2>'$sandbox/setup-err.txt' && grep -qF 'notifications.webhook_url is not set' '$sandbox/setup-err.txt'"
	# wait reaps the listener, so bash prints no "Terminated" line for it.
	kill $listeners 2>/dev/null || true
	wait $listeners 2>/dev/null || true
	listeners=
}

scenario_logs() {
	echo "logs: the dashboard's log pane shows cleaned and raw lines and pages back to the start"
	setup logs
	start 42 >/dev/null
	wait_status "review ✓" || true
	sleep 1
	task 42 >"$sandbox/clean.txt"
	check "clean shows Claude's result" contains "$sandbox/clean.txt" 'claude: subtype=success cost=$0.25'
	check "clean shows Claude's tool calls" contains "$sandbox/clean.txt" "claude Bash Run the tests"
	check "clean shows Codex usage without a price" contains "$sandbox/clean.txt" "(USD unavailable)"
	check "clean hides Codex JSON" bash -c "! grep -q '\"type\":\"turn' '$sandbox/clean.txt'"
	task 42 R >"$sandbox/raw.txt"
	check "R marks the pane raw" contains "$sandbox/raw.txt" "LOG · raw · acme/widgets#42"
	check "raw keeps Codex JSON" contains "$sandbox/raw.txt" '"type":"turn.completed"'
	task 42 sd >"$sandbox/show.txt"
	check "the show pane reports usage" contains "$sandbox/show.txt" 'Claude $0.32 (3 turns) · Codex 120 tokens (1 turn)'

	# Far more than one bounded read of the log, so g must load older chunks.
	local log first
	log=$(ls "$sandbox"/logs/acme-widgets-42.log)
	first=$(head -1 "$log" | cut -d' ' -f2-)
	awk 'BEGIN { for (i = 0; i < 6000; i++) printf "2026-10-04T10:00:00+00:00 filler line %d of a long run\n", i }' >>"$log"
	task 42 >"$sandbox/tail.txt"
	check "a long log opens at its tail" contains "$sandbox/tail.txt" "filler line 5999 of a long run"
	check "without its first line" bash -c "! grep -qF '$first' '$sandbox/tail.txt'"
	task 42 g >"$sandbox/start.txt"
	check "g loads older lines back to the first" contains "$sandbox/start.txt" "$first"
	task 42 Rg >"$sandbox/raw-start.txt"
	check "and in the raw view too" contains "$sandbox/raw-start.txt" "$first"
}

hit() { # hit <repo> <number> <title>
	local labels='[]'
	[ ! -f "$state/labels-$2.json" ] || labels=$(cat "$state/labels-$2.json")
	printf '{"number":%s,"title":"%s","url":"https://github.com/%s/issues/%s","state":"OPEN","updatedAt":"2026-09-25T10:00:00Z","repository":{"nameWithOwner":"%s"},"labels":%s}' "$2" "$3" "$1" "$2" "$1" "$labels"
}

scenario_inbox() {
	echo "inbox: first run, filters, and delegation from outside any checkout"
	setup inbox
	rm -rf "$sandbox/tasks"
	printf 'exclude_repositories: [acme/ignored]\n' >>"$sandbox/config.yaml"
	echo "[$(hit acme/widgets 42 'Add retries'),$(hit acme/ignored 7 'Ignore me')]" >"$state/search-issues-assignee.json"
	echo "[$(hit acme/widgets 950 'Review me')]" >"$state/search-prs-review-requested.json"
	FOREMAN_CWD=$sandbox

	check "declining setup leaves no tasks directory" bash -c "dash -- 'keys=n\\r' && [ ! -d '$sandbox/tasks' ]"
	dash -- 'keys=y\r' refreshed print >"$sandbox/inbox.txt" 2>&1 || true
	check "setup creates the tasks directory" test -d "$sandbox/tasks"
	check "the inbox shows repo-qualified items" contains "$sandbox/inbox.txt" "acme/widgets#42"
	check "excluded repositories are hidden" bash -c "! grep -q 'acme/ignored' '$sandbox/inbox.txt'"
	check "review requests aren't offered for delegation" bash -c "! grep -q 'acme/widgets#950' '$sandbox/inbox.txt'"
	check "selecting an issue delegates it" dash -- refreshed "pick=acme/widgets#42" 'keys=\r1\r' confirm-branch "wait=Started acme/widgets#42"
	check "the source checkout is cloned" test -d "$sandbox/repositories/acme-widgets/.git"
	check "the selection reaches a clean review" wait_status "review ✓"

	echo "[$(hit acme/widgets 42 'Add retries'),$(hit acme/widgets 43 'Fix pagination'),$(hit acme/ignored 7 'Ignore me')]" >"$state/search-issues-assignee.json"
	screen >"$sandbox/report.txt"
	check "a refresh shows new work" contains "$sandbox/report.txt" "acme/widgets#43"
	check "and hides excluded repositories" bash -c "! grep -q 'acme/ignored' '$sandbox/report.txt'"

	cp "$sandbox/config.yaml" "$sandbox/config.exclude"
	printf 'include_repositories: [acme/ignored, acme/other]\n' >>"$sandbox/config.yaml"
	echo "[$(hit acme/widgets 43 'Fix pagination'),$(hit acme/other 5 'Included'),$(hit acme/ignored 7 'Ignore me')]" >"$state/search-issues-assignee.json"
	screen >"$sandbox/include.txt"
	check "the include list shows its repositories" contains "$sandbox/include.txt" "acme/other#5"
	check "the include list beats the exclude list" contains "$sandbox/include.txt" "acme/ignored#7"
	check "the include list hides other repositories" bash -c "! grep -q 'acme/widgets#43' '$sandbox/include.txt'"
	dash --no-auto -s all -- refreshed print >"$sandbox/include-all.txt" 2>/dev/null
	check "the inbox names the configured view" contains "$sandbox/include-all.txt" "INBOX · configured repos"
	dash -- refreshed keys=v print >"$sandbox/view.txt" 2>/dev/null
	check "v keeps the configured repository filter" bash -c "! grep -q 'acme/widgets#43' '$sandbox/view.txt'"
	cp "$sandbox/config.exclude" "$sandbox/config.yaml"
	check "searches ask for gh's maximum" contains "$state/gh.log" "--limit=1000"

	printf '#!/bin/sh\n[ "$1" = -w ] && echo "edited $2" >"%s/edited"\n' "$sandbox" >"$sandbox/bin/editor"
	chmod +x "$sandbox/bin/editor"
	check "-c runs an editor with arguments" bash -c "cd '$sandbox' && EDITOR='editor -w' VISUAL= '$work/foreman' -c </dev/null && grep -qF '$sandbox/config.yaml' '$sandbox/edited'"
	check "-c prefers VISUAL" bash -c "cd '$sandbox' && rm '$sandbox/edited' && VISUAL='editor -w' EDITOR=false '$work/foreman' -c </dev/null && test -f '$sandbox/edited'"
	cp "$sandbox/config.yaml" "$sandbox/config.good"
	echo "mentoins: false" >>"$sandbox/config.yaml"
	check "a misspelled config key stops the dashboard and names the key" bash -c "! dash -- 2>'$sandbox/unknown-key.txt' && grep -qF mentoins '$sandbox/unknown-key.txt'"
	cp "$sandbox/config.good" "$sandbox/config.yaml"
	printf 'exclude_repositories:\n  - "acme/typo\\""\n' >>"$sandbox/config.yaml"
	check "an invalid config stops the dashboard" bash -c "! dash -- 2>/dev/null"
	check "and -c does not fix it by itself" bash -c "cd '$sandbox' && ! EDITOR=true VISUAL= '$work/foreman' -c 2>'$sandbox/edit-err.txt' </dev/null"
	check "and says to run -c again" contains "$sandbox/edit-err.txt" "run foreman -c again to fix it"
	printf '#!/bin/sh\ncp "%s/config.good" "$1"\n' "$sandbox" >"$sandbox/bin/fixer"
	chmod +x "$sandbox/bin/fixer"
	check "-c still opens an invalid config" bash -c "cd '$sandbox' && EDITOR=fixer VISUAL= '$work/foreman' -c 2>'$sandbox/edit-err.txt' </dev/null && grep -qF 'so you can fix it' '$sandbox/edit-err.txt'"
	check "and the fixed config opens the dashboard" dash -- refreshed
}

scenario_local() {
	echo "local: intake, delegation, restart, and portable export with no tracker credentials"
	setup local
	printf 'Proceed with search as described. Implement in https://github.com/acme/widgets.\n' >"$sandbox/local-triage.md"
	local id
	id=$(printf 'Add search to the widgets page.' | foreman issue add --title "Add search" --url https://linear.app/acme/issue/LIN-7/add-search \
		--description-file - --triage-file "$sandbox/local-triage.md" --tag frontend)
	check "intake prints a stable local ID" bash -c "[[ '$id' =~ ^L-[0-9A-F]{8}\$ ]]"
	check "the issue lists as triaged" bash -c "'$work/foreman' issue list | grep -qF '$id'$'\ttriaged'"
	check "the local issue appears in the inbox" dash --no-auto -s local -- refreshed "pick=$id"
	if dash --no-auto -s local -- refreshed "pick=$id" 'keys=\r' "wait=GitHub repository" 'keys=\r1\r' confirm-branch "wait=Started acme/widgets" >"$sandbox/local-start.txt" 2>&1; then
		pass "a local issue can be delegated"
	else
		fail "a local issue can be delegated"
	fi
	check "the task reaches a clean GitHub PR review" eventually 20 grep -q 'verdict: clean' "$sandbox/tasks/acme-widgets-local-$id.md"
	check "the source link never reaches GitHub" bash -c "! grep -qF 'linear.app' '$state/gh.log'"
	check "the prompt puts the local ID in the PR title and keeps the source link out" bash -c "grep -qF 'Put $id in the pull request title. Do not put the issue' '$state/plan-posted-prompt.txt'"
	check "no Linear or Jira call was made" bash -c "! grep -qiE 'linear|jira' '$state/gh.log'"
	check "the task survives a restart of the dashboard" dash --no-auto -s local -- refreshed "wait=$id"
	foreman issue export -o "$sandbox/work.yaml" >/dev/null
	check "the export holds the issue and its triage" bash -c "grep -qF '$id' '$sandbox/work.yaml' && grep -qF 'Proceed with search' '$sandbox/work.yaml'"
	check "the export holds no machine paths" bash -c "! grep -qF '$sandbox' '$sandbox/work.yaml'"
	check "importing the export again changes nothing" bash -c "'$work/foreman' issue import '$sandbox/work.yaml' | grep -qF '0 new records; 1 already present'"
}

scenario_inbox_lifecycle() {
	echo "inbox lifecycle: departed items, inaccessible issues, and recovery"
	setup inbox_lifecycle
	echo "[$(hit acme/widgets 42 'Add retries'),$(hit acme/widgets 43 'Unavailable')]" >"$state/search-issues-assignee.json"
	check "initial discovery succeeds" dash -- refreshed
	echo "[$(hit acme/widgets 44 'Current work')]" >"$state/search-issues-assignee.json"
	screen >"$sandbox/report.txt"
	check "an inaccessible historic item does not abort the refresh" contains "$sandbox/report.txt" "acme/widgets#44"
	check "its failure is counted as a warning" contains "$sandbox/report.txt" "! 1 warning"
	check "the departed issue is not offered" bash -c "! grep -q 'acme/widgets#42' '$sandbox/report.txt'"
	screen >/dev/null
	check "the departed issue is fetched only once" bash -c "[ \"\$(grep -c 'api repos/acme/widgets/issues/42' '$state/gh.log')\" = 1 ]"
	issue 43 'Available again'
	screen >"$sandbox/recovered.txt"
	check "a recovered item is not offered" bash -c "! grep -q 'acme/widgets#43' '$sandbox/recovered.txt'"
	check "and leaves no warning" bash -c "! grep -q 'warning' '$sandbox/recovered.txt'"
	screen >/dev/null
	check "a recovered departed issue stops being fetched" bash -c "[ \"\$(grep -c 'api repos/acme/widgets/issues/43' '$state/gh.log')\" = 3 ]"

	issue 45 'Deleted later'
	echo "[$(hit acme/widgets 44 'Current work'),$(hit acme/widgets 45 'Deleted later')]" >"$state/search-issues-assignee.json"
	screen >/dev/null
	echo "[$(hit acme/widgets 44 'Current work')]" >"$state/search-issues-assignee.json"
	touch "$state/gone-45"
	screen >"$sandbox/gone.txt"
	check "a deleted issue leaves no warning" bash -c "! grep -q 'warning' '$sandbox/gone.txt'"
	screen >/dev/null
	check "and is not looked up again" bash -c "[ \"\$(grep -c 'api repos/acme/widgets/issues/45' '$state/gh.log')\" = 1 ]"
}

turns() { grep -cx "$1" "$state/agents.log" || true; }

# reviewed <n> [seconds] waits for task #n's file to record a clean review.
reviewed() {
	local end=$((SECONDS + ${2:-10}))
	until grep -q 'verdict: clean' "$sandbox/tasks/acme-widgets-$1.md" 2>/dev/null; do
		[ $SECONDS -lt $end ] || return 1
		screen >/dev/null
		sleep 0.1
	done
}

scenario_rereview() {
	echo "rereview: new commits and interrupted reviews are reviewed without reimplementing"
	setup rereview
	echo '[{"name":"test","bucket":"pending","link":"https://ci/1"}]' >"$state/checks.json"
	start 42 >/dev/null
	wait_status "CI pending" || true
	# The developer pushes a commit to the PR after its clean review.
	local m pushed
	m=$(mktemp -d)
	git clone -q "$sandbox/origin.git" "$m"
	(cd "$m" && git checkout -q "$(sed -n 's/^branch: *//p' "$sandbox/tasks/acme-widgets-42.md")" && echo "// tidy" >>widgets.go &&
		git -c user.email=e2e@example.com -c user.name=e2e commit -qam tidy && git push -q origin HEAD)
	pushed=$(git -C "$m" rev-parse HEAD)
	rm -rf "$m"
	sed -i.bak "s/\"headRefOid\":\"[0-9a-f]*\"/\"headRefOid\":\"$pushed\"/" "$state/pr-942.json"
	screen >/dev/null
	check "a push after the clean review is reviewed again" wait_status "CI pending"
	check "by the reviewer alone" test "$(turns 'claude implement') $(turns 'codex review')" = "1 2"
	check "the review covers the new head" grep -q "head: $pushed" "$sandbox/tasks/acme-widgets-42.md"
	check "a final check covers the pushed commit before handoff" test "$(turns 'claude final-check')" = 1

	issue 43 "Fix pagination"
	E2E_REVIEW_SLEEP=30.017 start 43 >/dev/null
	local i=0
	until [ "$(turns 'codex review')" = 3 ] || [ $i -gt 100 ]; do sleep 0.1; i=$((i + 1)); done
	kill -KILL "$(runner_pid 43)"
	stop_agent review
	check "a runner killed mid-review is reaped" wait_status "FAILED" 5
	start 43 >/dev/null
	check "the restart finishes the review" reviewed 43
	check "without implementing again" test "$(turns 'claude implement')" = 2
}

scenario_conflicts() {
	echo "conflicts: a PR that conflicts with main is merged before its review"
	setup conflicts
	echo 'echo "// main" >>widgets.go' >"$state/main-moves"
	start 42 >/dev/null
	check "the merged PR reaches a clean review" wait_status "review ✓"
	check "the implementer merged once" test "$(turns 'claude merge')" = 1
	check "the merge took no fix round" eventually 5 bash -c "test \"\$(grep -c '^codex review' '$state/agents.log')\" = 1"
	local branch head
	branch=$(git -C "$sandbox/origin.git" for-each-ref --format='%(refname:short)' 'refs/heads/*/42-*')
	head=$(git -C "$sandbox/origin.git" rev-parse "$branch")
	check "the PR branch has a merge commit" test "$(git -C "$sandbox/origin.git" rev-list --merges --count main.."$branch")" = 1
	check "main is merged in, not rebased onto" git -C "$sandbox/origin.git" merge-base --is-ancestor main "$branch"
	check "the review covers the merge commit" grep -q "head: $head" "$sandbox/tasks/acme-widgets-42.md"

	issue 43 "Fix pagination"
	echo 'echo "package widgets" >other.go' >"$state/main-moves"
	start 43 >/dev/null
	check "a clean base update goes straight to review" reviewed 43
	check "with no merge turn" test "$(turns 'claude merge')" = 1
	branch=$(git -C "$sandbox/origin.git" for-each-ref --format='%(refname:short)' 'refs/heads/*/43-*')
	check "and no merge commit" test "$(git -C "$sandbox/origin.git" rev-list --merges --count "$branch")" = 0
}

scenario_respond() {
	echo "respond: several questions from one turn, answered in one sitting"
	setup respond
	touch "$state/block-once"
	start 42 >/dev/null
	check "the task waits on both questions" wait_status "NEEDS_DECISION"
	task 42 >"$sandbox/question.txt"
	check "enter opens the first question" contains "$sandbox/question.txt" "Retry 4xx?"
	check "the first answer leaves one question" dash -- refreshed keys=l pick=acme/widgets#42 'keys=\rB\r' "wait=1 question still waiting"
	check "the task still waits" wait_status "NEEDS_DECISION" 1
	check "the second answer relaunches the run" dash -- refreshed keys=l pick=acme/widgets#42 'keys=\r\r' "wait=Resumed acme/widgets#42 with the answers"
	check "the run reaches a clean review" wait_status "review ✓"
	check "the planner resumed once, with both answers" test "$(grep -c 'planner resume' "$state/role-sessions.log")" = 1
	check "resume carries the first answer" contains "$state/prompt.txt" "Decision: B. 4xx and 5xx"
	check "resume carries the second answer" contains "$state/prompt.txt" "Decision: A. 3 tries"
}

scenario_cancel() {
	echo "cancel: stopping a run keeps its work and can be resumed"
	setup cancel
	E2E_AGENT_SLEEP=30.017 start 42 >/dev/null
	check "the runner is working" wait_status "IMPLEMENTING" 5
	sleep 0.5
	local pid
	pid=$(runner_pid 42)
	check "c then y cancels the run" dash -- refreshed keys=l pick=acme/widgets#42 keys=cy "wait=Cancelled acme/widgets#42; the branch and worktree are kept"
	check "the task is FAILED" wait_status "FAILED" 1
	check "no runner or agent is left" processes_gone "$pid" implement
	local log
	log=$(ls "$sandbox"/logs/acme-widgets-42.log)
	check "the log shows who stopped it" contains "$log" "foreman: cancel requested; stopping runner"
	check "a second cancel has nothing to stop" dash -- refreshed keys=l pick=acme/widgets#42 keys=c "wait=acme/widgets#42 is FAILED with no runner; nothing to cancel"
	start 42 >/dev/null
	check "starting it again resumes the cancelled task" wait_status "review ✓"
}

scenario_reset() {
	echo "reset: a FAILED run is discarded locally and started again on its open PR"
	setup reset
	issue 42 "Add retries" '[{"name":"triaged"}]'
	start 42 >/dev/null
	check "the first run reaches a clean review" wait_status "review ✓"
	local file="$sandbox/tasks/acme-widgets-42.md" wt branch log
	wt=$(sed -n 's/^worktree: *//p' "$file")
	branch=$(sed -n 's/^branch: *//p' "$file")
	log=$(ls "$sandbox"/logs/acme-widgets-42.log)
	check "the first runner finishes before reset" eventually 5 grep -qF "finished" "$log"
	set_state "acme/widgets#42" FAILED
	echo wip >"$wt/notes.txt"
	echo '[[{"id":71,"html_url":"https://github.com/acme/widgets/pull/942#issuecomment-71","body":"Only retry idempotent calls.","updated_at":"2026-10-01T10:00:00Z","user":{"login":"brymartinez"}}]]' \
		>"$state/conv-repos-acme-widgets-issues-942-comments.json"
	local writes
	writes=$(grep -c 'api --method' "$state/gh.log" || true)

	mv "$state/pr-942.json" "$state/pr-942.hold"
	check "with GitHub failing, x then y keeps the run" dash -- refreshed keys=l pick=acme/widgets#42 keys=xy "wait=nothing was deleted"
	check "and the task file" grep -q '^state: FAILED' "$file"
	check "and the dirty worktree" test -f "$wt/notes.txt"
	mv "$state/pr-942.hold" "$state/pr-942.json"

	check "x then y resets the task" dash -- refreshed keys=l pick=acme/widgets#42 keys=xy "wait=Reset acme/widgets#42"
	check "the task file keeps only the PR link" bash -c "grep -q '^reset:' '$file' && ! grep -q '^implementation_agent:' '$file'"
	check "the dirty worktree is gone" test ! -e "$wt"
	check "the local branch is gone" test -z "$(git -C "$sandbox/repositories/acme-widgets" branch --list "$branch")"
	check "the runner log is gone" test ! -e "$log"
	check "the remote branch is kept" git --git-dir="$sandbox/origin.git" rev-parse --verify -q "refs/heads/$branch"
	check "reset wrote nothing to GitHub" test "$(grep -c 'api --method' "$state/gh.log")" = "$writes"
	check "the task leaves delegated work" bash -c "! (dash -- refreshed print 2>/dev/null | grep -qF FAILED)"

	local turns
	turns=$(grep -c . "$state/agents.log")
	dash --auto -- refreshed sleep=2 >/dev/null 2>&1
	check "auto mode leaves a reset issue alone" test "$(grep -c . "$state/agents.log")" = "$turns"
	check "and the reset mark stays" grep -q '^reset:' "$file"

	start 42 >/dev/null
	check "a manual start reaches a clean review" wait_status "review ✓"
	check "the new run continues PR #942" bash -c "grep -q '^pr: 942$' '$file' && grep -q '^prior_pr: 942$' '$file' && ! grep -q '^reset:' '$file'"
	check "on the PR's branch" grep -q "^branch: $branch\$" "$file"
	check "a fresh session receives the checked plan" contains "$state/plan-posted-prompt.txt" "### Task 1: retries"
	check "without prior PR discussion" bash -c "! grep -qE 'Continue updating pull request #942|Only retry idempotent calls' '$state/plan-posted-prompt.txt'"
	check "the branch kept the first run's commit" test "$(git --git-dir="$sandbox/origin.git" log --oneline "$branch" | grep -c 'feat: retries')" = 2
}

scenario_tui() {
	echo "tui: launch flags, the removed commands, and the dashboard's help"
	setup tui
	foreman </dev/null >"$sandbox/usage.txt" 2>&1
	check "foreman exits 0 on a pipe" test $? -eq 0
	check "and prints usage" contains "$sandbox/usage.txt" "-a, --auto"
	check "the usage names -c" contains "$sandbox/usage.txt" "foreman -c"
	check "the usage lists no removed command" bash -c "! grep -qE 'foreman (inbox|status|show|start|respond|resume|cancel|clean|config|logs)' '$sandbox/usage.txt'"
	local cmd
	for cmd in inbox status show start respond resume cancel clean config logs tui "config --edit" "--auto --no-auto" "-c -a"; do
		check "foreman $cmd exits 64" bash -c "cd '$sandbox' && '$work/foreman' $cmd </dev/null >/dev/null 2>&1; [ \$? -eq 64 ]"
	done
	check "foreman --version prints the version" bash -c "'$work/foreman' --version | grep -q '^foreman '"

	# The terminal check runs before the config is read, so nothing a piped `foreman`
	# never needed can make it fail where it used to print usage.
	foreman </dev/null >"$sandbox/broken.txt" 2>&1
	check "a pipe prints usage without the dashboard" test $? -eq 0
	check "and prints usage, not the error" contains "$sandbox/broken.txt" "-a, --auto"

	local saved="$sandbox/home/.local/share/foreman/state.json" version
	version=$("$work/foreman" --version)
	dash -- refreshed keys=? sleep=0.3 print >"$sandbox/help.txt" 2>/dev/null
	check "? shows the keys" contains "$sandbox/help.txt" "switch the log between cleaned and raw lines"
	check "and the version" contains "$sandbox/help.txt" "KEYS · $version"
	check "any key closes the help without quitting" dash -- refreshed keys=? keys=q "wait=DELEGATED WORK"
	check "--no-auto starts with auto mode off" dash --no-auto -- refreshed "wait=auto off"
	check "and saves nothing" test ! -e "$saved"
	issue 42 "Add retries" '[{"name":"triaged"}]'
	assign 42
	check "--auto starts with auto mode on" dash --auto -- refreshed "wait=auto on"
	check "and auto mode starts new work" wait_status "review ✓"
	check "-a saves nothing either" test ! -e "$saved"
	check "a turns auto mode on and saves it" dash --no-auto -- refreshed keys=a "wait=auto on"
	check "the saved choice is on" grep -q '"auto": *true' "$saved"
	check "a launch flag beats the saved choice" dash --no-auto -- refreshed "wait=auto off"
	check "and leaves it saved" grep -q '"auto": *true' "$saved"
}

scenario_routing() {
	echo "routing: a routed task keeps its profile"
	setup routing
	printf 'profiles: {}\n' >"$sandbox/routing.yaml"
	check "an invalid routing.yaml leaves the dashboard working" dash -- refreshed
	rm "$sandbox/routing.yaml"

	# A dashboard start routed #42 to a profile that plans with opus, and the run failed.
	cat >"$sandbox/seed-42.md" <<EOF2
---
repo: acme/widgets
number: 42
kind: issue
title: Add retries
url: https://github.com/acme/widgets/issues/42
state: FAILED
implementation_agent: claude
profile:
  name: deep
  agent: claude
  plan_model: opus
  model: opus
route_reason: broad or ambiguous design work
---
EOF2
	seed_task "acme/widgets#42" "$sandbox/seed-42.md"
	check "a retry with the same agent starts" start 42
	check "the run reaches a clean review" wait_status "review ✓"
	local log
	log=$(ls "$sandbox"/logs/acme-widgets-42.log)
	check "the log has the route line" contains "$log" "route:deep:claude:broad or ambiguous design work"
	check "the route line comes before the first turn" bash -c "grep -nE 'route:|claude:[a-z]+:plan' '$log' | head -1 | grep -qF route:"
	check "planning uses the profile's model" bash -c "! grep -qF 'claude model=sonnet' '$state/models.log'"
	check "the competing agent still reviews" contains "$state/agents.log" "codex review"
	task 42 s >"$sandbox/show.txt"
	check "the show pane lists the profile and reason" contains "$sandbox/show.txt" "Profile       deep (plan opus, implement opus) · broad or ambiguous design work"
	check "the task file keeps the profile" contains "$sandbox/tasks/acme-widgets-42.md" "route_logged: true"
}

scenario_feedback() {
	echo "feedback: PR comments stay with the developer"
	setup feedback
	echo '[{"name":"test","bucket":"pass","link":"https://ci/1"}]' >"$state/checks.json"
	start 42 >/dev/null
	check "the run reaches the developer" wait_status "READY_FOR_HUMAN"

	# The developer comments on the pull request.
	conv="$state/conv-repos-acme-widgets-issues-942-comments.json"
	printf '[[{"id":4401,"html_url":"https://github.com/acme/widgets/pull/942#issuecomment-4401","body":"Cap the retries.","updated_at":"2026-10-01T09:00:00Z","user":{"login":"brymartinez"}}]]\n' >"$conv"
	check "a new comment leaves the task ready" wait_status "READY_FOR_HUMAN" 5
	screen >"$sandbox/inbox.txt"
	check "the inbox does not offer a feedback resume" test "$(grep -cE '^    REVIEWED' "$sandbox/inbox.txt" || true)" = 0
	check "the agent was not asked to answer" test "$(turns 'claude feedback')" = 0
	check "the comment was not answered by foreman" jq -e 'length == 1 and .[0][0].id == 4401' "$conv"
}

# conflicts marks PR #942 as conflicting with its base.
conflicts() {
	sed -i.bak 's/,"mergeable":"[A-Z]*"//; s/"isCrossRepository":false/"isCrossRepository":false,"mergeable":"CONFLICTING"/' "$state/pr-942.json"
}

scenario_conflict() {
	echo "conflict: a handed-over PR that conflicts with main is repaired once"
	setup conflict
	echo '[{"name":"test","bucket":"pass","link":"https://ci/1"}]' >"$state/checks.json"
	start 42 >/dev/null
	check "the run reaches the developer" wait_status "READY_FOR_HUMAN"
	(
		cd "$sandbox/checkout"
		echo "package widgets // main moved" >main.go
		git add main.go && git commit -qm "main moves on" && git push -q origin main
	)

	conflicts
	screen >/dev/null
	check "the refresh starts a repair" eventually 10 grep -q 'claude conflict' "$state/agents.log"
	screen >/dev/null
	check "the repair is reviewed and handed back" wait_status "READY_FOR_HUMAN" 15
	check "the implementer repaired it once" test "$(turns 'claude conflict')" = 1
	check "in its own session" test "$(turns 'claude implement')" = 1
	check "the reviewer reviewed the merge" test "$(turns 'codex review')" = 2
	local wt
	wt=$(sed -n 's/^worktree: *//p' "$sandbox/tasks/acme-widgets-42.md")
	check "the branch now includes main" git -C "$wt" merge-base --is-ancestor "$(git --git-dir="$sandbox/origin.git" rev-parse main)" HEAD

	touch "$state/conflict-fail"
	conflicts
	screen >/dev/null
	check "a failed repair needs a decision" wait_status "NEEDS_DECISION" 15
	screen >/dev/null
	screen >/dev/null
	check "the same heads are not tried again" test "$(turns 'claude conflict')" = 2
	check "the task file names the blocker" contains "$sandbox/tasks/acme-widgets-42.md" "the merge breaks the tests"
	check "the worktree is kept" test -d "$wt"
}

scenario_history() {
	echo "history: merged and closed PRs with their phase times and logs"
	setup history
	check "the dashboard delegates #42" start 42
	check "the run is handed to the developer" wait_status "READY_FOR_HUMAN" 15
	check "the task file records the attempt's handoff" grep -q 'handoff_at:' "$sandbox/tasks/acme-widgets-42.md"
	sed -i.bak 's/"state":"OPEN"/"state":"MERGED","title":"Add retries","closedAt":"2026-10-04T10:00:00Z","mergedAt":"2026-10-04T10:00:00Z"/' "$state/pr-942.json"
	screen >/dev/null
	check "the merged PR ends the task" grep -q '^state: DONE' "$sandbox/tasks/acme-widgets-42.md"
	check "the merge ends the attempt" grep -q 'ended_at:' "$sandbox/tasks/acme-widgets-42.md"
	# An older task's log with no task file: its PR still has a row.
	printf '2026-09-01T09:00:00Z foreman: runner 1 started\n2026-09-01T09:20:00Z foreman: verified PR #907 https://github.com/acme/widgets/pull/907 at abc1234\n' >"$sandbox/logs/acme-widgets-7.log"
	echo '{"number":907,"url":"https://github.com/acme/widgets/pull/907","state":"CLOSED","title":"Old attempt","closedAt":"2026-09-02T10:00:00Z"}' >"$state/pr-907.json"
	dash -- refreshed keys=p "wait=#907" sleep=0.3 print >"$sandbox/history.txt" 2>/dev/null
	check "p opens the PR history" contains "$sandbox/history.txt" "PR HISTORY"
	check "the merged PR has a row with its title" grep -qE '#942 +Add retries +merged' "$sandbox/history.txt"
	check "the older PR from a log has a row" grep -qE '#907 +Old attempt +closed +unavailable' "$sandbox/history.txt"
	check "the newest close comes first" awk '/#942 +Add retries +merged/{a=NR} /#907 +Old attempt +closed/{b=NR} END{exit !(a && b && a<b)}' "$sandbox/history.txt"
	dash -- refreshed keys=p "wait=#942" 'keys=\r' "wait=total" sleep=0.3 print >"$sandbox/detail.txt" 2>/dev/null
	check "enter shows the phase times" contains "$sandbox/detail.txt" "planning"
	check "and the attempt's log" contains "$sandbox/detail.txt" "foreman: runner"
	check "j, ctrl-f, ctrl-b, ctrl-d, and ctrl-u page the list" dash -- refreshed keys=p "wait=#907" 'keys=j\x06\x02\x04\x15k' "wait=PR HISTORY"
	check "esc returns to the dashboard" dash -- refreshed keys=p "wait=#907" 'keys=\x1b' "wait=DELEGATED WORK"
}

evaluation_recorded() {
 foreman knowledge export acme/widgets 2>/dev/null | grep -qE '"type":"evaluated".*"evaluation":\{"task":"'"$1"'"'
}

scenario_learning() {
 echo "learning: recent reports from two tasks activate observed guidance"
 setup learning
 issue 43 "Fix pagination"
 for title in "Add retries" "Fix pagination"; do
  cat >"$state/evaluation-$title.json" <<'JSON'
{"assessment":"went fine","signals":[],"proposals":[{"kind":"practice","text":"Run go vet before each commit.","scope":"reusable","why":"vet caught a mistake","source":"observed","supports":[],"cites":[]}],"revisions":[]}
JSON
 done
 local guidance=$sandbox/knowledge/acme/widgets/knowledge.md
 local list=$sandbox/knowledge-list.txt
 start 42 >/dev/null
 check "the first task reaches a clean review" reviewed 42 20
 check "the first evaluation is appended" eventually 15 evaluation_recorded 42
 foreman knowledge list acme/widgets >"$list"
 check "one recent observation is a candidate" contains "$list" "candidate"
 check "the candidate stays out of knowledge.md" bash -c '! grep -qF "Run go vet" "$1"' _ "$guidance"
 start 43 >/dev/null
 check "the second task reaches a clean review" reviewed 43 20
 check "the second evaluation is appended" eventually 15 evaluation_recorded 43
 check "two recent observations activate the guidance" eventually 5 contains "$guidance" "Run go vet before each commit."
}

# write_knowledge_export creates one valid v2 event with a known task and text.
write_knowledge_export() {
 python3 -I - "$@" <<'PYTHON'
import datetime
import hashlib
import json
import sys

task, text = sys.argv[1:]
at = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
event = {
    "id": "", "type": "evaluated", "at": at,
    "evaluation": {
        "task": task, "task_at": at, "at": at, "fingerprint": "fp-" + task,
        "assessment": "Reviewed", "proposals": [{
            "kind": "convention", "text": text, "scope": "reusable",
            "source": "maintainer", "cites": ["D1"],
        }], "maintainer_refs": ["D1"],
    },
}
def encode(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False)

event["id"] = hashlib.sha256(encode(event).encode()).hexdigest()[:24]
print("<!-- foreman-knowledge-payload -->")
print("```jsonl")
print(encode({"format": "foreman-knowledge/2", "repo": "acme/widgets"}))
print(encode(event))
print("```")
PYTHON
}

# machine gives each CLI invocation its own database and rendered guidance.
machine() { sed -e "s|knowledge_dir: .*|knowledge_dir: $sandbox/knowledge-$1|" -e "s|database: .*|database: $sandbox/foreman-$1.db|" "$sandbox/config.yaml" >"$sandbox/config-$1.yaml"; }
on() { local m=$1; shift; FOREMAN_CONFIG="$sandbox/config-$m.yaml" foreman "$@"; }

scenario_knowledge_transfer() {
 echo "knowledge_transfer: export, append, preview, rebind, and maintain"
 setup knowledge_transfer
 machine b
 write_knowledge_export 1 "Wrap errors with the operation name." >"$sandbox/a-seed.md"
 write_knowledge_export 2 "Keep configuration documented." >"$sandbox/b-seed.md"
 local out=$sandbox/out.txt b=$sandbox/knowledge-b/acme/widgets/knowledge.md id
 check "ingest seeds the source" foreman knowledge ingest "$sandbox/a-seed.md"
 check "export writes the versioned payload" foreman knowledge export acme/widgets -o "$sandbox/a.md"
 check "the file uses format v2" contains "$sandbox/a.md" '"format":"foreman-knowledge/2"'
 check "ingest seeds the destination" on b knowledge ingest "$sandbox/b-seed.md"
 on b knowledge ingest "$sandbox/a.md" --dry-run >"$out"
 check "dry run previews the combined guidance" contains "$out" "Wrap errors"
 check "dry run leaves the destination unchanged" bash -c '! grep -qF "Wrap errors" "$1"' _ "$b"
 check "ingest adds the missing event" on b knowledge ingest "$sandbox/a.md"
 check "the destination now shows the source guidance" contains "$b" "Wrap errors"
 check "the destination keeps its prior guidance" contains "$b" "Keep configuration"
 on b knowledge ingest "$sandbox/a.md" >"$out"
 check "repeat reports that every event already exists" contains "$out" "nothing changed"
 if on b knowledge ingest "$sandbox/a.md" --repo acme/other >"$out" 2>&1; then
  fail "a different repository requires --rebind"
 else
  pass "a different repository requires --rebind"
 fi
 check "explicit rebind adds the same event under another repository" on b knowledge ingest "$sandbox/a.md" --repo acme/other --rebind
 id=$(on b knowledge list acme/other | awk '/Wrap errors/ {print $1}')
 check "pin takes a learning ID" on b knowledge pin acme/other "$id" --reason "Keep this guidance active"
 on b knowledge list acme/other >"$out"
 check "list reports the pin" contains "$out" "pinned"
 check "rewrite takes the same ID" on b knowledge rewrite acme/other "$id" --text "Describe the operation when wrapping errors." --reason "Clarify the wording"
 check "retire takes the same ID after rewrite" on b knowledge retire acme/other "$id" --reason "The guidance is obsolete"
 on b knowledge list acme/other >"$out"
 check "list reports retirement" contains "$out" "retired"
 check "restore takes the same ID" on b knowledge restore acme/other "$id" --reason "The guidance applies again"
 check "unpin takes the same ID" on b knowledge unpin acme/other "$id" --reason "Use the normal score"
 check "restore renders the rewritten text" contains "$sandbox/knowledge-b/acme/other/knowledge.md" "Describe the operation"
 sed 's/foreman-knowledge\/2/foreman-knowledge\/9/' "$sandbox/a.md" >"$sandbox/bad.md"
 if on b knowledge ingest "$sandbox/bad.md" >"$out" 2>&1; then
  fail "an invalid file is rejected"
 else
  pass "an invalid file is rejected"
 fi
}

scenario_account() {
	echo "account: a task keeps the gh account it started under for commits and pushes"
	setup account
	export E2E_CLONE_URL="e2e-host:$sandbox/origin.git"
	local file="$sandbox/tasks/acme-widgets-42.md" email=42+octo-work@users.noreply.github.com
	check "the dashboard delegates #42" start 42
	check "the runner reaches a clean review" wait_status "review ✓"
	check "the task pins the active gh account" grep -q '^account: octo-work$' "$file"
	check "and its noreply email" grep -q "^account_email: $email\$" "$file"
	check "the managed checkout pushes over SSH" contains "$sandbox/repositories/acme-widgets/.git/config" "e2e-host:"
	check "the SSH host was asked who it pushes as" contains "$state/ssh.log" "ssh -T -o BatchMode=yes e2e-host"
	check "the pushed commit is authored and committed by the pinned account" \
		test "$(git --git-dir="$sandbox/origin.git" log -1 --format='%an <%ae>|%cn <%ce>' --branches='*42-*')" = "octo-work <$email>|octo-work <$email>"
	check "the main checkout keeps its own identity" test "$(git -C "$sandbox/checkout" config user.name)" = e2e

	issue 43 "Fix pagination"
	file="$sandbox/tasks/acme-widgets-43.md"
	E2E_AGENT_SLEEP=30.017 start 43 >/dev/null
	check "a second task is working" wait_status "IMPLEMENTING" 5
	sleep 0.5
	kill -TERM "$(runner_pid 43)"
	check "stopping its runner leaves it FAILED" wait_status "FAILED" 5
	stop_agent implement
	local turns
	turns=$(grep -c . "$state/agents.log")
	echo '{"login":"octo-home","id":7}' >"$state/gh-user.json"
	start 43 >/dev/null 2>&1 || true
	check "a restart after gh switches accounts fails" grep -q '^state: FAILED' "$file"
	check "and says how to switch back" contains "$file" 'gh auth switch --user octo-work'
	check "and keeps the pin" grep -q '^account: octo-work$' "$file"
	rm "$state/gh-user.json"
	echo octo-home >"$state/ssh-user"
	start 43 >/dev/null 2>&1 || true
	check "a restart whose SSH key pushes as another account fails" grep -q '^state: FAILED' "$file"
	check "and names the SSH host" contains "$file" 'SSH host e2e-host pushes as octo-home'
	check "no agent ran for either restart" test "$(grep -c . "$state/agents.log")" = "$turns"
	rm "$state/ssh-user"
	start 43 >/dev/null
	check "a restart with matching accounts resumes the task" wait_status "review ✓"
	unset E2E_CLONE_URL
}

# use_storage <block> replaces the sandbox's storage section. A scenario that moves
# the workspace into a vault or a Notion stand-in seeds its data under sqlite first.
use_storage() {
	sed -i.bak '/^storage:$/,/^  backend: sqlite$/d' "$sandbox/config.yaml"
	printf '%s\n' "$1" >>"$sandbox/config.yaml"
}

# refresh_until <seconds> <expression> refreshes the dashboard, which pulls from and
# publishes to the workspace store, until the shell expression succeeds.
refresh_until() {
	local end=$((SECONDS + $1))
	until eval "$2"; do
		[ $SECONDS -lt $end ] || return 1
		dash --no-auto -s local -- refreshed >/dev/null 2>&1 || true
		sleep 0.2
	done
}

# note_get <file> <key> prints a frontmatter value of an Obsidian note without quotes.
note_get() { sed -n "s/^$2: *//p" "$1" | head -1 | tr -d "\"'"; }
# note_set <file> <key> <value> is a person editing one frontmatter key in Obsidian.
note_set() {
	python3 -I - "$@" <<'PY'
import re, sys
path, key, value = sys.argv[1:4]
text = open(path).read()
end = text.index("\n---\n", 4)
front, rest = text[:end], text[end:]
line = f"{key}: {value}"
if re.search(rf"^{key}:.*$", front, re.M):
    front = re.sub(rf"^{key}:.*$", lambda m: line, front, count=1, flags=re.M)
else:
    front += "\n" + line
open(path, "w").write(front + rest)
PY
}

# workflow <store> drives one task through the store the way a person does from another
# device: create, confirm scope, queue, answer two questions, and see the PR. The store
# adapter is a set of functions named <store>_create, _confirm, _queue, _answer, _field.
workflow() {
	local s=$1 id file dump
	"${s}_create"
	check "a refresh gives the new entry an L- ID" refresh_until 20 "[[ \"\$(${s}_field 'Foreman ID')\" =~ ^L-[0-9A-F]{8}\$ ]]"
	id=$("${s}_field" 'Foreman ID')
	file="$sandbox/tasks/acme-widgets-local-$id.md"
	check "the new entry is a local issue" bash -c "'$work/foreman' issue list | grep -qF '$id'"
	check "it is not triaged yet" bash -c "! '$work/foreman' issue list | grep -F '$id' | grep -qF triaged"
	sleep 1
	"${s}_confirm"
	check "confirming scope in the store saves the triage" refresh_until 20 "'$work/foreman' issue list | grep -F '$id' | grep -qF triaged"
	touch "$state/block-once"
	"${s}_queue"
	check "queueing starts the task with auto mode off" refresh_until 30 "grep -q '^state: NEEDS_DECISION' '$file'"
	check "the question reaches the store" refresh_until 30 "${s}_field Question | grep -qF 'Retry 4xx?'"
	check "the start clears the Queue box" refresh_until 20 "${s}_queue_ack"
	sleep 1
	"${s}_answer" B
	check "the first answer leaves the second question" refresh_until 30 "${s}_field Question | grep -qF 'Cap retries?'"
	check "and the answer is acknowledged" refresh_until 20 "${s}_answer_ack"
	sleep 1
	"${s}_answer" A
	check "the second answer resumes the same planner session" refresh_until 30 "grep -q 'planner resume' '$state/role-sessions.log'"
	check "the run reaches a clean review" eventually 40 grep -q 'verdict: clean' "$file"
	check "the PR link reaches the store" refresh_until 40 "${s}_field PR | grep -q 'pull/'"
	check "the planner resumed once" test "$(grep -c 'planner resume' "$state/role-sessions.log")" = 1
	check "resume carries both answers" bash -c "grep -qF 'Decision: B. 4xx and 5xx' '$state/prompt.txt' && grep -qF 'Decision: A. 3 tries' '$state/prompt.txt'"
	dump=$("${s}_dump")
	check "the store holds no host path" bash -c '! grep -qF "$1" <<<"$2"' bash "$sandbox" "$dump"
	check "nor a provider session id or runner pid" bash -c '! grep -qiE "session_id|runner_pid" <<<"$1"' bash "$dump"
}

obsidian_note() { echo "$sandbox/vault/Foreman/Tasks/Search page.md"; }
obsidian_create() {
	mkdir -p "$sandbox/vault/Foreman/Tasks"
	printf -- '---\nrepository: acme/widgets\n---\nAdd search to the widgets page.\n' >"$(obsidian_note)"
}
obsidian_confirm() {
	printf '\n## Confirmed triage\n\nProceed with search as described. Implement in https://github.com/acme/widgets.\n' >>"$(obsidian_note)"
	note_set "$(obsidian_note)" scope_confirmed true
}
obsidian_queue() { note_set "$(obsidian_note)" queue true; }
obsidian_queue_ack() { [ "$(obsidian_field Queue)" = false ]; }
obsidian_answer() { note_set "$(obsidian_note)" answer "$1"; }
obsidian_answer_ack() { [ -z "$(obsidian_field Answer)" ]; }
obsidian_dump() { cat "$(obsidian_note)"; }
obsidian_field() {
	case $1 in
	'Foreman ID') note_get "$(obsidian_note)" foreman_id ;;
	Question) note_get "$(obsidian_note)" foreman_question ;;
	Queue) note_get "$(obsidian_note)" queue ;;
	Answer) note_get "$(obsidian_note)" answer ;;
	PR) note_get "$(obsidian_note)" foreman_pr ;;
	esac
}
export -f note_get note_set obsidian_note obsidian_field obsidian_dump

scenario_obsidian() {
	echo "obsidian: move a workspace into a vault, then run a task from notes"
	setup obsidian
	local vault=$sandbox/vault out=$sandbox/out.txt id
	local knowledge_note="$vault/Foreman/Repository Knowledge/acme/widgets.md"
	mkdir -p "$vault"
	printf 'Proceed with search as described. Implement in https://github.com/acme/widgets.\n' >"$sandbox/local-triage.md"
	id=$(printf 'Kept from before the move.' | foreman issue add --title "Existing issue" --description-file - --triage-file "$sandbox/local-triage.md")
	write_knowledge_export 1 "Wrap errors with the operation name." >"$sandbox/seed.md"
    check "the host has knowledge before the move" foreman knowledge ingest "$sandbox/seed.md"
	use_storage "storage:
  backend: obsidian
  obsidian:
    vault: $vault"
	if foreman issue list >"$out" 2>&1; then fail "an unmoved workspace is refused"; else check "an unmoved workspace is refused and names the move" contains "$out" "foreman storage move"; fi
	check "storage check passes against the vault" foreman storage check
	check "the check leaves no test note" bash -c "! ls '$vault/Foreman/Tasks' | grep -q 'connectivity check'"
	foreman storage move >"$out" 2>&1 || true
	check "the move reports its counts" contains "$out" "Moved 0 tasks, 1 issues without a task"
	check "the move publishes guidance and the event log" contains "$knowledge_note" '<!-- foreman:knowledge-log -->'
    check "the log holds the original evaluation" contains "$knowledge_note" '"task":"1"'
	check "the issue is a note with its ID" bash -c "grep -rqF 'foreman_id: $id' '$vault/Foreman/Tasks'"
	check "the move sets no Queue box" bash -c "! grep -rq '^queue: true' '$vault/Foreman/Tasks'"
	check "the workspace opens after the move" foreman issue list
	foreman storage move >"$out" 2>&1 || true
	check "a second move changes nothing" contains "$out" "already moved"
	workflow obsidian
}

notion_stub() { python3 -I "$root/scripts/notion-stub.py" "$@"; }
notion_live_probe() { python3 -I "$root/scripts/notion-probe.py" "$@"; }
notion_admin() { # notion_admin <verb> [json]
	if [ -n "${FOREMAN_PROBE_TASKS_SOURCE:-}" ]; then
		local verb=$1
		shift
		notion_live_probe "$verb" "$FOREMAN_PROBE_TASKS_SOURCE" "$@"
	elif [ $# -gt 1 ]; then
		curl -fsS -X POST -H 'Content-Type: application/json' -d "$2" "$FOREMAN_NOTION_API/__admin/$1"
	else
		curl -fsS "$FOREMAN_NOTION_API/__admin/$1"
	fi
}
notion_json() { python3 -I -c 'import json,sys; d=json.load(sys.stdin); print(d.get(sys.argv[1], "") if isinstance(d, dict) else "")' "$1"; }
notion_page() {
	if [ -n "${FOREMAN_PROBE_TASKS_SOURCE:-}" ]; then
		notion_live_probe page "$FOREMAN_PROBE_TASKS_SOURCE"
	else
		curl -fsS -G --data-urlencode "prop=Name" --data-urlencode "equals=Search page" "$FOREMAN_NOTION_API/__admin/page"
	fi
}
notion_field() { notion_page 2>/dev/null | notion_json "$1"; }
notion_dump() {
	if [ -n "${FOREMAN_PROBE_TASKS_SOURCE:-}" ]; then
		notion_admin dump
	else
		notion_admin pages
	fi
}
notion_create() { notion_admin create '{"set":{"Name":"Search page","Repository":"acme/widgets"}}' >/dev/null; }
notion_confirm() {
	notion_admin edit '{"find":{"Name":"Search page"},"set":{"Confirmed triage":"Proceed with search as described. Implement in https://github.com/acme/widgets.","Scope confirmed":true}}' >/dev/null
}
notion_queue() { notion_admin edit '{"find":{"Name":"Search page"},"set":{"Queue":true}}' >/dev/null; }
notion_queue_ack() { [ "$(notion_field Queue)" = False ]; }
notion_answer() {
	local code
	code=$(notion_field Question | sed -n 's/^\[\([0-9a-f][0-9a-f]*\)\].*/\1/p')
	[ -n "$code" ] || return 1
	notion_admin edit "{\"find\":{\"Name\":\"Search page\"},\"set\":{\"Answer\":\"$code $1\"}}" >/dev/null
}
notion_answer_ack() { notion_field Answer | grep -qE '^[a-f0-9]{12} B$'; }
export -f notion_live_probe notion_admin notion_json notion_page notion_field notion_dump

scenario_notion() {
	echo "notion: move a workspace into Notion with a retry, then run a task from pages"
	setup notion
	local out=$sandbox/out.txt id
	notion_stub "$sandbox/notion-port" "$sandbox/notion-parent" >"$sandbox/notion.log" 2>&1 &
	listeners="$listeners $!"
	eventually 10 test -s "$sandbox/notion-port"
	eventually 10 test -s "$sandbox/notion-parent"
	export FOREMAN_NOTION_API="http://127.0.0.1:$(cat "$sandbox/notion-port")" FOREMAN_NOTION_TOKEN=secret_stub_token
	printf 'Proceed with search as described. Implement in https://github.com/acme/widgets.\n' >"$sandbox/local-triage.md"
	id=$(printf 'Kept from before the move.' | foreman issue add --title "Existing issue" --description-file - --triage-file "$sandbox/local-triage.md")
	use_storage "storage:
  backend: notion
  notion:
    parent_page_id: $(cat "$sandbox/notion-parent")"
	if foreman issue list >"$out" 2>&1; then fail "an unmoved workspace is refused"; else check "an unmoved workspace is refused and names the move" contains "$out" "foreman storage move"; fi
	check "storage check passes against the stand-in" foreman storage check
	notion_admin fail '{"method":"PATCH","prefix":"/v1/blocks","status":400}' >/dev/null
	if foreman storage move >"$out" 2>&1; then fail "a move that loses a write fails"; else pass "a move that loses a write fails"; fi
	check "and the workspace is still refused" bash -c "! '$work/foreman' issue list"
	notion_admin fail '{"clear":true}' >/dev/null
	foreman storage move >"$out" 2>&1 || true
	check "the retried move succeeds" contains "$out" "Moved 0 tasks, 1 issues without a task"
	check "the retry made one page, not two" test "$(notion_admin pages | python3 -I -c 'import json,sys; print(len([p for p in json.load(sys.stdin) if p["Foreman ID"] == sys.argv[1]]))' "$id")" = 1
	check "the move set no Queue box" bash -c "! notion_admin pages | grep -q '\"Queue\": true'"
	foreman storage move >"$out" 2>&1 || true
	check "a second move changes nothing" contains "$out" "already moved"
	workflow notion
	check "the token never reaches the logs or the task files" bash -c "! grep -rqF secret_stub_token '$sandbox/logs' '$sandbox/tasks' 2>/dev/null"
	unset FOREMAN_NOTION_API FOREMAN_NOTION_TOKEN
}

# Only scripts/probe-notion.sh --workflow opts into this scenario.
scenario_notion_live() {
	[ -n "${FOREMAN_PROBE_NOTION_PARENT:-}" ] && [ -n "${FOREMAN_PROBE_NOTION_VERSION:-}" ] || {
		echo "use scripts/probe-notion.sh --workflow <empty disposable page>" >&2
		return 1
	}
	notion_live_probe blank "$FOREMAN_PROBE_NOTION_PARENT"
	setup notion-live
	use_storage "storage:
  backend: notion
  notion:
    parent_page_id: $FOREMAN_PROBE_NOTION_PARENT"
	foreman storage check
	FOREMAN_PROBE_TASKS_SOURCE="$(notion_live_probe source "$FOREMAN_PROBE_NOTION_PARENT")"
	export FOREMAN_PROBE_TASKS_SOURCE
	workflow notion
	unset FOREMAN_PROBE_TASKS_SOURCE
}

triage_42() {
	assign 42
	dash -- refreshed 'pick=acme/widgets#42' 'keys=f' confirm-branch 'wait=Triage session ended'
}

scenario_simplified() {
	echo "simplified: confirmed plan, bounded review, and manual merge lesson"
	setup simple-pass
	check "confirmation starts without a second delegation" triage_42
	check "the reviewed change opens a PR" eventually 25 test -s "$state/pr-942.json"
	local task_file="$sandbox/tasks/acme-widgets-42.md" pushed
	check "Foreman records the opened PR" eventually 20 contains "$task_file" "pr: 942"
	check "the planner sees both confirmed requirements" contains "$state/prompt.txt" "- R2: Keep other calls unchanged."
	check "the implementer receives the prepared criteria" contains "$state/plan-posted-prompt.txt" "AC-2 (R2)"
	check "Foreman saves retry evidence" contains "$task_file" "5xx retry check passed"
	check "Foreman saves evidence for other responses" contains "$task_file" "Other responses check passed"
	check "the standard review checks the local candidate" contains "$state/adversarial-review-prompt.txt" "AC-2 (R2)"
	check "the final review checks the same scope" contains "$state/final-review-prompt.txt" "AC-2 (R2)"
	check "both reviewers see an unpublished branch" test "$(cat "$state/review-origin.log")" = $'local\nlocal'
	check "there are two reviews" test "$(grep -c '^codex review$' "$state/agents.log")" = 2
	pushed=$(jq -r '.headRefOid' "$state/pr-942.json")
	check "the standard review covers the published commit" contains "$state/adversarial-review-prompt.txt" "...$pushed"
	check "the final review covers the published commit" contains "$state/final-review-prompt.txt" "...$pushed"
	check "evidence names the published commit" contains "$task_file" "revision: $pushed"

	setup simple-handoff
	touch "$state/priority-blocker"
	check "confirmation starts the blocked task" triage_42
	check "three reviews ask for a decision" wait_status "NEEDS_DECISION"
	check "three reviews have completed" test "$(grep -c '^codex review$' "$state/agents.log")" = 3
	check "standard blockers prevent the final review" test ! -e "$state/final-review-prompt.txt"
	check "the blocked task has no PR" test ! -e "$state/pr-942.json"
	check "choosing a handoff opens no fourth review" dash -- refreshed keys=l 'pick=acme/widgets#42' 'keys=\rB\r' 'wait=HANDED_OFF'
	check "the handoff contains the outstanding priority" bash -c "grep -qF '[P2]' '$sandbox/logs/'*-handoff-*.md"

	local branch="feat/42-add-retries" head stamp out
	head=$(git -C "$sandbox/worktrees/acme-widgets/$branch" rev-parse HEAD)
	stamp=$(date -u +%Y-%m-%dT%H:%M:%SZ)
	jq -n --arg branch "$branch" --arg head "$head" --arg at "$stamp" '{
		number: 942, url: "https://github.com/acme/widgets/pull/942", state: "MERGED",
		headRefName: $branch, headRefOid: $head, baseRefName: "main",
		title: "fix: add retries", body: "Closes #42", createdAt: $at, mergedAt: $at
	}' >"$state/pr-942.json"
	jq -s . "$state/pr-942.json" >"$state/pr-list.json"
	out="$sandbox/knowledge.md"
	check "the next dashboard refresh catches the manual merge" dash -- refreshed print
	check "the merged lesson can be exported" foreman knowledge export acme/widgets -o "$out"
	check "the log holds one manual merge lesson" test "$(grep -c '"manual_handoff":true' "$out")" = 1
}

scenarios=${*:-simplified}
for s in $scenarios; do
	case "$s" in
		simplified | runner) scenario_simplified ;;
		knowledge_transfer) scenario_knowledge_transfer ;;
		notion_live)
			echo "The legacy Notion workflow probe is retired. Run scripts/probe-notion.sh without --workflow to check connectivity." >&2
			exit 2 ;;
		*)
			echo "Scenario '$s' used the retired planner workflow. Use 'simplified' for the current workflow." >&2
			exit 2 ;;
	esac
done
if [ $failures -gt 0 ]; then
	echo "$failures check(s) failed"
	exit 1
fi
echo "all checks passed"
