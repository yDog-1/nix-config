#!/usr/bin/env bash
set -euo pipefail
umask 077

runtime_dir=$(dirname -- "${BASH_SOURCE[0]}")
config_dir=${ISSUE_DEV_CONFIG:-${XDG_CONFIG_HOME:-$HOME/.config}/issue-dev}
prompt_dir=${ISSUE_DEV_PROMPTS:-$config_dir}
state=${ISSUE_DEV_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/issue-dev}
launcher=${ISSUE_DEV_LAUNCHER:-issue-dev}
readonly attempt_limit=3
export GH_HOST=github.com GH_PROMPT_DISABLED=1 GIT_TERMINAL_PROMPT=0
unset GH_DEBUG GIT_TRACE GIT_TRACE_CURL GIT_CURL_VERBOSE

log() { printf 'issue-dev %s\n' "$*" >&2; }
allowed() { [[ $1 =~ ^yDog-1/[A-Za-z0-9_][A-Za-z0-9_.-]*$ ]] && grep -Fxq -- "$1" "$config_dir/repos"; }
valid_number() { [[ $1 =~ ^[1-9][0-9]{0,9}$ ]]; }
digest() { local sum; sum=$(printf '%s' "$1" | sha256sum); printf '%s' "${sum%% *}"; }

if [[ ! -f $state/enabled ]]; then
  if [[ ${1:-} == retry-issue || ${1:-} == verify-autopilot ]]; then log 'automation is disabled'; exit 1; fi
  exit 0
fi
# shellcheck source=github.sh
source "$runtime_dir/github.sh"
# shellcheck source=repairs.sh
source "$runtime_dir/repairs.sh"
# shellcheck source=pr-stops.sh
source "$runtime_dir/pr-stops.sh"
# shellcheck source=status.sh
source "$runtime_dir/status.sh"
# shellcheck source=initial.sh
source "$runtime_dir/initial.sh"
# shellcheck source=initial-abandon.sh
source "$runtime_dir/initial-abandon.sh"
parent=''

select_record() {
  role=$1 id=$2 event=$(digest "$3")
  job=$state/jobs/$repo/$role-$id
  record=$job/${4:-}$event.event
}

# Keep one journal record per fingerprint, not merely the last event. CI and
# comment states can oscillate. A start consumes an attempt even if hc dies.
pending() {
  select_record "$@"
  attempts=0 result=started
  if [[ $1 == issue && $3 == initial ]] && initial_abandonment_exists "$2"; then return 1; fi
  if [[ -f $record ]]; then
    local phase
    read -r attempts result phase _ < "$record" || return 1
    # Never replay an uncertain start. Only a confirmed failure can retry.
    if [[ $1 == issue && $3 == initial && $attempts != 0 && $phase != exited ]]; then return 1; fi
  fi
  [[ $attempts =~ ^[0-9]$ && $attempts -lt $attempt_limit && $result == started ]]
}

merge_enabled() { [[ -f $state/enabled && -f $state/merge-enabled ]]; }

merge_pending() {
  role=pr id=$number event=$(digest "review:$1")
  job=$state/jobs/$repo/pr-$id
  record=$job/$event.event
  [[ -f $record.merge ]] || return 1
  merge_enabled && jq -e '.mergeReady == true and .repair == null' <<< "$snap" >/dev/null &&
    jq -e '.status == "proposed"' "$record.merge" >/dev/null
}

write_verdict() {
  local tmp
  tmp=$(mktemp "$job/.merge.XXXXXX")
  jq -c --arg status "$1" '. + {status:$status}' <<< "$2" > "$tmp"
  mv -T -- "$tmp" "$record.merge"
}

record_result() {
  local tmp
  tmp=$(mktemp "$job/.event.XXXXXX") || return
  if ! { printf '%s' "$attempts" && printf ' %s' "$@" && printf '\n'; } > "$tmp" ||
    ! mv -T -- "$tmp" "$record"; then
    rm -f -- "$tmp"
    return 1
  fi
}

issue_needs_pr() {
  jq -e '.hasPR == false' <<< "$1" >/dev/null && initial_authorized "$1"
}

# Hold the initial job lock while checking and publishing so concurrent
# detectors/workers cannot post the same waiting comment twice.
initial_dependencies_ready() {
  local dependencies reason links='' rc=1
  if ! dependencies=$(issue_dependencies "$number"); then
    reason='GitHubで前提Issueを取得できませんでした。' rc=2
  elif jq -e '.ready == true' <<< "$dependencies" >/dev/null; then
    return 0
  else
    if jq -e '.complete == true' <<< "$dependencies" >/dev/null; then
      reason='完了（CLOSED / COMPLETED）していない前提Issueがあります。'
    else
      reason='前提Issueの一覧が不完全なため、すべての完了を確認できませんでした。' rc=2
    fi
    links=$(jq -r '.links[] | "- <\(.)>"' <<< "$dependencies") || links=''
  fi
  log "$repo Issue #$number: $reason"
  local body='**自動初回実装: 前提Issueの確認待ち**'$'\n\n'"$reason"
  if [[ -n $links ]]; then body+=$'\n\n'"$links"; fi
  publish_task_status initial "$body" '' create initial-wait ||
    log "$repo Issue #$number: dependency wait notification deferred"
  return "$rc"
}

# The closure baseline is independent of explicit retry authorization. Store
# close times so a PR that reopens and closes again counts as a new closure.
valid_initial_baseline() {
  local closure='"[1-9][0-9]{0,9}@[0-9]{4}(-[0-9]{2}){2}T[0-9]{2}(:[0-9]{2}){2}Z"'
  [[ $1 == - || $1 =~ ^\[(|$closure(,$closure)*)\]$ ]]
}

validate_initial_context() {
  retry_closed=${retry_closed:--}
  valid_initial_baseline "$retry_closed" || return 1
  # Older records without an explicit marker never bypass another reservation.
  retry_kind=${retry_kind:-ordinary}
  [[ $retry_kind == ordinary || ( $retry_kind == explicit && $retry_closed != - ) ]]
}

