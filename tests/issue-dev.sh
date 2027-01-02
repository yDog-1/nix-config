#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
export CONTROLLER="${CONTROLLER:-${SNAPSHOT_CONFIG:-$root/packages/idd/runtime}/issue-dev.sh}"
if [[ $CONTROLLER != /* ]]; then CONTROLLER="$PWD/$CONTROLLER"; fi
if [[ ! -f $CONTROLLER ]]; then
  printf 'SKIP: controller not present: %s\n' "$CONTROLLER" >&2
  exit 77
fi
snapshot_config=${SNAPSHOT_CONFIG:-$(dirname -- "$CONTROLLER")}
if [[ -n ${IDD_GO_EXECUTABLE:-} ]]; then
  if [[ $IDD_GO_EXECUTABLE != /* || ! -f $IDD_GO_EXECUTABLE || ! -x $IDD_GO_EXECUTABLE ]]; then
    printf 'IDD_GO_EXECUTABLE must be an absolute path to an executable file\n' >&2
    exit 2
  fi
fi

scratch=$(mktemp -d)
scratch=$(cd -- "$scratch" && pwd -P)
trap 'rm -rf -- "$scratch"' EXIT
export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/home/.config" XDG_STATE_HOME="$scratch/home/.local/state"
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$scratch/gitconfig"
export GIT_ALLOW_PROTOCOL=file GIT_TERMINAL_PROMPT=0
export TEST_REPO=yDog-1/widget TEST_ISSUE=42 TEST_PR=87 TEST_SEED="$scratch/seed"
export TEST_URL="https://github.com/$TEST_REPO.git"
export TEST_HEAD_REF="issue-dev/issue-$TEST_ISSUE"
mkdir -p "$HOME" "$scratch/bin" "$scratch/config" "$scratch/runtime"
support=$(dirname -- "$CONTROLLER")
if [[ -n ${IDD_GO_EXECUTABLE:-} ]]; then
  cp -R --no-preserve=mode -- "$snapshot_config/." "$scratch/runtime/"
fi
cp --no-preserve=mode -- "$CONTROLLER" "$scratch/runtime/issue-dev.sh"
cp --no-preserve=mode -- "$support"/{pr-stops.sh,status.sh,initial.sh,initial-abandon.sh,start-pi.py,initial-prs.graphql,issue-dependencies.graphql,repair-policy.py,repairs.sh,ci-infra.sh} "$scratch/runtime/"
cp -- "$support/github.sh" "$scratch/runtime/github-base.sh"
export PATH="$scratch/bin:$PATH"

fail() {
  printf 'FAIL [%s]: %s\n' "${scenario:-setup}" "$*" >&2
  for log in hc launcher pi gh merged comments comment-post review-writes; do
    if [[ -s ${TEST_LOG:-/dev/null}/$log.jsonl ]]; then
      printf '%s calls:\n' "$log" >&2
      jq -c . "$TEST_LOG/$log.jsonl" >&2 || :
    fi
  done
  exit 1
}

assert_eq() {
  [[ $1 == "$2" ]] || fail "$3: expected <$1>, got <$2>"
}

cat > "$scratch/runtime/github.sh" <<'MOCK'
if [[ -n ${runtime_dir:-} ]]; then source "$runtime_dir/github-base.sh"; fi
initial_pr_inventory_mock() { printf '[]\n'; }
_issue_dev_snapshot() {
  [[ $1 == initial-prs ]] && initial_pr_inventory_mock
}
issue_snapshot() {
  [[ $# == 1 && $1 == "$TEST_ISSUE" && -f $ISSUE_DEV_CONFIG/issue.json ]] || return 2
  cat "$ISSUE_DEV_CONFIG/issue.json"
}
pr_snapshot() {
  [[ $# -ge 1 && $# -le 2 && $1 == "$TEST_PR" ]] || return 2
  # These fixtures supply an already-normalized snapshot. Tests with a real
  # check policy use enable_pr_candidate_fixture and the actual normalizer.
  jq -e '.Rules == null' <<< "${2:-null}" >/dev/null || return 2
  if [[ ${TEST_PAUSE_ON_MERGE_SNAPSHOT:-0} == 1 && -e $TEST_LOG/pi-verdict ]]; then
    rm -f -- "$ISSUE_DEV_STATE/merge-enabled"
  fi
  cat "$ISSUE_DEV_CONFIG/pr.json"
}
merged_pr_for_issue() {
  [[ $1 == "$TEST_ISSUE" ]] || return 2
  jq -r 'select(.state == "MERGED") | .number' "$ISSUE_DEV_CONFIG/pr.json"
}
issue_comments() {
  [[ $# == 1 && $1 == "$TEST_ISSUE" ]] || return 2
  if [[ ${TEST_COMMENTS_UNAVAILABLE:-0} == 1 ]]; then return 1; fi
  jq -s '.' "$TEST_LOG/comments.jsonl"
}
append_issue_comment() {
  local id
  id=$(jq -s 'map(.id) | (max // 0) + 1' "$TEST_LOG/comments.jsonl")
  jq -cn --argjson id "$id" --arg login "$1" --arg type "$2" --arg created_at "$3" --arg body "$4" \
    --arg updated_at "${5:-$3}" \
    '{id:$id,user:{login:$login,type:$type},body:$body,created_at:$created_at,updated_at:$updated_at}' >> "$TEST_LOG/comments.jsonl"
}
post_issue_comment() {
  [[ $# == 2 && $1 == "$TEST_ISSUE" ]] || return 2
  if [[ $2 == *実行中* && ${TEST_LIVE_STATUS:-0} != 1 ]]; then return 1; fi
  jq -cn --argjson number "$1" --arg body "$2" '{number:$number,body:$body}' >> "$TEST_LOG/comment-post.jsonl"
  if [[ ${TEST_POST_RESULT:-} == rejected ]]; then return 1; fi
  local timestamp=${TEST_COMMENT_TIME:-2026-01-02T00:00:00Z}
  append_issue_comment yDog-1 User "$timestamp" "$2"
  if [[ $2 == *実行中* && -n ${TEST_STATUS_PIPE:-} ]]; then printf 'posted\n' > "$TEST_STATUS_PIPE"; fi
  if [[ ${TEST_RETRY_DURING_POST:-0} == 1 ]]; then
    append_issue_comment yDog-1 User "$timestamp" '/agent retry'
  fi
  [[ ${TEST_POST_RESULT:-} != ambiguous ]]
}
update_issue_comment() {
  if [[ $2 == *実行中* && ${TEST_LIVE_STATUS:-0} != 1 ]]; then return 1; fi
  local timestamp=${TEST_COMMENT_TIME:-2026-01-02T00:00:00Z}
  jq -cn --argjson id "$1" --arg body "$2" '{id:$id,body:$body}' >> "$TEST_LOG/comment-patch.jsonl"
  [[ ${TEST_POST_RESULT:-} != rejected ]] || return 1
  jq -c --argjson id "$1" --arg body "$2" --arg timestamp "$timestamp" '
    if .id == $id then .body = $body | .updated_at = $timestamp else . end
  ' "$TEST_LOG/comments.jsonl" > "$TEST_LOG/updated-comments.jsonl"
  mv -- "$TEST_LOG/updated-comments.jsonl" "$TEST_LOG/comments.jsonl"
  if [[ ${TEST_RETRY_DURING_POST:-0} == 1 ]]; then
    append_issue_comment yDog-1 User "$timestamp" '/agent retry'
  fi
  [[ ${TEST_POST_RESULT:-} != ambiguous ]]
}
MOCK
source "$scratch/runtime/github.sh"
printf '%s\n' "$TEST_REPO" > "$scratch/config/repos"
printf 'Implement the test issue.\n' > "$scratch/config/implement.md"
printf 'Review the test PR.\n' > "$scratch/config/review.md"

cat > "$scratch/bin/launcher" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
jq -cn --args '$ARGS.positional' -- "$@" >> "$TEST_LOG/launcher.jsonl"
exec bash "$CONTROLLER" "$@"
MOCK
export ISSUE_DEV_LAUNCHER="$scratch/bin/launcher"

cat > "$scratch/bin/ghq" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case ${1:-} in
  root) printf '%s\n' "$GHQ_ROOT" ;;
  list)
    case " $* " in
      *' -p '*|*' --full-path '*) printf '%s\n' "$GHQ_ROOT/github.com/$TEST_REPO" ;;
      *) printf 'github.com/%s\n' "$TEST_REPO" ;;
    esac
    ;;
  *) printf 'unexpected ghq command: %s\n' "$*" >&2; exit 2 ;;
esac
MOCK

cat > "$scratch/bin/hc" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[[ ${1:-} == run ]] || { printf 'unexpected hc command: %s\n' "$*" >&2; exit 2; }
shift
bg=0 rm=0 name= label= cwd=
while (($#)); do
  case $1 in
    --bg) bg=1; shift ;;
    --rm) rm=1; shift ;;
    --name) name=$2; shift 2 ;;
    --label) label=$2; shift 2 ;;
    --cwd) cwd=$2; shift 2 ;;
    --json|--no-parent|--no-notify|--outlive-parent) shift ;;
    --) shift; break ;;
    -*) printf 'unexpected hc option: %s\n' "$1" >&2; exit 2 ;;
    *) break ;;
  esac
done
[[ $bg == 1 && $rm == 1 && -n $name && $label == ?*=?* && $cwd == /* && -d $cwd && $# -gt 0 ]] || {
  printf 'hc run requires --bg, --rm, --name, --label, --cwd, and command argv\n' >&2
  exit 2
}
jq -cn --arg name "$name" --arg label "$label" --arg cwd "$cwd" --args \
  '{name:$name,label:$label,cwd:$cwd,argv:$ARGS.positional}' -- "$@" >> "$TEST_LOG/hc.jsonl"
if [[ ${TEST_QUEUE_ONLY:-0} == 1 ]]; then exit 0; fi
if [[ -f $TEST_LOG/issue-at-launch.json ]]; then
  mv -- "$TEST_LOG/issue-at-launch.json" "$ISSUE_DEV_CONFIG/issue.json"
fi
cd -- "$cwd"
exec "$@"
MOCK

cat > "$scratch/bin/pi" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
session=
for ((i=1; i<=$#; i++)); do
  if [[ ${!i} == --session-id ]]; then
    j=$((i+1))
    session=${!j}
  elif [[ ${!i} == --session-id=* ]]; then
    session=${!i#*=}
  fi
done
[[ -n $session ]] || { printf 'Pi needs --session-id\n' >&2; exit 2; }
jq -cn --arg session "$session" --arg cwd "$(pwd -P)" \
  --arg head "$(git rev-parse HEAD)" --arg branch "$(git branch --show-current)" --arg prompt "${!#}" \
  '{session:$session,cwd:$cwd,head:$head,branch:$branch,prompt:$prompt}' >> "$TEST_LOG/pi.jsonl"
if [[ ${TEST_HOLD_PI:-0} == 1 ]]; then
  : > "$TEST_LOG/pi-ready"
  for ((i=0; i<1200; i++)); do
    [[ ! -e $TEST_LOG/pi-release ]] || break
    sleep 0.01
  done
  [[ -e $TEST_LOG/pi-release ]] || { printf 'timed out waiting to release Pi\n' >&2; exit 2; }
fi
if [[ ${TEST_KILL_PI:-0} == 1 ]]; then
  kill -KILL "$$"
fi
if [[ -n ${TEST_NEXT_HEAD:-} ]]; then
  git -C "$TEST_SEED" push -q "$TEST_URL" "$TEST_NEXT_HEAD:refs/heads/$TEST_HEAD_REF"
  jq --arg head "$TEST_NEXT_HEAD" '.head = $head' "$ISSUE_DEV_CONFIG/pr.json" > "$TEST_LOG/next-pr.json"
  mv -- "$TEST_LOG/next-pr.json" "$ISSUE_DEV_CONFIG/pr.json"
fi
if [[ -n ${TEST_REPAIR_REPLY_HEAD:-} ]]; then
  git -C "$TEST_SEED" push -q "$TEST_URL" "$TEST_REPAIR_REPLY_HEAD:refs/heads/$TEST_HEAD_REF"
  jq --arg head "$TEST_REPAIR_REPLY_HEAD" '
    .headRefOid = $head | .commits.nodes[0].commit.oid = $head |
    .reviewThreads.nodes[0].comments.nodes |= (. + [.[0] | .id = "reply" |
      .createdAt = "2026-01-03T00:00:00Z" | .replyTo = {id:"c"} |
      .body = "<!-- issue-dev:implementation --> Fixed; fixture-secret-reply"])' \
    "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/next-pr.json"
  mv -- "$TEST_LOG/next-pr.json" "$ISSUE_DEV_CONFIG/pr-node.json"
  printf '%s\n' 'fixture-secret-worker-output /private/fixture/path'
fi
if [[ -f $TEST_LOG/issue-after-pi.json ]]; then
  mv -- "$TEST_LOG/issue-after-pi.json" "$ISSUE_DEV_CONFIG/issue.json"
elif [[ ${TEST_DROP_ISSUE_SNAPSHOT:-0} == 1 ]]; then
  rm -- "$ISSUE_DEV_CONFIG/issue.json"
fi
printf 'Pi finished\n'
if [[ -n ${TEST_REVIEW_RESULT:-} ]]; then printf '%s\n' "$TEST_REVIEW_RESULT"; fi
if [[ ${TEST_FAIL_REVIEW:-0} == 1 ]]; then exit 1; fi
if [[ -n ${TEST_PROPOSAL:-} ]]; then
  : > "$TEST_LOG/pi-verdict"
  printf 'MERGE %s\n' "$TEST_PROPOSAL"
  if [[ ${TEST_TRAILING_BLANK:-0} == 1 ]]; then printf '\n'; fi
fi
MOCK

cat > "$scratch/bin/gh" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
jq -cn --args '$ARGS.positional' -- "$@" >> "$TEST_LOG/gh.jsonl"
[[ ${1:-} == api ]] || { printf 'unexpected gh command: %s\n' "$*" >&2; exit 2; }
shift
if [[ $# == 3 && $1 == user && $2 == --jq && $3 == .login ]]; then
  printf '%s\n' "${TEST_LOGIN:-yDog-1}"
  exit
fi
if [[ ${1:-} == graphql ]]; then
  go_runtime=${CONTROLLER%/runtime/issue-dev.sh}/share/issue-dev
  if [[ " $* " == *" query=@${CONTROLLER%/*}/initial-prs.graphql "* ||
        ( -n ${IDD_GO_EXECUTABLE:-} && " $* " == *" query=@$go_runtime/initial-prs.graphql "* ) ]]; then
    jq -n --arg repo "$TEST_REPO" '{data:{repository:{nameWithOwner:$repo,
      pullRequests:{totalCount:0,pageInfo:{hasNextPage:false},nodes:[]}}}}'
    exit
  fi
  if [[ " $* " == *" query=@${CONTROLLER%/*}/issue-dependencies.graphql "* ||
        ( -n ${IDD_GO_EXECUTABLE:-} && " $* " == *" query=@$go_runtime/issue-dependencies.graphql "* ) ]]; then
    [[ $* == *" -f owner=${TEST_REPO%%/*} -f name=${TEST_REPO#*/} -F number=$TEST_ISSUE" ]] || exit 2
    [[ ${TEST_DEPENDENCIES_UNAVAILABLE:-0} != 1 ]] || { echo 'private diagnostic' >&2; exit 1; }
    if [[ -f $TEST_LOG/dependencies-after-checkout.json &&
          -f $ISSUE_DEV_STATE/worktrees/$TEST_REPO/issue-$TEST_ISSUE/.git ]]; then
      mv -- "$TEST_LOG/dependencies-after-checkout.json" "$ISSUE_DEV_CONFIG/dependencies.json"
    fi
    if [[ -f $ISSUE_DEV_CONFIG/dependencies.json ]]; then
      cat "$ISSUE_DEV_CONFIG/dependencies.json"
    else
      jq -n --arg repo "$TEST_REPO" --argjson number "$TEST_ISSUE" '
        {data:{repository:{issue:{number:$number,repository:{nameWithOwner:$repo},
          blockedBy:{nodes:[],totalCount:0,pageInfo:{hasNextPage:false,endCursor:null}}}}}}'
    fi
    exit
  fi
  [[ -f $ISSUE_DEV_CONFIG/pr-node.json && " $* " == *" number=$TEST_PR "* ]] || {
    printf 'unexpected GraphQL request: %s\n' "$*" >&2
    exit 2
  }
  if [[ " $* " == *" query=@${CONTROLLER%/*}/pr-comments.graphql "* ||
        ( -n ${IDD_GO_EXECUTABLE:-} && " $* " == *" query=@$go_runtime/pr-comments.graphql "* ) ]]; then
    [[ " $* " == *' --paginate --slurp '* ]] || exit 2
    jq --arg incomplete "${TEST_INCOMPLETE_COMMENT_PAGES:-0}" '[. as $pr | (.comments.nodes | length) as $count |
      range(0; $count; 100) as $start |
      {data:{repository:(.repository + {pullRequest:($pr |
        .comments = {totalCount:$count,pageInfo:{hasNextPage:($start+100 < $count),endCursor:($start|tostring)},
          nodes:.comments.nodes[$start:$start+100]})})}}] | if $incomplete == "1" then .[:-1] else . end' \
      "$ISSUE_DEV_CONFIG/pr-node.json"
  else
    if [[ ${TEST_CANCEL_REPAIR_PID:-} =~ ^[1-9][0-9]*$ && -p $TEST_LOG/repair-lookup.fifo ]] &&
      jq -e '.ProcessEvidence == "child-wait"' \
        "$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR"/repair-diagnostic-*.json >/dev/null 2>&1; then
      : > "$TEST_LOG/repair-lookup-started"
      kill -TERM "$TEST_CANCEL_REPAIR_PID"
      # The controller cancels this in-flight snapshot and kills its command group.
      read -r < "$TEST_LOG/repair-lookup.fifo"
      exit 2
    fi
    jq 'if (.comments.nodes | length) > 100 then
           .comments |= {totalCount:(.nodes | length),pageInfo:{hasNextPage:true},nodes:.nodes[:100]}
        else . end | {data:{repository:{defaultBranchRef:.repository.defaultBranchRef,pullRequest:.}}}' \
      "$ISSUE_DEV_CONFIG/pr-node.json"
  fi
  exit
