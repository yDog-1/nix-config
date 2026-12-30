# Sourced by the controller. Reconciliation reads journals and writes comments;
# it never alters dispatch records or schedules Pi.
pr_stop() {
  local task=$1 signal=$2 head=$3 issue=$4 attempts=0 result='' phase=unknown recorded_head='' reason key
  local role id event job record
  if [[ $task == repair ]]; then
    local plan
    plan=$(repair_plan "$signal" "$issue") || return 2
    reason=$(jq -er '.reason' <<< "$plan") || return 2
    case $reason in admit|idle) return 1 ;; esac
    read -r phase attempts < <(jq -er '[.phase, .count] | @tsv' <<< "$plan") || return 2
    key=$(digest "$repo:$number:$issue:repair:$reason") || return 2
    printf '%s %s %s %s %s\n' "$key" "$head" "$phase" "$reason" "$attempts"
    return
  fi
  select_record pr "$number" "review:$signal"
  # A staged result survives a crash before the journal was marked done.
  if [[ -f $job/review-result.pending ]] && jq -e --arg event "$event" --arg head "$head" \
    '.event == $event and .head == $head' "$job/review-result.pending" >/dev/null 2>&1; then
    return 1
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
    prepare|prepare-failed) stage='Pi起動前の準備（Pi未起動）' ;;
    exited) stage='試行の終了を確認' ;;
    pi) stage='Piの起動・実行' ;;
    result) stage='Pi終了後の結果処理' ;;
    unknown) stage='不明（旧形式の記録）' ;;
    *) return 1 ;;
  esac
  case $reason in
    attempt-limit) description='同じイベントの試行上限に達しました。' ;;
    repair-limit) description='旧版でこのPRの修正試行の合計上限に達しました。' ;;
    no-progress) description='確認できる進展がないまま修正を繰り返しました。' ;;
    repair-start-budget) description='このPRの修正試行の安全上限に達しました。' ;;
    repair-time-budget) description='このPRの自動修正期間の安全上限に達しました。' ;;
    repair-timeout-invalid) description='修正のタイムアウト設定を安全な値として確認できません。' ;;
    repair-state-unknown) description='修正履歴または予算の消費量を確認できません。' ;;
    unknown-start) description='過去の修正が確実に終了したことを確認できません。' ;;
    manual-required) description='自動処理を続けるには手動対応が必要です。' ;;
    *) return 1 ;;
  esac
  [[ $head =~ ^[a-f0-9]{40}$ && $count =~ ^[0-9]{1,9}$ ]] || return 1
  case $status in
    active) next='GitHubで対象の状態を確認し、必要な対応を手動で行ってください。'; status=停止
      if [[ $reason == repair-limit ]]; then
        next+=' オーナーがこのPRだけの再開を許可する場合、この通知より後に新しいコメントの先頭行に `/agent retry-repair <HEAD>` と書いてください。`<HEAD>` は現在の完全なコミットSHAに置き換えてください。'
      fi ;;
    released) next='最新のPR状態を確認してください。'; status='停止解除または対象変更を確認' ;;
    *) return 1 ;;
  esac
  printf '**自動%s: %s**\n\n工程: %s\n\n理由: `%s` — %s\n\n試行回数: %s\n\n対象コミット: `%s`\n\n次の対応: %s\n' \
    "$label" "$status" "$stage" "$reason" "$description" "$count" "$head" "$next"
}

write_pr_stop() {
  local tmp
  tmp=$(mktemp "$pr_job/.status.XXXXXX") || return
  if ! printf '%s\n' "$2" > "$tmp" || ! mv -T -- "$tmp" "$1"; then
    rm -f -- "$tmp"
    return 1
  fi
}

