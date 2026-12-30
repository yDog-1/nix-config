# The marker is scoped to the GitHub item by the comments endpoint, not to an
# attempt, event fingerprint, or revision. Only account-owned comments qualify.
status_marker() { printf '<!-- issue-dev:status:%s -->' "$1"; }

status_comment() {
  jq -c --arg marker "$(status_marker "$1")" --arg legacy "${2:-}" '
    map(select(.user.type == "User" and (.user.login | ascii_downcase) == "ydog-1"))
    | def marked($m): map(select(.body | split("\n") | last == $m)) | min_by(.id);
      marked($marker) // (if $legacy != "" then marked($legacy) else null end)
      // (if $marker == "<!-- issue-dev:status:initial -->" then
          map(select(.body | split("\n") | last | test("^<!-- issue-dev:blocked:[a-f0-9]{32} -->$"))) | max_by(.id)
        else null end)
  ' <<< "$3"
}

status_write() {
  local existing=$1 body=$2 id
  [[ -f $state/enabled ]] || return 1
  if [[ $existing == null ]]; then
    post_issue_comment "$number" "$body"
  elif ! jq -e --arg body "$body" '.body == $body' <<< "$existing" >/dev/null; then
    id=$(jq -er '.id | tostring | select(test("^[1-9][0-9]*$"))' <<< "$existing") || return
    update_issue_comment "$id" "$body"
  fi
}

