#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ! -f $1 || ! -f $2 ]]; then
  printf 'usage: bash %s NEW_ISSUE_DEV_SH OLD_ISSUE_DEV_SH\n' "$0" >&2
  exit 2
fi

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
export HOME="$scratch/home" ISSUE_DEV_CONFIG="$scratch/config" ISSUE_DEV_STATE="$scratch/state"
export ISSUE_DEV_LAUNCHER="$scratch/bin/hc" GIT_ALLOW_PROTOCOL=file
export ROLLBACK_CALLS="$scratch/calls" PATH="$scratch/bin:$PATH"
repo=yDog-1/widget
job="jobs/$repo/issue-42"
pr="jobs/$repo/pr-87"
mkdir -p "$HOME" "$ISSUE_DEV_CONFIG" "$ISSUE_DEV_STATE/$job" "$ISSUE_DEV_STATE/$pr" \
  "$ISSUE_DEV_STATE/worktrees/$repo/issue-42" "$scratch/bin"
printf '%s\n' "$repo" > "$ISSUE_DEV_CONFIG/repos"
for tool in gh git ghq hc pi; do
  printf '#!%s\nprintf "%%s\\n" "${0##*/}" >> "$ROLLBACK_CALLS"\nexit 33\n' "$BASH" > "$scratch/bin/$tool"
  chmod +x "$scratch/bin/$tool"
done

# An older terminal record and a newer unmatched reservation. Old code cannot
# use the latter to guard a retry; the rollback must keep dispatch disabled.
head=$(printf 'a%.0s' {1..40})
old_event=$(printf 'b%.0s' {1..64})
reserved_event=$(printf 'c%.0s' {1..64})
printf '1 done\n' > "$ISSUE_DEV_STATE/$job/repair-87-$old_event.event"
printf '{"index":1,"event":"%s","attempt":1,"head":"%s","at":1800000000,"evidence":{"failedChecks":[],"passedChecks":[]},"credited":[],"ownerRetry":null}\n' \
  "$reserved_event" "$head" > "$ISSUE_DEV_STATE/$job/repair-pass-87-01.json"
printf '%s %s unknown unknown-start 1 sent\n' "$reserved_event" "$head" > "$ISSUE_DEV_STATE/$pr/repair-stop"
printf 'synthetic attempt log\n' > "$ISSUE_DEV_STATE/$job/last.log"
printf 'synthetic unsaved work\n' > "$ISSUE_DEV_STATE/worktrees/$repo/issue-42/notes"
touch "$ISSUE_DEV_STATE/enabled" "$ISSUE_DEV_STATE/merge-enabled"
rm -- "$ISSUE_DEV_STATE/enabled" "$ISSUE_DEV_STATE/merge-enabled"

manifest() (
  cd "$ISSUE_DEV_STATE"
  find . -type f -print0 | sort -z | xargs -0 sha256sum
)
before=$(manifest)
for controller in "$@"; do
  bash "$controller" detect-pr "$repo" <<< '{"number":87}'
  bash "$controller" detect pr "$repo" 87
  bash "$controller" run pr "$repo" 87
  bash "$controller" schedule-initial "$repo"
  bash "$controller" reconcile-issues "$repo"
  bash "$controller" reap "$repo"
  if bash "$controller" retry-issue "$repo" 42 2>"$scratch/retry.err"; then
    printf 'rollback allowed retry-issue: %s\n' "$controller" >&2
    exit 1
  fi
  grep -q 'automation is disabled' "$scratch/retry.err"
  [[ ! -e $ROLLBACK_CALLS && $(manifest) == "$before" ]] || {
    printf 'paused rollback touched journal or dispatched a command: %s\n' "$controller" >&2
    exit 1
  }
done
printf 'old and new controllers preserve repair journals while rollback is paused\n'
