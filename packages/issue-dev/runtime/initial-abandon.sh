initial_abandonment_exists() {
  local path=$state/jobs/$repo/issue-$1/initial-abandoned
  [[ -e $path || -L $path ]]
}

pr_has_abandoned_initial() {
  local ref pr
  ref=$(jq -er 'select(.trusted == true) | .headRef | select(startswith("issue-dev/issue-"))' <<< "$1") || return 1
  ref=${ref#issue-dev/issue-}
  valid_number "$ref" && initial_abandonment_exists "$ref" || return 1
  if jq -e --argjson issue "$ref" '.issue == $issue' <<< "$1" >/dev/null; then return 0; fi
  pr=$(jq -er '.number' <<< "$1") && valid_number "$pr" || return 1
  jq -e --argjson pr "$pr" 'any(.target.implementations[]; .number == $pr)' \
    "$state/jobs/$repo/issue-$ref/initial-abandoned" >/dev/null 2>&1
}

# Return a verified target or null (ineligible). A failed or incomplete read
# is an error, never evidence that the issue or its PRs are settled.
initial_abandon_target() {
  local issue=$1 branch=issue-dev/issue-$1 response
  response=$(gh api graphql -F "query=@$runtime_dir/issue-abandon.graphql" -f "owner=${repo%%/*}" \
    -f "name=${repo#*/}" -F "number=$issue" -f "head=$branch") || return
  jq -cs --arg repo "$repo" --arg branch "$branch" --argjson issue "$issue" '
    def require($ok): if $ok then . else error("incomplete abandonment target") end;
    def text: type == "string" and length > 0;
    def timestamp: type == "string" and (try (fromdateiso8601 | todateiso8601) catch null) == .;
    def owner: .__typename == "User" and (.login | ascii_downcase) == "ydog-1";
    def repo_name: type == "string" and test("\\A[A-Za-z0-9-]+/[A-Za-z0-9_.-]+\\z");
    def same_repo: type == "string" and ascii_downcase == ($repo | ascii_downcase);
    def prs:
      require(.pageInfo.hasNextPage == false and (.nodes | type == "array" and length <= 100)
        and (.nodes | length) == .totalCount) | .nodes
      | require(all(.[]; (.number | type == "number" and floor == . and . >= 1 and . <= 9999999999)
          and (.state | IN("OPEN", "MERGED", "CLOSED"))));
    require(length == 1) | .[0] | require((has("errors") | not) or .errors == [])
    | .data.repository | require(.nameWithOwner | same_repo)
    | (.defaultBranchRef.name | require(text)) as $base
    | (.issue | require(.number == $issue and (.id | text) and (.state | IN("OPEN", "CLOSED"))
        and has("stateReason") and has("author") and has("closedAt"))) as $item
    | if ($item.author | owner | not) or $item.state != "CLOSED" or $item.stateReason != "NOT_PLANNED" then null
      else
        ($item.closedAt | require(timestamp)) as $closedAt
        | ($item.closedByPullRequestsReferences | prs
            | require(all(.[]; .repository.nameWithOwner | repo_name))
            | require(length == (unique_by([(.repository.nameWithOwner | ascii_downcase), .number]) | length))) as $linked
        | (.branchPRs | prs | require(length == (unique_by(.number) | length))
            | require(all(.[]; .headRefName == $branch and (.baseRefName | text) and has("author")
                and has("headRepository") and (.headRepository | . == null or (.nameWithOwner | repo_name))))
            | map(select(.headRepository == null or (.headRepository.nameWithOwner | same_repo)))) as $related
        | if any($related[]; .headRepository == null) or any($linked[], $related[]; .state != "CLOSED") then null
          else
            ([$related[] | select((.author | owner) and .baseRefName == $base)
              | require((.closedAt | timestamp) and (.headRefOid | type == "string" and test("\\A[0-9a-f]{40}\\z")))
              | {number, closedAt, head: .headRefOid}] | sort_by(.number)) as $implementations
            | if ($implementations | length) == 0 then null
              else {issueId: $item.id, closedAt: $closedAt, base: $base, implementations: $implementations,
                prs: ([$related[], ($linked[] | select(.repository.nameWithOwner | same_repo))] | map(.number) | unique)}
              end
          end
      end
  ' <<< "$response" 2>/dev/null
}

initial_abandon_journal() {
  local count status reason nonce delivery cursor parent retry_closed retry_kind extra journal_sum
  [[ -f $1 && ! -L $1 ]] || return 1
  jq -Res 'test("\\A[!-~]+( [!-~]+)*\n\\z")' "$1" >/dev/null || return 1
  read -r count status reason nonce delivery cursor parent retry_closed retry_kind extra < "$1" || return 1
  [[ $count =~ ^[0-9]$ && $count -le $attempt_limit && ${cursor:-0} =~ ^(0|[1-9][0-9]*)$ &&
     ( ${parent:--} == - || $parent =~ ^[1-9][0-9]{0,9}$ ) && -z $extra ]] || return 1
  case $status in
    blocked)
      [[ $reason == pr-closed && $nonce =~ ^[a-f0-9]{32}$ &&
         ( $delivery == - || $delivery == sent || $delivery =~ ^[1-9][0-9]*$ ) ]] || return 1 ;;
    done)
      [[ $count != 0 && ${reason:--} == - && ${nonce:--} == - && ${delivery:--} == - ]] || return 1 ;;
    *) return 1 ;;
  esac
  validate_initial_context && initial_abandon_issue_settled "$1" "$status" "$count" || return 1
  journal_sum=$(sha256sum < "$1") || return 1
  printf '%s\n' "${journal_sum%% *}"
}

