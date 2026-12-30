#!/usr/bin/env bash
set -euo pipefail

fail() {
  printf 'layat: %s\n' "$*" >&2
  exit 1
}

usage='Usage: bash layat/apply.sh (--dry-run | --apply) [--checkout PATH]'
flags=()
case ${1:-} in
  --dry-run) flags=(--dryrun --verbose) ;;
  --apply) ;;
  *) fail "$usage" ;;
esac
shift

case $# in
  0)
    IFS= read -r -d '' script < <(realpath -ez -- "${BASH_SOURCE[0]}") || fail 'cannot resolve entry script'
    script_dir=${script%/*}
    candidate=${script_dir%/*}
    ;;
  2)
    [[ $1 == --checkout && -n $2 ]] || fail "$usage"
    candidate=$2
    ;;
  *) fail "$usage" ;;
esac

# Do not let an inherited Git context redirect discovery to another worktree.
unset GIT_DIR GIT_COMMON_DIR GIT_WORK_TREE GIT_INDEX_FILE
IFS= read -r -d '' checkout < <(realpath -ez -- "$candidate") || fail "cannot resolve checkout: $candidate"
case $checkout in
  *'?'* | *'#'* | *$'\n'*) fail "unsupported characters in checkout path: $checkout" ;;
esac
[[ -d $checkout && -e $checkout/.git && $(git -C "$checkout" rev-parse --show-toplevel 2>/dev/null) == "$checkout" ]] \
  || fail "not a Git worktree root: $checkout"
files=$checkout/layat/ydog-1/files
[[ -f $checkout/flake.nix && ! -L $checkout/flake.nix && -f $checkout/flake.lock && ! -L $checkout/flake.lock && -d $files ]] \
  && IFS= read -r -d '' resolved_files < <(realpath -ez -- "$files") \
  && [[ $resolved_files == "$files" ]] \
  || fail "missing or redirected layat checkout layout: $checkout"

# Evaluate tracked files from the selected worktree, keeping the live path as
# a plain string distinct from the flake's store snapshot.
cd -- "$checkout"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
manifest=$(LAYAT_CHECKOUT_ROOT=$checkout nix build --impure --no-update-lock-file \
  --out-link "$tmp/manifest" --print-out-paths --expr '
    let
      checkoutRoot = builtins.getEnv "LAYAT_CHECKOUT_ROOT";
      flake = builtins.getFlake checkoutRoot;
    in flake.lib.mkLayatManifest checkoutRoot
  ')
nix shell --no-update-lock-file .#layat --command layat apply --manifest "$manifest" "${flags[@]}" ydog-1