initial_retry_baseline() {
  local extra
  retry_closed=- retry_kind=ordinary
  if [[ -f $1 ]]; then
    read -r _ _ _ _ _ _ _ retry_closed retry_kind extra < "$1" && [[ -z $extra ]] || return 1
    validate_initial_context
  fi
}

capture_initial_baseline() {
  retry_closed=$(jq -ce '.closedImplementationPRs | select(type == "array")' <<< "$1") &&
    valid_initial_baseline "$retry_closed"
}

initial_implementation() {
  local baseline=${retry_closed:--}
  jq -er --argjson baseline "${baseline/#-/[]}" '
    if .implementation == "closed" then
      (.closedImplementationPRs | if type == "array" and length > 0 then . else error("missing closed PRs") end)
      | if (. - $baseline | length) > 0 then "closed" else "none" end
    else .implementation end
  ' <<< "$1"
}

initial_attempt_pr_state_ready() {
  [[ -f $record ]] || return 0
  local retry_closed retry_kind implementation
  initial_retry_baseline "$record" || return 2
  implementation=$(initial_implementation "$1") || return 2
  [[ $implementation != closed ]]
}

record_initial() {
  record_result "$@" "${parent:--}" "${retry_closed:--}" "${retry_kind:-ordinary}"
}

block_initial() {
  local nonce
  nonce=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n') || return
  [[ $nonce =~ ^[a-f0-9]{32}$ ]] || return 1
  record_initial blocked "$1" "$nonce" - "$2"
}

finish_initial() {
  local fresh reason=github-unavailable
  if fresh=$(issue_snapshot "$number") && jq -e '.owned == true and (.hasPR | type == "boolean")' <<< "$fresh" >/dev/null; then
    if jq -e '.implementation | IN("open", "merged", "complete")' <<< "$fresh" >/dev/null; then
      record_initial done - - - "$1" || return
      log "finished $repo Issue #$number: associated PR confirmed"
      return
    fi
    case $(initial_implementation "$fresh") in
      closed) reason=pr-closed ;;
      none) reason=no-associated-pr ;;
    esac
  fi
  block_initial "$reason" "$1"
  log "$repo Issue #$number blocked: $reason"
}