fi
case " $* " in
  *" repos/$TEST_REPO/actions/jobs/2468 "*) cat "$TEST_LOG/ci-job.json"; exit ;;
  *" repos/$TEST_REPO/check-runs/2468/annotations?per_page=100 "*) cat "$TEST_LOG/ci-annotations.json"; exit ;;
esac
pr_comments="$TEST_LOG/pr-comments.jsonl"
pr_node="$ISSUE_DEV_CONFIG/pr-node.json"
if [[ $# == 3 && $1 == --paginate && $2 == --slurp && $3 == "repos/$TEST_REPO/issues/$TEST_PR/comments" ]]; then
  [[ ${TEST_RESULT_LIST_FAILURE:-0} != 1 ]] || exit 1
  if [[ -f $TEST_LOG/pr-during-comment-list.json ]]; then
    mv -- "$TEST_LOG/pr-during-comment-list.json" "$pr_node"
  fi
  jq -s '[.]' "$pr_comments"
  exit
fi
if [[ $# == 5 && $1 == --method && $4 == -f && $5 == body=* ]]; then
  method=$2 body=${5#body=}
  if [[ ${TEST_REJECT_FIRST_START:-0} == 1 && $body == *実行中* && ! -f $TEST_LOG/start-rejected ]]; then
    : > "$TEST_LOG/start-rejected"
    exit 1
  fi
  # Older result/stop fixtures exercise delivery after a rejected start. The
  # live-status fixtures exercise both phases against the same stored comment.
  if [[ ${TEST_LIVE_STATUS:-0} != 1 && $body != *issue-dev:review-result:* &&
        ( $body == *実行中* || $body == *結果未確認* || $body == *': 完了**'* || $body == *': 試行終了**'* ) ]]; then exit 1; fi
  [[ ${TEST_RESULT_WRITE_FAILURE:-} != rejected ]] || exit 1
  timestamp=2026-01-02T00:00:00Z
  case $method in
    POST)
      [[ $3 == "repos/$TEST_REPO/issues/$TEST_PR/comments" ]]
      id=$(jq -s '(map(.id) | max // 0) + 1' "$pr_comments")
      jq -cn --argjson id "$id" --arg body "$body" --arg time "$timestamp" '
        {id:$id,body:$body,user:{login:"yDog-1",type:"User"},created_at:$time,updated_at:$time}' >> "$pr_comments"
      ;;
    PATCH)
      id=${3##*/}
      [[ $id =~ ^[0-9]+$ && $3 == "repos/$TEST_REPO/issues/comments/$id" ]]
      jq -se --argjson id "$id" 'any(.[]; .id == $id)' "$pr_comments" >/dev/null
      jq -c --argjson id "$id" --arg body "$body" 'if .id == $id then .body = $body else . end' \
        "$pr_comments" > "$TEST_LOG/pr-comments-next.jsonl"
      mv -- "$TEST_LOG/pr-comments-next.jsonl" "$pr_comments"
      ;;
    *) exit 2 ;;
  esac
  jq -cn --arg method "$method" --argjson id "$id" --arg body "$body" '{method:$method,id:$id,body:$body}' \
    >> "$TEST_LOG/review-writes.jsonl"
  jq --slurpfile comments "$pr_comments" '.comments.nodes |= (map(select(.id | startswith("result-") | not)) +
    ($comments | map({id:("result-" + (.id | tostring)),body,createdAt:.created_at,lastEditedAt:null,
    isMinimized:false,author:{__typename:"User",login:.user.login}})))' \
    "$pr_node" > "$TEST_LOG/pr-with-result.json"
  mv -- "$TEST_LOG/pr-with-result.json" "$pr_node"
  if [[ $body == *実行中* && -n ${TEST_STATUS_PIPE:-} ]]; then printf 'posted\n' > "$TEST_STATUS_PIPE"; fi
  [[ ${TEST_RESULT_WRITE_FAILURE:-} != ambiguous ]] || exit 1
  exit
fi
method= path= sha= merge_method=
while (($#)); do
  case $1 in
    --method|-X) method=$2; shift 2 ;;
    -f|--raw-field|-F|--field)
      case $2 in
        sha=*) sha=${2#sha=} ;;
        merge_method=*) merge_method=${2#merge_method=} ;;
        *) printf 'unexpected gh api field: %s\n' "$2" >&2; exit 2 ;;
      esac
      shift 2
      ;;
    repos/*) path=$1; shift ;;
    *) printf 'unexpected gh api argument: %s\n' "$1" >&2; exit 2 ;;
  esac
done
[[ $method == PUT && $path == "repos/$TEST_REPO/pulls/$TEST_PR/merge" &&
   $sha =~ ^[a-f0-9]{40}$ && $merge_method == squash ]] || {
  printf 'expected compare-and-merge PUT with full sha and squash\n' >&2
  exit 2
}
pr_file="$ISSUE_DEV_CONFIG/pr.json"
if [[ -f $ISSUE_DEV_CONFIG/pr-node.json ]]; then pr_file="$ISSUE_DEV_CONFIG/pr-node.json"; fi
if [[ $sha != "$(jq -r '.head // .headRefOid' "$pr_file")" ]]; then
  printf 'gh: head changed (HTTP 409)\n' >&2
  exit 1
fi
jq -cn --arg sha "$sha" '{sha:$sha}' >> "$TEST_LOG/merged.jsonl"
jq '.state = "MERGED" | if has("mergeReady") then .mergeReady = false else . end' "$pr_file" > "$TEST_LOG/merged-pr.json"
mv -- "$TEST_LOG/merged-pr.json" "$pr_file"
printf '{"merged":true,"sha":"%s"}\n' "$sha"
MOCK
for mock in "$scratch/bin/"*; do
  { printf '#!%s\n' "$BASH"; tail -n +2 "$mock"; } > "$mock.new"
  mv -- "$mock.new" "$mock"
  chmod +x "$mock"
done

# Each local clone starts with a stale main; the PR branch is not cloned.
git config --global user.name 'Issue Dev Test'
git config --global user.email 'issue-dev@example.invalid'
git config --global init.defaultBranch main
git config --global "url.file://$scratch/remote.git.insteadOf" "$TEST_URL"
git config --global --add "url.file://$scratch/remote.git.insteadOf" "${TEST_URL%.git}"
git init -q --bare "$scratch/remote.git"
git init -q "$scratch/seed"
seed() { git -C "$scratch/seed" "$@"; }
seed commit -q --allow-empty -m 'Stale local main'
stale_base=$(seed rev-parse HEAD)
seed commit -q --allow-empty -m 'Exact remote main'
base=$(seed rev-parse HEAD)
seed switch -q -c "$TEST_HEAD_REF"
seed commit -q --allow-empty -m 'First PR head'
head1=$(seed rev-parse HEAD)
seed commit -q --allow-empty -m 'Revised PR head'
head2=$(seed rev-parse HEAD)
publish_head() { seed push -q "$TEST_URL" "$1:refs/heads/$TEST_HEAD_REF"; }
event_digest() { printf '%s' "$*" | sha256sum | cut -d ' ' -f 1; }

fixture() {
  scenario=$1
  local dir="$scratch/$scenario"
  export ISSUE_DEV_CONFIG="$dir/config" ISSUE_DEV_STATE="$dir/state" TEST_LOG="$dir/log" GHQ_ROOT="$dir/ghq"
  mkdir -p "$ISSUE_DEV_STATE" "$TEST_LOG" "$GHQ_ROOT/github.com"
  cp -R -- "$scratch/config" "$ISSUE_DEV_CONFIG"
  cp -R -- "$scratch/runtime" "$dir/runtime"
  export CONTROLLER="$dir/runtime/issue-dev.sh"
  if [[ -n ${IDD_GO_EXECUTABLE:-} ]]; then
    mkdir -p "$dir/bin" "$dir/share"
    cp -- "$IDD_GO_EXECUTABLE" "$dir/bin/issue-dev"
    ln -s ../runtime "$dir/share/issue-dev"
    printf '#!/usr/bin/env bash\nexec "$(dirname -- "$0")/../bin/issue-dev" "$@"\n' > "$CONTROLLER"
  fi
  seed push -q "$TEST_URL" "+$stale_base:refs/heads/main" "+$head1:refs/heads/$TEST_HEAD_REF"
  git clone -q --single-branch --branch main "$TEST_URL" "$GHQ_ROOT/github.com/$TEST_REPO"
  seed push -q "$TEST_URL" main
  : > "$ISSUE_DEV_STATE/enabled"
  local log
  for log in hc launcher pi gh merged comments comment-post comment-patch review-writes pr-comments; do : > "$TEST_LOG/$log.jsonl"; done
  issue_snapshot_file true false
}

issue_snapshot_file() {
  jq -n --argjson eligible "$1" --argjson hasPR "$2" \
    '{eligible:$eligible,owned:true,open:true,base:"main",hasPR:$hasPR,closedImplementationPRs:[],implementation:(if $hasPR then "open" else "none" end)}' > "$ISSUE_DEV_CONFIG/issue.json"
}

# No repair/review work is requested while CI is pending. The failure and
# review cases opt in separately via the snapshot, not via GitHub check mocks.
pr_snapshot_file() {
  local repair='' review=''
  if [[ $2 == true ]]; then repair=$(event_digest repair "$1" "${6:-initial}"); fi
  if [[ $3 == true ]]; then review=$(event_digest review "$1" "${6:-initial}"); fi
  jq -n --argjson issue "$TEST_ISSUE" --argjson number "$TEST_PR" --arg head "$1" --arg baseOid "$base" \
    --arg headRef "$TEST_HEAD_REF" --arg state "${5:-OPEN}" --arg repair "$repair" \
    --arg review "$review" --argjson mergeReady "$4" \
    'def signal: if . == "" then null else . end;
    {number:$number,trusted:true,issue:$issue,head:$head,base:"main",baseOid:$baseOid,headRef:$headRef,state:$state,
     draft:false,repair:($repair | signal),review:($review | signal),mergeReady:$mergeReady,
     issueState:"OPEN",repairEvidence:{failedChecks:[],passedChecks:[]}}' > "$ISSUE_DEV_CONFIG/pr.json"
}

pr_candidate_fixture() {
  fixture "$1"
  enable_pr_candidate_fixture
}

enable_pr_candidate_fixture() {
  cp -- "$snapshot_config/"{github.sh,github.jq,pr.graphql,pr-comments.graphql} "$(dirname -- "$CONTROLLER")/"
  jq -n --arg repo "$TEST_REPO" --argjson number "$TEST_PR" --argjson issue "$TEST_ISSUE" \
    --arg head "$head1" --arg base "$base" --arg branch "$TEST_HEAD_REF" '
    def conn($nodes): {pageInfo:{hasNextPage:false},nodes:$nodes};
    def owner: {__typename:"User",login:"yDog-1"};
    {id:"PR_fixture",number:$number, repository:{id:"R_fixture",nameWithOwner:$repo,defaultBranchRef:{name:"main",target:{oid:$base}}},
     author:owner,state:"OPEN",isDraft:false,headRefOid:$head,headRefName:$branch,baseRefName:"main",baseRefOid:$base,
     headRepository:{nameWithOwner:$repo},mergeable:"MERGEABLE",mergeStateStatus:"CLEAN",reviewDecision:null,
     labels:conn([]),closingIssuesReferences:conn([{id:"I_fixture",number:$issue,state:"OPEN",author:owner,repository:{nameWithOwner:$repo}}]),
     commits:{nodes:[{commit:{oid:$head,committedDate:"2026-01-01T00:00:00Z",statusCheckRollup:{
       state:"PENDING",contexts:conn([{__typename:"CheckRun",status:"IN_PROGRESS",conclusion:null}])}}}]},
     comments:conn([]),reviewThreads:conn([])}' > "$ISSUE_DEV_CONFIG/pr-node.json"
}

update_pr_node() {
  jq "$@" "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/next-node.json"
  mv -- "$TEST_LOG/next-node.json" "$ISSUE_DEV_CONFIG/pr-node.json"
}

set_ci() {
  update_pr_node --arg result "$1" '.commits.nodes[0].commit.statusCheckRollup |=
    (.state = $result | .contexts.nodes[0] |= (.status = "COMPLETED" | .conclusion = $result))'
}

add_review_thread() {
  update_pr_node --argjson resolved "$1" '.reviewThreads.nodes = [{id:"t",isResolved:$resolved,comments:{
    pageInfo:{hasNextPage:false},nodes:[{id:"c",body:"<!-- issue-dev:review --> Handle empty input",
      createdAt:"2026-01-02T00:00:00Z",lastEditedAt:null,isMinimized:false,state:"SUBMITTED",
      author:{__typename:"User",login:"yDog-1"},replyTo:null}]}}]'
}

reply_and_resolve_review_thread() {
  update_pr_node '.reviewThreads.nodes[0] |= (.isResolved = true |
    .comments.nodes |= (. + [.[0] | .id = "reply" | .createdAt = "2026-01-03T00:00:00Z" |
    .replyTo = {id:"c"} | .body = "<!-- issue-dev:implementation --> Fixed"]))'
}

detect_pr() {
  timeout 25 bash "$CONTROLLER" detect-pr "$TEST_REPO" < "$ISSUE_DEV_CONFIG/pr-node.json"
}

drive() {
  local number=$TEST_ISSUE
  if [[ $2 == pr ]]; then number=$TEST_PR; fi
  timeout 25 bash "$CONTROLLER" "$1" "$2" "$TEST_REPO" "$number"
}

run_ok() {
  drive "$@" || fail "controller exited $? for $*"
}

reconcile_issues() {
  timeout "${1:-25}" bash "$CONTROLLER" reconcile-issues "$TEST_REPO" </dev/null
}

reconcile_ok() {
  reconcile_issues "$@" || fail "issue reconciliation exited $?"
}

reconcile_with_api_error() {
  local rc=0
  reconcile_issues || rc=$?
  ((rc <= 1)) || fail "issue reconciliation exited $rc during an API error"
}

issue_job() { printf '%s/jobs/%s/issue-%s\n' "$ISSUE_DEV_STATE" "$TEST_REPO" "$TEST_ISSUE"; }

blocked_nonce() {
  local record attempts result reason nonce
  record=$(issue_job)/$(event_digest initial).event
  read -r attempts result reason nonce _ < "$record" || fail 'could not read initial journal'
  assert_eq blocked "$result" 'initial journal state'
  assert_eq "$1" "$reason" 'blocked reason'
  [[ $nonce =~ ^[a-f0-9]{32}$ ]] || fail "expected a 32-hex blocked nonce, got: $nonce"
  printf '%s\n' "$nonce"
}

assert_retry_notice() {
  local marker="<!-- issue-dev:blocked:$1 -->"
  assert_eq 1 "$(jq -s --arg marker "$marker" '
    map(select(.user == {login:"yDog-1",type:"User"} and
      (.body | contains($marker) and contains("/agent retry")))) | length
  ' "$TEST_LOG/comments.jsonl")" "owner retry notices for nonce $1"
}

count() {
  local actual
  actual=$(jq -s length "$TEST_LOG/$1.jsonl")
  assert_eq "$2" "$actual" "$1 call count"
}

pi_value() {
  jq -sr ".[${1}].${2}" "$TEST_LOG/pi.jsonl"
}

worktree() { printf '%s/worktrees/%s/%s\n' "$ISSUE_DEV_STATE" "$TEST_REPO" "$1"; }

assert_pi_worktree() {
  local path
  path=$(worktree "$2")
  assert_eq "$path" "$(pi_value "$1" cwd)" 'Pi worktree cwd'
  assert_eq "$3" "$(pi_value "$1" head)" 'commit seen by Pi'
  [[ -f $path/.git ]] || fail "not a linked Git worktree: $path"
  assert_eq "$path" "$(git -C "$path" rev-parse --show-toplevel)" 'Git worktree root'
}

test_issue_gates() {
  fixture issue-gates
  rm -- "$ISSUE_DEV_STATE/enabled"
  run_ok detect issue
  run_ok run issue
  : > "$ISSUE_DEV_STATE/enabled"
  printf 'yDog-1/other\n' > "$ISSUE_DEV_CONFIG/repos"
  if drive detect issue || drive run issue; then fail 'unlisted repository was accepted'; fi
  printf '%s\n' "$TEST_REPO" > "$ISSUE_DEV_CONFIG/repos"
  issue_snapshot_file false false
  run_ok detect issue
  issue_snapshot_file true true
  run_ok run issue
  count hc 0
  count pi 0

  # The issue gets a PR after scheduling but before the worker starts.
  cp -- "$ISSUE_DEV_CONFIG/issue.json" "$TEST_LOG/issue-at-launch.json"
  issue_snapshot_file true false
  run_ok detect issue
  count hc 1
  count launcher 1
  count pi 0
}

test_abandoned_dependency_repository_identity() {
  fixture abandoned-dependency-repository-identity
  local data deps="$ISSUE_DEV_CONFIG/dependencies.json"
  local other=yDog-1/other local_marker="$ISSUE_DEV_STATE/jobs/$TEST_REPO/issue-9/initial-abandoned"
  local other_marker="$ISSUE_DEV_STATE/jobs/$other/issue-9/initial-abandoned"
  printf '%s\n' "$TEST_REPO" "$other" > "$ISSUE_DEV_CONFIG/repos"
  data=$(jq -n --arg repo "$TEST_REPO" --argjson number "$TEST_ISSUE" '
    def completed($name; $id):
      {number:9,id:$id,repository:{nameWithOwner:$name,id:$id},
       url:"https://github.com/\($name)/issues/9",state:"CLOSED",stateReason:"COMPLETED"};
    {data:{repository:{issue:{number:$number,repository:{nameWithOwner:$repo},
      blockedBy:{nodes:[completed($repo; "local"),completed("ydog-1/Other"; "cross")],
        totalCount:2,pageInfo:{hasNextPage:false,endCursor:"end"}}}}}}')
  printf '%s\n' "$data" > "$deps"
  read_dependencies() (
    local repo=$TEST_REPO state=$ISSUE_DEV_STATE config_dir=$ISSUE_DEV_CONFIG runtime_dir=${CONTROLLER%/*}
    source "$runtime_dir/github-base.sh"
    issue_dependencies "$TEST_ISSUE"
  )
  assert_dependencies() {
    local expected=$1 result
    result=$(read_dependencies) || fail 'could not normalize dependency result'
    jq -e --argjson links "$expected" '.complete == true and .links == $links and .ready == ($links == [])' \
      <<< "$result" >/dev/null || fail "expected blocked dependency links $expected, got $result"
  }

  assert_dependencies '[]'
  mkdir -p "${local_marker%/*}" "${other_marker%/*}"
  printf '%s\n' 'unverifiable abandonment record' > "$local_marker"
  assert_dependencies '["https://github.com/yDog-1/widget/issues/9"]'
  rm -- "$local_marker"
  ln -s -- missing-receipt "$other_marker"
  assert_dependencies '["https://github.com/ydog-1/Other/issues/9"]'
  printf '%s\n' "$TEST_REPO" 'yDog-1/Other' > "$ISSUE_DEV_CONFIG/repos"
  assert_dependencies '["https://github.com/ydog-1/Other/issues/9"]'
  printf '%s\n' "$TEST_REPO" "$other" > "$ISSUE_DEV_CONFIG/repos"
  printf '%s\n' 'unverifiable abandonment record' > "$local_marker"
  assert_dependencies '["https://github.com/yDog-1/widget/issues/9","https://github.com/ydog-1/Other/issues/9"]'
  jq '.data.repository.issue.blockedBy.nodes |= map(.number = 19 | .url |= sub("/9$"; "/19"))' <<< "$data" > "$deps"
  assert_dependencies '[]'
  : > "$ISSUE_DEV_STATE/jobs/$other/issue-19"
  assert_dependencies '["https://github.com/ydog-1/Other/issues/19"]'
  rm -- "$local_marker" "$other_marker"
  printf '%s\n' "$TEST_REPO" "$other" 'yDog-1/Widget' > "$ISSUE_DEV_CONFIG/repos"
  mkdir -p "$ISSUE_DEV_STATE/jobs/yDog-1/Widget/issue-9"
  printf '%s\n' 'unverifiable abandonment record' > "$ISSUE_DEV_STATE/jobs/yDog-1/Widget/issue-9/initial-abandoned"
  printf '%s\n' "$data" > "$deps"
  assert_dependencies '["https://github.com/yDog-1/widget/issues/9"]'
  count launcher 0
  count pi 0
}

test_issue_dependencies() {
  fixture issue-dependencies
  local candidate data deps="$ISSUE_DEV_CONFIG/dependencies.json" ready output
  candidate=$(jq -cn --arg repo "$TEST_REPO" --argjson number "$TEST_ISSUE" \
    '{number:$number, repository:{nameWithOwner:$repo}}')
  detect_issue() {
    timeout 25 bash "$CONTROLLER" detect-issue "$TEST_REPO" <<< "$candidate"
  }
  if candidate='{"number":42,"repository":{"nameWithOwner":"elsewhere/widget"}}' detect_issue; then
    fail 'candidate from another repository accepted'
  fi
  count gh 0
  output=$(TEST_DEPENDENCIES_UNAVAILABLE=1 TEST_LOGIN=someone-else detect_issue 2>&1)
  [[ $output != *'private diagnostic'* ]] || fail 'API diagnostic leaked'
  count comment-post 0
  TEST_DEPENDENCIES_UNAVAILABLE=1 detect_issue
  TEST_DEPENDENCIES_UNAVAILABLE=1 detect_issue
  count comment-post 1
  count comment-patch 0

  data=$(jq -n --arg repo "$TEST_REPO" --argjson number "$TEST_ISSUE" '
    def ref($repo; $id; $state; $reason):
      {number:9, id:$id, repository:{nameWithOwner:$repo,id:$repo},
       url:"https://github.com/\($repo)/issues/9",state:$state,stateReason:$reason};
    {data:{repository:{issue:{number:$number,repository:{nameWithOwner:$repo},
      blockedBy:{nodes:[ref("other/repo"; "issue-a"; "OPEN"; null),
                        ref("other/second"; "issue-b"; "CLOSED"; "NOT_PLANNED")],
        totalCount:2,pageInfo:{hasNextPage:false,endCursor:"end"}}}}}}')
  jq . <<< "$data" > "$deps"
  detect_issue
  detect_issue
  count hc 0
  count pi 0
  count comments 1
  count comment-patch 1
  jq -e '.body | contains("<https://github.com/other/repo/issues/9>") and
    contains("<https://github.com/other/second/issues/9>")' "$TEST_LOG/comments.jsonl" >/dev/null

  ready=$(jq '.data.repository.issue.blockedBy.nodes[] |= (.state = "CLOSED" | .stateReason = "COMPLETED")' <<< "$data")
  jq '.data.repository.issue.blockedBy.pageInfo.hasNextPage = true' <<< "$ready" > "$deps"
  detect_issue
  count hc 0
  count comment-patch 2
  [[ ! -e $(issue_job)/$(event_digest initial).event ]] || fail 'waiting consumed a journal attempt'

  # Discovery sees all prerequisites completed; one reopens after checkout.
  jq '.data.repository.issue.blockedBy.nodes[0] |= (.state = "OPEN" | .stateReason = "REOPENED")' \
    <<< "$ready" > "$TEST_LOG/dependencies-after-checkout.json"
  jq . <<< "$ready" > "$deps"
  detect_issue
  count hc 1
  count pi 0
  [[ ! -e $(issue_job)/$(event_digest initial).event ]] || fail 'dependency race consumed a journal attempt'
  assert_eq "$base" "$(git -C "$(worktree "issue-$TEST_ISSUE")" rev-parse HEAD)" 'checkout before prerequisite completes'

  # GitHub merges the prerequisite into main and marks it completed again.
  local prerequisite_head
  seed switch -q --detach "$base"
  printf '%s\n' 'Prerequisite implementation' > "$TEST_SEED/prerequisite.txt"
  seed add prerequisite.txt
  seed commit -qm 'Merge prerequisite implementation'
  prerequisite_head=$(seed rev-parse HEAD)
  seed push -q "$TEST_URL" "$prerequisite_head:refs/heads/main"
  jq . <<< "$ready" > "$deps"

  # Do not start on the stale checkout while a local edit prevents updating it.
  local tree
  tree=$(worktree "issue-$TEST_ISSUE")
  printf '%s\n' 'Keep this local edit' > "$tree/local-edit.txt"
  detect_issue
  count hc 2
  count pi 0
  [[ ! -e $(issue_job)/$(event_digest initial).event ]] || fail 'stale checkout wait consumed a journal attempt'
  assert_eq "$base" "$(git -C "$tree" rev-parse HEAD)" 'dirty checkout still at old base'
  assert_eq 'Keep this local edit' "$(<"$tree/local-edit.txt")" 'local edit preserved'
  count comments 1
  jq -e '.body | contains("自動初回実装: worktreeの更新待ち")' "$TEST_LOG/comments.jsonl" >/dev/null
  rm -- "$tree/local-edit.txt"

  issue_snapshot_file true true
  mv -- "$ISSUE_DEV_CONFIG/issue.json" "$TEST_LOG/issue-after-pi.json"
  issue_snapshot_file true false
  TEST_LIVE_STATUS=1 detect_issue
  detect_issue
  reconcile_ok
  count hc 3
  count pi 1
  assert_pi_worktree 0 "issue-$TEST_ISSUE" "$prerequisite_head"
  count comments 1
  jq -e '.body | contains("自動初回実装: PRのマージ待ち")' "$TEST_LOG/comments.jsonl" >/dev/null
}

test_issue_repeat_and_lock() {
  fixture issue-repeat-and-lock
  local first i
  TEST_HOLD_PI=1 drive detect issue > "$TEST_LOG/first-run.log" 2>&1 &
  first=$!
  for ((i=0; i<500; i++)); do
    [[ ! -e $TEST_LOG/pi-ready ]] || break
    kill -0 "$first" 2>/dev/null || break
    sleep 0.01
  done
  if [[ ! -e $TEST_LOG/pi-ready ]]; then
    : > "$TEST_LOG/pi-release"
    wait "$first" || :
    cat "$TEST_LOG/first-run.log" >&2
    fail 'detect did not launch the issue worker'
  fi
  # Exercise both scheduler and worker entrypoints while the first worker holds the lock.
  timeout 2 bash "$CONTROLLER" detect issue "$TEST_REPO" "$TEST_ISSUE" > "$TEST_LOG/duplicate-detect.log" 2>&1 || :
  timeout 2 bash "$CONTROLLER" run issue "$TEST_REPO" "$TEST_ISSUE" > "$TEST_LOG/duplicate-run.log" 2>&1 || :
  : > "$TEST_LOG/pi-release"
  wait "$first" || { cat "$TEST_LOG/first-run.log" >&2; fail 'first issue worker failed'; }
  count hc 1
  count launcher 1
  count pi 1
  assert_pi_worktree 0 "issue-$TEST_ISSUE" "$base"
  assert_eq "$TEST_HEAD_REF" "$(pi_value 0 branch)" 'issue branch'
  run_ok detect issue
  run_ok run issue
  count hc 1
  count pi 1
  issue_snapshot_file true true
  pr_snapshot_file "$head1" true false false
  run_ok run pr
  count hc 1
  count launcher 1
  count pi 2
  assert_pi_worktree 1 "issue-$TEST_ISSUE" "$head1"
  assert_eq "$TEST_HEAD_REF" "$(pi_value 1 branch)" 'same issue branch during repair'
  assert_eq "$(pi_value 0 session)" "$(pi_value 1 session)" 'same issue Pi session ID'
}

test_issue_no_pr_requires_retry() {
  fixture issue-no-pr-requires-retry
  local output
  output=$(run_ok detect issue 2>&1) || fail "$output"
  [[ $output == *'blocked: no-associated-pr'* ]] || fail "expected no-associated-pr, got: $output"
  run_ok detect issue
  run_ok run issue
  count hc 1
  count pi 1

  local first_nonce second_nonce tree
  local notice_time=2026-01-02T00:00:00Z retry_time=2026-01-03T00:00:00Z
  first_nonce=$(blocked_nonce no-associated-pr) || fail 'missing first blocked nonce'
  append_issue_comment outsider User "$notice_time" "<!-- issue-dev:blocked:$first_nonce -->"
  append_issue_comment yDog-1 Bot "$notice_time" "<!-- issue-dev:blocked:$first_nonce -->"
  append_issue_comment yDog-1 User "$notice_time" '/agent retry'

  # No discovery results or issue number are passed to reconciliation.
  local gh_before
  gh_before=$(jq -s length "$TEST_LOG/gh.jsonl")
  reconcile_ok
  count gh "$gh_before"
  count comment-post 1
  assert_retry_notice "$first_nonce"
  append_issue_comment outsider User "$notice_time" '/agent retry'
  append_issue_comment yDog-1 Bot "$notice_time" '/agent retry'
  append_issue_comment yDog-1 User 2026-01-01T00:00:00Z '/agent retry'
  append_issue_comment yDog-1 User "$notice_time" $'Some context\n/agent retry'
  append_issue_comment yDog-1 User "$notice_time" '/agent retry please'
  append_issue_comment yDog-1 User "$notice_time" '/agent retry' "$retry_time"
  reconcile_ok
  run_ok detect issue
  count comment-post 1
  count hc 1
  count pi 1

  append_issue_comment yDog-1 User "$retry_time" $'/agent retry\nMore context after the command.'
  # The current eligibility, PR association, and worker lock all gate retry.
  issue_snapshot_file false false
  reconcile_ok
  jq '.eligible = true | .hasPR = true' "$ISSUE_DEV_CONFIG/issue.json" > "$TEST_LOG/unrelated-pr.json"
  mv -- "$TEST_LOG/unrelated-pr.json" "$ISSUE_DEV_CONFIG/issue.json"
  reconcile_ok
  rm -- "$ISSUE_DEV_CONFIG/issue.json"
  reconcile_with_api_error
  issue_snapshot_file true false
  (
    exec 9> "$(issue_job)/lock"
    flock -n 9 || fail 'could not hold the issue worker lock'
    reconcile_ok 2 9>&-
  )
  run_ok detect issue
  count hc 1
  count pi 1

  tree=$(worktree "issue-$TEST_ISSUE")
  printf 'first attempt notes\n' > "$tree/local-notes"
  reconcile_ok
  count hc 1
  count pi 1
  run_ok detect issue
  count hc 2
  count pi 2
  assert_pi_worktree 1 "issue-$TEST_ISSUE" "$base"
  assert_eq 'first attempt notes' "$(< "$tree/local-notes")" 'local work preserved on retry'
  assert_eq "$(pi_value 0 session)" "$(pi_value 1 session)" 'same issue Pi session ID on retry'

  # The old command has the same timestamp as the updated notice, but was
  # already present before the PATCH and cannot rearm another attempt.
  second_nonce=$(blocked_nonce no-associated-pr) || fail 'missing second blocked nonce'
  [[ $second_nonce != "$first_nonce" ]] || fail 'blocked nonce was reused'
  TEST_COMMENT_TIME=$retry_time reconcile_ok
  reconcile_ok
  assert_retry_notice "$second_nonce"
  count comment-post 1
  count comment-patch 1
  run_ok detect issue
  count hc 2
  count pi 2

  # A deleted notice is not posted again and cannot authorize a GitHub retry.
  append_issue_comment yDog-1 User "$retry_time" '/agent retry'
  jq -c --arg marker "<!-- issue-dev:blocked:$second_nonce -->" 'select(.body | contains($marker) | not)' \
    "$TEST_LOG/comments.jsonl" > "$TEST_LOG/remaining-comments.jsonl"
  mv -- "$TEST_LOG/remaining-comments.jsonl" "$TEST_LOG/comments.jsonl"
  reconcile_ok
  run_ok detect issue
  count comment-post 1
  count comment-patch 1
  count hc 2
  count pi 2

  # The documented local fallback still only schedules the next detection.
  timeout 25 bash "$CONTROLLER" retry-issue "$TEST_REPO" "$TEST_ISSUE"
  count hc 2
  count pi 2
  run_ok detect issue
  count hc 3
  count pi 3
}

test_issue_pr_confirmed_while_open() {
  fixture issue-pr-confirmed-while-open
  issue_snapshot_file true true
  mv -- "$ISSUE_DEV_CONFIG/issue.json" "$TEST_LOG/issue-after-pi.json"
  issue_snapshot_file true false
  local output
  output=$(run_ok detect issue 2>&1) || fail "$output"
  [[ $output == *'associated PR confirmed'* ]] || fail "expected PR confirmation, got: $output"
  run_ok detect issue
  run_ok run issue
  count hc 1
  count pi 1

  # An open implementation PR keeps the initial slot and ignores retry commands.
  append_issue_comment yDog-1 User 2026-01-02T00:00:00Z '/agent retry'
  reconcile_ok
  count comment-post 1
  jq -e '.body | contains("PRのマージ待ち")' "$TEST_LOG/comment-post.jsonl" >/dev/null
  run_ok detect issue
  count hc 1
  count pi 1
}

test_issue_unverified_pr_requires_retry() {
  local failure output nonce
  for failure in unavailable malformed; do
    fixture "issue-snapshot-$failure"
    if [[ $failure == unavailable ]]; then
      output=$(TEST_DROP_ISSUE_SNAPSHOT=1 drive detect issue 2>&1) || :
    else
      jq '.hasPR = "false"' "$ISSUE_DEV_CONFIG/issue.json" > "$TEST_LOG/issue-after-pi.json"
      output=$(drive detect issue 2>&1) || :
    fi
    [[ $output == *'blocked: github-unavailable'* ]] || fail "expected github-unavailable, got: $output"
    count hc 1
    count pi 1

    nonce=$(blocked_nonce github-unavailable) || fail 'missing blocked nonce after bad snapshot'
    reconcile_ok
    assert_retry_notice "$nonce"
    issue_snapshot_file true false
    reconcile_ok
    run_ok detect issue
    count hc 1
    count pi 1

    append_issue_comment yDog-1 User 2026-01-02T00:00:00Z '/agent retry'
    reconcile_ok
    count hc 1
    count pi 1
    run_ok detect issue
    count hc 2
    count pi 2
  done
}

test_issue_retry_comment_api_failures() {
  fixture issue-retry-comment-api-failures
  run_ok detect issue
  local nonce
  nonce=$(blocked_nonce no-associated-pr) || fail 'missing blocked nonce'

  TEST_COMMENTS_UNAVAILABLE=1 reconcile_with_api_error
  count comment-post 0
  TEST_POST_RESULT=rejected reconcile_with_api_error
  count comment-post 1
  count comments 0

  # GitHub accepted the write, but the caller did not receive success.
  TEST_POST_RESULT=ambiguous reconcile_with_api_error
  count comment-post 2
  assert_retry_notice "$nonce"
  append_issue_comment yDog-1 User 2026-01-02T00:00:00Z '/agent retry'
  TEST_COMMENTS_UNAVAILABLE=1 reconcile_with_api_error
  run_ok detect issue
  count hc 1
  count pi 1
  count comment-post 2

  reconcile_ok
  count comment-post 2
  assert_retry_notice "$nonce"
  count pi 1
  run_ok detect issue
  count hc 2
  count pi 2
}

test_issue_comment_retry_through_pr_review() {
  fixture issue-comment-retry-through-pr-review
  run_ok detect issue
  local nonce
  nonce=$(blocked_nonce no-associated-pr) || fail 'missing blocked nonce'

  # A reply lands immediately after GitHub appends the notice, before POST returns.
  TEST_RETRY_DURING_POST=1 reconcile_ok
  assert_retry_notice "$nonce"
  count comments 2
  run_ok detect issue
  count hc 1
  count pi 1

  reconcile_ok
  count hc 1
  count pi 1
  count comment-post 1
  issue_snapshot_file true true
  mv -- "$ISSUE_DEV_CONFIG/issue.json" "$TEST_LOG/issue-after-pi.json"
  issue_snapshot_file true false
  local output
  output=$(run_ok detect issue 2>&1) || fail "$output"
  [[ $output == *'associated PR confirmed'* ]] || fail "retry did not confirm its PR: $output"
  assert_eq "$(pi_value 0 session)" "$(pi_value 1 session)" 'same issue session after comment retry'

  enable_pr_candidate_fixture
  set_ci SUCCESS
  detect_pr
  assert_pi_worktree 2 "pr-$TEST_PR" "$head1"

  add_review_thread false
  detect_pr
  assert_pi_worktree 3 "issue-$TEST_ISSUE" "$head1"
  assert_eq "$(pi_value 1 session)" "$(pi_value 3 session)" 'repair resumes the issue session'

  publish_head "$head2"
  update_pr_node --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit |=
    (.oid = $head | .committedDate = "2026-01-04T00:00:00Z")'
  reply_and_resolve_review_thread
  detect_pr
  assert_pi_worktree 4 "pr-$TEST_PR" "$head2"
  assert_eq "$(pi_value 2 session)" "$(pi_value 4 session)" 'changed head resumes the review session'
  detect_pr
  count hc 5
  count pi 5
  count merged 0
}

test_pr_ci_and_review() {
  pr_candidate_fixture pr-ci-and-review
  detect_pr
  count hc 0
  count gh 0
  count pi 0

  # CI changes without a new commit or comment.
  set_ci FAILURE
  detect_pr
  count hc 1
  count pi 1
  assert_pi_worktree 0 "issue-$TEST_ISSUE" "$head1"
  set_ci SUCCESS
  detect_pr
  count hc 2
  count pi 2
  assert_pi_worktree 1 "pr-$TEST_PR" "$head1"
  assert_eq '' "$(pi_value 1 branch)" 'review must use a detached worktree'

  : > "$TEST_LOG/gh.jsonl"
  detect_pr
  count hc 2
  count merged 0
  count pi 2

  # An implementation reply alone changes the review event, not the PR head.
  add_review_thread true
  detect_pr
  count hc 2
  count merged 0
  reply_and_resolve_review_thread
  detect_pr
  count hc 3
  count pi 3
  assert_pi_worktree 2 "pr-$TEST_PR" "$head1"
  assert_eq "$(pi_value 1 session)" "$(pi_value 2 session)" 'same PR review Pi session ID for re-review'

  publish_head "$head2"
  update_pr_node --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit |=
    (.oid = $head | .committedDate = "2026-01-04T00:00:00Z")'
  detect_pr
  count hc 4
  count pi 4
  assert_pi_worktree 3 "pr-$TEST_PR" "$head2"
  assert_eq "$(pi_value 1 session)" "$(pi_value 3 session)" 'same PR review Pi session ID across revisions'
  count merged 0
}

test_pr_discovery_and_stale_worker() {
  pr_candidate_fixture pr-discovery-and-stale-worker
  set_ci SUCCESS
  TEST_QUEUE_ONLY=1 detect_pr
  count hc 1
  count launcher 0
  count gh 0
  count pi 0
  jq -e --arg launcher "$ISSUE_DEV_LAUNCHER" --arg repo "$TEST_REPO" --arg pr "$TEST_PR" '
    .argv | length == 8 and .[:7] == [$launcher,"run","pr",$repo,$pr,"pr",$pr]
      and (.[7] | test("^[0-9a-f]{64}$"))' "$TEST_LOG/hc.jsonl" >/dev/null || fail 'unexpected PR handoff'

  # A new head leaves the role and ID unchanged but invalidates the fingerprint.
  local -a queued
  mapfile -t queued < <(jq -r '.argv[]' "$TEST_LOG/hc.jsonl")
  publish_head "$head2"
  update_pr_node --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit |=
    (.oid = $head | .committedDate = "2026-01-04T00:00:00Z")'
  timeout 25 "${queued[@]}"
  count launcher 1
  [[ -s $TEST_LOG/gh.jsonl ]] || fail 'scheduled worker did not re-read GitHub'
  count pi 0
  [[ ! -d $ISSUE_DEV_STATE/worktrees ]] || fail 'stale handoff created a worktree'

  detect_pr
  count hc 2
  count pi 1
  assert_pi_worktree 0 "pr-$TEST_PR" "$head2"
}

test_repair_with_stale_pr_base() {
  pr_candidate_fixture repair-with-stale-pr-base
  update_pr_node --arg stale "$stale_base" '.baseRefOid = $stale | .mergeable = "CONFLICTING" | .mergeStateStatus = "DIRTY"'
  detect_pr
  assert_pi_worktree 0 "issue-$TEST_ISSUE" "$head1"
  [[ $(pi_value 0 prompt) == *"default base is main at $base."* ]] || fail 'repair did not receive the live base'
  detect_pr
  update_pr_node --arg live "$base" '.baseRefOid = $live'
  detect_pr
  count hc 1
  count pi 1
}

test_repair_ref_moved_before_fetch() {
  local ref next_base tree journal expected_head
  next_base=$(seed commit-tree "$base^{tree}" -p "$base" -m 'New remote main')
  for ref in base head; do
    # Start from an existing implementation worktree with untracked user data.
    fixture "repair-race-$ref"
    run_ok run issue
    tree=$(worktree "issue-$TEST_ISSUE")
    printf 'keep this\n' > "$tree/local-notes"
    enable_pr_candidate_fixture
    update_pr_node --arg stale "$stale_base" '.baseRefOid = $stale | .mergeStateStatus = "BEHIND"'
    TEST_QUEUE_ONLY=1 detect_pr
    local -a queued
    mapfile -t queued < <(jq -r '.argv[]' "$TEST_LOG/hc.jsonl")
    if [[ $ref == base ]]; then
      seed push -q "$TEST_URL" "$next_base:refs/heads/main"
    else
      publish_head "$head2"
    fi
    # GitHub still returns the original observed refs; fetch sees the update.
    timeout 25 "${queued[@]}"
    count hc 1
    count pi 1
    assert_eq "$base" "$(git -C "$tree" rev-parse HEAD)" 'race changed worktree HEAD'
    assert_eq 'keep this' "$(<"$tree/local-notes")" 'race changed local data'
    compgen -G "$(issue_job)/repair-*.event" >/dev/null && fail 'race consumed a repair attempt'
    local -a attempt_logs=("$(issue_job)"/*-attempt-*.log)
    assert_eq "$(issue_job)/$(event_digest initial)-attempt-1.log" "${attempt_logs[*]}" 'only the initial implementation has an attempt log'

    # Once the observed refs catch up, the next poll can repair exactly once.
    if [[ $ref == base ]]; then
      update_pr_node --arg tip "$next_base" '.repository.defaultBranchRef.target.oid = $tip'
    else
      update_pr_node --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit.oid = $head'
    fi
    # The existing untracked file blocks a needed fast-forward; remove only the test fixture.
    rm -- "$tree/local-notes"
    detect_pr
    detect_pr
    count hc 2
    count pi 2
    expected_head=$(jq -r '.headRefOid' "$ISSUE_DEV_CONFIG/pr-node.json")
    assert_pi_worktree 1 "issue-$TEST_ISSUE" "$expected_head"
    journal=$(compgen -G "$(issue_job)/repair-*.event")
    assert_eq "1 done result $expected_head" "$(<"$journal")" 'first stable repair attempt'
    if [[ $ref == base ]]; then
      [[ $(pi_value 1 prompt) == *"default base is main at $next_base."* ]] || fail 'stable repair used old base'
    fi
  done
}

test_repair_fetch_failure_is_logged() {
  pr_candidate_fixture repair-fetch-failure-is-logged
  set_ci FAILURE
  # The PR snapshot has a valid HEAD, but Git cannot fetch its branch.
  seed push -q "$TEST_URL" ":refs/heads/$TEST_HEAD_REF"
  local output status=0 journal attempt_log
  output=$(LC_ALL=C drive run pr 2>&1) || status=$?
  assert_eq 1 "$status" 'fetch failure status'
  count pi 0
  [[ ! -e $(worktree "issue-$TEST_ISSUE") ]] || fail 'failed fetch created a worktree'
  journal=$(compgen -G "$(issue_job)/repair-*.event")
  assert_eq "1 started prepare-failed $head1" "$(<"$journal")" 'confirmed failure before Pi counts as a retryable attempt'
  if [[ -n ${IDD_GO_EXECUTABLE:-} ]]; then
    jq -e '.Launch == "not-started" and .Process == "not-started" and .Outcome == "unverified"' \
      "$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR"/repair-diagnostic-*.json >/dev/null || fail 'preflight diagnostic not recorded'
  fi
  attempt_log=$(compgen -G "$(issue_job)/*-attempt-1.log")
  grep -Fq "couldn't find remote ref refs/heads/$TEST_HEAD_REF" "$attempt_log" ||
    fail "fetch diagnostic missing from attempt log; worker output: $output"
  if [[ -n ${IDD_GO_EXECUTABLE:-} ]]; then
    # Model a missing event write with the reservation and no-launch receipt intact.
    rm -- "$journal"
    detect_pr
    count launcher 0
    count pi 0
    jq -se 'any(.[]; .body | contains("`unknown-start`") and contains("#1") and
      contains("未起動 / `not-started`") and contains("`not-evaluated`"))' \
      "$TEST_LOG/review-writes.jsonl" >/dev/null || fail 'the unmatched reservation disappeared from the stop notice'
  fi
}

test_repair_handoff_checks_live_base() {
  pr_candidate_fixture repair-handoff-checks-live-base
  set_ci FAILURE
  TEST_QUEUE_ONLY=1 detect_pr
  local -a queued
  mapfile -t queued < <(jq -r '.argv[]' "$TEST_LOG/hc.jsonl")
  local next_base
  next_base=$(seed commit-tree "$base^{tree}" -p "$base" -m 'New base for CI repair')
  seed push -q "$TEST_URL" "$next_base:refs/heads/main"
  update_pr_node --arg tip "$next_base" '.repository.defaultBranchRef.target.oid = $tip'
  # Still the same CI repair signal, but the queued checkout identity is stale.
  timeout 25 "${queued[@]}"
  count pi 0
  [[ ! -e $(worktree "issue-$TEST_ISSUE") ]] || fail 'stale base handoff created a worktree'
  detect_pr
  count pi 1
  [[ $(pi_value 0 prompt) == *"default base is main at $next_base."* ]] || fail 'new handoff used old base'
}

test_pr_discovery_rejects_invalid_nodes() {
  pr_candidate_fixture pr-discovery-rejects-invalid-nodes
  set_ci SUCCESS
  local mutation status
  for mutation in '.repository.nameWithOwner = "yDog-1/other"' '.number = 1.5' 'del(.repository.defaultBranchRef)'; do
    status=0
    jq "$mutation" "$ISSUE_DEV_CONFIG/pr-node.json" | timeout 25 bash "$CONTROLLER" detect-pr "$TEST_REPO" || status=$?
    [[ $status == 0 || $status == 2 ]] || fail "unexpected status $status for $mutation"
    count hc 0
    count gh 0
    count pi 0
  done
}

assert_review_write() {
  local index=$1 method=$2 id=$3 sha=$4 expected=$5
  local marker="<!-- issue-dev:review-result:$sha -->"
  local body='**自動レビュー: 完了**'$'\n\n'"レビュー対象: \`$sha\`"$'\n\n'"$expected"$'\n\n'"$marker"$'\n\n<!-- issue-dev:status:review -->'
  jq -se --argjson i "$index" --arg method "$method" --argjson id "$id" --arg body "$body" '
    .[$i] == {method:$method,id:$id,body:$body}' "$TEST_LOG/review-writes.jsonl" >/dev/null || fail 'incorrect result write'
}

assert_withheld_review_write() {
  local index=$1 method=$2 id=$3 sha=$4 gaps=$5
  local expected=$'判定: **指摘なし・承認保留**\n\n不足している検証: '"$gaps"
  # The same integration scenarios also run against the frozen Bash controller.
  # Only Go publishes the structured explanation for a missing diagnosis.
  if [[ -n ${IDD_GO_EXECUTABLE:-} ]]; then
    local -a holds=("$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR/"*.event.hold)
    [[ ${#holds[@]} == 1 && -f ${holds[0]} ]] || fail 'expected one durable verification hold'
    local event=${holds[0]##*/}
    event=${event%.event.hold}
    [[ $event =~ ^[0-9a-f]{64}$ ]] || fail 'invalid hold event ID'
    jq -e --arg repo "$TEST_REPO" --argjson pr "$TEST_PR" --arg head "$sha" --arg event "$event" '
      .Repo == $repo and .PR == $pr and .Head == $head and .Event == $event and .Attempt == 1
      and .Status == "manual-required" and .Reason == "detail-unavailable"
    ' "${holds[0]}" >/dev/null || fail 'hold did not match the current review attempt'
    expected+=$'\n\nVerification: **manual-required**'" · review \`$event\` · attempt 1"
    expected+=$'\n\n- Unmet criterion and expected check identity: unavailable.\n- Observed: no usable structured evidence explanation for this revision and attempt.'
    expected+=$'\n\nThe review did not supply a valid structured criterion and observation for this attempt. Ask the reviewer to identify the changed component, exact acceptance criterion and observable evidence.'
  fi
  assert_review_write "$index" "$method" "$id" "$sha" "$expected"
}

