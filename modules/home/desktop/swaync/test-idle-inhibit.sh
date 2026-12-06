#!/usr/bin/env bash
set -u

script="${1:?usage: test-idle-inhibit.sh <idle-inhibit.sh>}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

mkdir -p "$tmp/bin"
flag="$tmp/dms-inhibit-active"
{
  # No /usr/bin/env inside the Nix build sandbox.
  printf '#!%s\n' "$(command -v bash)"
  cat <<'STUB'
case "$*" in
  "ipc call inhibit status")
    if [ -e "$STUB_ACTIVE_FLAG" ]; then echo 'Idle inhibit is enabled indefinitely'; else echo 'Idle inhibit is disabled'; fi
    ;;
  "ipc call inhibit enable") : > "$STUB_ACTIVE_FLAG" ;;
  "ipc call inhibit disable") rm -f "$STUB_ACTIVE_FLAG" ;;
  *) echo "unexpected dms call: $*" >&2; exit 1 ;;
esac
STUB
} > "$tmp/bin/dms"
chmod +x "$tmp/bin/dms"
export PATH="$tmp/bin:$PATH"
export STUB_ACTIVE_FLAG="$flag"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

expect_state() {
  local got
  got=$(bash "$script" state) || fail "state exited non-zero"
  [ "$got" = "$1" ] || fail "state = '$got', want '$1'"
}

expect_toggle() {
  local want=$1 running
  shift
  env "$@" bash "$script" toggle || fail "toggle exited non-zero"
  if [ -e "$flag" ]; then running=started; else running=stopped; fi
  [ "$running" = "$want" ] || fail "DMS inhibit $running after toggle, want $want"
}

# Idle handling starts uninhibited.
expect_state FALSE

# A toggle click reports the state the button just moved to
expect_toggle started SWAYNC_TOGGLE_STATE=true
expect_state TRUE
expect_toggle stopped SWAYNC_TOGGLE_STATE=false
expect_state FALSE

# Missing env (e.g. manual run) falls back to disabling idle inhibition
expect_toggle started SWAYNC_TOGGLE_STATE=true
expect_toggle stopped
expect_state FALSE

bash "$script" bogus 2> /dev/null && fail "unknown action accepted"

echo "DMS idle-inhibit ok"
