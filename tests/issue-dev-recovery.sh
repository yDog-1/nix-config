#!/usr/bin/env bash
set -euo pipefail

runtime_dir=${SNAPSHOT_CONFIG:-$(dirname -- "${BASH_SOURCE[0]}")/../packages/issue-dev/runtime}
# shellcheck source=../packages/issue-dev/runtime/status.sh
source "$runtime_dir/status.sh"
# shellcheck source=../packages/issue-dev/runtime/repairs.sh
source "$runtime_dir/repairs.sh"

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
export PATH="$scratch:$PATH" TEST_LOGIN_FILE="$scratch/login"
printf '#!%s\n' "$BASH" > "$scratch/gh"
printf '[[ $* == "api user --jq .login" ]] && read -r login < "$TEST_LOGIN_FILE" && printf "%%s\\n" "$login"\n' >> "$scratch/gh"
chmod +x "$scratch/gh"

number=87 id=42 repo=yDog-1/widget state=$scratch/state attempts=0
job=$state/jobs/$repo/issue-$id
mkdir -p "$job"
touch "$state/enabled"
head=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
other_head=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
signal=signal
digest() { local sum; sum=$(printf '%s' "$1" | sha256sum); printf '%s\n' "${sum%% *}"; }
event=$(digest "pr:$number:repair:$signal")
for i in {1..8}; do
  printf '1 done result %s\n' "$head" > "$job/repair-$number-$(digest "legacy:$i").event"
done
snap=$(jq -cn --arg head "$head" '{head:$head,issueState:"OPEN",
  repairEvidence:{failedChecks:[],passedChecks:[]},
  repairOwnerComments:[{id:"node-2",head:$head,createdAt:"2026-01-01T00:00:01Z",eligible:true}]}')

comments() {
  jq -cn --arg head "$head" --arg marker "$(status_marker repair)" '
    def comment($id;$date;$body):
      {id:$id,node_id:"node-\($id)",created_at:$date,updated_at:$date,user:{login:"yDog-1",type:"User"},body:$body};
    [comment(1;"2026-01-01T00:00:00Z";"`/agent retry-repair <HEAD>`\n\($marker)"),
     comment(2;"2026-01-01T00:00:01Z";"/agent retry-repair \($head)")]'
}
append_command() {
  comments | jq -c --arg head "$1" '. + [.[1] | .id = 3 | .node_id = "node-3" |
    .created_at = "2026-01-01T00:00:02Z" | .updated_at = .created_at | .body = "/agent retry-repair \($head)"]'
}
issue_comments() { test -f "$scratch/comments" && jq -ec . "$scratch/comments"; }
pr_snapshot() {
  case $change in
    deleted) comments | jq -c 'del(.[1])' > "$scratch/comments" ;;
    edited) comments | jq -c '.[1].updated_at = "2026-01-01T00:00:02Z"' > "$scratch/comments" ;;
    superseded|retargeted)
      local replacement=$head
      if [[ $change == retargeted ]]; then replacement=$other_head; fi
      append_command "$replacement" > "$scratch/comments" ;;
    notice) comments | jq -c '.[0] |= (.id = 4 | .node_id = "node-4")' > "$scratch/comments" ;;
    credentials) printf 'outsider\n' > "$TEST_LOGIN_FILE" ;;
    unknown) rm "$scratch/comments" ;;
    minimized) jq -c '.repairOwnerComments[0].eligible = false' <<< "$snap"; return ;;
    target) jq -c '.issueState = "CLOSED"' <<< "$snap"; return ;;
  esac
  printf '%s\n' "$snap"
}

(
  append_command "$other_head" > "$scratch/comments"
  printf 'yDog-1\n' > "$TEST_LOGIN_FILE"
  snap=$(jq -c --arg head "$other_head" '
    .repairOwnerComments += [{id:"node-3",head:$head,createdAt:"2026-01-01T00:00:02Z",eligible:true}]' <<< "$snap")
  repair_plan "$signal" "$id" | jq -e '.reason == "repair-limit"' >/dev/null
  snap=$(jq -c '.repairOwnerComments[-1].eligible = false' <<< "$snap")
  repair_plan "$signal" "$id" | jq -e '.reservation.ownerRetry == 2' >/dev/null
  printf 'PASS: newest eligible owner command determines the target\n'
)

shopt -s nullglob
for change in deleted edited superseded retargeted notice credentials unknown minimized target none; do
  comments > "$scratch/comments"
  printf 'yDog-1\n' > "$TEST_LOGIN_FILE"
  repair_generation=1
  repair_owner='{"id":2,"node":"node-2","notice":[1,"2026-01-01T00:00:00Z"]}'
  rc=0
  reserve_repair "$signal" 0 || rc=$?
  reservations=("$job/repair-pass-$number-"*.json)
  if [[ $change == none ]]; then
    [[ $rc == 0 && ${#reservations[@]} == 1 ]]
    jq -e '.ownerRetry == 2' "${reservations[0]}" >/dev/null
    printf 'PASS: matching command and target reserve the legacy recovery\n'
  elif ((rc == 0 || ${#reservations[@]} != 0)); then
    printf 'FAIL: %s command/target reserved a legacy recovery (exit %s, reservations %s)\n' "$change" "$rc" "${#reservations[@]}" >&2
    exit 1
  fi
done

rm -- "${reservations[0]}"
reserve_repair "$signal" 1
jq -e '.ownerRetry == null' "${reservations[0]}" >/dev/null
printf '1 started prepare-failed %s\n' "$head" > "$job/repair-$number-$event.event"
comments | jq -c 'del(.[1])' > "$scratch/comments"
repair_plan "$signal" "$id" | jq -e '.reason == "repair-limit"' >/dev/null
printf 'PASS: failed checkout spends an attempt without authorizing a later launch\n'

comments > "$scratch/comments"
attempts=1 repair_generation=2
reserve_repair "$signal" 0
jq -e '.ownerRetry == 2 and .attempt == 2' "$job/repair-pass-$number-02.json" >/dev/null
printf '2 started prepare %s\n' "$head" > "$job/repair-$number-$event.event"
repair_plan "$signal" "$id" | jq -e '.reason == "unknown-start"' >/dev/null
printf 'PASS: a later attempt can reserve recovery, but an unresolved grant cannot replay\n'
