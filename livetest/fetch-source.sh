#!/bin/sh
# Check out a repository at a ref without a token for it: fetch-source.sh REPO REF DIR
# A live-src/ ref is a snapshot in this repository (push-source.sh), any other is on GitHub.
set -eu
case "$2" in
  live-src/*) from=origin ;;
  *) from=${SOURCE_URL:-https://github.com/oddparts}/$1 ;;
esac
git fetch --quiet --no-tags --depth 1 "$from" "$2"
git worktree add --quiet --detach "$3" FETCH_HEAD
echo "$1 $2: $(git -C "$3" log -1 --format='%H %s')"