publish_task_status() {
  local task=$1 body=$2 mode=${4:-create} existing comments fresh
  comments=$(issue_comments "$number") || return
  existing=$(status_comment "$task" "$3" "$comments") || return
  [[ $existing != null || $mode == create ]] || return 0
  if [[ $mode == running-only ]]; then
    # Offboarding can only replace an existing, account-owned live status.
    jq -e '.body | split("\n") | first | IN("**自動修正: 実行中**", "**自動レビュー: 実行中**")' \
      <<< "$existing" >/dev/null || return 0
  fi
  body+=$'\n\n'"$(status_marker "$task")"
  jq -e --arg body "$body" '.body == $body' <<< "$existing" >/dev/null && return 0
  # Revalidate after listing; a result for a previous revision must not be posted.
  if [[ $task != initial ]]; then
    [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
    fresh=$(pr_snapshot "$number") || return
    [[ $fresh == "$snap" ]] || return 1
  elif [[ ${5:-} == running || ${5:-} == retry-running || ${5:-} == initial-wait ]]; then
    if [[ ${5:-} == initial-wait ]]; then
      [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
    fi
    fresh=$(issue_snapshot "$number") && issue_needs_pr "$fresh" || return 1
  fi
  if [[ ${5:-} == retry-running ]]; then
    # Revalidation can take time. Don't resend once Pi has closed the pipe.
    start_pipe_open 0.01 || return 0
  fi
  status_write "$existing" "$body"
}

# Only Bash's read timeout (status > 128) indicates that the pipe is still
# open with no further data. EOF means the launcher has exited.
start_pipe_open() {
  local rc=0
  read -r -t "$1" _ || rc=$?
  ((rc > 128))
}

# This observer runs alongside Pi. The pipe is written only after successful
# exec, and is independent of Pi output. Keep a receipt for crash recovery even
# when GitHub is unavailable. The outer worker serializes terminal writes with
# this one through the output pipe. Retaining the worker locks also prevents
# crash recovery from overtaking an in-flight start notification.
observe_pi_start() (
  local ack
  read -r ack && [[ $ack == started ]] || return 0
  local pr_job=$job file label task body started_at revision=-
  if [[ $kind == issue ]]; then
    task=initial label=初回実装
  else
    # Leave the attempt in prepare until exec actually succeeds. The observer
    # completes before the worker processes Pi's exit, so it cannot overwrite
    # a terminal journal entry.
    record_result started pi "$head" || log "$repo PR #$number: Pi start phase not recorded"
    pr_job=$state/jobs/$repo/pr-$number
    if [[ $role == pr ]]; then task=review label=レビュー; else task=repair label=修正; fi
    revision=$(status_revision "$snap") || return
  fi
  file=$pr_job/$task-start
  write_pr_stop "$file" "$event $attempts $revision" || return
  started_at=$(date -u +'%Y-%m-%dT%H:%M:%SZ') || return
  body="**自動$label: 実行中**"$'\n\n'"起動確認 (UTC): $started_at"$'\n\n'"試行回数: $attempts"
  if [[ $kind == pr ]]; then body+=$'\n\n'"対象コミット: \`$head\`"; fi
  # A stalled API request cannot stall Pi or indefinitely hold the worker open.
  gh() { timeout --kill-after=2s 10s gh "$@" 2>/dev/null; }
  # Adopt any currently tracked pre-upgrade stop rather than posting a duplicate.
  local legacy='' key
  if [[ $task == review ]]; then legacy="<!-- issue-dev:review-result:$head -->"; fi
  if [[ -f $pr_job/$task-stop ]]; then
    read -r key _ < "$pr_job/$task-stop"
    if [[ $key =~ ^[a-f0-9]{64}$ ]]; then legacy="<!-- issue-dev:pr-stop:$key -->"; fi
  fi
  local delivery=running delay=2
  until publish_task_status "$task" "$body" "$legacy" create "$delivery"; do
    log "$repo $kind #$number: start notification unconfirmed"
    # Re-read the marker on every retry, including after a lost response.
    # This timer runs only after a delivery failure and wakes early on EOF.
    start_pipe_open "$delay" && [[ -f $state/enabled ]] || return 0
    delivery=retry-running delay=15
  done
)

status_revision() {
  local revision
  revision=$(jq -ec '[.head, .base, .baseOid, .headRef, .issue]' <<< "$1") || return
  digest "$revision"
}

reconcile_pr_status() {
  local task=$1 label file event started_count revision extra current record count result recorded_head body state_name head
  file=$pr_job/$task-start
  [[ -f $file ]] || return 0
  read -r event started_count revision extra < "$file" || return
  [[ $event =~ ^[a-f0-9]{64}$ && $started_count =~ ^[1-9]$ && $started_count -le $attempt_limit &&
     $revision =~ ^[a-f0-9]{64}$ && -z $extra ]] || return 1
  local initial_ref initial_key
  if initial_ref=$(jq -er 'select(.state == "CLOSED") | .headRef | capture("^issue-dev/issue-(?<issue>[1-9][0-9]{0,9})$").issue' <<< "$snap"); then
    initial_key=$(digest initial) || return 1
    # Closing a PR does not settle an execution receipt for its initial reservation.
    if [[ -e $state/jobs/$repo/issue-$initial_ref/$initial_key.event ]]; then return 0; fi
  fi
  if [[ $task == repair ]]; then label=修正; else label=レビュー; fi
  if jq -e '.trusted == false' <<< "$snap" >/dev/null; then
    # The receipt ties this to a previously managed repository/PR. Do not
    # upload a result, a stop reason, or even a new comment for this PR.
    publish_task_status "$task" "**自動$label: 管理対象外になったため追跡終了**" '' running-only || return
    rm -f -- "$file"
    return
  fi
  current=$(status_revision "$snap") || return
  state_name=$(jq -r '.state' <<< "$snap") || return
  head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$snap") || return
  if [[ $revision != "$current" || $state_name != OPEN ]]; then
    body="**自動$label: 対象変更またはPR終了を確認**"
    publish_task_status "$task" "$body" '' existing || return
  else
    # A verified stop or a staged review result takes precedence over the
    # generic outcome. Delivery of either follows its own existing journal.
    [[ ! -f $pr_job/$task-stop ]] || return 0
    if [[ $task == review ]]; then
      [[ ! -f $pr_job/review-result.pending ]] || return 0
      record=$pr_job/$event.event
    else
      local issue
      issue=$(jq -r '.issue // empty' <<< "$snap") || return
      valid_number "$issue" || return 0
      record=$state/jobs/$repo/issue-$issue/repair-$number-$event.event
    fi
    [[ -f $record ]] || return 1
    read -r count result _ recorded_head _ < "$record" || return
    [[ $count =~ ^[1-9]$ && $count -le $attempt_limit && $recorded_head == "$head" ]] || return 1
    # A later attempt may have failed in preparation, before there was a new
    # receipt. Do not describe that attempt as having executed Pi.
    case $result in
      done) body="**自動$label: 完了**" ;;
      started) body="**自動$label: 停止（実行終了、結果未確認）**"; count=$started_count ;;
      blocked) body=$(pr_stop_message "$task" "$head" pi manual-required "$count" active) || return ;;
      *) return 1 ;;
    esac
    if [[ $result != blocked ]]; then
      body+=$'\n\n'"試行回数: $count"$'\n\n'"対象コミット: \`$head\`"
    fi
    publish_task_status "$task" "$body" '' || return
  fi
  rm -f -- "$file"
}

# A closed PR is absent from the normal open-PR scan. Reconcile any unsettled
# execution receipts there as well, using the same lock as the PR worker.
reconcile_pr_receipts() {
  local pr_job number snap='' failed=0
  for pr_job in "$state/jobs/$repo/pr-"*; do
    [[ -f $pr_job/repair-start || -f $pr_job/review-start ]] || continue
    number=${pr_job##*/pr-}
    valid_number "$number" || continue
    if ! reconcile_pr_stops; then failed=1; fi
  done
  return "$failed"
}
