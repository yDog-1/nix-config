# Sourced by the controller; GH credentials and repository are inherited.
_issue_dev_snapshot() {
  local kind=$1 requested=$2 query=$1 response
  shift 2
  if [[ $kind == merged ]]; then query=issue; fi
  response=$(gh api graphql -F "query=@$config_dir/$query.graphql" \
    -f "owner=${repo%%/*}" -f "name=${repo#*/}" -F "number=$requested" "$@") || return
  _issue_dev_normalize "$kind" "$requested" <<<"$response"
} 2>/dev/null

_issue_dev_normalize() {
  jq -ces --arg kind "$1" --arg repo "$repo" --arg number "$2" --arg head "issue-dev/issue-$2" \
    -f "$config_dir/github.jq"
} 2>/dev/null

issue_snapshot() {
  _issue_dev_snapshot issue "$1" -f "head=issue-dev/issue-$1"
}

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
  local snapshot
  snapshot=$(_issue_dev_snapshot pr "$1") || return
  _issue_dev_fingerprint "$snapshot"
}

pr_candidate_snapshot() {
  local snapshot
  snapshot=$(_issue_dev_normalize pr-candidate "") || return
  _issue_dev_fingerprint "$snapshot"
}

_issue_dev_fingerprint() {
  local snapshot=$1 key signals digest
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
