# Sourced by the controller; GH credentials and repository are inherited.
_issue_dev_snapshot() {
  local kind=$1 requested=$2 query=$1 response
  shift 2
  if [[ $kind == merged ]]; then query=issue; fi
  response=$(gh api graphql -F "query=@$config_dir/$query.graphql" \
    -f "owner=${repo%%/*}" -f "name=${repo#*/}" -F "number=$requested" "$@") || return
  jq -ces --arg kind "$kind" --arg repo "$repo" --arg head "issue-dev/issue-$requested" \
    -f "$config_dir/github.jq" <<<"$response"
} 2>/dev/null

issue_snapshot() {
  _issue_dev_snapshot issue "$1" -f "head=issue-dev/issue-$1"
}

merged_pr_for_issue() {
  local snapshot
  snapshot=$(_issue_dev_snapshot merged "$1" -f "head=issue-dev/issue-$1") || return
  [[ $snapshot == '""' ]] || printf '%s\n' "$snapshot"
}

pr_snapshot() {
  local snapshot key signals digest
  snapshot=$(_issue_dev_snapshot pr "$1") || return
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
