#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
runtime_dir=${SNAPSHOT_CONFIG:-$root/packages/issue-dev/runtime}
source "$runtime_dir/ci-infra.sh"

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
export FIXTURE_DIR=$scratch PATH="$scratch:$PATH"
printf '#!%s\n' "$BASH" > "$scratch/gh"
cat >> "$scratch/gh" <<'MOCK'
set -euo pipefail
printf '%s\n' "$*" >> "$FIXTURE_DIR/calls"
[[ $# == 6 && $1 == api && $2 == --hostname && $3 == github.com && $4 == --method && $5 == GET ]] || exit 2
case $6 in
  repos/ThomasWaldmann/borg/actions/jobs/1301097675[0-9][0-9]) endpoint=job ;;
  'repos/ThomasWaldmann/borg/check-runs/130109767589/annotations?per_page=100') endpoint=annotations ;;
  *) exit 2 ;;
esac
cat -- "$FIXTURE_DIR/$endpoint.json"
if [[ $endpoint == job && -p $FIXTURE_DIR/release ]]; then
  touch "$FIXTURE_DIR/ready"
  read -r _ < "$FIXTURE_DIR/release"
fi
if [[ -f $FIXTURE_DIR/$endpoint.hang ]]; then exec sleep 60; fi
if [[ -f $FIXTURE_DIR/$endpoint.error ]]; then
  printf 'gh: API rate limit exceeded (HTTP 429)\n' >&2
  exit 1
fi
MOCK
chmod +x "$scratch/gh"

repo=ThomasWaldmann/borg
head=e0ec1acd5c417d67ac835ddad35c6a0f1ef3a3da
job='{"id":130109767589,"run_id":42891260349,"name":"tests (Linux)","head_sha":"e0ec1acd5c417d67ac835ddad35c6a0f1ef3a3da","status":"completed","conclusion":"cancelled","runner_id":0,"runner_name":"","steps":[],"labels":["macos-15"],"check_run_url":"https://api.github.com/repos/ThomasWaldmann/borg/check-runs/130109767589"}'
annotations='[{"annotation_level":"notice","message":"notice text"},{"annotation_level":"failure","path":".github","start_line":1,"end_line":1,"title":"","raw_details":"","message":"The job was not acquired by Runner of type hosted even after multiple attempts"}]'
input=$(jq -cn --arg head "$head" '{number:98, head:$head, repair:[$head,[],true,null], mergeReady:false,
  ciInfraCandidate:{run:"42891260349",job:"130109767589",name:"tests (Linux)"}}')
job_call='api --hostname github.com --method GET repos/ThomasWaldmann/borg/actions/jobs/130109767589'
annotation_call='api --hostname github.com --method GET repos/ThomasWaldmann/borg/check-runs/130109767589/annotations?per_page=100'

fail() { printf 'FAIL [%s]: %s\n' "$scenario" "$*" >&2; exit 1; }
setup() {
  scenario=$1
  state=${test_state:-$(mktemp -d "$scratch/state.XXXXXX")}
  printf '%s\n' "$job" > "$scratch/job.json"
  printf '%s\n' "$annotations" > "$scratch/annotations.json"
  : > "$scratch/calls"
  rm -f -- "$scratch/"{job,annotations}.{error,hang} "$scratch/"{ready,release}
}
assert_calls() {
  local expected=''
  case $1 in
    job) expected=$job_call ;;
    both) expected=$job_call$'\n'$annotation_call ;;
    none) ;;
    *) expected=${job_call%130109767589}$1 ;;
  esac
  [[ $(<"$scratch/calls") == "$expected" ]] || fail "unexpected calls: $(<"$scratch/calls")"
  [[ ! -s $scratch/stderr ]] || fail 'unexpected diagnostic on stderr'
}
assert_unchanged() {
  local actual
  actual=$(suppress_confirmed_ci_infra "$1" 2> "$scratch/stderr") || fail 'did not return a snapshot'
  [[ $actual == "$1" ]] || fail "expected original snapshot, got: $actual"
  assert_calls "$2"
}
assert_confirmed() {
  local actual
  actual=$(suppress_confirmed_ci_infra "$1" 2> "$scratch/stderr") || fail 'did not return a snapshot'
  jq -es --argjson expected "$2" 'length == 1 and .[0] == $expected' <<< "$actual" >/dev/null ||
    fail "expected $2, got: $actual"
  assert_calls "${3:-both}"
}