test_review_result_without_findings() {
  pr_candidate_fixture review-result-without-findings
  set_ci SUCCESS
  : > "$ISSUE_DEV_STATE/merge-enabled"
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" detect_pr
  count review-writes 1
  assert_review_write 0 POST 1 "$head1" '判定: **指摘なし**'
  count merged 0
  count pi 1

  # The posted GitHub comment is now visible to GraphQL detection.
  detect_pr
  count hc 1
  count pi 1
  count merged 0

  # A real re-review trigger on the same head must not post a duplicate.
  add_review_thread true
  reply_and_resolve_review_thread
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" detect_pr
  count pi 2
  count review-writes 1
  count pr-comments 1

  publish_head "$head2"
  update_pr_node --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit.oid = $head'
  TEST_REVIEW_RESULT="REVIEW-RESULT $head2 NO-FINDINGS" detect_pr
  count pi 3
  count review-writes 2
  count pr-comments 1
  assert_review_write 1 PATCH 1 "$head2" '判定: **指摘なし**'
  count merged 0
}

test_review_result_withheld() {
  pr_candidate_fixture review-result-withheld
  set_ci SUCCESS
  : > "$ISSUE_DEV_STATE/merge-enabled"
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 WITHHELD deployment,device" detect_pr
  count review-writes 1
  assert_withheld_review_write 0 POST 1 "$head1" 'デプロイ検証、実機検証'
  detect_pr
  count pi 1
  count merged 0

  add_review_thread true
  reply_and_resolve_review_thread
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" detect_pr
  count pi 2
  count review-writes 2
  count pr-comments 1
  assert_review_write 1 PATCH 1 "$head1" '判定: **指摘なし**'
  detect_pr
  count pi 2
  count merged 0
}