read_initial_record() {
  local recorded_parent extra
  read -r attempts result reason nonce delivery cursor recorded_parent retry_closed retry_kind extra < "$record" &&
    [[ $attempts =~ ^[0-9]$ && $attempts -le $attempt_limit && ${cursor:-0} =~ ^[0-9]+$ && -z $extra ]] &&
    validate_initial_context || return 1
  parent=${recorded_parent#-}
  [[ -z $parent ]] || valid_number "$parent"
}

rearm_initial() {
  [[ -f $state/enabled ]] || { log 'automation is disabled'; return 1; }
  if initial_abandonment_exists "$number"; then return 1; fi
  # Keep other stopped records intact. Another runnable, active, or uncertain
  # reservation must settle before consuming this explicit retry command.
  initial_slot "$number" "$number" explicit-retry || return
  local retry_closed retry_kind=explicit
  capture_initial_baseline "$2" || return 2
  attempts=0
  record_initial started - - - "$1" || return 2
  log "$repo Issue #$number scheduled for retry on the next poll"
}

retry_issue() {
  local fresh reason nonce delivery cursor retry_closed retry_kind
  lock_initial_repo || { log "$repo: initial implementation is busy"; return 1; }
  select_record issue "$number" initial
  if initial_abandonment_exists "$number"; then
    log "$repo Issue #$number has an abandonment record and cannot be retried"
    return 1
  fi
  [[ -f $record ]] || { log "$repo Issue #$number has no initial run to retry"; return 1; }
  exec 9>"$job/lock"
  flock -n 9 || { log "$repo Issue #$number is already running"; return 1; }
  if ! read_initial_record || [[ $result != blocked ]]; then
    log "$repo Issue #$number is not blocked"
    return 1
  fi
  fresh=$(issue_snapshot "$number") || { log "$repo Issue #$number could not be verified on GitHub"; return 1; }
  if ! retry_authorized "$fresh"; then
    log "$repo Issue #$number is not ready or already has an associated PR"
    return 1
  fi
  rearm_initial "${cursor:-0}" "$fresh"
}

retry_authorized() {
  # A separately ready-labelled issue also has explicit manual authorization.
  if jq -e '.eligible == true' <<< "$1" >/dev/null; then parent=''; fi
  issue_needs_pr "$1"
}

reconcile_issue() (
  local reason nonce delivery cursor comments marker message fresh notice notice_id command_id retry_closed retry_kind
  select_record issue "$number" initial
  if [[ ! -f $record ]] && ! initial_abandonment_exists "$number"; then return 0; fi
  exec 9>"$job/lock"
  flock -n 9 || return 0
  if initial_abandonment_exists "$number"; then
    initial_abandonment "$number" && publish_initial_abandoned
    return "$?"
  fi
  read_initial_record || return 1
  local implementation=unknown
  if [[ $result != complete ]]; then
    if ! fresh=$(issue_snapshot "$number"); then
      [[ $result != blocked || $reason != pr-closed ]] || return 1
      if [[ $result != blocked ]]; then
        if ((attempts > 0)); then
          publish_task_status initial '**自動初回実装: GitHubで実行結果の確認待ち**' '' || return
        fi
        return 1
      fi
    else
      jq -e '.owned == true' <<< "$fresh" >/dev/null || return 1
      if jq -e '.open == false and (.implementation == "closed" or .stateReason == "NOT_PLANNED")' <<< "$fresh" >/dev/null; then
        # A closed unmerged implementation does not resolve uncertain receipts.
        # Preserve the journal even before the owner changes the closure reason.
        if jq -e '.stateReason == "NOT_PLANNED"' <<< "$fresh" >/dev/null; then
          reconcile_initial_abandonment
          return "$?"
        fi
        return 0
      fi
      implementation=$(initial_implementation "$fresh") || return
    fi
    case $implementation in
      open|merged|complete)
        local next=done
        if [[ $implementation == complete ]]; then
          next=complete
          touch "$job/initial-completion-pending" || return
        fi
        if [[ $result != "$next" ]]; then
          record_initial "$next" - - - "${cursor:-0}" || return
          result=$next
        fi ;;
      closed|none)
        if [[ $result == done ]]; then
          local stop=pr-closed
          if [[ $implementation == none ]]; then stop=github-unavailable; fi
          block_initial "$stop" "${cursor:-0}" || return
          read_initial_record || return 1
        elif [[ $result == started && ( $implementation == closed ||
          ( $attempts -gt 0 && ( $attempts -eq $attempt_limit || $reason != exited ) ) ) ]]; then
          local stop=worker-interrupted
          if [[ $attempts -gt 0 && $reason != exited ]]; then stop=worker-interrupted
          elif [[ $implementation == closed ]]; then stop=pr-closed
          elif [[ $attempts -eq $attempt_limit ]]; then stop=attempt-limit; fi
          block_initial "$stop" "${cursor:-0}" || return
          read_initial_record || return 1
        fi ;;
    esac
  fi
  if [[ $result != blocked ]]; then
    case $result in
      complete)
        [[ -f $job/initial-completion-pending ]] || return 0
        message='**自動初回実装: 完了**'$'\n\n''既定ブランチへのPRのマージとIssueの完了を確認しました。' ;;
      done)
        if [[ $implementation == open ]]; then
          message='**自動初回実装: PRのマージ待ち**'
        else
          message='**自動初回実装: マージとIssue完了の照合待ち**'
        fi ;;
      started)
        [[ -f $job/initial-start ]] || return 0
        message='**自動初回実装: 停止（実行終了、結果未確認）**' ;;
      *) return 1 ;;
    esac
    publish_task_status initial "$message" '' || return
    rm -f -- "$job/initial-start" "$job/initial-completion-pending"
    return
  fi
  case $reason in
    attempt-limit) message='初回実装が試行上限に達したため停止しました。' ;;
    no-associated-pr) message='初回実装を停止しました。対応するPRがまだありません。' ;;
    pr-closed) message='対応する実装PRがマージされずに終了したため停止しました。' ;;
    worker-interrupted) message='初回実装のワーカーが結果を記録せず終了したため停止しました。' ;;
    github-unavailable) message='初回実装を停止しました。GitHubで対応PRの有無を確認できませんでした。' ;;
    *) return 1 ;;
  esac
  if [[ -z $nonce ]]; then
    block_initial "$reason" "${cursor:-0}" || return
    read_initial_record || return 1
  fi
  [[ $nonce =~ ^[a-f0-9]{32}$ ]] || return 1
  marker="<!-- issue-dev:blocked:$nonce -->"
  comments=$(issue_comments "$number") || return
  notice=$(status_comment initial "$marker" "$comments") || return
  if ! jq -e --arg marker "$marker" '.body // "" | split("\n") | index($marker) != null' <<< "$notice" >/dev/null; then
    [[ $delivery == - ]] || return 0
    # An updated comment keeps its old ID. Record the pre-write high-water
    # mark before attempting delivery so older commands cannot authorize retry.
    cursor=$(jq -r --argjson cursor "${cursor:-0}" '[ $cursor, .[].id ] | max' <<< "$comments") || return
    record_initial blocked "$reason" "$nonce" - "$cursor" || return
    message+=$'\n\nIssueがOpenで着手許可（`agent:ready` または親Issueの承認）があり、対応PRがなければ、新しいコメントの先頭行に `/agent retry` と書いて再開できます。'
    status_write "$notice" "$message"$'\n\n'"$marker"$'\n'"$(status_marker initial)" || return
    record_initial blocked "$reason" "$nonce" sent "$cursor" || return
    rm -f -- "$job/initial-start"
    return
  fi
  rm -f -- "$job/initial-start" || return
  notice_id=$(jq -r '.id' <<< "$notice") || return
  case $delivery in
    -|sent) record_initial blocked "$reason" "$nonce" "$notice_id" "${cursor:-0}" || return ;;
    "$notice_id") ;;
    *) return 0 ;;
  esac
  command_id=$(jq -r --argjson notice "$notice" --argjson cursor "${cursor:-0}" '
    map(select(.id > $notice.id and .id > $cursor and .created_at >= $notice.updated_at and
      .created_at == .updated_at and .user.type == "User" and (.user.login | ascii_downcase) == "ydog-1" and
      (.body | split("\n") | first | sub("\r$"; "") == "/agent retry"))) | max_by(.id) | .id // empty
  ' <<< "$comments") || return
  [[ -n $command_id ]] || return 0
  fresh=$(issue_snapshot "$number") || return
  retry_authorized "$fresh" || return 0
  # Store consumption and permission to run in the same journal replacement.
  local retry_rc=0
  rearm_initial "$command_id" "$fresh" || retry_rc=$?
  # A competing reservation leaves the command unused for a later pass.
  return "$((retry_rc == 2))"
)