reconcile_pr_stop() {
  local task=$1 head=$2 issue=$3 signal=$4 file=$pr_job/$1-stop
  local current='' rc=0 key stopped_head phase reason count delivery extra marker body legacy='' adopt=$pr_job/repair-stop-adopt
  if { [[ $task == review && $signal =~ ^[a-f0-9]{64}$ ]] || { [[ $task == repair ]] && valid_number "$issue"; }; }; then
    current=$(pr_stop "$task" "$signal" "$head" "$issue") || rc=$?
    ((rc <= 1)) || return 1
  fi
  if [[ -f $file ]]; then
    read -r key stopped_head phase reason count delivery extra < "$file" || return
    [[ $key =~ ^[a-f0-9]{64}$ && ( $delivery == sent || $delivery == pending ) && -z $extra ]] || return 1
    if [[ $task == repair ]]; then
      # Preserve the prior stop when its live status is about to be replaced.
      if [[ -n $current && ${current%% *} != "$key" && ! -f $adopt ]]; then
        write_pr_stop "$adopt" "$key" || return
      fi
      if [[ ${current%% *} != "$key" ]]; then
        if [[ ! -f $pr_job/repair-stop-$key ]]; then
          write_pr_stop "$pr_job/repair-stop-$key" "$key $stopped_head $phase $reason $count $delivery" || return
        fi
      fi
      if [[ -z $current ]]; then
        # A new head or eligible snapshot isn't a restart. Only a start
        # receipt can retire the live repair stop.
        [[ -f $pr_job/repair-start ]] || return 0
        rm -f -- "$file" "$adopt"
        return
      fi
    elif [[ ${current%% *} != "$key" ]]; then
      # A null signal alone is not evidence that work resumed (e.g. CI wait).
      if [[ $head == "$stopped_head" && -z $signal ]]; then
        [[ -f $pr_job/$task-start ]] || return 0
        # A newer start may have replaced the comment while this stop was
        # unresolved. Retire the live status without dropping the known reason.
        marker="<!-- issue-dev:pr-stop:$key -->"
        body=$(pr_stop_message "$task" "$head" "$phase" "$reason" "$count" active) || return
        publish_task_status "$task" "$body"$'\n\n'"$marker" "$marker" existing || return
        rm -f -- "$pr_job/$task-start"
        return
      else
        marker="<!-- issue-dev:pr-stop:$key -->"
        body='**自動レビュー: 停止解除または対象変更を確認**'
        # A newer execution already owns the status comment, when present.
        if [[ ! -f $pr_job/$task-start ]]; then
          publish_task_status "$task" "$body" "$marker" existing || return
        fi
        rm -f -- "$file" || return
      fi
    fi
    if [[ ${current%% *} == "$key" && $delivery == sent && ! -f $pr_job/$task-start ]]; then
      if [[ $task == repair || $current == "$key $stopped_head $phase $reason $count" ]]; then return 0; fi
    fi
  fi
  [[ -n $current ]] || return 0
  read -r key stopped_head phase reason count <<< "$current"
  body=$(pr_stop_message "$task" "$stopped_head" "$phase" "$reason" "$count" active) || return
  marker="<!-- issue-dev:pr-stop:$key -->"
  if [[ $task == repair && -f $adopt ]]; then
    legacy=$(<"$adopt") || return
    [[ $legacy =~ ^[a-f0-9]{64}$ ]] || return 1
    legacy="<!-- issue-dev:pr-stop:$legacy -->"
  fi
  write_pr_stop "$file" "$current pending" || return
  publish_task_status "$task" "$body"$'\n\n'"$marker" "${legacy:-$marker}" || return
  write_pr_stop "$file" "$current sent" || return
  if [[ $task == repair ]]; then rm -f -- "$adopt" || return; fi
  rm -f -- "$pr_job/$task-start"
}

reconcile_pr_stops() (
  local pr_job=$state/jobs/$repo/pr-$number head issue repair_signal review_signal rc=0 task signal
  [[ -f $state/enabled ]] || return 0
  if [[ ! -d $pr_job ]]; then
    jq -e '.trusted == true and .state == "OPEN" and .issue != null and .repair != null' <<< "$snap" >/dev/null || return 0
    mkdir -p -- "$pr_job" || return
  fi
  exec 8>"$pr_job/reconcile.lock"
  flock -n 8 || return 0
  if [[ -z $snap ]]; then snap=$(pr_snapshot "$number") || return; fi
  # An unmanaged PR is never eligible for normal stop notifications, but an
  # execution receipt can still retire its own already published live status.
  jq -e --argjson number "$number" '.number == $number and (.trusted | type == "boolean")' \
    <<< "$snap" >/dev/null || return 1
  head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$snap") || return
  issue=$(jq -r '.issue // empty' <<< "$snap") || return
  repair_signal=$(jq -r '.repair // empty' <<< "$snap") || return
  review_signal=$(jq -r '.review // empty' <<< "$snap") || return
  for task in repair review; do
    if jq -e '.trusted == true and .state == "OPEN"' <<< "$snap" >/dev/null; then
      if [[ $task == repair ]]; then signal=$repair_signal; else signal=$review_signal; fi
      reconcile_pr_stop "$task" "$head" "$issue" "$signal" || { rc=1; continue; }
    fi
    reconcile_pr_status "$task" || rc=1
  done
  return "$rc"
)
