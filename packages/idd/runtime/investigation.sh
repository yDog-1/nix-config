# Status-only preflight. No isolated model backend is provisioned; do not
# enqueue Pi, create a worktree, or enter the implementation result path.
investigation_notice() (
  local job=$state/jobs/$repo/investigation-$number
  local snap fresh reason dependencies comments existing body receipt
  snap=$(issue_snapshot "$number") || return 2
  reason=$(jq -r '.investigation // empty' <<< "$snap") || return 2
  [[ -n $reason ]] || return 0
  mkdir -p "$job" || return 2
  exec 9>"$job/lock" || return 2
  flock -n 9 || return 0
  case $reason in
    conflict) body='**自動調査: 停止（label-conflict）**'$'\n\n''`agent:investigate` を `agent:ready` または `agent:autopilot` と併用できません。' ;;
    requested)
      if jq -e '.hasPR == true' <<< "$snap" >/dev/null; then
        body='**自動調査: 停止（associated-pr）**'$'\n\n''対応するPRがあるため、自動調査を開始しません。'
      elif ! dependencies=$(issue_dependencies "$number") || ! jq -e '.ready == true' <<< "$dependencies" >/dev/null; then
        body='**自動調査: 前提Issueの確認待ち**'$'\n\n''すべての前提Issueの完了を確認できませんでした。'
      else
        body='**自動調査: 停止（sandbox-unavailable）**'$'\n\n''認証情報とホストから分離された調査環境が未実装です。調査は開始していません。'
      fi ;;
    *) return 2 ;;
  esac
  body+=$'\n\n'"$(status_marker investigation)"
  comments=$(issue_comments "$number") || return 2
  existing=$(status_comment investigation '' "$comments") || return 2
  jq -e --arg body "$body" '.body == $body' <<< "$existing" >/dev/null && return 0

  receipt=$job/create-attempted
  if [[ $existing == null && ( -e $receipt || -L $receipt ) ]]; then
    # GitHub cannot deduplicate comment creation by request ID. If a POST
    # was attempted, only adopt a comment observed on this exact Issue.
    log "$repo Issue #$number: investigation status comment not observed; no duplicate POST"
    return 2
  fi
  [[ $(gh api user --jq .login) == yDog-1 ]] || return 2
  fresh=$(issue_snapshot "$number") || return 2
  [[ $fresh == "$snap" && -f $state/enabled ]] || return 0
  if [[ $existing == null ]]; then
    # Under the Issue lock the receipt was confirmed absent. Only clear it
    # when this process knows it never invoked the GitHub write.
    touch -- "$receipt" || return 2
    if [[ ! -f $state/enabled ]]; then
      rm -- "$receipt" || return 2
      return 0
    fi
    if post_issue_comment "$number" "$body"; then return 3; fi
  elif status_write "$existing" "$body"; then
    return 3
  fi
  log "$repo Issue #$number: investigation status delivery unconfirmed"
  return 4
)

schedule_investigations() (
  # A candidate makes at most six requests. Reserve their full allowance
  # before starting it, so a scan deadline never leaves a creation receipt
  # for a POST we intentionally skipped. Four configured repos get a turn
  # within ~96 seconds of investigation preflight, not four minutes each.
  gh() { timeout --kill-after=1s 2s gh "$@" 2>/dev/null; }
  local queue number rc failed=0 cursor=0 ordered tmp scanned=0 deadline=$((SECONDS + 24))
  local dir=$state/jobs/$repo/investigations
  mkdir -p "$dir" || return 1
  exec 7>"$dir/lock" || return 1
  flock -n 7 || return 0
  if [[ -f $dir/cursor ]]; then
    read -r cursor < "$dir/cursor" && valid_number "$cursor" || return 1
  fi
  queue=$(_issue_dev_snapshot investigation-queue '') || { log "$repo: investigation queue unavailable or incomplete"; return 1; }
  ordered=$(jq -r --argjson cursor "$cursor" '(.[] | select(. > $cursor)), (.[] | select(. <= $cursor))' <<< "$queue") || return 1
  [[ -n $ordered ]] || return 0
  while IFS= read -r number; do
    [[ -f $state/enabled ]] && ((scanned < 8 && SECONDS + 18 <= deadline)) || break
    valid_number "$number" || return 1
    scanned=$((scanned + 1))
    # Save the position before visiting, so interruption cannot monopolize
    # the next poll. The creation receipt, not the cursor, governs retries.
    tmp=$(mktemp "$dir/.cursor.XXXXXX") || return 1
    if ! printf '%s\n' "$number" > "$tmp" || ! mv -T -- "$tmp" "$dir/cursor"; then
      rm -f -- "$tmp"
      return 1
    fi
    rc=0
    investigation_notice || rc=$?
    case $rc in
      0) ;;
      # A write attempt consumes this poll's write budget even on failure.
      3) break ;;
      4) failed=1; break ;;
      *) log "$repo Issue #$number: investigation status deferred"; failed=1 ;;
    esac
  done <<< "$ordered"
  return "$failed"
)
