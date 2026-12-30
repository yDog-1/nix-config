# Sourced by the controller. The candidate identifies a GitHub Actions job
# already vetted by the snapshot normalizer; repo is the controller's OWNER/REPO.
_issue_dev_ci_infra_identity() {
  jq -ces '
    def decimal: type == "string" and test("\\A[1-9][0-9]{0,15}\\z")
      and (tonumber <= 9007199254740991);
    select(length == 1) | .[0]
    | select((.number | type == "number" and . >= 1 and . <= 9999999999 and floor == .)
        and (.head | type == "string" and test("\\A[0-9a-f]{40}\\z"))
        and (.repair | type == "array" and length == 4 and (.[1] | type == "array") and .[2] == true)
        and .repair[0] == .head)
    | . as $snap | .ciInfraCandidate
    | select((.run | decimal) and (.job | decimal) and (.name | type == "string" and length > 0))
    | {run, job, name, number: $snap.number, head: $snap.head}
  ' <<< "$1"
}

_issue_dev_read_ci_infra() {
  local repository=$1 identity=$2 job=$3 response
  local -a get=(timeout --kill-after=1s 5s gh api --hostname github.com --method GET)
  response=$("${get[@]}" "repos/$repository/actions/jobs/$job") || return 1
  local check_path="repos/$repository/check-runs/$job"
  jq -es --argjson id "$identity" --arg repo "$repository" '
    def standard_hosted:
      IN("ubuntu-latest", "ubuntu-22.04", "ubuntu-24.04", "ubuntu-22.04-arm", "ubuntu-24.04-arm",
         "macos-latest", "macos-14", "macos-15", "macos-26",
         "windows-latest", "windows-2022", "windows-2025");
    select(length == 1) | .[0]
    | type == "object"
        and .id == ($id.job | tonumber) and .run_id == ($id.run | tonumber)
        and .name == $id.name and .head_sha == $id.head
        and .status == "completed" and .conclusion == "cancelled"
        and .runner_id == 0 and .runner_name == "" and .steps == []
        and (.labels | type == "array" and length == 1 and (.[0] | standard_hosted))
        and (.check_run_url | capture("\\Ahttps://api\\.github\\.com/repos/(?<repo>[^/]+/[^/]+)/check-runs/(?<job>[0-9]+)\\z")
          | (.repo | ascii_downcase) == ($repo | ascii_downcase) and .job == $id.job)
  ' <<< "$response" >/dev/null || return 1

  # A full page could hide another failure. Stay fail-closed without paging.
  response=$("${get[@]}" "$check_path/annotations?per_page=100") || return 1
  jq -es '
    select(length == 1) | .[0]
    | type == "array" and length < 100
      and all(.[]; type == "object" and (.annotation_level == "notice" or .annotation_level == "failure"))
      and ([.[] | select(.annotation_level == "failure")] | length == 1 and (.[0] |
        .path == ".github" and .start_line == 1 and .end_line == 1
        and .title == "" and .raw_details == ""
        and .message == "The job was not acquired by Runner of type hosted even after multiple attempts"))
  ' <<< "$response" >/dev/null
}

_issue_dev_write_ci_infra_cache() {
  local tmp
  tmp=$(mktemp "$1.XXXXXX") || return 1
  if ! printf '%s\n' "$2" > "$tmp" || ! mv -T -- "$tmp" "$1"; then
    rm -f -- "$tmp"
    return 1
  fi
}

_issue_dev_ci_infra_cached() (
  local repository=$1 identity=$2 job=$3 dir=$4
  local cache=$dir/$job.json now deadline lock_fd outcome=unclassified
  umask 077
  mkdir -p -- "$dir" || return 75
  exec {lock_fd}> "$dir/probe.lock" || return 75
  flock -n "$lock_fd" || return 75

  if [[ -e $cache ]]; then
    if jq -es --argjson id "$identity" 'length == 1 and .[0] == [$id, "confirmed"]' "$cache" >/dev/null; then
      return 0
    fi
    deadline=$(jq -ers '
      select(length == 1) | .[0]
      | select(type == "array" and length == 3 and .[1] == "pending")
      | .[2] | select(type == "number" and floor == . and . > 0 and . <= 9999999999)
    ' "$cache") || return 1
    now=$(date +%s) || return 75
    if ((deadline > now && deadline - now <= 30)); then return 75; fi
    # The previous process may have sent either GET. Never replay a reservation.
    _issue_dev_write_ci_infra_cache "$cache" '[null,"unclassified"]' || return 75
    return 1
  fi

  shopt -s nullglob
  local -a observations=("$dir/"*.json)
  ((${#observations[@]} < 24)) || return 1
  now=$(date +%s) || return 75
  _issue_dev_write_ci_infra_cache "$cache" "[$identity,\"pending\",$((now + 30))]" || return 75
  if _issue_dev_read_ci_infra "$repository" "$identity" "$job"; then outcome=confirmed; fi
  _issue_dev_write_ci_infra_cache "$cache" "[$identity,\"$outcome\"]" || return 75
  [[ $outcome == confirmed ]]
)

_issue_dev_confirm_ci_infra() {
  local repository=${repo-} identity number job ids
  [[ $repository =~ ^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_.-]{1,100}$ &&
    ${repository#*/} != . && ${repository#*/} != .. ]] || return 1
  identity=$(_issue_dev_ci_infra_identity "$1") || return 1
  ids=$(jq -er '[.number, .job] | @tsv' <<< "$identity") || return 1
  IFS=$'\t' read -r number job <<< "$ids" || return 1
  [[ -n ${state-} ]] || return 75
  _issue_dev_ci_infra_cached "$repository" "$identity" "$job" "$state/ci-infra/v1/${repository,,}/$number"
}

# Exit 75 with no snapshot while an observation is in flight or unavailable.
# A final unclassified observation preserves the original repair signal.
suppress_confirmed_ci_infra() {
  local snap=$1 rc=0
  _issue_dev_confirm_ci_infra "$snap" || rc=$?
  case $rc in
    0) jq -c '
      .ciInfraConfirmed = true
      | .repair |= if .[1] == [] and .[3] == null then null else .[2] = false end
    ' <<< "$snap" ;;
    1) printf '%s\n' "$snap" ;;
    *) return "$rc" ;;
  esac
} 2>/dev/null