reconcile_issues() (
  lock_initial_repo || return "$(( $? == 2 ))"
  local dir number failed=0
  for dir in "$state/jobs/$repo/issue-"*; do
    number=${dir##*/issue-}
    valid_number "$number" || continue
    if ! reconcile_issue; then
      log "$repo Issue #$number: GitHub retry reconciliation deferred"
      failed=1
    fi
  done
  return "$failed"
)

review_result_matches() {
  jq -e --argjson reviewed "$1" '
    .trusted == true and .state == "OPEN" and
    ([.head, .base, .baseOid, .headRef] == ($reviewed | [.head, .base, .baseOid, .headRef]))
  ' <<< "$2" >/dev/null
}

snapshot_event() {
  role='' id='' event='' delivery_only=0 repair_generation='' repair_owner=''
  if [[ $kind == issue ]]; then
    issue_needs_pr "$snap" || return "$?"
    pending issue "$number" initial || return 1
    # Recheck before dispatch if this is a retry or a prior attempt exists.
    initial_attempt_pr_state_ready "$snap" || return "$?"
    return 0
  else
    jq -e '.trusted == true' <<< "$snap" >/dev/null || return 1
    if pr_has_abandoned_initial "$snap"; then return 1; fi
    case $(jq -r '.state' <<< "$snap") in
      MERGED) return 3 ;;
      OPEN) ;;
      *) return 1 ;;
    esac
    local issue repair review plan saved='' saved_event=''
    result_file=$state/jobs/$repo/pr-$number/review-result.pending
    issue=$(jq -r '.issue // empty' <<< "$snap")
    repair=$(jq -r '.repair // empty' <<< "$snap")
    review=$(jq -r '.review // empty' <<< "$snap")
    if valid_number "$issue"; then
      plan=$(repair_plan "$repair" "$issue") || return 2
      if [[ -n $repair ]] && jq -e '.reason == "admit"' <<< "$plan" >/dev/null &&
        pending issue "$issue" "pr:$number:repair:$repair" "repair-$number-"; then
        repair_generation=$(jq -er '.reservation.index' <<< "$plan") || return 2
        repair_owner=$(jq -cr '.ownerAuthorization // empty' <<< "$plan") || return 2
        return 0
      fi
    fi
    if [[ -n $review ]] && merge_pending "$review"; then return 0; fi
    if [[ -f $result_file ]]; then
      saved=$(<"$result_file") || return 2
      saved_event=$(jq -er '.event | select(test("^[a-f0-9]{64}$"))' <<< "$saved") || return 2
    fi
    if [[ -n $review && ! -f $record.merge ]] && pending pr "$number" "review:$review" && [[ $event != "$saved_event" ]]; then
      return 0
    fi
    if [[ -n $saved_event ]] && review_result_matches "$saved" "$snap"; then
      select_record pr "$number" "deliver-review:$saved_event"
      delivery_only=1
      return 0
    fi
  fi
  return 1
}

worktree_path() { printf '%s/worktrees/%s/%s-%s' "$state" "$repo" "$1" "$2"; }

git_local() { git -c core.hooksPath=/dev/null "$@"; }

repo_dir() {
  local root origin
  root=$(ghq root) || return
  clone=$root/github.com/$repo
  url=https://github.com/$repo.git
  origin=$(git_local -C "$clone" config --get remote.origin.url) || return
  case $origin in
    "$url"|"${url%.git}"|"git@github.com:$repo.git"|"git@github.com:$repo"|"ssh://git@github.com/$repo.git"|"ssh://git@github.com/$repo") ;;
    *) log "unexpected origin for $repo"; return 1 ;;
  esac
  common=$(git_local -C "$clone" rev-parse --path-format=absolute --git-common-dir) || return
}

owned_tree() {
  local top shared
  [[ -f $1/owned && -d $2 && ! -L $2 ]] || return 1
  top=$(git_local -C "$2" rev-parse --show-toplevel) || return
  shared=$(git_local -C "$2" rev-parse --path-format=absolute --git-common-dir) || return
  [[ $top == "$2" && $shared == "$common" ]]
}

clean_tree() {
  local status
  status=$(git_local -C "$1" status --porcelain --untracked-files=all --ignored) || return
  [[ -z $status ]]
}

# Status 2 means a verified ref moved, not a failed worktree preparation.
fetch_tree_refs() {
  local ref expected_base
  repo_dir || return 1
  base=$(jq -er '.base' <<< "$snap") || return 1
  ref=$base
  if [[ $kind == pr ]]; then
    head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$snap") || return 1
    expected_base=$(jq -er '.baseOid | select(test("^[a-f0-9]{40}$"))' <<< "$snap") || return 1
    ref=$(jq -er '.headRef' <<< "$snap") || return 1
    [[ $role == pr || $ref == "$branch" ]] || return 1
  fi
  git check-ref-format "refs/heads/$ref" || return 1
  git check-ref-format "refs/heads/$base" || return 1
  # Do not use the shared FETCH_HEAD across worktrees.
  local fetched="refs/issue-dev/fetched/$role-$id"
  local -a fetch=(git -c core.hooksPath=/dev/null)
  if [[ $kind == pr && $role == issue ]]; then fetch=(timeout --kill-after=5s 90s "${fetch[@]}"); fi
  "${fetch[@]}" -C "$clone" fetch --no-tags --no-write-fetch-head "$url" \
    "+refs/heads/$ref:$fetched/head" "+refs/heads/$base:$fetched/base" || return 1
  target=$(git_local -C "$clone" rev-parse "$fetched/head^{commit}") || return 1
  base_head=$(git_local -C "$clone" rev-parse "$fetched/base^{commit}") || return 1
  if [[ $kind == pr && $expected_base != "$base_head" ]]; then
    log "$repo base $base moved before checkout; defer to next poll"
    return 2
  fi
  if [[ $kind == pr && $head != "$target" ]]; then
    log "$repo PR #$number moved before checkout; defer to next poll"
    return 2
  fi
}

# Status 3 means an unstarted initial checkout cannot safely include the base yet.
prepare_tree() {
  local local_head
  tree=$(worktree_path "$role" "$id")
  if [[ ! -f $job/owned ]]; then
    [[ ! -e $tree && ! -L $tree ]] || return 1
    if [[ $role == issue ]] && git_local -C "$clone" show-ref --verify --quiet "refs/heads/$branch"; then
      log "$repo already has $branch; refusing to adopt it"
      return 1
    fi
    touch "$job/owned" || return
  fi
  if [[ ! -e $tree && ! -L $tree ]]; then
    mkdir -p "$(dirname "$tree")" || return
    if [[ $role == pr ]]; then
      git_local -C "$clone" worktree add --detach "$tree" "$target" || return
    elif git_local -C "$clone" show-ref --verify --quiet "refs/heads/$branch"; then
      git_local -C "$clone" worktree add "$tree" "$branch" || return
    else
      git_local -C "$clone" worktree add -b "$branch" "$tree" "$target" || return
    fi
  fi
  owned_tree "$job" "$tree" || return
  local_head=$(git_local -C "$tree" rev-parse HEAD) || return
  if [[ $role == pr ]]; then
    [[ -z $(git_local -C "$tree" branch --show-current) ]] || return 1
    if [[ $local_head != "$target" ]]; then
      clean_tree "$tree" || { log "review worktree is not clean: $tree"; return 1; }
      git_local -C "$tree" switch --detach "$target" || return
    fi
    clean_tree "$tree" || { log "review worktree is not clean: $tree"; return 1; }
  else
    [[ $(git_local -C "$tree" symbolic-ref --short HEAD) == "$branch" ]] || return 1
    if [[ $kind == pr ]] && ! git_local -C "$tree" merge-base --is-ancestor "$target" "$local_head"; then
      clean_tree "$tree" || { log "implementation worktree is not clean: $tree"; return 1; }
      git_local -C "$tree" merge --ff-only "$target"
    elif [[ $kind == issue && ! -e $record ]] &&
      ! git_local -C "$tree" merge-base --is-ancestor "$target" "$local_head"; then
      # A dependency wait can leave a checkout but no initial attempt. Do not
      # start on a stale base, and do not overwrite local work to update it.
      clean_tree "$tree" &&
        git_local -C "$tree" merge-base --is-ancestor "$local_head" "$target" &&
        git_local -C "$tree" merge --ff-only "$target" || return 3
    fi
  fi
}

