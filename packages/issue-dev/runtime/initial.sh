# Initial implementation only. Review/repair/merge never take this lock.
lock_initial_repo() {
  mkdir -p "$state/jobs/$repo" || return 2
  exec 6>"$state/jobs/$repo/initial.lock" || return 2
  flock -n 6
}

# Check under the repository lock and, for an existing job, its stable lock.
initial_slot_item() {
  local candidate=$1 item=$2 file=$3 explicit=$4 status count reason nonce fresh retry_closed retry_kind extra rc=0
  initial_abandonment "$item" || rc=$?
  case $rc in
    0) [[ $item != "$candidate" ]]; return ;;
    1) ;;
    *) return 2 ;;
  esac
  if [[ -e $file || -L $file ]]; then
    [[ -f $file ]] || return 2
    read -r count status reason nonce _ _ _ retry_closed retry_kind extra < "$file" || return 2
    [[ $count =~ ^[0-9]$ && $count -le $attempt_limit && -z $extra ]] && validate_initial_context || return 2
    case $status in
      complete) return 0 ;;
      started|done|blocked) [[ $item != "$candidate" ]] || return 0 ;;
      *) return 2 ;;
    esac
    # Keep the original exception for explicit retries of legacy journals.
    if [[ $explicit == true && $status == blocked && $retry_closed == - && $retry_kind == ordinary &&
      ( $reason == no-associated-pr || $reason == pr-closed ) && $nonce =~ ^[a-f0-9]{32}$ &&
      ! -e ${file%/*}/initial-start && ! -L ${file%/*}/initial-start ]]; then
      fresh=$(issue_snapshot "$item") || return 2
      if jq -e '.owned == true and .hasPR == false and (.implementation | IN("none", "closed"))' <<< "$fresh" >/dev/null; then
        return 0
      fi
    fi
    log "$repo: initial implementation reserved by Issue #$item"
  elif [[ -d $state/sessions/$repo/issue-$item || -e ${file%/*}/initial-start || -L ${file%/*}/initial-start ]]; then
    fresh=$(issue_snapshot "$item") || return 2
    if jq -e '.owned == true and .implementation == "complete"' <<< "$fresh" >/dev/null; then
      return 0
    fi
    log "$repo Issue #$item: unsettled session or start receipt without initial journal"
  else
    return 0
  fi
  initial_blocker=$item
  return 1
}

initial_slot() {
  local candidate=$1 dir item key file retry_closed retry_kind explicit=false
  initial_blocker=''
  key=$(digest initial) || return 2
  initial_retry_baseline "$state/jobs/$repo/issue-$candidate/$key.event" || return 2
  if [[ ${3:-} == explicit-retry || $retry_kind == explicit ]]; then explicit=true; fi
  for dir in "$state/jobs/$repo/issue-"* "$state/sessions/$repo/issue-"*; do
    [[ -d $dir ]] || continue
    item=${dir##*/issue-}
    valid_number "$item" || return 2
    file=$state/jobs/$repo/issue-$item/$key.event
    if [[ -d ${file%/*} && $dir == "$state/sessions/"* ]]; then continue; fi
    if [[ -d ${file%/*} && $item != "${2:-}" && $item != "${4:-}" ]]; then
      {
        flock -n 5 || return 1
        initial_slot_item "$candidate" "$item" "$file" "$explicit" || return "$?"
      } 5>>"${file%/*}/lock" || return 2
    else
      initial_slot_item "$candidate" "$item" "$file" "$explicit" || return "$?"
    fi
  done
  return 0
}

initial_pr_inventory() {
  local prs
  prs=$(_issue_dev_snapshot initial-prs '') || { log "$repo: Open PR inventory unavailable or incomplete"; return 2; }
  if jq -e 'length > 0' <<< "$prs" >/dev/null; then
    log "$repo: waiting for implementation PR(s) $(jq -r 'join(", ")' <<< "$prs")"
    return 1
  fi
}

initial_authorized() {
  local fresh=$1 grant
  if [[ -z ${parent:-} ]]; then
    jq -e '.eligible == true' <<< "$fresh" >/dev/null
  else
    [[ $parent != "$number" ]] || return 1
    jq -e '.owned == true and .open == true and .leaf == true' <<< "$fresh" >/dev/null || return 1
    grant=$(_issue_dev_snapshot autopilot-parent "$parent") || return 2
    jq -e --argjson fresh "$fresh" --argjson child "$number" --argjson parent "$parent" '
      $fresh.parent == {id: .id, number: $parent} and any(.children[]; .number == $child and .id == $fresh.issueId)
    ' <<< "$grant" >/dev/null
  fi
}

launch_worker() {
  local name args=()
  if [[ $kind == issue && -n ${parent:-} ]]; then args=("$parent"); fi
  name=$(digest "$repo/$role#$id") || return
  repo_dir || return
  hc run --bg --rm --no-parent --no-notify --name "id-${name:0:24}" --cwd "$clone" \
    --label "herdr.space=$repo" --label "herdr.tab=$repo/$role#$id" --label 'issue-dev.managed=true' \
    -- "$launcher" run "$kind" "$repo" "$number" "$role" "$id" "$dispatch" "${args[@]}"
}

initial_candidate() {
  local rc=0
  select_event || return "$?"
  mkdir -p "$job" || return 2
  (
    flock -n 9 || exit 1
    initial_dependencies_ready || exit "$?"
    clear_initial_reservation_wait || log "$repo Issue #$number: reservation status cleanup deferred"
  ) 9>"$job/lock" || rc=$?
  return "$rc"
}

schedule_initial_candidate() {
  local initial_blocker rc=0
  initial_slot "$number" || rc=$?
  if ((rc)); then
    if [[ -n $initial_blocker && $initial_blocker != "$number" ]]; then
      waiting+=("$number $initial_blocker $parent")
    fi
    return "$rc"
  fi
  ((pr_gate == 0)) || return 1
  initial_candidate || return "$?"
  exec 6>&-
  launch_worker || return 2
}

# Update an existing wait before dispatch, without claiming that Pi started.
# Both the repository and candidate job locks are held by initial_candidate.
clear_initial_reservation_wait() (
  local comments existing body initial_blocker
  comments=$(issue_comments "$number") || return 1
  existing=$(status_comment initial-reservation '' "$comments") || return 1
  [[ $existing != null ]] || return 0
  body='**自動初回実装: 予約による待機を終了**'$'\n\n''確認時点で、リポジトリの初回実装予約はこの Issue の着手を妨げていません。実行開始や完了を示すものではありません。'
  body+=$'\n\n'"$(status_marker initial-reservation)"
  jq -e --arg body "$body" '.body == $body' <<< "$existing" >/dev/null && return 0
  [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
  initial_slot "$number" "$number" && initial_pr_inventory && initial_reservation_wait_ready || return 1
  status_write "$existing" "$body"
)

initial_reservation_wait_ready() {
  local dependencies
  select_event || return
  dependencies=$(issue_dependencies "$number") || return
  jq -e '.ready == true' <<< "$dependencies" >/dev/null
}

initial_reservation_message() {
  local blocker=$1 file=$2 pr_gate=$3 fresh
  fresh=$(issue_snapshot "$blocker") || return
  jq -e '.owned == true' <<< "$fresh" >/dev/null || return
  printf '**自動初回実装: リポジトリの予約待ち**\n\nIssue #%s の初回実装予約を確認しました。\n\n' "$blocker"
  if jq -e '.implementation == "open"' <<< "$fresh" >/dev/null; then
    printf 'Issue #%s の実装 PR は Open です。オーナーは関連する作業と PR の進行状況を確認してください。\n' "$blocker"
  elif ((pr_gate == 0)) && initial_abandon_journal "$file" >/dev/null &&
    jq -e '.open == false and .hasPR == false and .implementation == "closed"' <<< "$fresh" >/dev/null; then
    printf '停止記録があり、実装 PR はマージされずに終了しています。\n\n'
    if ! jq -e '.stateReason == "NOT_PLANNED"' <<< "$fresh" >/dev/null; then
      printf '作業を放棄するには、オーナーが Issue #%s を「対応しない（Not planned）」で終了し直す必要があります。\n\n' "$blocker"
    fi
    printf "オーナーは関連する作業と PR の終了を確認し、Issue #%s に放棄手順を含む停止通知が表示された後、新しいコメントに \`/agent abandon\` とだけ書いてください。\n" "$blocker"
  else
    printf '予約を安全に解除できる状態は確認できません。オーナーは Issue #%s の作業と関連 PR の状態を確認してください。\n' "$blocker"
  fi
  if [[ -n $parent ]]; then printf '\n着手許可: 親 Issue #%s（autopilot）\n' "$parent"; fi
}

publish_initial_reservation_wait() (
  local blocker=$1 initial_blocker key file comments existing body rc=0 inventory=0
  key=$(digest initial) || return 1
  file=$state/jobs/$repo/issue-$blocker/$key.event
  mkdir -p "$state/jobs/$repo/issue-$number" || return 1
  exec 9>>"$state/jobs/$repo/issue-$number/lock" || return 1
  flock -n 9 && initial_reservation_wait_ready || return 1
  comments=$(issue_comments "$number") || return 1
  existing=$(status_comment initial-reservation '' "$comments") || return 1

  # Recheck after listing. A reservation may have been released or the
  # candidate may no longer have approval. Keep existing job locks for the write.
  if [[ -d ${file%/*} ]]; then
    exec 7>>"${file%/*}/lock" || return 1
    flock -n 7 || return 1
  fi
  initial_slot "$number" "$number" '' "$blocker" || rc=$?
  [[ $rc == 1 && $initial_blocker == "$blocker" ]] || return 1
  initial_pr_inventory || inventory=$?
  ((inventory != 2)) || return 1
  body=$(initial_reservation_message "$blocker" "$file" "$inventory") || return 1
  body+=$'\n\n'"$(status_marker initial-reservation)"
  # An unchanged comment doesn't spend this poll's one-write budget.
  jq -e --arg body "$body" '.body == $body' <<< "$existing" >/dev/null && return 1
  [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
  initial_reservation_wait_ready || return 1
  status_write "$existing" "$body" || log "$repo Issue #$number: reservation wait notification deferred"
)

schedule_initial() {
  local queue grant p choice blocker key file journal_status pr_gate=0
  local kind=issue number='' parent='' candidates=''
  lock_initial_repo || return "$(( $? == 2 ))"
  initial_pr_inventory || pr_gate=$?
  ((pr_gate != 2)) || return 1
  if ((pr_gate)); then
    # This is only a read budget prefilter. initial_slot verifies the
    # reservation under lock before it can be used for a notice.
    key=$(digest initial) || return 1
    local possible_reservation=false
    for file in "$state/jobs/$repo/issue-"*/"$key.event"; do
      if [[ -f $file ]] && read -r _ journal_status _ < "$file" &&
        [[ $journal_status == started || $journal_status == done || $journal_status == blocked ]]; then
        possible_reservation=true
        break
      fi
    done
    [[ $possible_reservation == true ]] || return 0
  fi
  queue=$(_issue_dev_snapshot initial-queue '') || { log "$repo: initial Issue queue unavailable or incomplete"; return 1; }
  # Prefer manual ready work. Verify all parent inventories before choosing
  # among them. Take the lowest child number (then parent number) across parents.
  local -a ready parents choices waiting=()
  mapfile -t ready < <(jq -r '.ready[]' <<< "$queue")
  mapfile -t parents < <(jq -r '.parents[]' <<< "$queue")
  for number in "${ready[@]}"; do
    if schedule_initial_candidate; then return 0; elif (($? == 2)); then return "$((pr_gate == 0))"; fi
  done
  for p in "${parents[@]}"; do
    grant=$(_issue_dev_snapshot autopilot-parent "$p") || { log "$repo Issue #$p: Sub-issues or approval unavailable or incomplete"; return 1; }
    choice=$(jq -r --arg p "$p" '.children[] | "\(.number) \($p)"' <<< "$grant") || return
    if [[ -n $choice ]]; then candidates+="$choice"$'\n'; fi
  done
  mapfile -t choices < <(printf '%s' "$candidates" | sort -k1,1n -k2,2n)
  for choice in "${choices[@]}"; do
    read -r number parent <<< "$choice"
    valid_number "$number" && valid_number "$parent" || return 1
    if schedule_initial_candidate; then return 0; elif (($? == 2)); then return "$((pr_gate == 0))"; fi
  done
  for choice in "${waiting[@]}"; do
    read -r number blocker parent <<< "$choice"
    if publish_initial_reservation_wait "$blocker"; then break; fi
  done
  return 0
}
