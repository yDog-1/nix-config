#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
runtime_dir=${SNAPSHOT_CONFIG:-$root/packages/issue-dev/runtime}
repo=yDog-1/widget
source "$runtime_dir/github.sh"

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
export FIXTURE_DIR=$scratch PATH="$scratch:$PATH"
printf '#!%s\n' "$BASH" > "$scratch/gh"
cat >> "$scratch/gh" <<'MOCK'
set -euo pipefail
[[ $1 == api ]] || exit 2
case $2 in
  graphql)
    case " $* " in
      *'/pr.graphql '*) query=pr ;;
      *'/pr-comments.graphql '*) query=pages ;;
      *'/issue.graphql '*) query=issue ;;
      *) exit 2 ;;
    esac ;;
  --method) query=$3 ;;
  *) exit 2 ;;
esac
printf '%s\n' "$query" >> "$FIXTURE_DIR/calls"
n=$(wc -l < "$FIXTURE_DIR/calls")
stem=$FIXTURE_DIR/$n
printf 'private diagnostic\n' >&2
[[ ! -f $stem.out ]] || cat -- "$stem.out"
[[ ! -f $stem.hang ]] || exec sleep 60
exit "$(<"$stem.rc")"
MOCK
chmod +x "$scratch/gh"

# Record requested backoff without sleeping. The external mock still runs under
# the real timeout, including in the hanging-request fixture.
sleep() { printf '%s\n' "$1" >> "$scratch/waits"; }