assert_unavailable() {
  local actual rc=0
  actual=$(suppress_confirmed_ci_infra "$1" 2> "$scratch/stderr") || rc=$?
  [[ $rc == 75 && -z $actual ]] || fail "expected 75 and no snapshot; got $rc and [$actual]"
  assert_calls "$2"
}

setup 'confirmed hosted runner outage is the only repair reason'
confirmed=$(jq '.repair = null | .ciInfraConfirmed = true' <<< "$input")
assert_confirmed "$input" "$confirmed"

setup 'standard hosted Linux label and case-insensitive repository identity'
jq '.labels = ["ubuntu-latest"] | .check_run_url |= sub("/ThomasWaldmann/"; "/thomaswaldmann/")' \
  <<< "$job" > "$scratch/job.json"
assert_confirmed "$input" "$confirmed"

for other_reason in '.[1] = [["owner-fix"]]' '.[3] = "base-oid"' '.[1] = [["owner-fix"]] | .[3] = "base-oid"'; do
  setup "confirmed outage alongside $other_reason"
  snapshot=$(jq ".repair |= ($other_reason)" <<< "$input")
  assert_confirmed "$snapshot" "$(jq '.repair[2] = false | .ciInfraConfirmed = true' <<< "$snapshot")"
done

for variant in 'del(.ciInfraCandidate)' '.ciInfraCandidate.job |= tonumber' '.ciInfraCandidate.run += "?page=2"' \
  '.ciInfraCandidate.job = "9007199254740992"' '.ciInfraCandidate.job += "\n"' '.ciInfraCandidate.name = null' \
  '.number = "98"' '.head = "invalid"' '.repair = null' '.repair |= .[0:2]' '.repair[2] = false'; do
  setup "ineligible snapshot: $variant"
  assert_unchanged "$(jq "$variant" <<< "$input")" none
done

for wrong_repo in 'ThomasWaldmann/..' 'ThomasWaldmann/borg?per_page=1' 'ThomasWaldmann/borg/actions'; do
  setup "invalid repo: $wrong_repo"
  repo=$wrong_repo assert_unchanged "$input" none
done

for variant in '.conclusion = "failure"' '.status = "in_progress"' '.runner_id = 42' '.runner_id = "0"' \
  '.runner_name = "hosted"' '.steps = null' '.steps = [{name:"build"}]' '.id |= tostring' '.run_id |= tostring' \
  '.run_id += 1' '.id += 1' '.name += "-other"' '.head_sha = "other"' 'del(.check_run_url)' \
  '.check_run_url += "?page=1"' '.check_run_url |= sub("/borg/"; "/other/")' \
  '.check_run_url |= sub("api.github.com"; "example.com")' 'del(.labels)' '.labels = "macos-15"' \
  '.labels = []' '.labels = ["self-hosted"]' '.labels += ["self-hosted"]' '.labels = ["macos-custom"]'; do
  setup "unconfirmed job: $variant"
  jq "$variant" <<< "$job" > "$scratch/job.json"
  assert_unchanged "$input" job
done

for variant in '[]' '.[0]' '.[0].annotation_level = "failure"' '.[0].annotation_level = "warning"' \
  '.[1].annotation_level = "notice"' '.[1].message += "."' '.[1].message |= sub("hosted"; "self-hosted")' \
  '.[1].path = "build.sh"' '.[1].start_line = "1"' '.[1].end_line = 2' '.[1].title = null' \
  'del(.[1].raw_details)' '. + [range(98) | {annotation_level:"notice"}]'; do
  setup "unknown annotation: $variant"
  jq "$variant" <<< "$annotations" > "$scratch/annotations.json"
  assert_unchanged "$input" both
done

