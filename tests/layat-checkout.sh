#!/usr/bin/env bash
# Integration test: requires Nix with flakes enabled, and clones the committed HEAD.
set -euo pipefail

source_repo=$(git -C "$(dirname -- "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
export HOME=$fixture/home
export XDG_CONFIG_HOME=$HOME/.config XDG_STATE_HOME=$HOME/.local/state
export XDG_CACHE_HOME=$HOME/.cache XDG_DATA_HOME=$HOME/.local/share
mkdir -p "$HOME" "$fixture/unrelated"
cd "$fixture/unrelated"

files=layat/ydog-1/files
marker=.layat-checkout-test
bookmarks=.config/gtk-3.0/bookmarks
a=$HOME/nix-config
b="$fixture/clone B"
linked="$fixture/linked worktree"
entry=$b/layat/apply.sh

make_clone() {
  git clone --quiet -- "$source_repo" "$1"
  printf '%s\n' "$2" > "$1/$files/$marker"
  printf '%s only\n' "$2" > "$1/$files/$marker-$2"
  git -C "$1" add -- "$files/$marker" "$files/$marker-$2"
  git -C "$1" -c user.name=Fixture -c user.email=fixture@example.invalid \
    -c commit.gpgsign=false commit --quiet -m "Fixture marker: $2"
}

assert_link() {
  [[ $(readlink -- "$HOME/$marker") == "$1/$files/$marker" ]]
  [[ $(<"$HOME/$marker") == "$2" ]]
}

expect_failure() {
  if "$@"; then
    printf 'expected failure: %s\n' "$*" >&2
    exit 1
  fi
}

printf 'Fixture source: %s\n' "$(git -C "$source_repo" rev-parse HEAD)"
make_clone "$b" B
ln -s "$b" 'alias B'
ln -s "$entry" entry-alias

bash ./entry-alias --dry-run
[[ ! -e $HOME/$marker && ! -L $HOME/$marker && ! -e $HOME/$bookmarks ]]

# Legacy pure discovery must fail preflight instead of applying any files.
expect_failure nix shell "$b#layat" --command layat -f "$b/flake.nix" apply ydog-1
[[ ! -e $HOME/$marker && ! -L $HOME/$marker && ! -e $HOME/$bookmarks ]]

# A foreign destination also fails the complete apply before bookmarks are copied.
printf 'foreign\n' > "$HOME/$marker"
expect_failure bash "$entry" --apply --checkout 'alias B'
[[ ! -L $HOME/$marker && $(<"$HOME/$marker") == foreign && ! -e $HOME/$bookmarks ]]
rm -- "$HOME/$marker"
bash "$entry" --apply --checkout 'alias B'
assert_link "$b" B
[[ -f $HOME/$bookmarks && ! -L $HOME/$bookmarks && -w $HOME/$bookmarks ]]
cmp -- "$b/$files/$bookmarks" "$HOME/$bookmarks"
printf 'edited bookmarks\n' > "$HOME/$bookmarks"
printf 'B edited live\n' > "$b/$files/$marker"
assert_link "$b" 'B edited live'

# Invoke B explicitly from A's script and C's cwd while ~/nix-config exists.
make_clone "$a" A
bash "$a/layat/apply.sh" --apply --checkout "$b"
assert_link "$b" 'B edited live'
[[ $(readlink -- "$HOME/$marker-B") == "$b/$files/$marker-B" && ! -e $HOME/$marker-A ]]
bash "$a/layat/apply.sh" --apply
assert_link "$a" A
bash "$entry" --apply --checkout "$b"
assert_link "$b" 'B edited live'
bash "$a/layat/apply.sh" --apply
assert_link "$a" A

# A linked worktree must resolve to its own files, not its Git common dir.
git -C "$b" worktree add --quiet --detach "$linked" HEAD
bash "$entry" --apply --checkout "$linked"
assert_link "$linked" B

expect_failure bash "$entry" --apply --checkout .
expect_failure bash "$entry" --apply --checkout "$fixture/missing"
expect_failure bash "$entry" --apply --checkout "$b/layat"
expect_failure bash "$entry" --apply --checkout "$a" --checkout "$b"
assert_link "$linked" B
[[ $(<"$HOME/$bookmarks") == 'edited bookmarks' ]]
printf 'layat checkout integration passed\n'