test_review_result_retries_without_pi() {
  pr_candidate_fixture review-result-retries-without-pi
  set_ci SUCCESS
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" TEST_RESULT_LIST_FAILURE=1 detect_pr
  local pending="$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR/review-result.pending"
  [[ -f $pending ]] || fail 'did not persist result after listing failed'
  count pi 1
  count pr-comments 0

  # Recover a worker interrupted between saving the result and marking Pi done.
  local journal="${pending%/*}/$(jq -er '.event' "$pending").event"
  printf '1 started\n' > "$journal"
  TEST_RESULT_WRITE_FAILURE=rejected detect_pr
  assert_eq "1 done result $head1" "$(<"$journal")" 'recovered review journal'
  [[ -f $pending ]] || fail 'discarded result after POST failed'
  count pi 1
  count pr-comments 0

  # GitHub committed the POST but its response was lost. The next attempt must
  # confirm the existing comment instead of POSTing it again.
  TEST_RESULT_WRITE_FAILURE=ambiguous detect_pr
  [[ -f $pending ]] || fail 'discarded result before confirming ambiguous POST'
  count pi 1
  count pr-comments 1
  detect_pr
  [[ ! -e $pending ]] || fail 'did not clear confirmed result'
  count pi 1
  count review-writes 1
  assert_review_write 0 POST 1 "$head1" '判定: **指摘なし**'
  detect_pr
  count hc 4
  count pi 1
  count merged 0

  add_review_thread true
  reply_and_resolve_review_thread
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 WITHHELD device" TEST_RESULT_WRITE_FAILURE=rejected detect_pr
  [[ -f $pending ]] || fail 'discarded result after PATCH failed'
  count pi 2
  count review-writes 1
  detect_pr
  [[ ! -e $pending ]] || fail 'did not clear updated result'
  count pi 2
  count pr-comments 1
  count review-writes 2
  assert_withheld_review_write 1 PATCH 1 "$head1" '実機検証'
}

