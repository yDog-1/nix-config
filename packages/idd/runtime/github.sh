# Sourced by the controller; GH credentials and repository are inherited.
_issue_dev_pr_retry_delay() {
  local status=$1 line name delay='' remaining='' value
  while IFS= read -r line; do
    line=${line%$'\r'}
    [[ $line =~ ^[a-zA-Z0-9_-]+: ]] || return 1
    value=${line#*:}
    name=${line%%:*}
    case ${name,,} in
      retry-after)
        [[ -z $delay && $value =~ ^[[:blank:]]*([0-2])[[:blank:]]*$ ]] || return 1
        delay=${BASH_REMATCH[1]}
        ;;
      x-ratelimit-remaining)
        [[ -z $remaining && $value =~ ^[[:blank:]]*[1-9][0-9]*[[:blank:]]*$ ]] || return 1
        remaining=$value
        ;;
    esac
  done
  case $status in
    502|503|504) printf '%s\n' "${delay:-1}" ;;
    429) [[ -n $delay ]] && printf '%s\n' "$delay" ;;
    *) return 1 ;;
  esac
}

# Only the fixed, read-only single-PR query uses HTTP metadata for retries.
# The observer's gh shell wrapper already has its own timeout; preserve its
# single-shot behavior (and the in-process gh fixtures' calling convention).
_issue_dev_read_pr() {
  if [[ $(type -t gh) == function ]]; then
    gh api graphql "$@"
    return
  fi
  local response line status headers delay rc attempt
  for attempt in 1 2; do
    rc=0
    response=$(
      rc=0
      timeout --kill-after=1s 5s gh api graphql "$@" --include || rc=$?
      printf '\n.' # Preserve the header terminator even if gh prints no body.
      exit "$rc"
    ) || rc=$?
    response=${response%$'\n.'}
    if [[ $response != HTTP/* ]]; then
      ((rc == 0)) || return "$rc"
      printf '%s\n' "$response"
      return
    fi
    # gh emits a LF status line and CRLF headers. Read through the first
    # blank line without treating anything in the JSON body as metadata.
    line=${response%%$'\n'*}
    [[ ${line%$'\r'} =~ ^HTTP/[0-9.]+\ ([0-9]{3})(\ [^[:cntrl:]]*)?$ ]] || return 1
    status=${BASH_REMATCH[1]} headers=''
    response=${response#*$'\n'}
    while [[ $response == *$'\n'* ]]; do
      line=${response%%$'\n'*}
      response=${response#*$'\n'}
      [[ -n ${line%$'\r'} ]] || break
      headers+="$line"$'\n'
    done
    [[ -z ${line%$'\r'} ]] || return 1
    if ((rc == 0)); then
      [[ $status == 2[0-9][0-9] ]] || return 1
      printf '%s\n' "$response"
      return
    fi
    # gh uses 1 for API failures. A watchdog timeout/kill must not retry,
    # even if the process already printed a retryable status line.
    ((rc == 1 && attempt == 1)) || return "$rc"
    delay=$(printf '%s' "$headers" | _issue_dev_pr_retry_delay "$status") || return "$rc"
    if [[ $delay != 0 ]]; then sleep "$delay" || return 1; fi
  done
}

_issue_dev_snapshot() {
  local kind=$1 requested=$2 query=$1 response
  shift 2
  if [[ $kind == merged ]]; then query=issue; fi
  local number_arg=()
  if [[ -n $requested ]]; then number_arg=(-F "number=$requested"); fi
  local args=(-F "query=@$runtime_dir/$query.graphql" -f "owner=${repo%%/*}"
    -f "name=${repo#*/}" "${number_arg[@]}" "$@")
  if [[ $kind == pr ]]; then
    response=$(_issue_dev_read_pr "${args[@]}") || return
  else
    response=$(gh api graphql "${args[@]}") || return
  fi
  _issue_dev_normalize "$kind" "$requested" "${ordinary_check_policy:-null}" <<<"$response"
} 2>/dev/null

# Complete an overflowing Conversation connection without dropping owner
# commands or changing their GraphQL IDs and edit timestamps. Other incomplete
# connections still fail closed in the normalizer.
_issue_dev_complete_pr_comments() {
  local kind=$1 requested=$2 original page_number pages
  original=$(jq -ces 'select(length == 1) | .[0]') || return
  page_number=$(jq -er --arg kind "$kind" --arg repo "$repo" --arg requested "$requested" '
    if $kind == "pr" then .data.repository.pullRequest else . end
    | if .comments.pageInfo.hasNextPage == true then
        select((.repository.nameWithOwner | ascii_downcase) == ($repo | ascii_downcase))
        | .number | select(type == "number" and floor == . and . >= 1 and . <= 9999999999)
        | tostring | select($requested == "" or . == $requested)
      else "" end
  ' <<< "$original") || return
  if [[ -z $page_number ]]; then
    printf '%s\n' "$original"
    return
  fi
  # Bound the entire paginated read. Do not retry a batch without unambiguous
  # status and rate-limit metadata for the particular page that failed.
  local gh_command=(gh)
  if [[ $(type -t gh) != function ]]; then gh_command=(timeout --kill-after=1s 10s gh); fi
  pages=$("${gh_command[@]}" api graphql --paginate --slurp -F "query=@$runtime_dir/pr-comments.graphql" \
    -f "owner=${repo%%/*}" -f "name=${repo#*/}" -F "number=$page_number") || return
  printf '%s\n%s\n' "$original" "$pages" | jq -ces --arg kind "$kind" --arg repo "$repo" '
    def require($ok): if $ok then . else error("incomplete PR comment pagination") end;
    def identity: [.number, .state, .headRefOid, .headRefName, .baseRefOid, .baseRefName];
    def pr: if $kind == "pr" then .data.repository.pullRequest else . end;
    def write_comments($complete):
      if $kind == "pr" then .data.repository.pullRequest.comments = $complete else .comments = $complete end;
    require(length == 2 and (.[1] | type == "array" and length > 1))
    | (.[0] | pr) as $original
    | (.[1] | map(
        require((has("errors") | not) or .errors == [])
        | .data.repository
        | require((.nameWithOwner | ascii_downcase) == ($repo | ascii_downcase)
            and .defaultBranchRef == $original.repository.defaultBranchRef)
        | .pullRequest
        | require(identity == ($original | identity))
        | .comments
        | require(.totalCount == $original.comments.totalCount and (.nodes | type == "array" and length > 0))
      )) as $pages
    | require($pages[0].nodes == $original.comments.nodes and $pages[-1].pageInfo.hasNextPage == false
        and all($pages[:-1][]; .pageInfo.hasNextPage == true))
    | ($pages | map(.nodes) | add) as $nodes
    | require(($nodes | length) == $original.comments.totalCount
        and ($nodes | group_by(.id) | all(.[]; length == 1)))
    | .[0] | write_comments({pageInfo:{hasNextPage:false},nodes:$nodes})
  '
}

_issue_dev_normalize() {
  local kind=$1 requested=$2
  if [[ $kind == pr || $kind == pr-candidate ]]; then
    _issue_dev_complete_pr_comments "$kind" "$requested" || return
  else
    # No fallback is needed for Issue snapshots.
    jq -ces 'select(length == 1) | .[0]'
  fi | jq -ces --arg kind "$kind" --arg repo "$repo" --arg number "$requested" --arg head "issue-dev/issue-$requested" \
    --argjson checkPolicy "${3:-null}" -f "$runtime_dir/github.jq"
} 2>/dev/null

issue_snapshot() {
  _issue_dev_snapshot issue "$1" -f "head=issue-dev/issue-$1"
}

issue_candidate_number() {
  jq -ers --arg repo "$repo" '
    select(length == 1) | .[0]
    | select((.repository.nameWithOwner | ascii_downcase) == ($repo | ascii_downcase))
    | .number | select(type == "number" and . >= 1 and . <= 9999999999 and floor == .)
  ' 2>/dev/null
}

_issue_dev_dependency_report() {
  python3 - "$repo" "${state:-}" "${config_dir:-}" 3<<< "$1" <<'PY'
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import sys


@contextmanager
def directory(path, parent=None, *, listing=False, missing_ok=False):
    flags = os.O_DIRECTORY | (os.O_RDONLY if listing else os.O_PATH)
    if parent is not None:
        flags |= os.O_NOFOLLOW
    try:
        fd = os.open(path, flags, dir_fd=parent)
    except FileNotFoundError:
        if not missing_ok:
            raise
        yield None
    else:
        try:
            yield fd
        finally:
            os.close(fd)


def matching_names(fd, wanted):
    return [name for name in os.listdir(fd) if name.isascii() and name.lower() == wanted]


def marker_absent(state, repository, number):
    # The allowlist can change casing without moving older job records. List
    # only the owner/repo namespaces, and check the exact issue in each match.
    owner, name = repository.split("/")
    try:
        with directory(state, missing_ok=True) as root:
            if root is None:
                return True
            with directory("jobs", root, listing=True, missing_ok=True) as jobs:
                if jobs is None:
                    return True
                for owner_name in matching_names(jobs, owner):
                    with directory(owner_name, jobs, listing=True) as owner_dir:
                        for repo_name in matching_names(owner_dir, name):
                            with directory(repo_name, owner_dir) as repo_dir:
                                with directory(f"issue-{number}", repo_dir, missing_ok=True) as issue:
                                    if issue is None:
                                        continue
                                    try:
                                        os.lstat("initial-abandoned", dir_fd=issue)
                                    except FileNotFoundError:
                                        continue
                                    return False
    except OSError:
        return False
    return True


repo, state, config = sys.argv[1:]
with os.fdopen(3) as snapshot:
    report = json.load(snapshot)
candidates = report.pop("candidates")
if state:
    managed = re.compile(r"ydog-1/[a-z0-9_][a-z0-9_.-]*", re.ASCII | re.IGNORECASE)
    candidates = [(ref.lower(), number, url) for ref, number, url in candidates if managed.fullmatch(ref)]
    repos = {repo} if not config else set()
    allowlist_read = True
    if config and candidates:
        try:
            allowlist = Path(config) / "repos"
            if not allowlist.is_file():
                raise OSError("repository allowlist is not a regular file")
            repos.update(allowlist.read_bytes().decode("ascii").split("\n"))
        except (OSError, UnicodeError):
            allowlist_read = False
    for ref, number, url in candidates:
        configured = any(managed.fullmatch(name) and name.lower() == ref for name in repos)
        if (not allowlist_read or (ref == repo.lower() and not configured)
                or (configured and not marker_absent(state, ref, number))):
            report["links"].append(url)
report["links"] = sorted(set(report["links"]))
report["ready"] = report["complete"] and not report["links"]
print(json.dumps(report, separators=(",", ":")))
PY
}

issue_dependencies() {
  local response normalized
  response=$(gh api graphql -F "query=@$runtime_dir/issue-dependencies.graphql" \
    -f "owner=${repo%%/*}" -f "name=${repo#*/}" -F "number=$1") || return
  normalized=$(jq -ces --arg repo "$repo" --arg number "$1" '
    def text: type == "string" and length > 0;
    def reference:
      (.repository.nameWithOwner | type == "string" and test("\\A[A-Za-z0-9-]+/[A-Za-z0-9_.-]+\\z"))
      and (.repository.id | text) and (.id | text)
      and (.number | type == "number" and . >= 1 and . <= 9999999999 and floor == .)
      and ((.url | ascii_downcase) == ("https://github.com/\(.repository.nameWithOwner)/issues/\(.number)" | ascii_downcase));
    def known_state:
      has("stateReason") and (.stateReason | IN(null, "REOPENED", "COMPLETED", "NOT_PLANNED", "DUPLICATE"))
      and (.state | IN("OPEN", "CLOSED"));
    def completed: .state == "CLOSED" and .stateReason == "COMPLETED";
    select(length == 1) | .[0]
    | select((has("errors") | not) or .errors == [])
    | .data.repository.issue
    | select(.number == ($number | tonumber) and (.repository.nameWithOwner | ascii_downcase) == ($repo | ascii_downcase))
    | .blockedBy as $connection
    | [$connection.nodes[]? | select(try reference catch false)] as $refs
    | (($connection.nodes | type == "array" and length <= 10 and length == ($refs | length))
        and $connection.totalCount == ($refs | length)
        and $connection.pageInfo.hasNextPage == false
        and (if ($refs | length) == 0 then ($connection.pageInfo | has("endCursor") and .endCursor == null)
             else ($connection.pageInfo.endCursor | text) end)
        and ($refs | all(.[]; known_state)
          and (unique_by(.id) | length) == length
          and (unique_by([.repository.id, .number]) | length) == length
          and (unique_by(.url | ascii_downcase) | length) == length)) as $complete
    | {complete: $complete,
       links: [$refs[] | select(($complete and completed) | not) | .url],
       candidates: [select($complete) | $refs[] | select(completed) | [.repository.nameWithOwner, (.number | floor), .url]]}
  ' <<< "$response") || return
  _issue_dev_dependency_report "$normalized"
} 2>/dev/null

issue_comments() {
  local response
  response=$(gh api --paginate --slurp "repos/$repo/issues/$1/comments") || return
  jq -ces '
    def timestamp:
      type == "string" and (try (fromdateiso8601 | todateiso8601) catch null) == .;
    def comment:
      type == "object"
      and (.id | type == "number" and isfinite and . > 0 and floor == .)
      and (.created_at | timestamp)
      and (.updated_at | timestamp)
      and (.body | type == "string")
      and has("user")
      and (.user | . == null or (type == "object" and (.type | type == "string") and (.login | type == "string")));
    if length != 1 or (.[0] | type != "array" or length == 0) then error("invalid comment response") else .[0] end
    | if all(.[]; type == "array" and all(.[]; comment)) then add else error("invalid comment page") end
    | if all(group_by(.id)[]; length == 1) then . else error("duplicate comment id") end
  ' <<<"$response"
} 2>/dev/null

post_issue_comment() {
  gh api --method POST "repos/$repo/issues/$1/comments" -f "body=$2" >/dev/null 2>&1
}

update_issue_comment() {
  gh api --method PATCH "repos/$repo/issues/comments/$1" -f "body=$2" >/dev/null 2>&1
}

merged_pr_for_issue() {
  local snapshot
  snapshot=$(_issue_dev_snapshot merged "$1" -f "head=issue-dev/issue-$1") || return
  [[ $snapshot == '""' ]] || printf '%s\n' "$snapshot"
}

pr_snapshot() {
  local snapshot ordinary_check_policy=${2:-null}
  snapshot=$(_issue_dev_snapshot pr "$1") || return
  _issue_dev_fingerprint "$snapshot"
}

pr_candidate_snapshot() {
  local snapshot
  snapshot=$(_issue_dev_normalize pr-candidate "" "${1:-null}") || return
  _issue_dev_fingerprint "$snapshot"
}

_issue_dev_fingerprint() {
  local snapshot=$1 key signals digest
  if jq -e '.ciInfraCandidate != null' <<< "$snapshot" >/dev/null; then
    # shellcheck source=ci-infra.sh
    source "$runtime_dir/ci-infra.sh"
    snapshot=$(suppress_confirmed_ci_infra "$snapshot") || return
  fi
  for key in repair review; do
    signals=$(jq -c --arg key "$key" '.[$key]' <<<"$snapshot") || return
    if [[ $signals != null ]]; then
      digest=$(sha256sum <<<"$signals") || return
      snapshot=$(jq -c --arg key "$key" --arg digest "${digest%% *}" \
        '.[$key] = $digest' <<<"$snapshot") || return
    fi
  done
  printf '%s\n' "$snapshot"
} 2>/dev/null