cleanup_one() (
  local type=$1 item=$2 merged_head=$3 dir path local_head
  dir=$state/jobs/$repo/$type-$item
  if [[ $type == issue ]] && initial_abandonment_exists "$item"; then return 0; fi
  path=$(worktree_path "$type" "$item")
  [[ -f $dir/owned && -d $path ]] || return 0
  exec 9>"$dir/lock"
  flock -n 9 || return 0
  owned_tree "$dir" "$path" || return 1
  local_head=$(git_local -C "$path" rev-parse HEAD) || return
  if ! clean_tree "$path" || ! git_local -C "$path" merge-base --is-ancestor "$local_head" "$merged_head"; then
    log "preserving dirty or divergent worktree: $path"
    return 0
  fi
  git_local -C "$clone" worktree remove "$path" || return
  log "removed merged worktree: $path"
)

cleanup_merged() {
  local issue merged_head
  if pr_has_abandoned_initial "$snap"; then return 0; fi
  issue=$(jq -r '.issue // empty' <<< "$snap")
  merged_head=$(jq -r '.head // empty' <<< "$snap")
  [[ $merged_head =~ ^[a-f0-9]{40}$ ]] || return 1
  repo_dir || return
  if ! git_local -C "$clone" cat-file -e "$merged_head^{commit}" 2>/dev/null; then
    git_local -C "$clone" fetch --no-tags --no-write-fetch-head "$url" "refs/pull/$number/head" || return
    git_local -C "$clone" cat-file -e "$merged_head^{commit}" || return
  fi
  cleanup_one pr "$number" "$merged_head" || return
  if valid_number "$issue"; then
    log "linked $repo Issue #$issue: $(jq -r '.issueState // "unknown"' <<< "$snap")"
    cleanup_one issue "$issue" "$merged_head"
  fi
}

select_event() {
  local rc=0
  if (($#)); then
    snap=$1
  elif [[ $kind == issue ]]; then
    snap=$(issue_snapshot "$number") || rc=2
  else
    snap=$(pr_snapshot "$number") || rc=2
  fi
  if ((rc == 0)); then snapshot_event || rc=$?; fi
  case $rc in
    0)
      dispatch=$event
      if [[ $kind == issue ]]; then
        local journal=''
        if [[ -f $record ]]; then journal=$(<"$record") || return 2; fi
        dispatch=$(digest "$event:$parent:$journal")
      else
        # Revalidate checkout identity even for repair signals that don't depend
        # on the base tip. Don't reset their journal or replay completed repairs.
        local revision
        revision=$(jq -c '[.head, .headRef, .base, .baseOid]' <<< "$snap") || return 2
        dispatch=$(digest "$event:$revision${repair_generation:+:$repair_generation}${repair_owner:+:$repair_owner}")
      fi
      return 0 ;;
    1) return 1 ;;
    3) cleanup_merged >&2 || log "cleanup failed for $repo PR #$number"; return 1 ;;
    *) log "snapshot unavailable: $repo $kind #$number"; return 2 ;;
  esac
}

try_merge() {
  local fresh response approved approved_head
  merge_enabled || return 0
  approved=$(<"$record.merge")
  fresh=$(pr_snapshot "$number") || { log "merge deferred: snapshot unavailable"; return 0; }
  if ! jq -e --argjson approved "$approved" '
    .trusted == true and .state == "OPEN" and .draft == false and .mergeReady == true and .repair == null
    and (.issue | type == "number") and $approved.status == "proposed"
    and ([.head, .base, .baseOid, .headRef, .issue, .review] ==
      ($approved | [.head, .base, .baseOid, .headRef, .issue, .review]))' <<< "$fresh" >/dev/null; then
    log "merge deferred: GitHub gates or revision changed for $repo PR #$number"
    return 0
  fi
  approved_head=$(jq -r '.head' <<< "$approved")
  [[ $approved_head =~ ^[a-f0-9]{40}$ ]] || return 1
  merge_enabled || return 0
  # A merge request can succeed even if the network drops the response. Never
  # automatically send a second PUT for this same decision.
  write_verdict sent "$approved"
  merge_enabled || { write_verdict proposed "$approved"; return 0; }
  if response=$(gh api --method PUT "repos/$repo/pulls/$number/merge" -f "sha=$approved_head" -f merge_method=squash 2>/dev/null) &&
    jq -e '.merged == true' <<< "$response" >/dev/null; then
    log "merged $repo PR #$number at $approved_head"
  else
    log "merge not confirmed for $repo PR #$number; check GitHub (no automatic retry of this verdict)"
  fi
}