test_review_result_retry_skips_stale_result() {
  pr_candidate_fixture review-result-retry-skips-stale-result
  set_ci SUCCESS
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" TEST_RESULT_LIST_FAILURE=1 detect_pr
  count pi 1
  count review-writes 0
  publish_head "$head2"
  update_pr_node --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit.oid = $head'
  TEST_REVIEW_RESULT="REVIEW-RESULT $head2 WITHHELD device" detect_pr
  count pi 2
  count review-writes 1
  assert_withheld_review_write 0 POST 1 "$head2" '実機検証'
  detect_pr
  count pi 2
  count review-writes 1
}

test_ordinary_review_ignores_identified_rehearsal_failure() {
  [[ -n ${IDD_GO_EXECUTABLE:-} ]] || return 0
  pr_candidate_fixture ordinary-review-ci
  local policy="$ISSUE_DEV_STATE/review-check-policy/$TEST_REPO.tsv"
  mkdir -p -- "${policy%/*}"
  printf 'required\tW_ci\tpull_request\t%s\n' build jvm-core ssh-e2e > "$policy"
  printf 'required\tW_android\tpull_request\tandroid-ssh\n' >> "$policy"
  printf 'supplemental\tW_rehearsal\tpush\t%s\n' 'Rehearsal JVM Core' 'Rehearsal Android' report >> "$policy"
  update_pr_node '
    .createdAt = "2026-01-01T00:00:00Z" | {id,number,headRefOid,repository,headRefName} as $pr
    | def job($workflow; $event; $name; $result):
        {__typename:"CheckRun",id:($workflow + $name),name:$name,status:"COMPLETED",conclusion:$result,checkSuite:{
          app:{id:"A_actions",databaseId:15368,slug:"github-actions"},repository:$pr.repository,
          commit:{oid:$pr.headRefOid},branch:{name:$pr.headRefName},
          workflowRun:{id:("run-" + $workflow),runAttempt:1,createdAt:"2026-01-01T00:01:00Z",event:$event,workflow:{id:$workflow}},
          matchingPullRequests:{totalCount:1,pageInfo:{hasNextPage:false},nodes:[$pr]}}};
    .commits.nodes[0].commit.statusCheckRollup |= (.state="SUCCESS" | .contexts |= (
      .nodes = (["build","jvm-core","ssh-e2e" | job("W_ci";"pull_request";.;"SUCCESS")]
        + [job("W_android";"pull_request";"android-ssh";"SUCCESS")])
      | .totalCount = (.nodes | length)))
    | . as $green
    | .mergeStateStatus="BLOCKED"
    | .comments.nodes += [{id:"rereview",body:"/agent re-review",createdAt:"2026-01-02T00:00:00Z",lastEditedAt:null,
                         isMinimized:false,author:{__typename:"User",login:"yDog-1"}}]
    | .commits.nodes[0].commit.statusCheckRollup |= (.state="FAILURE" | .contexts |= (
      .nodes += ["Rehearsal JVM Core","Rehearsal Android","report" | job("W_rehearsal";"push";.;"FAILURE")]
      | .totalCount = (.nodes | length)))
    | {green:$green,mixed:.}'
  cp "$ISSUE_DEV_CONFIG/pr-node.json" "$TEST_LOG/rollups.json"
  jq '.green' "$TEST_LOG/rollups.json" > "$ISSUE_DEV_CONFIG/pr-node.json"
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 WITHHELD device" detect_pr
  count pi 1
  assert_pi_worktree 0 "pr-$TEST_PR" "$head1"

  jq '.mixed | .commits.nodes[0].commit.statusCheckRollup.contexts.nodes |= (
    .[:3] |= map(.checkSuite.workflowRun.runAttempt = 2) | .[0].conclusion = "FAILURE"
  )' "$TEST_LOG/rollups.json" > "$TEST_LOG/partial-rerun.json"
  cp "$TEST_LOG/partial-rerun.json" "$ISSUE_DEV_CONFIG/pr-node.json"
  detect_pr
  count hc 1
  count pi 1

  jq '.mixed' "$TEST_LOG/rollups.json" > "$ISSUE_DEV_CONFIG/pr-node.json"
  : > "$ISSUE_DEV_STATE/merge-enabled"
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS"$'\n'"MERGE $head1" detect_pr
  detect_pr
  count hc 2
  count pi 2
  assert_pi_worktree 1 "pr-$TEST_PR" "$head1"
  count merged 0
  local -a reservations=("$(issue_job)/repair-pass-$TEST_PR-"*.json)
  [[ ! -e ${reservations[0]} ]] || fail 'rehearsal consumed repair budget'

  # A required failure in the independent first-attempt workflow still admits
  # repair. Neither the stale failure nor the queued job in the rerun counts.
  cp "$TEST_LOG/partial-rerun.json" "$ISSUE_DEV_CONFIG/pr-node.json"
  update_pr_node '.commits.nodes[0].commit.statusCheckRollup.contexts.nodes |= (
    .[1] |= (.status="QUEUED" | .conclusion=null) | .[3].conclusion = "FAILURE"
  )'
  detect_pr
  count pi 3
  assert_pi_worktree 2 "issue-$TEST_ISSUE" "$head1"
  reservations=("$(issue_job)/repair-pass-$TEST_PR-"*.json)
  jq -se 'length == 1 and .[0].evidence == {
    failedChecks: [(["RequiredActionsJob","W_android","pull_request","android-ssh"] | tojson)], passedChecks:[]
  }' "${reservations[@]}" >/dev/null || fail 'repair evidence must contain only the independent required failure'
}

