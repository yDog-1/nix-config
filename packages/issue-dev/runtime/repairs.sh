# Sourced by the controller. Call with a trusted, open PR snapshot.
repair_owner_retry() (
  local head=$1 snapshot=$2 comments notice graphql
  graphql=$(jq -ec '.repairOwnerComments | select(type == "array" and any(.[]; .eligible))' <<< "$snapshot") || return 1
  gh() { timeout --kill-after=1s 10s gh "$@"; }
  [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
  comments=$(issue_comments "$number") || return 1
  notice=$(status_comment repair '' "$comments") || return 1
  jq -ec --arg head "$head" --argjson notice "$notice" --argjson graphql "$graphql" '
    select($notice != null and ($notice.body | contains("`/agent retry-repair <HEAD>`")))
    | map(select(.user.type == "User" and (.user.login | ascii_downcase) == "ydog-1"
        and .created_at == .updated_at and .created_at > $notice.updated_at)
        | (.body | split("\n") | first | sub("\r$"; "")
            | capture("\\A/agent retry-repair (?<head>[a-f0-9]{40})\\z").head) as $target
        | {id, node_id, created_at, head: $target}
        | . as $rest
        | select(all($graphql[]; .id != $rest.node_id or .eligible != false or .head != $rest.head
            or .createdAt != $rest.created_at)))
    # REST cannot see minimization. The remaining eligible rows must agree in both APIs.
    | select((map([.node_id, .head, .created_at]) | sort) ==
        ([$graphql[] | select(.eligible and .createdAt > $notice.updated_at) | [.id, .head, .createdAt]] | sort))
    | max_by([.created_at, .id])
    | select(.head == $head and (.id | tostring | test("^[1-9][0-9]*$")))
    | {id, node: .node_id, notice: [$notice.id, $notice.updated_at]}' <<< "$comments"
)

repair_plan() {
  local signal=$1 issue=$2 key='' path authorization owner head retry
  if [[ -n $signal ]]; then key=$(digest "pr:$number:repair:$signal") || return; fi
  path=$state/jobs/$repo/issue-$issue
  local -a policy=(python3 "$runtime_dir/repair-policy.py" "$path" "$number" "$key")
  local timeout=${ISSUE_DEV_TIMEOUT-60m}
  retry=$("${policy[@]}" 0 "$timeout" <<< "$snap") || return
  if [[ -n $signal && $(jq -r '.reason' <<< "$retry") == repair-limit ]] &&
    jq -e '.issueState == "OPEN"' <<< "$snap" >/dev/null; then
    head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$snap") || return
    if authorization=$(repair_owner_retry "$head" "$snap"); then
      owner=$(jq -er '.id' <<< "$authorization") || return
      retry=$("${policy[@]}" "$owner" "$timeout" <<< "$snap") || return
      retry=$(jq -c --argjson authorization "$authorization" '
        if .reservation.ownerRetry == $authorization.id then .ownerAuthorization = $authorization else . end' <<< "$retry") || return
    fi
  fi
  printf '%s\n' "$retry"
}

reserve_repair() {
  local signal=$1 preflight_failed=$2 plan fresh admission owner
  [[ -f $state/enabled ]] || return 1
  plan=$(repair_plan "$signal" "$id") || return 1
  admission=$(jq -ec --arg event "$event" --argjson owner "${repair_owner:-null}" \
    --argjson attempt "$((attempts + 1))" --argjson index "$repair_generation" '
    select(.reason == "admit" and .reservation.event == $event and .reservation.attempt == $attempt
      and .reservation.index == $index and .ownerAuthorization == $owner)' <<< "$plan") || return 2
  fresh=$(pr_snapshot "$number") || return 1
  [[ $fresh == "$snap" ]] || return 2
  # Bracket the post-checkout PR snapshot with REST command and notice reads.
  # GitHub cannot make these reads atomic with the eventual local exec.
  if [[ -n $repair_owner ]]; then
    owner=$(repair_owner_retry "$head" "$fresh") || return 2
    [[ $owner == "$repair_owner" ]] || return 2
  fi
  [[ -f $state/enabled ]] || return 2
  repair_timeout=$(jq -er '.timeout' <<< "$admission") || return 1
  repair_reserved_at=$(jq -er '.reservation.at' <<< "$admission") || return 1
  if [[ -n $repair_owner && $preflight_failed == 0 ]]; then
    remaining_repair_time >/dev/null || return 2
  fi
  # A failed checkout spends an attempt but must not authorize a later launch.
  jq -ec --argjson failed "$preflight_failed" '
    .reservation | if $failed == 1 then .ownerRetry = null else . end' <<< "$admission" |
    python3 "$runtime_dir/repair-policy.py" reserve "$job" "$number"
}

queue_repair_worker() (
  local pr_job=$state/jobs/$repo/pr-$number queued='' at='' extra now
  mkdir -p -- "$pr_job" || return
  exec 7>"$pr_job/repair-queue.lock"
  flock -n 7 || return 0
  flock -n "$job/lock" true || return 0
  now=$(date +%s) || return
  if [[ -f $pr_job/repair-queued ]]; then
    read -r queued at extra < "$pr_job/repair-queued" || return
    [[ $queued =~ ^[a-f0-9]{64}$ && $at =~ ^[1-9][0-9]{0,10}$ && -z $extra ]] || return 1
    # Allow another handoff if a launcher was lost. The worker must still
    # match the dispatch generation before spending a repair attempt.
    if [[ $queued == "$dispatch" ]] && ((now - at < 300)); then return 0; fi
  fi
  [[ -f $state/enabled ]] || return 0
  write_pr_stop "$pr_job/repair-queued" "$dispatch $now" || return
  exec 7>&-
  launch_worker
)

remaining_repair_time() {
  local now elapsed
  now=$(date +%s) || return
  elapsed=$((now - repair_reserved_at))
  ((elapsed >= 0 && elapsed < repair_timeout)) || return 1
  printf '%ss\n' "$((repair_timeout - elapsed))"
}

record_repair_exit() {
  # A timeout, signal, missing acknowledgement, or failed exec is not a
  # confirmed repair exit. Leave its start unresolved so it cannot replay.
  local phase
  ((pi_rc < 124)) || return 0
  read -r _ _ phase _ < "$record" || return
  if [[ $phase == pi ]]; then record_result started exited "$head" || return; fi
}