# 0: verified terminal reservation, 1: absent, 2: present but unverifiable.
# The command is consumed once; later comment edits/deletion cannot rearm it.
initial_abandonment() {
  local issue=$1 dir=$state/jobs/$repo/issue-$1 path journal hash canonical target cursor
  path=$dir/initial-abandoned
  initial_abandonment_exists "$issue" || return 1
  [[ -f $path && ! -L $path ]] || return 2
  journal=$dir/$(digest initial).event
  hash=$(initial_abandon_journal "$journal") || return 2
  read -r _ _ _ _ _ cursor _ < "$journal" || return 2
  canonical=$(jq -cesS --arg repo "$repo" --argjson issue "$issue" --arg hash "$hash" --argjson cursor "${cursor:-0}" '
    def id: type == "number" and floor == . and . >= 1 and . <= 9007199254740991;
    def timestamp: type == "string" and (try (fromdateiso8601 | todateiso8601) catch null) == .;
    select(length == 1) | .[0]
    | select(keys == ["command", "issue", "journal", "repo", "target", "version"] and .version == 1
        and .repo == $repo and .issue == $issue and .journal == $hash
        and (.command | keys == ["at", "id", "node", "notice"] and (.id | id) and (.notice | id)
          and .id > .notice and .id > $cursor and (.node | type == "string" and length > 0) and (.at | timestamp)))
  ' "$path" 2>/dev/null) || return 2
  jq -Res --arg canonical "$canonical" '. == ($canonical + "\n")' "$path" >/dev/null || return 2
  target=$(initial_abandon_target "$issue") || return 2
  [[ $target != null ]] || return 2
  jq -e --argjson target "$target" '
    def timestamp: type == "string" and (try (fromdateiso8601 | todateiso8601) catch null) == .;
    def revisions: del(.closedAt, .implementations[].closedAt);
    [.target.closedAt, .target.implementations[].closedAt] as $closures
    | all($closures[]; timestamp) and .command.at > ($closures | max)
      and (.target | revisions) == ($target | revisions)
  ' <<< "$canonical" >/dev/null || return 2
}

initial_abandon_command() {
  local target=$1 comments=$2 notice=$3 command node response
  command=$(jq -c --argjson notice "$notice" --argjson cursor "${cursor:-0}" --argjson target "$target" '
    if $notice == null then null
    else
      ([$target.closedAt, $target.implementations[].closedAt, $notice.updated_at] | max) as $after
      | map(select(.id > $notice.id and .id > $cursor and .id <= 9007199254740991
          and .created_at > $after and .created_at == .updated_at and .body == "/agent abandon"
          and .user.type == "User" and (.user.login | ascii_downcase) == "ydog-1")
        | {id, at: .created_at, node: .node_id, notice: $notice.id}) | max_by(.id)
    end
  ' <<< "$comments") || return 2
  [[ $command != null ]] || return 1
  node=$(jq -er '.node | select(type == "string" and length > 0)' <<< "$command") || return 2
  response=$(gh api graphql -F "query=@$runtime_dir/issue-abandon-command.graphql" -f "id=$node") || return 2
  local eligible
  eligible=$(jq -cs --argjson command "$command" --argjson target "$target" '
    if length != 1 or (.[0] | has("errors") and .errors != []) or (.[0].data | has("node") | not)
      then error("incomplete command read") else .[0].data.node end
    | (.__typename == "IssueComment" and .id == $command.node and .issue.id == $target.issueId
      and .createdAt == $command.at and .body == "/agent abandon" and .isMinimized == false
      and has("lastEditedAt") and .lastEditedAt == null and .includesCreatedEdit == false
      and .author.__typename == "User" and (.author.login | ascii_downcase) == "ydog-1")
  ' <<< "$response" 2>/dev/null) || return 2
  [[ $eligible == true ]] || return 1
  printf '%s\n' "$command"
}

initial_abandon_issue_settled() {
  local dir=${1%/*} event=${1##*/} status=$2 count=$3 receipt
  receipt=$dir/initial-start
  [[ ! -e $dir/initial-completion-pending && ! -L $dir/initial-completion-pending ]] || return 1
  if [[ -e $receipt || -L $receipt ]]; then
    # A done record proves that this attempt returned and recorded a PR.
    # Require a matching receipt, and retain it verbatim.
    [[ $status == done && -f $receipt && ! -L $receipt ]] &&
      jq -Res --arg expected "${event%.event} $count -" '. == ($expected + "\n")' "$receipt" >/dev/null || return 1
  fi
}

# Hold the same PR locks as review, repair, merge, and receipt reconciliation.
# Paths belong to the current subshell; the locks stay held until it exits.
initial_abandon_lock_prs() {
  local pr dir fd artifact numbers
  numbers=$(jq -r '.prs[]' <<< "$1") || return 1
  for pr in $numbers; do
    dir=$state/jobs/$repo/pr-$pr
    mkdir -p -- "$dir" || return 1
    for artifact in reconcile.lock lock repair-queue.lock; do
      exec {fd}<>"$dir/$artifact" && flock -n "$fd" || return 1
    done
    for artifact in review-start repair-start review-result.pending; do
      [[ ! -e $dir/$artifact && ! -L $dir/$artifact ]] || return 1
    done
    initial_abandon_pr_handoff_settled "$dir/repair-queued" && initial_abandon_pr_journals "$pr" || return 1
  done
}

initial_abandon_pr_handoff_settled() {
  local path=$1 at now
  if [[ ! -e $path && ! -L $path ]]; then return 0; fi
  [[ -f $path && ! -L $path ]] || return 1
  at=$(jq -Rers 'capture("\\A[0-9a-f]{64} (?<at>[1-9][0-9]{0,9})\n\\z").at' "$path") || return 1
  now=$(date +%s) || return 1
  ((now - at > 300))
}

# The PR locks exclude active execution; they don't resolve a lost result or
# a repair reservation that was persisted before its journal was updated.
initial_abandon_pr_journals() {
  python3 - "$runtime_dir/repair-policy.py" "$state/jobs/$repo" "$1" <<'PY'
from pathlib import Path
import runpy
import sys

policy_file, jobs_path, pr = sys.argv[1:]
jobs = Path(jobs_path)
policy = runpy.run_path(policy_file)
try:
    for path in (jobs / f"pr-{pr}").glob("*.event"):
        lines = path.read_text().splitlines()
        fields = lines[0].split() if len(lines) == 1 else []
        if not policy["HASH"].fullmatch(path.stem) or not fields or fields[0] not in {"1", "2", "3"}:
            sys.exit(1)
        if fields[1:] == ["done"]:
            continue  # Pre-phase review journal.
        if len(fields) != 4 or tuple(fields[1:3]) not in {("done", "result"), ("blocked", "pi")} or not policy["OID"].fullmatch(fields[3]):
            sys.exit(1)
    for job in jobs.glob("issue-*"):
        events, passes = policy["journals"](job, pr)
        admitted = {record["event"] for record in passes}
        if any(status == "started" and (phase not in policy["RETRYABLE_PHASES"] or event not in admitted)
               for event, (_, status, phase, _) in events.items()):
            sys.exit(1)
        # Check reservation accounting before consulting the policy's result;
        # an all-zero new event cannot be mistaken for a resumed attempt.
        if passes and policy["decide"](job, pr, "", {"head": passes[-1]["head"]}, 0, passes[-1]["at"], "60m")["reason"] == "unknown-start":
            sys.exit(1)
except (KeyError, OSError, TypeError, ValueError):
    sys.exit(1)
PY
}

initial_abandon_herdr_idle() {
  local numbers pr tab live
  numbers=$(jq -r '.prs[]' <<< "$1") || return 1
  local -a tabs=("issue#$number")
  for pr in $numbers; do tabs+=("pr#$pr"); done
  for tab in "${tabs[@]}"; do
    live=$(timeout --kill-after=1s 10s hc ls --json --label "herdr.tab=$repo/$tab") || return 1
    jq -es 'length == 1 and (.[0].terminals | type == "array" and length == 0)' <<< "$live" >/dev/null || return 1
  done
}

initial_abandon_notice() {
  local existing
  existing=$(status_comment initial '' "$2") || return 1
  jq -c --arg pinned "$1" 'select((.body // "" | split("\n") | index($pinned)) != null)' <<< "$existing"
}

publish_initial_abandoned() {
  local prs
  prs=$(jq -er '[.target.implementations[].number | "#\(.)"] | join(", ")' "$job/initial-abandoned") || return 1
  [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
  publish_task_status initial '**自動初回実装: 放棄済み**'$'\n\n'"オーナーの指示で予約を終了しました。未マージの実装PR: $prs。完了や再試行にはなりません。" ''
}

# The initial repository and issue locks are already held by reconciliation.
reconcile_initial_abandonment() (
  local target fresh notice comments command hash marker revision message tmp rc=0
  hash=$(initial_abandon_journal "$record") || return 0
  target=$(initial_abandon_target "$number") || return 1
  [[ $target != null ]] || return 0
  jq -e --argjson baseline "${retry_closed/#-/[]}" '
    any(.implementations[]; "\(.number)@\(.closedAt)" as $closure | ($baseline | index($closure)) == null)
  ' <<< "$target" >/dev/null || return 0
  revision=$(digest "$hash:$target") || return 1
  marker="<!-- issue-dev:abandon:$revision -->"
  comments=$(issue_comments "$number") || return 1
  notice=$(initial_abandon_notice "$marker" "$comments") || return 1
  if [[ -n $notice ]]; then
    command=$(initial_abandon_command "$target" "$comments" "$notice") || rc=$?
    if ((rc)); then return "$((rc == 2))"; fi
  fi
  [[ $(gh api user --jq .login 2>/dev/null) == yDog-1 ]] || return 1
  initial_abandon_lock_prs "$target" && initial_abandon_herdr_idle "$target" || return 0
  # Revalidate GitHub after taking the PR locks, before publishing or consuming.
  comments=$(issue_comments "$number") || return 1
  local confirmed_notice
  confirmed_notice=$(initial_abandon_notice "$marker" "$comments") || return 1
  if [[ -z $notice ]]; then
    [[ -z $confirmed_notice ]] || return 0
    fresh=$(initial_abandon_target "$number") || return 1
    [[ $target == "$fresh" && -f $state/enabled ]] || return 0
    local current prs
    current=$(status_comment initial '' "$comments") || return 1
    prs=$(jq -r '.implementations[] | "- #\(.number) (`\(.head)`)"' <<< "$target") || return 1
    message='**自動初回実装: 未マージで停止**'$'\n\n''終了した実装PR:'$'\n'"$prs"
    message+=$'\n\n''予約を放棄するには、オーナーがこの通知の後に `/agent abandon` だけを新しいコメントとして投稿してください。'
    status_write "$current" "$message"$'\n\n'"$marker"$'\n'"$(status_marker initial)"
    return
  fi
  [[ $confirmed_notice == "$notice" ]] || return 0
  local confirmed
  confirmed=$(initial_abandon_command "$target" "$comments" "$notice") || rc=$?
  if ((rc)); then return "$((rc == 2))"; fi
  [[ $command == "$confirmed" ]] || return 0
  fresh=$(initial_abandon_target "$number") || return 1
  [[ $target == "$fresh" && -f $state/enabled ]] || return 0
  tmp=$(mktemp "$job/.initial-abandoned.XXXXXX") || return 1
  if ! jq -cnS --arg repo "$repo" --argjson issue "$number" --arg journal "$hash" \
    --argjson target "$target" --argjson command "$command" \
    '{version: 1, repo: $repo, issue: $issue, journal: $journal, target: $target, command: $command}' > "$tmp" ||
    ! ln -T -- "$tmp" "$job/initial-abandoned"; then rc=1; fi
  rm -f -- "$tmp"
  ((rc == 0)) || return 1
  log "$repo Issue #$number: initial implementation abandoned by owner"
  publish_initial_abandoned
)