test_evidence_review_retries_confirmed_prelaunch_failure() {
  [[ -n ${IDD_GO_EXECUTABLE:-} ]] || return 0 # Evidence review is Go-only.
  pr_candidate_fixture evidence-review-prelaunch-retry
  set_ci SUCCESS
  update_pr_node '.reviewDecision = "APPROVED" | .createdAt = "2026-01-01T00:00:00Z"
    | {id,number,headRefOid,headRefName,repository} as $pr
    | .commits.nodes[0].commit.statusCheckRollup.contexts |= (.totalCount = 1 | .nodes[0] |= (
      .id = "CR_build" | .name = "build" | .checkSuite = {
        app:{databaseId:15368,slug:"github-actions"},repository:$pr.repository,
        branch:{name:$pr.headRefName},commit:{oid:$pr.headRefOid},
        workflowRun:{id:"WR_ci",runAttempt:1,createdAt:"2026-01-01T00:01:00Z",event:"pull_request",workflow:{id:"W_ci"}},
        matchingPullRequests:{totalCount:1,pageInfo:{hasNextPage:false},nodes:[$pr]}
      }))'
  local policy="$ISSUE_DEV_STATE/review-check-policy/$TEST_REPO.tsv"
  mkdir -p -- "${policy%/*}"
  printf 'required\tW_ci\tpull_request\tbuild\n' > "$policy"
  : > "$ISSUE_DEV_STATE/merge-enabled"
  TEST_REVIEW_RESULT="REVIEW-EVIDENCE $head1 synthetic-refusal-control missing"$'\n'"REVIEW-RESULT $head1 WITHHELD tests" detect_pr
  count pi 1
  local job="$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR" request record
  local -a holds=("$job/"*.event.hold)
  [[ ${#holds[@]} == 1 && -f ${holds[0]} ]] || fail 'expected one original evidence hold'
  jq -e '.Status == "evidence-needed"' "${holds[0]}" >/dev/null || fail 'original hold cannot accept evidence'
  # Exercise scheduling/checkout separately from the receipt producer: seed
  # the two durable records written after an authorized, confirmed report.
  request=$(event_digest 'synthetic-confirmed-report')
  jq -c --arg request "$request" '{Hold:.,RequestKey:$request,Status:"waiting"}' "${holds[0]}" > "${holds[0]%.hold}.waiting-$request"
  jq -c --arg request "$request" '{Hold:.,RequestKey:$request,Status:"verified"}' "${holds[0]}" > "${holds[0]%.hold}.receipt"
  record="$job/$(event_digest "evidence-review:$head1").event"

  TEST_QUEUE_ONLY=1 detect_pr
  local -a queued
  mapfile -t queued < <(jq -sr 'last.argv[]' "$TEST_LOG/hc.jsonl")
  seed push -q "$TEST_URL" ":refs/heads/$TEST_HEAD_REF"
  local status=0
  timeout 25 "${queued[@]}" || status=$?
  assert_eq 1 "$status" 'confirmed fetch failure'
  assert_eq "1 started not-launched $head1" "$(<"$record")" 'durable no-start proof'
  count pi 1
  count merged 0

  publish_head "$head1"
  timeout 25 "${queued[@]}" # The old dispatch cannot claim the next attempt.
  count pi 1
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS"$'\n'"MERGE $head1" detect_pr
  count pi 2
  [[ $(pi_value 1 prompt) == *'one independent same-HEAD review'* ]] || fail 'not an independent evidence review'
  assert_eq "2 done result $head1" "$(<"$record")" 'confirmed review on retry'
  [[ ! -e $record.merge ]] || fail 'evidence review created a merge proposal'
  detect_pr
  count pi 2
  count merged 0
}

test_review_result_skips_failed_or_unknown() {
  pr_candidate_fixture review-result-failed-or-unknown
  set_ci SUCCESS
  if TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" TEST_FAIL_REVIEW=1 detect_pr; then
    fail 'failed review was treated as successful'
  fi
  count review-writes 0
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 WITHHELD unexpected-text" detect_pr
  count pi 2
  count review-writes 0

  # Existing findings still trigger repair, not a zero-findings comment.
  add_review_thread false
  detect_pr
  assert_pi_worktree 2 "issue-$TEST_ISSUE" "$head1"
  count review-writes 0
  count merged 0
}

test_review_result_revalidates_target() {
  local change
  for change in head closed; do
    pr_candidate_fixture "review-result-race-$change"
    set_ci SUCCESS
    if [[ $change == head ]]; then
      jq --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit.oid = $head' \
        "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/pr-during-comment-list.json"
    else
      # Exercise the same immediately-before-write check on a delivery retry.
      TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" TEST_RESULT_LIST_FAILURE=1 detect_pr
      jq '.state = "CLOSED"' "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/pr-during-comment-list.json"
    fi
    TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" detect_pr
    count pi 1
    count review-writes 0
    [[ ! -e $TEST_LOG/pr-during-comment-list.json ]] || fail 'did not request Conversation comments'
  done
}

test_merge_disabled() {
  fixture merge-disabled
  pr_snapshot_file "$head1" false true true
  TEST_PROPOSAL="$head1" run_ok run pr
  count pi 1
  count merged 0
}

test_revision_race() {
  fixture revision-race
  : > "$ISSUE_DEV_STATE/merge-enabled"
  pr_snapshot_file "$head1" false true true
  # While Pi is reviewing the exact old head, GitHub advances to the new one.
  TEST_NEXT_HEAD="$head2" TEST_PROPOSAL="$head1" run_ok run pr
  count pi 1
  assert_pi_worktree 0 "pr-$TEST_PR" "$head1"
  count merged 0
  assert_eq "$head2" "$(jq -r .head "$ISSUE_DEV_CONFIG/pr.json")" 'PR head after the race'
  count merged 0
  pr_snapshot_file "$head2" false true true
  TEST_PROPOSAL="$head2" run_ok run pr
  count pi 2
  count merged 1
  assert_eq "$head2" "$(jq -r .sha "$TEST_LOG/merged.jsonl")" 'merged commit'
}

test_dirty_completion() {
  fixture dirty-completion
  local path
  pr_snapshot_file "$head1" true false false
  run_ok run pr
  pr_snapshot_file "$head1" false true false
  run_ok run pr
  count pi 2
  path=$(worktree "pr-$TEST_PR")
  printf 'uncommitted work\n' > "$path/local-notes"
  pr_snapshot_file "$head1" false false false MERGED
  issue_snapshot_file true true
  run_ok run pr
  count pi 2
  count merged 0
  [[ ! -e $(worktree "issue-$TEST_ISSUE") ]] || fail 'completion did not remove a clean merged issue worktree'
  [[ -f $path/.git ]] || fail 'completion removed a dirty linked worktree'
  assert_eq 'uncommitted work' "$(< "$path/local-notes")" 'untracked file after completion'
  assert_eq '?? local-notes' "$(git -C "$path" status --short -- local-notes)" 'untracked status after completion'
}

test_merge_final_nonempty_line() {
  fixture merge-final-nonempty-line
  : > "$ISSUE_DEV_STATE/merge-enabled"
  pr_snapshot_file "$head1" false true true
  TEST_TRAILING_BLANK=1 TEST_PROPOSAL="$head1" run_ok run pr
  count merged 1
}

test_merge_reconciles_without_pi() {
  pr_candidate_fixture merge-deferred
  : > "$ISSUE_DEV_STATE/merge-enabled"
  set_ci SUCCESS
  update_pr_node '.mergeStateStatus = "BLOCKED"'
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" TEST_PROPOSAL="$head1" detect_pr
  count pi 1
  count merged 0
  count review-writes 1
  assert_review_write 0 POST 1 "$head1" '判定: **指摘なし**'
  update_pr_node '.mergeStateStatus = "CLEAN"'
  detect_pr
  count pi 1
  count merged 1
}

test_pause_during_merge() {
  fixture pause-during-merge
  : > "$ISSUE_DEV_STATE/merge-enabled"
  pr_snapshot_file "$head1" false true true
  TEST_PAUSE_ON_MERGE_SNAPSHOT=1 TEST_PROPOSAL="$head1" run_ok run pr
  count pi 1
  count merged 0
}

test_outstanding_repair_blocks_merge() {
  fixture pending-fix-request
  : > "$ISSUE_DEV_STATE/merge-enabled"
  pr_snapshot_file "$head1" true true true
  run_ok run pr
  TEST_PROPOSAL="$head1" run_ok run pr
  count pi 2
  count merged 0
}

test_reap_unseen_merge() {
  fixture reap-unseen-merge
  run_ok run issue
  seed push -q "$TEST_URL" "$head1:refs/pull/$TEST_PR/head"
  pr_snapshot_file "$head1" false false false MERGED
  bash "$CONTROLLER" reap "$TEST_REPO"
  [[ ! -e $(worktree "issue-$TEST_ISSUE") ]] || fail 'reap did not remove the merged issue worktree'
  count pi 1
}

add_pr_command() {
  update_pr_node --arg id "$1" --arg login "$2" --arg time "$3" --arg body "$4" '
    .comments.nodes += [{id:$id,body:$body,createdAt:$time,lastEditedAt:null,isMinimized:false,
      author:{__typename:"User",login:$login}}]'
}

advance_repair_head() {
  local head
  head=$(seed commit-tree "$1^{tree}" -p "$1" -m "$2")
  publish_head "$head"
  update_pr_node --arg head "$head" '.headRefOid = $head | .commits.nodes[0].commit.oid = $head'
}

assert_repair_stop_notice() {
  local reason=$1
  assert_eq 1 "$(jq -s --arg reason "\`$reason\`" '
    map(select(.method == "POST" and (.body | contains($reason)))) | length
  ' "$TEST_LOG/review-writes.jsonl")" "posted $reason notices"
}

test_repair_same_account_closure_no_progress() {
  pr_candidate_fixture repair-same-account-closure-no-progress
  set_ci FAILURE
  local n writes previous=$head1
  add_review_thread false
  for n in {1..3}; do
    advance_repair_head "$previous" "No progress $n"
    previous=$(jq -r '.headRefOid' "$ISSUE_DEV_CONFIG/pr-node.json")
    add_pr_command "fix-$n" yDog-1 2026-01-02T00:00:00Z '/agent fix'
    detect_pr
    count launcher "$n"
    count pi "$n"
  done

  # Even an older payload naming the shared account as resolver cannot prove reviewer progress.
  update_pr_node '.reviewThreads.nodes[0] |=
    (.isResolved = true | .resolvedBy = {__typename:"User",login:"yDog-1"})'
  for n in {4..5}; do
    advance_repair_head "$previous" "Still no progress $n"
    previous=$(jq -r '.headRefOid' "$ISSUE_DEV_CONFIG/pr-node.json")
    add_pr_command "fix-$n" yDog-1 2026-01-02T00:00:00Z '/agent fix'
    detect_pr
    assert_eq 3 "$(jq -s length "$TEST_LOG/launcher.jsonl")" "launches after $n distinct HEAD/comment stamps without verified progress"
    assert_repair_stop_notice no-progress
    writes=$(jq -s length "$TEST_LOG/review-writes.jsonl")
    run_ok run pr
    detect_pr
    count pi 3
    count review-writes "$writes"
  done
}

test_repair_completion_and_no_progress() {
  [[ -n ${IDD_GO_EXECUTABLE:-} ]] || return 0
  pr_candidate_fixture repair-completion-and-no-progress
  add_review_thread false
  update_pr_node '.commits.nodes[0].commit.statusCheckRollup |=
    (.state = "FAILURE" | .contexts.nodes = [{__typename:"CheckRun",name:"fixture-secret-check",
      checkSuite:{app:{id:"ci-app"}},status:"COMPLETED",conclusion:"FAILURE"}])'
  TEST_REPAIR_REPLY_HEAD="$head2" detect_pr
  detect_pr
  # A third distinct signal at the same HEAD, still red.
  add_pr_command fix-third yDog-1 2026-01-03T00:00:00Z '/agent fix'
  detect_pr
  add_pr_command fix-fourth yDog-1 2026-01-03T00:00:00Z '/agent fix'
  detect_pr
  run_ok run pr
  detect_pr
  count launcher 3
  count pi 3
  assert_repair_stop_notice no-progress
  jq -se '[.[] | select(.body | contains("`no-progress`")) | .body] as [$body] |
    ($body | split("`exited-zero`") | length) == 4 and
    ($body | split("PR HEAD更新を確認") | length) == 2 and
    ($body | split("同じPR HEAD（更新なし）") | length) == 3 and
    ($body | split("レビュー指摘への修正報告 1 件（独立確認なし）") | length) == 2 and
    ($body | split("不採用 `no-check-recovery`") | length) == 4 and
    ($body | contains("次の対応")) and
    ($body | test("fixture-secret|/private/fixture/path") | not)' "$TEST_LOG/review-writes.jsonl" >/dev/null ||
    fail 'the stop notice must distinguish three exits, one repair report and zero CI recoveries'
  local job="$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR"
  jq -se 'length == 3 and all(.[]; .ProcessEvidence == "child-wait" and .Process == "exited-zero")' \
    "$job"/repair-diagnostic-*.json >/dev/null || fail 'exit receipts missing or duplicated'
  jq -e '.Decision == "not-adopted" and .Attempt.progress.Credited == 0' \
    "$job"/repair-progress-stop-*.json >/dev/null || fail 'terminal progress decision not recorded'

  # A new still-red HEAD keeps the same stop reason. Edit the existing
  # comment so earlier results are no longer presented as matching HEAD.
  advance_repair_head "$head2" 'Unrelated change after repair stop'
  local moved
  moved=$(jq -r '.headRefOid' "$ISSUE_DEV_CONFIG/pr-node.json")
  TEST_RESULT_WRITE_FAILURE=rejected detect_pr
  detect_pr
  detect_pr
  count launcher 3
  count pi 3
  jq -se --arg head "$moved" '[.[] | select(.body | contains("`no-progress`"))] as [$posted, $patched] |
    ($posted.method == "POST" and $patched.method == "PATCH" and $posted.id == $patched.id) and
    ($patched.body | contains($head) and contains("通知時HEADとは別（関連不明）"))' \
    "$TEST_LOG/review-writes.jsonl" >/dev/null || fail 'the same stop on a new HEAD must patch its existing notice once'
}

check_repair_cancelled_outcome() {
  local pi_exit=$1 phase=$2 process=$3 rc=0 journal
  pr_candidate_fixture "repair-cancelled-outcome-$pi_exit"
  set_ci FAILURE
  mkfifo "$TEST_LOG/repair-lookup.fifo"
  TEST_FAIL_REVIEW="$pi_exit" timeout 25 bash -c '
    export TEST_CANCEL_REPAIR_PID=$$
    exec bash "$CONTROLLER" run pr "$TEST_REPO" "$TEST_PR"
  ' || rc=$?
  [[ -f $TEST_LOG/repair-lookup-started ]] || fail 'the post-exit lookup did not start'
  count pi 1
  journal=$(compgen -G "$(issue_job)/repair-*.event")
  assert_eq "1 $phase $head1" "$(<"$journal")" 'cancelling the lookup must preserve the terminal phase'
  assert_eq "$pi_exit" "$rc" 'cancelling the lookup must preserve the repair exit status'
  jq -e --arg process "$process" '.Process == $process and .Outcome == "unverified" and .ResultHead == ""' \
    "$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR"/repair-diagnostic-*.json >/dev/null || fail 'process and outcome receipts must stay separate'
}

test_repair_cancellation_during_outcome_lookup() {
  [[ -n ${IDD_GO_EXECUTABLE:-} ]] || return 0
  check_repair_cancelled_outcome 0 'done result' exited-zero
  check_repair_cancelled_outcome 1 'started exited' exited-nonzero
}

test_repair_verified_ci_progress() {
  pr_candidate_fixture repair-verified-ci-progress
  update_pr_node '.commits.nodes[0].commit.statusCheckRollup |=
    (.state = "FAILURE" | .contexts.nodes = [range(1; 11) |
      {__typename:"CheckRun",name:"check-\(.)",checkSuite:{app:{id:"ci-app"}},status:"COMPLETED",conclusion:"FAILURE"}])'
  local n previous=$head1
  for n in {1..10}; do
    if ((n > 1)); then
      update_pr_node --arg name "check-$((n - 1))" '
        (.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[] | select(.name == $name)).conclusion = "SUCCESS"'
      advance_repair_head "$previous" "Fix check $((n - 1))"
      previous=$(jq -r '.headRefOid' "$ISSUE_DEV_CONFIG/pr-node.json")
    fi
    detect_pr
    count launcher "$n"
    count pi "$n"
  done
  detect_pr
  count launcher 10
  count pi 10
  count review-writes 0
}

test_repair_blocked_head_rerun_is_not_progress() {
  pr_candidate_fixture repair-blocked-head-rerun
  update_pr_node '.commits.nodes[0].commit.statusCheckRollup |=
    (.state = "FAILURE" | .contexts.nodes = ["check-X", "check-Y" |
      {__typename:"CheckRun",name:.,checkSuite:{app:{id:"ci-app"}},status:"COMPLETED",conclusion:"FAILURE"}])'
  local n blocked
  for n in {1..3}; do
    add_pr_command "fix-$n" yDog-1 2026-01-02T00:00:00Z '/agent fix'
    detect_pr
    count pi "$n"
  done
  advance_repair_head "$head1" "HEAD B first seen with two red checks"
  blocked=$(jq -r '.headRefOid' "$ISSUE_DEV_CONFIG/pr-node.json")
  detect_pr
  assert_repair_stop_notice no-progress
  count pi 3

  update_pr_node '(.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[0]).conclusion = "SUCCESS"'
  detect_pr
  run_ok run pr
  count launcher 3
  count pi 3

  advance_repair_head "$blocked" "HEAD C keeps the result from the HEAD B rerun"
  detect_pr
  run_ok run pr
  count launcher 3
  count pi 3
  assert_repair_stop_notice no-progress
}

test_repair_hosted_runner_cancellation() {
  local result
  for result in unassigned assigned wrong-check multiple-failures; do
    pr_candidate_fixture "repair-hosted-runner-$result"
    update_pr_node --arg repo "$TEST_REPO" '
      .commits.nodes[0].commit.statusCheckRollup |= (.state = "FAILURE" | .contexts.nodes = [{
        __typename:"CheckRun",name:"Build",checkSuite:{app:{id:"app",databaseId:15368,slug:"github-actions"}},
        detailsUrl:"https://github.com/\($repo)/actions/runs/1357/job/2468",
        resourcePath:"/\($repo)/runs/2468",status:"COMPLETED",conclusion:"CANCELLED"}])'
    jq -n --arg repo "$TEST_REPO" --arg head "$head1" --arg result "$result" '
      {id:2468,run_id:1357,head_sha:$head,name:"Build",status:"completed",conclusion:"cancelled",
       check_run_url:"https://api.github.com/repos/\($repo)/check-runs/2468",labels:["ubuntu-latest"],
       runner_id:(if $result == "assigned" then 1 else 0 end),runner_name:"",steps:[]}' > "$TEST_LOG/ci-job.json"
    printf '%s\n' '[{"path":".github","start_line":1,"end_line":1,"annotation_level":"failure","title":"","raw_details":"","message":"The job was not acquired by Runner of type hosted even after multiple attempts"}]' > "$TEST_LOG/ci-annotations.json"
    if [[ $result == wrong-check ]]; then
      update_pr_node '(.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[0]).resourcePath += "9"'
    elif [[ $result == multiple-failures ]]; then
      update_pr_node '.commits.nodes[0].commit.statusCheckRollup.contexts.nodes +=
        [{__typename:"CheckRun",name:"Unit test",status:"COMPLETED",conclusion:"FAILURE"}]'
    fi
    detect_pr
    if [[ $result == unassigned ]]; then
      run_ok run pr
      detect_pr
      count launcher 0
      count pi 0
      count merged 0
      local -a journal
      shopt -s nullglob
      journal=("$(issue_job)"/repair-*.event)
      ((${#journal[@]} == 0)) || fail 'infra-only cancellation consumed a repair'
      add_pr_command fix-owner yDog-1 2026-01-02T00:00:00Z '/agent fix'
      detect_pr
      [[ $(pi_value 0 prompt) == *'verified GitHub-hosted runner acquisition cancellation'* ]] ||
        fail 'separate owner fix did not distinguish infrastructure evidence'
    fi
    count launcher 1
    count pi 1
  done
}

test_repair_queued_worker_replay() {
  pr_candidate_fixture repair-queued-worker-replay
  set_ci FAILURE
  TEST_QUEUE_ONLY=1 detect_pr
  TEST_QUEUE_ONLY=1 detect_pr
  count hc 1
  count pi 0

  local -a queued
  local rc=0
  mapfile -t queued < <(jq -r '.argv[]' "$TEST_LOG/hc.jsonl")
  TEST_FAIL_REVIEW=1 timeout 25 "${queued[@]}" || rc=$?
  assert_eq 1 "$rc" 'first queued repair exit status'
  count pi 1
  timeout 25 "${queued[@]}"
  count hc 1
  count pi 1

  detect_pr
  count hc 2
  count pi 2
  if [[ -n ${IDD_GO_EXECUTABLE:-} ]]; then
    jq -se 'map(.Process) == ["exited-nonzero", "exited-zero"] and all(.[]; .Launch == "confirmed")' \
      "$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR"/repair-diagnostic-*.json >/dev/null || fail 'replayed event overwrote an exit receipt'
  fi
}

append_pr_retry_comment() {
  local id
  id=$(jq -s '(map(.id) | max // 0) + 1' "$TEST_LOG/pr-comments.jsonl")
  jq -cn --argjson id "$id" --arg login "$1" --arg time "$2" --arg body "$3" '
    {id:$id,node_id:"result-\($id)",body:$body,user:{login:$login,type:"User"},created_at:$time,updated_at:$time}' >> "$TEST_LOG/pr-comments.jsonl"
  add_pr_command "result-$id" "$1" "$2" "$3"
}

seed_legacy_repairs() {
  local n event
  mkdir -p -- "$(issue_job)" "$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR" "$TEST_LOG/legacy-$TEST_PR"
  for n in {1..8}; do
    event=$(event_digest "pr:$TEST_PR:repair:$(event_digest "legacy-$n")")
    printf '1 done result %s\n' "$head1" > "$TEST_LOG/legacy-$TEST_PR/repair-$TEST_PR-$event.event"
  done
  cp -- "$TEST_LOG/legacy-$TEST_PR/"*.event "$(issue_job)/"
}

assert_legacy_repairs_preserved() {
  local record
  for record in "$TEST_LOG/legacy-$TEST_PR/"*.event; do
    cmp -s -- "$record" "$(issue_job)/${record##*/}" || fail "legacy journal changed: ${record##*/}"
  done
}

test_repair_legacy_recovery() {
  pr_candidate_fixture repair-legacy-recovery
  set_ci FAILURE
  seed_legacy_repairs
  local retry="/agent retry-repair $head1"
  append_pr_retry_comment yDog-1 2026-01-01T12:00:00Z "$retry"
  detect_pr
  detect_pr
  run_ok run pr
  count launcher 0
  count pi 0
  count review-writes 1
  assert_repair_stop_notice repair-limit
  assert_legacy_repairs_preserved

  append_pr_retry_comment outsider 2026-01-03T00:00:00Z "$retry"
  detect_pr
  count launcher 0
  count pi 0
  append_pr_retry_comment yDog-1 2026-01-03T00:00:01Z "/agent retry-repair $head2"
  append_pr_retry_comment yDog-1 2026-01-03T00:00:02Z "$retry extra"
  detect_pr
  run_ok run pr
  count launcher 0
  count pi 0
  count review-writes 1
  assert_legacy_repairs_preserved

  append_pr_retry_comment yDog-1 2026-01-03T00:00:03Z "$retry"
  detect_pr
  detect_pr
  count launcher 1
  count pi 1
  assert_pi_worktree 0 "issue-$TEST_ISSUE" "$head1"
  assert_legacy_repairs_preserved

  # Same Issue and HEAD, but the retry comment belongs to the first PR only.
  export TEST_PR=$((TEST_PR + 1))
  update_pr_node --argjson number "$TEST_PR" '.number = $number | .comments.nodes = []'
  : > "$TEST_LOG/pr-comments.jsonl"
  : > "$TEST_LOG/review-writes.jsonl"
  seed_legacy_repairs
  detect_pr
  detect_pr
  count launcher 1
  count pi 1
  count review-writes 1
  assert_repair_stop_notice repair-limit
  assert_legacy_repairs_preserved

  # A fresh, exact owner command must not override an uncertain prior start.
  printf '1 started pi %s\n' "$head1" > "$(issue_job)/repair-$TEST_PR-$(event_digest uncertain).event"
  append_pr_retry_comment yDog-1 2026-01-03T00:00:04Z "$retry"
  detect_pr
  run_ok run pr
  count launcher 1
  count pi 1
  assert_legacy_repairs_preserved
}

test_repair_legacy_notice_patch_retry() {
  pr_candidate_fixture repair-legacy-notice-patch-retry
  set_ci FAILURE
  seed_legacy_repairs
  local key marker
  key=$(event_digest "$TEST_REPO:$TEST_PR:repair:$head1:budget:repair-limit")
  marker="<!-- issue-dev:pr-stop:$key -->"
  printf '%s %s dispatch repair-limit 8 sent\n' "$key" "$head1" > "$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR/repair-stop"
  append_pr_retry_comment yDog-1 2026-01-01T12:00:00Z "$marker"

  TEST_RESULT_WRITE_FAILURE=rejected detect_pr
  count pr-comments 1
  count review-writes 0
  assert_eq "$marker" "$(jq -r '.body' "$TEST_LOG/pr-comments.jsonl")" 'original notice after rejection'
  assert_eq 1 "$(jq -s --arg path "repos/$TEST_REPO/issues/comments/1" '
    map(select(.[1:4] == ["--method","PATCH",$path])) | length
  ' "$TEST_LOG/gh.jsonl")" 'attempts to patch the V1 notice before retry'

  detect_pr
  detect_pr
  count hc 0
  count pi 0
  count pr-comments 1
  count review-writes 1
  jq -e '.method == "PATCH" and .id == 1 and (.body | contains("`repair-limit`") and
    contains("`/agent retry-repair <HEAD>`") and endswith("<!-- issue-dev:status:repair -->"))' \
    "$TEST_LOG/review-writes.jsonl" >/dev/null || fail 'retry did not update the original legacy notice'
  assert_eq 0 "$(jq -s 'map(select(.[1:3] == ["--method","POST"])) | length' "$TEST_LOG/gh.jsonl")" 'legacy notice POST attempts'
}

test_repair_legacy_issue_closes_during_checkout() {
  pr_candidate_fixture repair-legacy-issue-closes-during-checkout
  set_ci FAILURE
  seed_legacy_repairs
  detect_pr
  assert_repair_stop_notice repair-limit
  append_pr_retry_comment yDog-1 2026-01-03T00:00:00Z "/agent retry-repair $head1"
  TEST_QUEUE_ONLY=1 detect_pr
  count hc 1
  count pi 0

  local -a queued reservations
  mapfile -t queued < <(jq -r '.argv[]' "$TEST_LOG/hc.jsonl")
  REAL_GIT=$(type -P git)
  export REAL_GIT
  mkdir -p -- "$TEST_LOG/bin"
  {
    printf '#!%s\n' "$BASH"
    cat <<'MOCK'
set -euo pipefail
if [[ " $* " == *' worktree add '* ]]; then
  "$REAL_GIT" "$@"
  jq '(.closingIssuesReferences.nodes[] | select(.number == (env.TEST_ISSUE | tonumber))).state = "CLOSED"' \
    "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/pr-after-checkout.json"
  mv -- "$TEST_LOG/pr-after-checkout.json" "$ISSUE_DEV_CONFIG/pr-node.json"
else
  exec "$REAL_GIT" "$@"
fi
MOCK
  } > "$TEST_LOG/bin/git"
  chmod +x "$TEST_LOG/bin/git"
  PATH="$TEST_LOG/bin:$PATH" timeout 25 "${queued[@]}"

  assert_eq CLOSED "$(jq -r '.closingIssuesReferences.nodes[0].state' "$ISSUE_DEV_CONFIG/pr-node.json")" 'linked Issue state after worktree add'
  count pi 0
  shopt -s nullglob
  reservations=("$(issue_job)/repair-pass-$TEST_PR-"*.json)
  assert_eq 0 "${#reservations[@]}" 'recovery reservations after linked Issue closed'
  assert_legacy_repairs_preserved
}

test_abnormal_exit() {
  fixture abnormal-exit
  if TEST_KILL_PI=1 drive run issue; then fail 'SIGKILL was treated as success'; fi
  count pi 1
  issue_snapshot_file true true
  mv -- "$ISSUE_DEV_CONFIG/issue.json" "$TEST_LOG/issue-after-pi.json"
  issue_snapshot_file true false
  run_ok detect issue
  count pi 2
  assert_eq "$(pi_value 0 session)" "$(pi_value 1 session)" 'stable session after abnormal exit'
  assert_eq "$(pi_value 0 cwd)" "$(pi_value 1 cwd)" 'stable worktree after abnormal exit'
  run_ok detect issue
  count pi 2
}

test_retry_limit() {
  fixture retry-limit
  local record attempts result nonce n
  record=$(issue_job)/$(event_digest initial).event
  for n in 1 2 3; do
    if TEST_KILL_PI=1 drive run issue; then fail 'expected failed attempt'; fi
    if ((n < 3)); then
      reconcile_ok
      count comment-post 1
      jq -e '.body | contains("結果未確認")' "$TEST_LOG/comment-post.jsonl" >/dev/null
    fi
    read -r attempts result _ < "$record" || fail 'could not read initial journal'
    assert_eq "$n started" "$attempts $result" "initial journal after $n killed attempt(s)"
  done
  count pi 3

  (
    exec 9> "$(issue_job)/lock"
    flock -n 9 || fail 'could not hold the issue worker lock'
    reconcile_ok 2 9>&-
    read -r attempts result _ < "$record" || fail 'could not read initial journal'
    assert_eq '3 started' "$attempts $result" 'initial journal while worker lock is held'
    count comment-post 1
    count comment-patch 0
  )

  reconcile_ok
  nonce=$(blocked_nonce attempt-limit) || fail 'missing attempt-limit blocked nonce'
  reconcile_ok
  assert_retry_notice "$nonce"
  count comment-post 1
  assert_eq '初回実装が試行上限に達したため停止しました。' \
    "$(jq -r '.body | split("\n") | first' "$TEST_LOG/comment-patch.jsonl")" 'attempt-limit notice'
  run_ok detect issue
  run_ok run issue
  count launcher 0
  count pi 3

  append_issue_comment yDog-1 User 2026-01-03T00:00:00Z '/agent retry'
  reconcile_ok
  count launcher 0
  count pi 3
  issue_snapshot_file true true
  mv -- "$ISSUE_DEV_CONFIG/issue.json" "$TEST_LOG/issue-after-pi.json"
  issue_snapshot_file true false
  run_ok detect issue
  count launcher 1
  count pi 4
  assert_eq "$(pi_value 0 session)" "$(pi_value 3 session)" 'same issue Pi session ID after attempt-limit retry'
  reconcile_ok
  count comment-post 1
}

test_pr_stop_review_reconciliation() {
  pr_candidate_fixture pr-stop-review
  local sensitive='SECRET_TOKEN=example-private /home/hidden/internal-host'
  detect_pr
  count pi 0
  count review-writes 0
  set_ci SUCCESS
  local n
  for n in 1 2 3; do
    if TEST_REVIEW_RESULT="$sensitive" TEST_FAIL_REVIEW=1 detect_pr; then fail 'expected failed Pi attempt'; fi
    count review-writes 0
  done
  TEST_RESULT_LIST_FAILURE=1 detect_pr
  TEST_RESULT_WRITE_FAILURE=rejected detect_pr
  count review-writes 0
  TEST_RESULT_WRITE_FAILURE=ambiguous detect_pr
  count review-writes 1
  detect_pr
  count review-writes 1
  jq -e --arg head "$head1" '
    .method == "POST" and (.body | contains("`attempt-limit`") and contains("試行回数: 3")
      and contains("Piの起動・実行") and contains($head))
  ' "$TEST_LOG/review-writes.jsonl" >/dev/null
  count pi 3
  count launcher 3

  # Pending CI alone does not release a previously reported stop.
  update_pr_node '.commits.nodes[0].commit.statusCheckRollup = null'
  detect_pr
  count review-writes 1
  update_pr_node '.commits.nodes[0].commit.statusCheckRollup = {state:"SUCCESS",contexts:{pageInfo:{hasNextPage:false},
    nodes:[{__typename:"CheckRun",status:"COMPLETED",conclusion:"SUCCESS"}]}}'
  # A new authorized event makes the same HEAD eligible again.
  update_pr_node --arg secret "$sensitive" '.comments.nodes += [{id:"retry",body:("/agent re-review\n" + $secret),
    createdAt:"2026-01-02T00:00:00Z",lastEditedAt:null,isMinimized:false,author:{__typename:"User",login:"yDog-1"}}]'
  TEST_QUEUE_ONLY=1 TEST_RESULT_WRITE_FAILURE=ambiguous detect_pr
  count review-writes 2
  TEST_QUEUE_ONLY=1 detect_pr
  count review-writes 2
  count pi 3
  jq -se '.[0].id == .[1].id and .[1].method == "PATCH" and (.[1].body | contains("停止解除")) and
    all(.[].body; (test("SECRET_TOKEN|example-private|/home/hidden|internal-host") | not))' \
    "$TEST_LOG/review-writes.jsonl" >/dev/null
}

test_pr_stop_prepare() {
  pr_candidate_fixture pr-stop-prepare
  export TEST_LIVE_STATUS=1
  set_ci FAILURE
  seed push -q "$TEST_URL" ":refs/heads/$TEST_HEAD_REF"
  local n
  for n in 1 2 3; do
    if detect_pr; then fail 'expected failed worktree preparation'; fi
    count review-writes 0
  done
  TEST_LOGIN=other detect_pr
  count review-writes 0
  detect_pr
  detect_pr
  count pi 0
  count launcher 3
  count review-writes 1
  jq -e '.method == "POST" and (.body | contains("修正") and contains("Pi未起動") and
    contains("`attempt-limit`") and (contains("refs/heads") | not))' "$TEST_LOG/review-writes.jsonl" >/dev/null
}

test_pr_stop_result_staging() {
  pr_candidate_fixture pr-stop-result-staging
  set_ci SUCCESS
  # Make saving the result fail after Pi completes.
  mkdir -p "$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR/review-result.pending"
  local n
  for n in 1 2 3; do
    if TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" detect_pr; then fail 'expected result staging failure'; fi
    count review-writes 0
  done
  detect_pr
  count pi 3
  count review-writes 1
  jq -e '.method == "POST" and (.body | contains("Pi終了後の結果処理") and contains("`attempt-limit`")
    and (contains("review-result.pending") | not))' "$TEST_LOG/review-writes.jsonl" >/dev/null
}

test_pr_stop_manual_and_stale() {
  local stale
  for stale in none CLOSED MERGED head; do
    pr_candidate_fixture "pr-stop-manual-$stale"
    set_ci SUCCESS
    TEST_REVIEW_RESULT="PR-STOP $head1 MANUAL-REQUIRED" detect_pr
    count pi 1
    count review-writes 0
    case $stale in
      CLOSED|MERGED)
        jq --arg state "$stale" '.state = $state' "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/pr-during-comment-list.json" ;;
      head)
        jq --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit.oid = $head' \
          "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/pr-during-comment-list.json" ;;
    esac
    detect_pr
    count pi 1
    count launcher 1
    if [[ $stale == none ]]; then
      detect_pr
      count review-writes 1
      jq -e '.method == "POST" and (.body | contains("`manual-required`") and contains("試行回数: 1"))' \
        "$TEST_LOG/review-writes.jsonl" >/dev/null
    else
      count review-writes 0
      TEST_QUEUE_ONLY=1 run_ok detect pr
      count review-writes 0
    fi
  done
}

# Start the worker against a gated Pi. The mock signals after GitHub has stored
# the live comment, but Pi cannot exit until the test releases it.
start_live_worker() {
  local kind=$1
  export TEST_LIVE_STATUS=1 TEST_STATUS_PIPE="$TEST_LOG/status-ready"
  mkfifo -- "$TEST_STATUS_PIPE"
  exec 7<>"$TEST_STATUS_PIPE"
  TEST_HOLD_PI=1 drive detect "$kind" > "$TEST_LOG/worker.log" 2>&1 &
  live_worker=$!
  local posted
  if ! read -r -t 8 posted <&7 || [[ $posted != posted ]]; then
    : > "$TEST_LOG/pi-release"
    fail 'no status comment while Pi was held open'
  fi
  exec 7>&-
  unset TEST_STATUS_PIPE
  [[ ! -e $TEST_LOG/pi-release ]] || fail 'Pi was released too early'
}

finish_live_worker() {
  : > "$TEST_LOG/pi-release"
  wait "$live_worker" || fail 'live worker failed'
  reconcile_ok
  reconcile_ok
  count pi 1
}

test_live_issue_status() {
  fixture live-issue-status
  local live_worker
  TEST_POST_RESULT=ambiguous start_live_worker issue
  jq -se 'length == 1 and (.[0].body | contains("実行中") and contains("issue-dev:status:initial"))' \
    "$TEST_LOG/comments.jsonl" >/dev/null
  finish_live_worker
  count comment-post 1
  count comment-patch 1
  assert_retry_notice "$(blocked_nonce no-associated-pr)"
}

test_live_review_status() {
  pr_candidate_fixture live-review-status
  set_ci SUCCESS
  local live_worker
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 WITHHELD device" start_live_worker pr
  jq -se --arg head "$head1" 'length == 1 and (.[0].body | contains("実行中") and contains($head))' \
    "$TEST_LOG/pr-comments.jsonl" >/dev/null
  finish_live_worker
  count pr-comments 1
  count review-writes 2
  assert_withheld_review_write 1 PATCH 1 "$head1" '実機検証'
}

test_live_start_retries_notification_only() {
  pr_candidate_fixture live-start-retry
  set_ci SUCCESS
  local live_worker
  TEST_REJECT_FIRST_START=1 TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" start_live_worker pr
  [[ -f $TEST_LOG/start-rejected ]] || fail 'mock did not reject the first start write'
  count pi 1
  count launcher 1
  count pr-comments 1
  jq -e '.body | contains("実行中")' "$TEST_LOG/pr-comments.jsonl" >/dev/null
  finish_live_worker
  count launcher 1
  count pr-comments 1
  count review-writes 2
  assert_review_write 1 PATCH 1 "$head1" '判定: **指摘なし**'
}

test_live_status_overflows_pr_comments() {
  pr_candidate_fixture live-status-comment-pagination
  set_ci SUCCESS
  jq -cn 'range(1;101) | {id:.,body:"Pre-existing comment",user:{login:"yDog-1",type:"User"},
    created_at:"2026-01-02T00:00:00Z",updated_at:"2026-01-02T00:00:00Z"}' > "$TEST_LOG/pr-comments.jsonl"
  update_pr_node --slurpfile comments "$TEST_LOG/pr-comments.jsonl" '.comments.nodes = ($comments |
    map({id:("result-" + (.id | tostring)),body,createdAt:.created_at,lastEditedAt:null,
      isMinimized:false,author:{__typename:"User",login:.user.login}}))'
  local live_worker
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" start_live_worker pr
  count pr-comments 101
  jq -se '.[100].id == 101 and (.[100].body | contains("実行中"))' "$TEST_LOG/pr-comments.jsonl" >/dev/null
  finish_live_worker
  count pr-comments 101
  count review-writes 2
  assert_review_write 1 PATCH 101 "$head1" '判定: **指摘なし**'

  # A late owner command beyond the first page must still reach detection.
  update_pr_node '.comments.nodes += [{id:"late-command",body:"/agent re-review",createdAt:"2026-01-03T00:00:00Z",
    lastEditedAt:null,isMinimized:false,author:{__typename:"User",login:"yDog-1"}}]'
  jq '.comments |= {totalCount:(.nodes | length),pageInfo:{hasNextPage:true},nodes:.nodes[:100]}' \
    "$ISSUE_DEV_CONFIG/pr-node.json" > "$TEST_LOG/comment-pr-candidate.json"
  local rc=0
  TEST_INCOMPLETE_COMMENT_PAGES=1 TEST_QUEUE_ONLY=1 timeout 25 bash "$CONTROLLER" detect-pr "$TEST_REPO" \
    < "$TEST_LOG/comment-pr-candidate.json" || rc=$?
  assert_eq 2 "$rc" 'partial Conversation snapshot rejected'
  count hc 1
  TEST_QUEUE_ONLY=1 timeout 25 bash "$CONTROLLER" detect-pr "$TEST_REPO" < "$TEST_LOG/comment-pr-candidate.json"
  count hc 2
  count launcher 1
  count pi 1
  count review-writes 2
}

test_live_review_stop() {
  pr_candidate_fixture live-review-stop
  set_ci SUCCESS
  local live_worker
  TEST_REVIEW_RESULT="PR-STOP $head1 MANUAL-REQUIRED" start_live_worker pr
  finish_live_worker
  count pr-comments 1
  jq -se 'length == 2 and .[0].id == .[1].id and .[1].method == "PATCH"
    and (.[1].body | contains("`manual-required`") and contains("issue-dev:status:review"))' \
    "$TEST_LOG/review-writes.jsonl" >/dev/null
}

test_live_repair_revision_change() {
  pr_candidate_fixture live-repair-revision-change
  set_ci FAILURE
  local live_worker
  TEST_REVIEW_RESULT='SECRET_TOKEN=example-private /home/hidden/internal-host' start_live_worker pr
  jq -se 'length == 1 and (.[0].body | contains("自動修正: 実行中"))' "$TEST_LOG/pr-comments.jsonl" >/dev/null
  publish_head "$head2"
  update_pr_node --arg head "$head2" '.headRefOid = $head | .commits.nodes[0].commit.oid = $head'
  finish_live_worker
  count pr-comments 1
  jq -se --arg old "$head1" 'length == 2 and .[0].id == .[1].id and .[1].method == "PATCH"
    and (.[1].body | contains("対象変更") and (contains($old) | not))
    and all(.[].body; (test("SECRET_TOKEN|example-private|/home/hidden|internal-host") | not))' \
    "$TEST_LOG/review-writes.jsonl" >/dev/null
}

test_live_review_unmanaged() {
  pr_candidate_fixture live-review-unmanaged
  set_ci SUCCESS
  update_pr_node '.labels.nodes = [{name:"agent:review"}] | .closingIssuesReferences.nodes = []'
  local live_worker receipt="$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR/review-start"
  TEST_REVIEW_RESULT="REVIEW-RESULT $head1 NO-FINDINGS" start_live_worker pr
  cp -- "$ISSUE_DEV_CONFIG/pr-node.json" "$TEST_LOG/managed-pr.json"
  update_pr_node '.labels.nodes = []'
  reconcile_ok
  detect_pr
  count pi 1
  count review-writes 1

  : > "$TEST_LOG/pi-release"
  wait "$live_worker" || fail 'live worker failed'
  [[ -f $receipt ]] || fail 'missing review start receipt'
  cp -- "$receipt" "$TEST_LOG/saved-start"
  # Don't PATCH based on the stale offboarding snapshot if the label is
  # restored while listing comments.
  cp -- "$TEST_LOG/managed-pr.json" "$TEST_LOG/pr-during-comment-list.json"
  if reconcile_issues; then fail 'expected revalidation to defer the PATCH'; fi
  count review-writes 1
  [[ -f $receipt ]] || fail 'receipt lost before revalidation succeeded'

  update_pr_node '.labels.nodes = []'
  jq -c '.id = 2 | .user.login = "outsider"' "$TEST_LOG/pr-comments.jsonl" > "$TEST_LOG/foreign-comment"
  cat "$TEST_LOG/foreign-comment" >> "$TEST_LOG/pr-comments.jsonl"
  reconcile_ok
  reconcile_ok
  detect_pr
  count pi 1
  count launcher 1
  count pr-comments 2
  jq -se 'length == 2 and .[0].id == .[1].id and .[1].method == "PATCH"
    and (.[1].body | contains("管理対象外になったため追跡終了") and contains("issue-dev:status:review"))' \
    "$TEST_LOG/review-writes.jsonl" >/dev/null
  [[ ! -e $receipt ]] || fail 'retired receipt remained'

  # If an earlier write never landed (or the owner deleted the comment), a
  # receipt and a copied marker by another user still cannot create a comment.
  cp -- "$TEST_LOG/saved-start" "$receipt"
  cp -- "$TEST_LOG/foreign-comment" "$TEST_LOG/pr-comments.jsonl"
  reconcile_ok
  count review-writes 2
  [[ ! -e $receipt ]] || fail 'receipt remained without an owned comment'
}

test_closed_initial_pr_preserves_unsettled_receipts() {
  fixture closed-initial-pr-preserves-unsettled-receipts
  local job record pr_job task
  job=$(issue_job)
  record=$job/$(event_digest initial).event
  pr_job=$ISSUE_DEV_STATE/jobs/$TEST_REPO/pr-$TEST_PR
  mkdir -p "$job" "$pr_job"
  printf '%s\n' '1 done' > "$record"
  printf '%s\n' '{"owned":true,"open":false,"eligible":false,"hasPR":false,"stateReason":"COMPLETED","implementation":"closed"}' > "$ISSUE_DEV_CONFIG/issue.json"
  pr_snapshot_file "$head1" false false false CLOSED
  printf '%064d 1 %064d\n' 1 2 > "$TEST_LOG/unsettled-receipt"
  for task in review repair; do cp -- "$TEST_LOG/unsettled-receipt" "$pr_job/$task-start"; done
  reconcile_ok
  reconcile_ok
  assert_eq '1 done' "$(<"$record")" 'closed implementation kept its original journal'
  for task in review repair; do
    cmp -s "$TEST_LOG/unsettled-receipt" "$pr_job/$task-start" || fail "unsettled $task receipt was not preserved"
  done
  count pi 0
  count review-writes 0
}

test_status_without_exec() {
  pr_candidate_fixture status-without-exec
  export TEST_LIVE_STATUS=1
  set_ci SUCCESS
  TEST_QUEUE_ONLY=1 detect_pr
  count pr-comments 0
  # An executable path is not proof the kernel can exec Pi.
  local original="$scratch/bin/pi"
  mv -- "$original" "$original.saved"
  printf '#!/nonexistent/issue-dev-test-interpreter\n' > "$original"
  chmod +x "$original"
  local status=0 n
  for n in 1 2 3; do
    status=0
    detect_pr || status=$?
    [[ $status == 127 ]] || fail "expected Pi exec failure, got $status"
    count pr-comments 0
  done
  mv -- "$original.saved" "$original"
  detect_pr
  detect_pr
  count pi 0
  count launcher 3
  count pr-comments 1
  jq -se 'length == 1 and (.[0].body | contains("Pi未起動") and contains("`attempt-limit`")
    and contains("試行回数: 3") and (contains("実行中") | not))' "$TEST_LOG/pr-comments.jsonl" >/dev/null
}

# Preserve errexit inside each scenario while still reporting independent failures.
set +e
failed=0
for test in test_live_issue_status test_live_review_status test_live_start_retries_notification_only \
  test_live_status_overflows_pr_comments test_live_review_stop test_live_repair_revision_change \
  test_live_review_unmanaged test_closed_initial_pr_preserves_unsettled_receipts test_status_without_exec \
  test_issue_gates test_abandoned_dependency_repository_identity test_issue_dependencies test_issue_repeat_and_lock test_issue_no_pr_requires_retry \
  test_issue_pr_confirmed_while_open test_issue_unverified_pr_requires_retry \
  test_issue_retry_comment_api_failures test_issue_comment_retry_through_pr_review test_pr_ci_and_review \
  test_pr_discovery_and_stale_worker test_repair_with_stale_pr_base test_repair_ref_moved_before_fetch \
  test_repair_fetch_failure_is_logged test_repair_handoff_checks_live_base test_pr_discovery_rejects_invalid_nodes \
  test_review_result_without_findings test_review_result_withheld \
  test_review_result_retries_without_pi test_review_result_retry_skips_stale_result \
  test_ordinary_review_ignores_identified_rehearsal_failure test_evidence_review_retries_confirmed_prelaunch_failure test_review_result_skips_failed_or_unknown test_review_result_revalidates_target \
  test_merge_disabled test_revision_race test_dirty_completion test_merge_final_nonempty_line \
  test_merge_reconciles_without_pi test_pause_during_merge test_outstanding_repair_blocks_merge \
  test_reap_unseen_merge test_repair_same_account_closure_no_progress test_repair_completion_and_no_progress test_repair_cancellation_during_outcome_lookup test_repair_verified_ci_progress test_repair_queued_worker_replay test_repair_blocked_head_rerun_is_not_progress test_repair_hosted_runner_cancellation \
  test_repair_legacy_recovery test_repair_legacy_notice_patch_retry test_repair_legacy_issue_closes_during_checkout \
  test_abnormal_exit test_retry_limit \
  test_pr_stop_review_reconciliation test_pr_stop_prepare test_pr_stop_result_staging test_pr_stop_manual_and_stale; do
  (set -e; "$test")
  if (($? == 0)); then
    printf 'PASS: %s\n' "$test"
  else
    failed=1
  fi
done
exit "$failed"