render_review_result() {
  local line=$1 prefix="REVIEW-RESULT $head " verdict message gaps
  [[ $line == "$prefix"* ]] || return 0
  verdict=${line#"$prefix"}
  message='**自動レビュー: 完了**'$'\n\n'"レビュー対象: \`$head\`"$'\n\n'
  case $verdict in
    NO-FINDINGS) message+='判定: **指摘なし**' ;;
    WITHHELD\ *)
      # Publish only fixed labels, never text copied from Pi's response or logs.
      gaps=$(jq -nr --arg gaps "${verdict#WITHHELD }" '
        {deployment:"デプロイ検証", device:"実機検証", "end-to-end":"E2E検証",
         tests:"必要なテスト", "head-evidence":"対象HEADでの検証証拠"} as $labels
        | ($gaps | split(",") | unique) as $keys
        | if ($keys | length) > 0 and all($keys[]; $labels[.] != null)
          then $keys | map($labels[.]) | join("、") else empty end
      ') || return
      [[ -n $gaps ]] || return 0
      message+="判定: **指摘なし・承認保留**"$'\n\n'"不足している検証: $gaps"
      ;;
    *) return 0 ;;
  esac
  printf '%s\n\n<!-- issue-dev:review-result:%s -->\n' "$message" "$head"
}

stage_review_result() {
  local message tmp
  message=$(render_review_result "$1") || return
  [[ -n $message ]] || return 0
  tmp=$(mktemp "$job/.result.XXXXXX") || return
  if ! jq -c --arg event "$event" --argjson attempts "$attempts" --arg body "$message" '
    {head, base, baseOid, headRef, event:$event, attempts:$attempts, body:$body}
  ' <<< "$snap" > "$tmp" || ! mv -T -- "$tmp" "$result_file"; then
    rm -f -- "$tmp"
    return 1
  fi
}