close_pr=$(jq -cn --arg h "$(printf 'a%.0s' {1..40})" --arg b "$(printf 'b%.0s' {1..40})" '
  {data:{repository:{pullRequest:{
    number:87,state:"CLOSED",isDraft:false,headRefOid:$h,baseRefOid:$b,baseRefName:"main",headRefName:"topic",
    repository:{nameWithOwner:"yDog-1/widget",defaultBranchRef:{name:"main",target:{oid:$b}}},
    author:{__typename:"User",login:"someone"}
  }}}}')

fail() { printf 'FAIL [%s]: %s\n' "$scenario" "$*" >&2; exit 1; }
setup() {
  scenario=$1
  rm -f -- "$scratch/"{calls,waits,err} "$scratch/"{1,2,3}.{out,rc,hang}
}
reply() {
  printf '%s\n' "$2" > "$scratch/$1.rc"
  printf '%s\n' "$3" > "$scratch/$1.out"
}
http() { printf 'HTTP/2.0 %s\n%s\r\n%s' "$1" "$2" "$3"; }
assert_calls() {
  [[ $(<"$scratch/calls") == "$1" ]] || fail "expected calls [$1], got [$(<"$scratch/calls")]"
  [[ ! -s $scratch/err ]] || fail 'stderr was not suppressed'
}
assert_success() {
  local output
  output=$(pr_snapshot 87 2> "$scratch/err") || fail 'snapshot unavailable'
  jq -e '.number == 87 and .state == "CLOSED" and .trusted == false' <<< "$output" > /dev/null ||
    fail 'did not return the normalized successful snapshot'
}
assert_unavailable() {
  local output
  if output=$("$@" 2> "$scratch/err"); then fail 'unexpected success'; fi
  [[ -z $output ]] || fail 'returned an incomplete or invalid response'
}

setup 'explicit service failure recovers with server backoff'
reply 1 1 "$(http '503 Service Unavailable' $'Retry-After: 2\r\n' '{"message":"busy"}')"
reply 2 0 "$(http '200 OK' $'Content-Type: application/json\r\n' "$close_pr")"
assert_success
assert_calls $'pr\npr'
[[ $(<"$scratch/waits") == 2 ]] || fail 'did not honor Retry-After'

for response in \
  "$(http '403 Forbidden' '' '{}')" \
  "$(http '503 Service Unavailable' $'Retry-After: 300\r\n' '{}')" \
  "$(http '503 Service Unavailable' $'Retry-After: Wed, 30 Dec 2026 00:00:00 GMT\r\n' '{}')" \
  "$(http '503 Service Unavailable' $'Retry-After: 0\r\nRetry-After: 1\r\n' '{}')" \
  "$(http '503 Service Unavailable' $'X-RateLimit-Remaining: 0\r\n' '{}')" \
  "$(http '429 Too Many Requests' '' '{}')" \
  '{"errors":[{"message":"Unavailable (HTTP 503)"}]}'; do
  setup 'defer unknown, unauthorized or rate-limited reads'
  reply 1 1 "$response"
  reply 2 0 "$close_pr"
  assert_unavailable pr_snapshot 87
  assert_calls pr
  [[ ! -e $scratch/waits ]] || fail 'unexpected backoff'
done

setup 'short explicit rate-limit delay is honored'
reply 1 1 "$(http '429 Too Many Requests' $'rEtRy-AfTeR: 1\r\nX-RateLimit-Remaining: 100\r\n' '{}')"
reply 2 0 "$close_pr"
assert_success
assert_calls $'pr\npr'
[[ $(<"$scratch/waits") == 1 ]] || fail 'did not honor the rate-limit delay'

setup 'one retry, body from failed attempts discarded'
reply 1 1 "$(http '502 Bad Gateway' '' "$close_pr")"
reply 2 1 "$(http '504 Gateway Timeout' '' "$close_pr")"
reply 3 0 "$close_pr"
assert_unavailable pr_snapshot 87
assert_calls $'pr\npr'
[[ $(<"$scratch/waits") == 1 ]] || fail 'expected one default backoff'

setup 'legacy body-only success fixture'
reply 1 0 "$close_pr"
assert_success
assert_calls pr

setup 'successful HTTP response with a GraphQL error is not retried'
reply 1 0 "$(http '200 OK' '' '{"errors":[{"message":"try again"}]}')"
assert_unavailable pr_snapshot 87
assert_calls pr

setup 'red CI is snapshot data, not a read failure'
red_pr=$(jq -c '
  def conn($nodes): {nodes:$nodes,totalCount:($nodes|length),pageInfo:{hasNextPage:false}};
  .data.repository.pullRequest |= (. + {
    state:"OPEN",author:{__typename:"User",login:"yDog-1"},headRepository:{nameWithOwner:"yDog-1/widget"},
    labels:conn([{name:"agent:review"}]),closingIssuesReferences:conn([]),comments:conn([]),reviewThreads:conn([]),
    mergeable:"MERGEABLE",mergeStateStatus:"UNSTABLE",reviewDecision:null,
    commits:{nodes:[{commit:{oid:.headRefOid,committedDate:"2026-01-01T00:00:00Z",statusCheckRollup:{
      state:"FAILURE",contexts:conn([{__typename:"CheckRun",name:"build",status:"COMPLETED",conclusion:"FAILURE"}])
    }}}]}
  })' <<< "$close_pr")
reply 1 0 "$(http '200 OK' '' "$red_pr")"
output=$(pr_snapshot 87 2> "$scratch/err") || fail 'red CI made the snapshot unavailable'
jq -e '.trusted and .state == "OPEN" and (.repair | type == "string") and .review == null' <<< "$output" >/dev/null ||
  fail 'normal red CI signal was not preserved'
assert_calls pr

setup 'timeout discards even a valid partial body and does not retry'
reply 1 1 "$(http '503 Service Unavailable' '' "$close_pr")"
touch "$scratch/1.hang"
rc=0
output=$(pr_snapshot 87 2> "$scratch/err") || rc=$?
[[ $rc == 124 && -z $output ]] || fail "expected timeout with no snapshot, got $rc"
assert_calls pr

setup 'partial Conversation is not used or retried'
reply 1 0 "$(jq -c '.data.repository.pullRequest.comments.pageInfo.hasNextPage = true' <<< "$close_pr")"
reply 2 1 '[{"data":{}}]'
assert_unavailable pr_snapshot 87
assert_calls $'pr\npages'

setup 'Issue snapshots remain single-shot'
reply 1 1 "$(http '503 Service Unavailable' '' '{}')"
assert_unavailable issue_snapshot 87
assert_calls issue
setup 'comment mutations remain single-shot'
reply 1 1 "$(http '503 Service Unavailable' '' '{}')"
reply 2 1 "$(http '503 Service Unavailable' '' '{}')"
assert_unavailable post_issue_comment 87 example
assert_unavailable update_issue_comment 42 example
assert_calls $'POST\nPATCH'

printf 'issue-dev PR read retries passed\n'
