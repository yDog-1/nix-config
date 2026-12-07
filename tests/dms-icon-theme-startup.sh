#!/usr/bin/env bash
set -euo pipefail

package=${1:?usage: dms-icon-theme-startup.sh DMS_PACKAGE [NODE_TEST]}
nodeTest=${2:-$(dirname "$0")/dms-icon-theme-startup.mjs}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp"/{home,config,data,cache,state,runtime}
chmod 700 "$tmp/runtime"

# Run the extracted production helper with only fake DMS state. No shell,
# compositor, desktop settings, D-Bus, or Home Manager activation is involved.
env -i \
  HOME="$tmp/home" \
  XDG_CONFIG_HOME="$tmp/config" \
  XDG_DATA_HOME="$tmp/data" \
  XDG_CACHE_HOME="$tmp/cache" \
  XDG_STATE_HOME="$tmp/state" \
  XDG_RUNTIME_DIR="$tmp/runtime" \
  PATH="$PATH" \
  node "$nodeTest" \
  "$package/share/quickshell/dms/Common/SettingsData.qml"

test -z "$(find "$tmp" -mindepth 1 -type f -print -quit)"
