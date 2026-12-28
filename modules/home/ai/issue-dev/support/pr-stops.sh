# Sourced by the controller. Reconciliation reads journals and writes comments;
# it never alters dispatch records or schedules Pi.
pr_stop() {
  local task=$1 signal=$2 head=$3 issue=$4 prefix='' attempts=0 result='' phase=unknown recorded_head='' reason key
  local total saw_head role id event job record
  if [[ $task == repair ]]; then
    prefix="repair-$number-"
    select_record issue "$issue" "pr:$number:repair:$signal" "$prefix"
  else
    select_record pr "$number" "review:$signal"
    # A staged result survives a crash before the journal was marked done.
    if [[ -f $job/review-result.pending ]] && jq -e --arg event "$event" --arg head "$head" \
      '.event == $event and .head == $head' "$job/review-result.pending" >/dev/null 2>&1; then
      return 1
    fi
  fi
  if [[ -f $record ]]; then
    read -r attempts result phase recorded_head _ < "$record" || return 2
    [[ $attempts =~ ^[1-9]$ && $attempts -le $attempt_limit ]] || return 2
    [[ -z $recorded_head || $recorded_head == "$head" ]] || return 2
  fi
  key=$event
  if [[ $result == blocked && $phase == pi ]]; then
    reason=manual-required
  elif [[ $result == started && $attempts -eq $attempt_limit ]]; then
    reason=attempt-limit
    case $phase in prepare|pi|result) ;; *) phase=unknown ;; esac
  elif [[ $task == repair && $result != done ]]; then
    repair_attempts "$prefix" "$head" || return 2
    # The quota spans HEADs, but do not announce an old stop on an unattempted HEAD.
    ((total >= repair_limit && (saw_head || attempts))) || return 1
    key=budget phase=dispatch reason=repair-limit attempts=$total
  else
    return 1
  fi
  key=$(digest "$repo:$number:$task:$head:$key:$reason") || return 2
  printf '%s %s %s %s %s\n' "$key" "$head" "$phase" "$reason" "$attempts"
}

pr_stop_message() {
  local task=$1 head=$2 phase=$3 reason=$4 count=$5 status=$6 description next stage label
  case $task in repair) label=修正 ;; review) label=レビュー ;; *) return 1 ;; esac
  case $phase in
    dispatch) stage='修正の起動判定' ;;
    prepare) stage='Pi起動前の準備（Pi未起動）' ;;
    pi) stage='Piの起動・実行' ;;
    result) stage='Pi終了後の結果処理' ;;
    unknown) stage='不明（旧形式の記録）' ;;
    *) return 1 ;;
  esac
  case $reason in
    attempt-limit) description='同じイベントの試行上限に達しました。' ;;
    repair-limit) description='このPRの修正試行の合計上限に達しました。' ;;
    manual-required) description='自動処理を続けるには手動対応が必要です。' ;;
    *) return 1 ;;
  esac
  [[ $head =~ ^[a-f0-9]{40}$ && $count =~ ^[1-9][0-9]{0,2}$ ]] || return 1
  case $status in
    active) next='GitHubで対象の状態を確認し、必要な対応を手動で行ってください。'; status=停止 ;;
    released) next='最新のPR状態を確認してください。'; status='停止解除または対象変更を確認' ;;
    *) return 1 ;;
  esac
  printf '**自動%s: %s**\n\n工程: %s\n\n理由: `%s` — %s\n\n試行回数: %s\n\n対象コミット: `%s`\n\n次の対応: %s\n' \
    "$label" "$status" "$stage" "$reason" "$description" "$count" "$head" "$next"
}

write_pr_stop() {
  local tmp
  tmp=$(mktemp "$pr_job/.stop.XXXXXX") || return
  if ! printf '%s\n' "$2" > "$tmp" || ! mv -T -- "$tmp" "$1"; then
    rm -f -- "$tmp"
    return 1
  fi
}

publish_pr_stop() {
  local marker=$1 body=$2 status=$3 comments existing comment_id fresh
  comments=$(issue_comments "$number") || return
  existing=$(jq -c --arg marker "$marker" '
    map(select(.user.type == "User" and (.user.login | ascii_downcase) == "ydog-1"
      and (.body | split("\n") | last == $marker))) | min_by(.id)
  ' <<< "$comments") || return
  [[ $existing != null || $status == active ]] || return 0
  jq -e --arg body "$body" '.body == $body' <<< "$existing" >/dev/null && return 0
  [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
  # The candidate can be stale after listing comments; recheck before writing.
  fresh=$(pr_snapshot "$number") || return
  [[ $fresh == "$snap" && -f $state/enabled ]] || return 1
  if [[ $existing == null ]]; then
    post_issue_comment "$number" "$body"
  else
    comment_id=$(jq -er '.id | tostring | select(test("^[1-9][0-9]*$"))' <<< "$existing") || return
    update_issue_comment "$comment_id" "$body"
  fi
}

reconcile_pr_stop() {
  local task=$1 head=$2 issue=$3 signal=$4 file=$pr_job/$1-stop
  local current='' rc=0 key stopped_head phase reason count delivery extra marker body
  if [[ $signal =~ ^[a-f0-9]{64}$ ]] && { [[ $task == review ]] || valid_number "$issue"; }; then
    current=$(pr_stop "$task" "$signal" "$head" "$issue") || rc=$?
    ((rc <= 1)) || return 1
  fi
  if [[ -f $file ]]; then
    read -r key stopped_head phase reason count delivery extra < "$file" || return
    [[ $key =~ ^[a-f0-9]{64}$ && ( $delivery == sent || $delivery == pending ) && -z $extra ]] || return 1
    if [[ ${current%% *} != "$key" ]]; then
      # A null signal alone is not evidence that work resumed (e.g. CI wait).
      [[ $head != "$stopped_head" || -n $signal || ( $task == repair && -n $review_signal ) ]] || return 0
      marker="<!-- issue-dev:pr-stop:$key -->"
      body=$(pr_stop_message "$task" "$stopped_head" "$phase" "$reason" "$count" released) || return
      publish_pr_stop "$marker" "$body"$'\n\n'"$marker" released || return
      rm -f -- "$file" || return
    elif [[ $current == "$key $stopped_head $phase $reason $count" && $delivery == sent ]]; then
      return 0
    fi
  fi
  [[ -n $current ]] || return 0
  read -r key stopped_head phase reason count <<< "$current"
  body=$(pr_stop_message "$task" "$stopped_head" "$phase" "$reason" "$count" active) || return
  marker="<!-- issue-dev:pr-stop:$key -->"
  write_pr_stop "$file" "$current pending" || return
  publish_pr_stop "$marker" "$body"$'\n\n'"$marker" active || return
  write_pr_stop "$file" "$current sent"
}

reconcile_pr_stops() (
  local pr_job=$state/jobs/$repo/pr-$number head issue repair_signal review_signal rc=0
  [[ -d $pr_job && -f $state/enabled ]] || return 0
  jq -e '.trusted == true and .state == "OPEN"' <<< "$snap" >/dev/null || return 0
  exec 8>"$pr_job/reconcile.lock"
  flock -n 8 || return 0
  head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$snap") || return
  issue=$(jq -r '.issue // empty' <<< "$snap") || return
  repair_signal=$(jq -r '.repair // empty' <<< "$snap") || return
  review_signal=$(jq -r '.review // empty' <<< "$snap") || return
  reconcile_pr_stop repair "$head" "$issue" "$repair_signal" || rc=1
  reconcile_pr_stop review "$head" "$issue" "$review_signal" || rc=1
  return "$rc"
)