for endpoint in job annotations; do
  expected=both
  if [[ $endpoint == job ]]; then expected=job; fi
  setup "$endpoint request fails even though stdout contains valid evidence"
  touch "$scratch/$endpoint.error"
  assert_unchanged "$input" "$expected"
  setup "$endpoint request returns malformed JSON"
  printf 'not JSON\n' > "$scratch/$endpoint.json"
  assert_unchanged "$input" "$expected"
done

setup 'job request hangs after returning an otherwise valid body'
touch "$scratch/job.hang"
assert_unchanged "$input" job

test_state=$scratch/confirmed-state
setup 'first confirmation probes GitHub'
assert_confirmed "$input" "$confirmed"
setup 'next snapshot reuses the confirmation, while retaining newly arrived feedback'
touch "$scratch/job.error"
snapshot=$(jq '.repair[1] = [["new feedback"]]' <<< "$input")
assert_confirmed "$snapshot" "$(jq '.repair[2] = false | .ciInfraConfirmed = true' <<< "$snapshot")" none
setup 'new job on the same head does not reuse the old confirmation'
assert_unchanged "$(jq '.ciInfraCandidate.job = "130109767590"' <<< "$input")" 130109767590
setup 'another run does not overwrite the previous confirmation'
assert_confirmed "$input" "$confirmed" none
setup 'no candidate, including an ordinary green poll, never uses the cached confirmation'
assert_unchanged "$(jq 'del(.ciInfraCandidate) | .repair = null' <<< "$input")" none

test_state=$scratch/inconclusive-state
fixture_now=1000
date() { [[ $* == +%s ]] && printf '%s\n' "$fixture_now"; }
setup 'rate-limited auxiliary read leaves CI repair intact'
touch "$scratch/job.error"
assert_unchanged "$input" job
setup 'the same job is never probed again even far past a pending deadline'
fixture_now=100000
assert_unchanged "$input" none
setup 'new job is eligible after rate limit on a different job'
assert_unchanged "$(jq '.ciInfraCandidate.job = "130109767590"' <<< "$input")" 130109767590

unset test_state
fixture_now=1000
setup 'a concurrent verifier cannot emit a red repair while the first probe holds the PR lock'
mkfifo "$scratch/release"
suppress_confirmed_ci_infra "$input" > "$scratch/first-output" &
first=$!
for ((i = 0; i < 200; i++)); do
  [[ ! -f $scratch/ready ]] || break
  sleep 0.01
done
[[ -f $scratch/ready ]] || fail 'first verifier did not reach GitHub mock'
assert_unavailable "$input" job
assert_unavailable "$(jq '.ciInfraCandidate.job = "130109767590"' <<< "$input")" job
# Retain the real reservation without the live lock, as after a controller crash.
cp -R -- "$state" "$scratch/interrupted-state"
timeout 2 "$BASH" -c 'printf "release\n" > "$1"' _ "$scratch/release" || fail 'could not release the GitHub mock'
wait "$first" || fail 'first verifier failed after release'
jq -es --argjson expected "$confirmed" 'length == 1 and .[0] == $expected' "$scratch/first-output" >/dev/null ||
  fail 'the first verifier did not confirm the outage'
assert_calls both

test_state=$scratch/interrupted-state
setup 'the persisted fresh reservation is unavailable even without a live lock'
fixture_now=1029
assert_unavailable "$input" none
setup 'the persisted deadline expires to unclassified, without a replacement probe'
fixture_now=1030
assert_unchanged "$input" none
setup 'an expired reservation remains unclassified on later polls'
fixture_now=100000
assert_unchanged "$input" none

test_state=$scratch/budget-state
for ((i = 0; i < 24; i++)); do
  id=$((130109767500 + i))
  setup "distinct job $i consumes one slot"
  assert_unchanged "$(jq --arg job "$id" '.ciInfraCandidate.job = $job' <<< "$input")" "$id"
done
setup 'the 25th distinct job on the same PR receives no auxiliary probe'
assert_unchanged "$input" none
setup 'another PR gets an independent auxiliary budget'
snapshot=$(jq '.number += 1' <<< "$input")
assert_confirmed "$snapshot" "$(jq '.number += 1' <<< "$confirmed")"

printf 'CI infrastructure verification fixtures passed\n'
