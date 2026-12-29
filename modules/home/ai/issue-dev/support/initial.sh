# Initial implementation only. Review/repair/merge never take this lock.
lock_initial_repo() {
  mkdir -p "$state/jobs/$repo" || return 2
  exec 6>"$state/jobs/$repo/initial.lock" || return 2
  flock -n 6
}

# Must be called under the repository lock. The initial job journals are the
# durable reservations, including journals from before repository locking.
# A missing journal alongside a session or start receipt is not proof of idle.
initial_slot() {
  local candidate=$1 dir item key file status count reason nonce fresh retry_closed retry_kind
  local journal_baseline journal_kind extra
  key=$(digest initial) || return 2
  initial_retry_baseline "$state/jobs/$repo/issue-$candidate/$key.event" || return 2
  local candidate_kind=$retry_kind
  for dir in "$state/jobs/$repo/issue-"* "$state/sessions/$repo/issue-"*; do
    [[ -d $dir ]] || continue
    item=${dir##*/issue-}
    valid_number "$item" || return 2
    file=$state/jobs/$repo/issue-$item/$key.event
    if [[ -f $state/jobs/$repo/issue-$item/lock && $item != "${2:-}" ]]; then
      flock -n "$state/jobs/$repo/issue-$item/lock" true || return 1
    fi
    if [[ -f $file ]]; then
      read -r count status reason nonce _ _ _ retry_closed retry_kind extra < "$file" || return 2
      [[ $count =~ ^[0-9]$ && $count -le $attempt_limit && -z $extra ]] && validate_initial_context || return 2
      journal_baseline=$retry_closed journal_kind=$retry_kind
      case $status in
        complete) continue ;;
        started|done|blocked) [[ $item != "$candidate" ]] || continue ;;
        *) return 2 ;;
      esac
      # Older schedulers could strand more than one stopped journal. Only an
      # explicit retry may pass one proven stopped with no active PR. Keep
      # the other journal and never skip an active or uncertain reservation.
      if [[ ( ${3:-} == explicit-retry || $candidate_kind == explicit ) && $status == blocked &&
        $journal_baseline == - && $journal_kind == ordinary &&
        ( $reason == no-associated-pr || $reason == pr-closed ) && $nonce =~ ^[a-f0-9]{32}$ &&
        ! -e $state/jobs/$repo/issue-$item/initial-start ]]; then
        fresh=$(issue_snapshot "$item") || return 2
        if jq -e '.owned == true and .hasPR == false and (.implementation | IN("none", "closed"))' <<< "$fresh" >/dev/null; then
          continue
        fi
      fi
      log "$repo: initial implementation reserved by Issue #$item"
      return 1
    elif [[ $dir == "$state/sessions/"* || -f $dir/initial-start ]]; then
      # A session can predate this scheduler (for example, a repair of a
      # manually created PR). Only verified completion makes it safe to skip.
      fresh=$(issue_snapshot "$item") || return 2
      if ! jq -e '.owned == true and .implementation == "complete"' <<< "$fresh" >/dev/null; then
        log "$repo Issue #$item: unsettled session or start receipt without initial journal"
        return 1
      fi
    fi
  done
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
    initial_dependencies_ready
  ) 9>"$job/lock" || rc=$?
  return "$rc"
}

schedule_initial() {
  local queue grant p choice rc=0
  local kind=issue number='' parent='' candidates=''
  lock_initial_repo || return "$(( $? == 2 ))"
  initial_pr_inventory || return "$(( $? == 2 ))"
  queue=$(_issue_dev_snapshot initial-queue '') || { log "$repo: initial Issue queue unavailable or incomplete"; return 1; }
  # Prefer manual ready work. Verify all parent inventories before choosing
  # among them. Take the lowest child number (then parent number) across parents.
  local -a ready parents choices
  mapfile -t ready < <(jq -r '.ready[]' <<< "$queue")
  mapfile -t parents < <(jq -r '.parents[]' <<< "$queue")
  for number in "${ready[@]}"; do
    rc=0
    initial_slot "$number" || rc=$?
    if ((rc == 2)); then return 1; elif ((rc)); then continue; fi
    if initial_candidate; then
      exec 6>&-
      launch_worker
      return
    else
      rc=$?
      if ((rc == 2)); then return 1; fi
    fi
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
    rc=0
    initial_slot "$number" || rc=$?
    if ((rc == 2)); then return 1; elif ((rc)); then continue; fi
    if initial_candidate; then
      exec 6>&-
      launch_worker
      return
    else
      rc=$?
      if ((rc == 2)); then return 1; fi
    fi
  done
  return 0
}
