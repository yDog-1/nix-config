#!/usr/bin/env bash
set -euo pipefail
umask 077
runtime_dir=$1 repo=$2 state=$3 config_dir=$4 mode=$5 op=$6
shift 6
source "$runtime_dir/github.sh"
if [[ $mode == observer ]]; then
  gh() { timeout --foreground --kill-after=2s 10s gh "$@" 2>/dev/null; }
fi
case $op in
  issue_snapshot) issue_snapshot "$1" ;;
  issue_candidate_number) issue_candidate_number ;;
  issue_dependencies) issue_dependencies "$1" ;;
  issue_comments) issue_comments "$1" ;;
  initial-prs|initial-queue) _issue_dev_snapshot "$op" '' ;;
  autopilot-parent) _issue_dev_snapshot autopilot-parent "$1" ;;
  pr_snapshot) pr_snapshot "$1" "${2:-null}" ;;
  pr_candidate_snapshot) pr_candidate_snapshot "${1:-null}" ;;
  merged_pr_for_issue) merged_pr_for_issue "$1" ;;
  owner_account) gh api user --jq .login 2>/dev/null ;;
  abandon_target)
    [[ $1 =~ ^[1-9][0-9]{0,9}$ ]] || exit 2
    source "$runtime_dir/initial-abandon.sh"
    initial_abandon_target "$1"
    ;;
  abandon_command)
    [[ -n $1 ]] || exit 2
    gh api graphql -F "query=@$runtime_dir/issue-abandon-command.graphql" -f "id=$1"
    ;;
  repair-policy) exec python3 "$runtime_dir/repair-policy.py" "$@" ;;
  repair-owner-retry)
    number=$1
    [[ $number =~ ^[1-9][0-9]{0,9}$ && $2 =~ ^[a-f0-9]{40}$ ]] || exit 2
    source "$runtime_dir/status.sh"
    source "$runtime_dir/repairs.sh"
    repair_owner_retry "$2" "$(< /dev/stdin)"
    ;;
  post_issue_comment)
    [[ -f $state/enabled && $1 =~ ^[1-9][0-9]{0,9}$ ]] || exit 1
    post_issue_comment "$1" "$2"
    ;;
  update_issue_comment)
    [[ -f $state/enabled && $1 =~ ^[1-9][0-9]*$ ]] || exit 1
    update_issue_comment "$1" "$2"
    ;;
  *) exit 2 ;;
esac