finish_saved_review() {
  # Recover a crash between saving the result and marking the Pi event done.
  local saved_event saved_head record attempts
  saved_event=$(jq -er '.event | select(test("^[a-f0-9]{64}$"))' <<< "$1") || return
  saved_head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$1") || return
  attempts=$(jq -er --argjson limit "$attempt_limit" '
    .attempts | select(type == "number" and floor == . and . >= 1 and . <= $limit)
  ' <<< "$1") || return
  record=$job/$saved_event.event
  record_result done result "$saved_head"
}

publish_review_result() {
  local reviewed=$1 reviewed_head marker message comments existing fresh started_event
  reviewed_head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$reviewed") || return
  message=$(jq -er '.body | select(type == "string")' <<< "$reviewed") || return
  marker="<!-- issue-dev:review-result:$reviewed_head -->"
  [[ -f $state/enabled ]] || return 1
  comments=$(issue_comments "$number") || return
  existing=$(status_comment review "$marker" "$comments") || return
  # Do this after listing comments, immediately before the GitHub write.
  fresh=$(pr_snapshot "$number") || return
  review_result_matches "$reviewed" "$fresh" || return 0
  status_write "$existing" "$message"$'\n\n'"$(status_marker review)" || return
  if [[ -f $job/review-start ]]; then
    read -r started_event _ < "$job/review-start" || return
    if [[ $started_event == "$(jq -r '.event' <<< "$reviewed")" ]]; then rm -f -- "$job/review-start"; fi
  fi
}

deliver_review_result() {
  local saved
  saved=$(<"$result_file") || return
  if publish_review_result "$saved"; then
    rm -f -- "$result_file"
  else
    log "review result comment not confirmed for $repo PR #$number; delivery deferred"
  fi
}

run_event() {
  local want_role=$1 want_id=$2 want_dispatch=$3
  local first_role=$role first_id=$id first_dispatch=$dispatch
  if [[ -n $want_role ]]; then
    [[ $role == "$want_role" && $id == "$want_id" && $dispatch == "$want_dispatch" ]] || return 0
  fi
  if [[ $kind == issue ]]; then
    lock_initial_repo || return "$(( $? == 2 ))"
    local slot_rc=0
    { initial_slot "$number" && initial_pr_inventory; } || slot_rc=$?
    if ((slot_rc)); then return "$((slot_rc == 2))"; fi
  else
    local pr_job=$state/jobs/$repo/pr-$number
    mkdir -p "$pr_job"
    exec 8>"$pr_job/reconcile.lock"
    flock -n 8 || return 0
  fi
  mkdir -p "$job"
  exec 9>"$job/lock"
  flock -n 9 || return 0
  # Re-read after claiming the stable role lock, not just when the poller saw it.
  local rc=0
  select_event || rc=$?
  if ((rc != 0)); then
    return "$((rc == 2))"
  fi
  [[ $role == "$first_role" && $id == "$first_id" && $dispatch == "$first_dispatch" ]] || return 0
  [[ -f $state/enabled ]] || return 0
  if ((delivery_only)); then
    finish_saved_review "$(<"$result_file")"
    deliver_review_result
    return
  fi
  if [[ $role == pr && -f $record.merge ]]; then
    exec > >(exec 8>&- 9>&-; tee -a "$job/$event-merge.log") 2>&1
    try_merge
    exec 9>&-
    if snap=$(pr_snapshot "$number") && jq -e '.trusted == true and .state == "MERGED"' <<< "$snap" >/dev/null; then
      cleanup_merged
    fi
    return 0
  fi
  local branch="issue-dev/issue-$id" base head base_head target fetch_status=0 prepare_status=0 fetch_log fetch_output=''
  local retry_closed=- retry_kind=ordinary repair_signal='' repair_timeout='' repair_reserved_at=''
  if [[ $kind == pr ]]; then
    head=$(jq -er '.head | select(test("^[a-f0-9]{40}$"))' <<< "$snap")
    if [[ $role == issue ]]; then repair_signal=$(jq -er '.repair' <<< "$snap") || return; fi
  else
    initial_retry_baseline "$record" || return 1
    if [[ ! -f $record ]]; then capture_initial_baseline "$snap" || return 1; fi
  fi
  # Buffer diagnostics until we know whether this preflight counts as an attempt.
  fetch_log=$(mktemp "$job/.fetch.XXXXXX")
  fetch_tree_refs > "$fetch_log" 2>&1 || fetch_status=$?
  if [[ $kind == issue || -n $repair_signal ]] && ((fetch_status == 0)); then
    prepare_tree >> "$fetch_log" 2>&1 || prepare_status=$?
  fi
  fetch_output=$(<"$fetch_log")
  rm -f -- "$fetch_log"
  if [[ $kind == pr ]] && ((fetch_status == 2)); then
    printf '%s\n' "$fetch_output" >&2
    return 0
  fi
  if [[ $kind == issue ]]; then
    # Checkout can take time. Verify eligibility and dependencies again while
    # holding the job lock, before journaling an attempt or executing Pi.
    local fresh expected_base
    expected_base=$(jq -er '.base' <<< "$snap") || return 1
    fresh=$(issue_snapshot "$number") || return 1
    [[ $(jq -r '.base' <<< "$fresh") == "$expected_base" ]] || return 0
    issue_needs_pr "$fresh" || return 0
    initial_slot "$number" "$number" && initial_pr_inventory || return 0
    initial_dependencies_ready || return 0
    fresh=$(issue_snapshot "$number") || return 1
    [[ $(jq -r '.base' <<< "$fresh") == "$expected_base" ]] || return 0
    issue_needs_pr "$fresh" || return 0
    [[ -f $state/enabled ]] || return 0
    local implementation
    implementation=$(initial_implementation "$fresh") || return 1
    if [[ $implementation == closed ]]; then
      # Preserve the first baseline even when a PR closes during preflight.
      # Existing journals are handled by reconciliation, without another try.
      if [[ ! -f $record ]]; then block_initial pr-closed 0 || return; fi
      return 0
    fi
    if ((prepare_status == 3)); then
      local reason='未試行のworktreeに最新ベースが含まれず、安全にfast-forwardできません。既存の作業は保持しました。'
      log "$repo Issue #$number: $reason"
      publish_task_status initial "**自動初回実装: worktreeの更新待ち**"$'\n\n'"$reason" '' create initial-wait ||
        log "$repo Issue #$number: worktree wait notification deferred"
      return 0
    fi
  fi
  if [[ $role == pr && -f $result_file ]]; then
    # A new review supersedes the pending result; never replay the older Pi run.
    finish_saved_review "$(<"$result_file")"
    rm -f -- "$result_file"
  fi
  local cursor=0
  if [[ -n $repair_signal ]]; then
    reserve_repair "$repair_signal" "$((fetch_status != 0 || prepare_status != 0))" || return "$(( $? != 2 ))"
  fi
  attempts=$((attempts + 1))
  if [[ $kind == issue ]]; then
    if [[ -f $record ]]; then read -r _ _ _ _ _ cursor _ < "$record"; fi
    local phase=-
    if ((fetch_status || prepare_status)); then phase=exited; fi
    record_initial started "$phase" - - "${cursor:-0}" || return
  else
    local phase=prepare
    if [[ -n $repair_signal ]] && ((fetch_status || prepare_status)); then phase=prepare-failed; fi
    record_result started "$phase" "$head" || return
  fi
  exec > >(exec 6>&- 8>&- 9>&-; tee "$job/$event-attempt-$attempts.log") 2>&1
  trap 'status=$?; log "worker exited with status $status"' EXIT
  log "$repo $role#$id event ${event:0:12} attempt $attempts"
  if [[ -n $fetch_output ]]; then printf '%s\n' "$fetch_output" >&2; fi
  ((fetch_status == 0)) || return "$fetch_status"
  ((prepare_status == 0)) || return "$prepare_status"
  if [[ $kind == pr && $role == pr ]]; then prepare_tree; fi

  local prompt role_prompt session sessions pi_path
  session="${repo//\//-}-$role-$id"
  sessions=$state/sessions/$repo/$role-$id
  mkdir -p "$sessions"
  if [[ $role == pr ]]; then
    role_prompt=review
    prompt="Review $repo PR #$number at HEAD $head against base $base at $base_head. Linked Issue: $(jq -r '.linkedIssue // .issue // "none"' <<< "$snap"). Review only this revision."
  else
    role_prompt=implement
    prompt="Work on $repo Issue #$id on branch issue-dev/issue-$id; default base is $base at $base_head."
    if [[ $kind == pr ]]; then
      prompt+=" Resume work for PR #$number (observed HEAD $head); inspect current trusted feedback, CI failures and mergeability, then address what is actionable now."
      if jq -e '.ciInfraConfirmed == true' <<< "$snap" >/dev/null; then
        prompt+=" A verified GitHub-hosted runner acquisition cancellation is not a source failure. Do not edit source to address that cancellation or request a rerun."
      fi
    else
      if [[ -n $parent ]]; then prompt+=" Initial authorization: autopilot parent #$parent."; fi
      prompt+=" Implement the issue and open its linked PR."
    fi
  fi
  if [[ $kind == pr ]]; then
    prompt+=" If this work cannot continue without confirmed manual intervention, end with the exact final line PR-STOP $head MANUAL-REQUIRED. Do not use it for pending CI, transient errors, or work limited only by this pass."
  fi
  # Non-interactive Pi has no scheduler and never owns the retry/merge decision.
  local pi_rc=0 duration=${ISSUE_DEV_TIMEOUT:-60m}
  if [[ -n $repair_signal ]]; then
    if ! duration=$(remaining_repair_time) || [[ ! -f $state/enabled ]]; then
      # The recovery grant is now durable. Leave it unresolved so the next
      # poll cannot take it as permission to launch without the owner's command.
      if [[ -z $repair_owner ]]; then record_result started prepare-failed "$head" || return; fi
      return 0
    fi
  fi
  (
    cd "$tree" || exit 1
    pi_path=$(type -P pi) && command -v timeout >/dev/null || exit 127
    timeout --kill-after=20s "$duration" python3 "$runtime_dir/start-pi.py" "$pi_path" -p --no-approve --no-extensions --no-mcp \
      --no-skills --no-prompt-templates --no-themes --no-context-files \
      --session-dir "$sessions" --session-id "$session" --name "$repo/$role#$id" \
      --append-system-prompt "$prompt_dir/$role_prompt.md" -- "$prompt"
  ) 3> >(observe_pi_start) | tee "$job/last.log" || pi_rc=$?
  if [[ $kind == issue ]]; then
    if ((pi_rc)); then
      record_initial started exited - - "${cursor:-0}" || return
      return "$pi_rc"
    fi
    finish_initial "${cursor:-0}"
    return
  fi
  if ((pi_rc)); then
    if [[ -n $repair_signal ]]; then record_repair_exit || return; fi
    return "$pi_rc"
  fi
  record_result started result "$head"
  local lines last_line result_line
  lines=$(jq -Rrs 'split("\n") | map(select(test("\\S"))) | .[-2:] | join("\n")' "$job/last.log")
  last_line=${lines##*$'\n'}
  if [[ $last_line == "PR-STOP $head MANUAL-REQUIRED" ]]; then
    record_result blocked pi "$head"
    return
  fi
  if [[ $role == pr ]]; then
    result_line=$last_line
    if [[ $last_line == "MERGE $head" ]]; then
      result_line=${lines%$'\n'*}
      [[ $result_line == "REVIEW-RESULT $head NO-FINDINGS" ]] || result_line=''
      if merge_enabled && jq -e '.issue | type == "number"' <<< "$snap" >/dev/null; then
        write_verdict proposed "$snap"
      else
        log "merge proposed but disabled or not linked to a managed Issue"
      fi
    fi
    stage_review_result "$result_line"
  fi
  record_result done result "$head"
  if [[ $role == pr && -f $result_file ]]; then deliver_review_result; fi
  if [[ -f $record.merge ]]; then try_merge; fi
  log "finished $repo $role#$id event ${event:0:12}"
  if [[ $role == pr ]]; then
    exec 9>&-
    if snap=$(pr_snapshot "$number") && jq -e '.trusted == true and .state == "MERGED"' <<< "$snap" >/dev/null; then
      cleanup_merged
    fi
  fi
}

reap() {
  local path item issue merged failed=0
  shopt -s nullglob
  for path in "$state/worktrees/$repo/"{issue,pr}-*; do
    item=${path##*/}
    issue=${item#*-}
    valid_number "$issue" || continue
    if [[ $item == issue-* ]]; then
      merged=$(merged_pr_for_issue "$issue") || { failed=1; continue; }
      valid_number "$merged" || continue
      number=$merged
    else
      number=$issue
    fi
    snap=$(pr_snapshot "$number") || { failed=1; continue; }
    if jq -e '.trusted == true and .state == "MERGED"' <<< "$snap" >/dev/null; then
      cleanup_merged || failed=1
    fi
  done
  return "$failed"
}

case ${1:-} in
  schedule-initial)
    repo=${2:-}
    allowed "$repo" || { log 'repository is not allowed'; exit 2; }
    schedule_initial
    ;;
  schedule-investigations)
    repo=${2:-}
    allowed "$repo" || { log 'repository is not allowed'; exit 2; }
    # shellcheck source=investigation.sh
    source "$runtime_dir/investigation.sh"
    schedule_investigations
    ;;
  verify-autopilot)
    repo=${2:-} parent=${3:-} number=${4:-}
    allowed "$repo" && valid_number "$parent" && valid_number "$number" || exit 2
    ! initial_abandonment_exists "$number" &&
      fresh=$(issue_snapshot "$number") && issue_needs_pr "$fresh" &&
      dependencies=$(issue_dependencies "$number") && jq -e '.ready == true' <<< "$dependencies" >/dev/null
    ;;
  retry-issue)
    repo=${2:-} number=${3:-}
    allowed "$repo" && valid_number "$number" || { log 'usage: issue-dev retry-issue OWNER/REPO NUMBER'; exit 2; }
    retry_issue
    ;;
  reconcile-issues)
    repo=${2:-}
    allowed "$repo" || { log 'repository is not allowed'; exit 2; }
    rc=0
    reconcile_issues || rc=1
    reconcile_pr_receipts || rc=1
    exit "$rc"
    ;;
  reap)
    repo=${2:-}
    allowed "$repo" || { log 'repository is not allowed'; exit 2; }
    reap
    ;;
  detect-issue|detect-pr|detect|run)
    action=$1 rc=0
    if [[ $action == detect-issue ]]; then
      repo=${2:-} kind=issue
      allowed "$repo" || { log 'repository is not allowed'; exit 2; }
      number=$(issue_candidate_number) && valid_number "$number" || { log "invalid Issue candidate for $repo"; exit 2; }
      select_event || rc=$?
    elif [[ $action == detect-pr ]]; then
      repo=${2:-} kind=pr
      allowed "$repo" || { log 'repository is not allowed'; exit 2; }
      candidate=$(pr_candidate_snapshot) || { log "invalid or incomplete PR candidate for $repo"; exit 2; }
      number=$(jq -er '.number' <<< "$candidate")
      valid_number "$number" || { log 'invalid PR number'; exit 2; }
      select_event "$candidate" || rc=$?
    else
      kind=${2:-} repo=${3:-} number=${4:-}
      [[ $kind == issue || $kind == pr ]] && allowed "$repo" && valid_number "$number" || { log 'invalid event'; exit 2; }
      if [[ $action == run && $kind == issue && -n ${8:-} ]]; then
        valid_number "$8" && [[ ${5:-} == issue && ${6:-} == "$number" && -n ${7:-} ]] || exit 2
        parent=$8
      fi
      select_event || rc=$?
    fi
    if [[ $kind == pr && $action != run && $rc != 2 ]]; then
      reconcile_pr_stops || log "$repo PR #$number: stop notification deferred"
    fi
    if ((rc != 0)); then exit "$((rc == 2))"; fi
    if [[ $action == run ]]; then
      run_event "${5:-}" "${6:-}" "${7:-}"
    else
      mkdir -p "$job"
      if [[ $kind == issue ]]; then
        lock_initial_repo || exit "$(( $? == 2 ))"
        initial_slot "$number" && initial_pr_inventory || exit "$(( $? == 2 ))"
        initial_candidate || exit 0
        exec 6>&-
      elif [[ $role == issue ]]; then
        queue_repair_worker
        exit
      else
        flock -n "$job/lock" true || exit 0
      fi
      launch_worker
    fi
    ;;
  *) log 'usage: issue-dev retry-issue OWNER/REPO NUMBER; issue-dev schedule-initial|schedule-investigations OWNER/REPO; issue-dev detect-issue|detect-pr OWNER/REPO < node.json; issue-dev detect|run issue|pr OWNER/REPO NUMBER; issue-dev reap OWNER/REPO'; exit 2 ;;
esac
