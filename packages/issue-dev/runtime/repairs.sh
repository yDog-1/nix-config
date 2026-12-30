# Sourced by the controller. Call with a trusted, open PR snapshot.
repair_owner_retry() (
  local head=$1 comments notice owner
  gh() { timeout --kill-after=1s 10s gh "$@"; }
  comments=$(issue_comments "$number") || return 1
  notice=$(status_comment repair '' "$comments") || return 1
  owner=$(jq -er --arg head "$head" --argjson notice "$notice" '
    select($notice != null and ($notice.body | contains("`/agent retry-repair <HEAD>`")))
    | map(select(.user.type == "User" and (.user.login | ascii_downcase) == "ydog-1"
        and .created_at == .updated_at and .created_at > $notice.updated_at
        and (.body | split("\n") | first | sub("\r$"; "")) == "/agent retry-repair \($head)"))
    | min_by(.id) | .id // empty' <<< "$comments") || return
  [[ $owner =~ ^[1-9][0-9]*$ && $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
  printf '%s\n' "$owner"
)

repair_plan() {
  local signal=$1 issue=$2 key='' path owner head retry
  if [[ -n $signal ]]; then key=$(digest "pr:$number:repair:$signal") || return; fi
  path=$state/jobs/$repo/issue-$issue
  local -a policy=(python3 "$runtime_dir/repair-policy.py" "$path" "$number" "$key")
  local timeout=${ISSUE_DEV_TIMEOUT-60m}
  retry=$("${policy[@]}" 0 "$timeout" <<< "$snap") || return
  if [[ -n $signal && $(jq -r '.reason' <<< "$retry") == repair-limit ]] &&
    jq -e '.issueState == "OPEN"' <<< "$snap" >/dev/null; then
    head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$snap") || return
    if owner=$(repair_owner_retry "$head"); then
      retry=$("${policy[@]}" "$owner" "$timeout" <<< "$snap") || return
    fi
  fi
  printf '%s\n' "$retry"
}

reserve_repair() {
  local signal=$1 plan fresh
  [[ -f $state/enabled ]] || return 1
  plan=$(repair_plan "$signal" "$id") || return 1
  fresh=$(pr_snapshot "$number") || return 1
  [[ $fresh == "$snap" && -f $state/enabled ]] || return 2
  repair_timeout=$(jq -er 'select(.reason == "admit") | .timeout' <<< "$plan") || return 1
  repair_reserved_at=$(jq -er '.reservation.at' <<< "$plan") || return 1
  jq -ec --arg event "$event" --argjson attempt "$((attempts + 1))" '
    .reservation | select(.event == $event and .attempt == $attempt)' <<< "$plan" |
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
