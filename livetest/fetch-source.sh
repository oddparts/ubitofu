#!/bin/sh
# Check out a sibling oddparts repository from GitHub: fetch-source.sh REPO REF DIR
set -eu
from=${SOURCE_URL:-https://github.com/oddparts}/$1
git fetch --quiet --no-tags --depth 1 "$from" "$2"
git worktree add --quiet --detach "$3" FETCH_HEAD
echo "$1 $2: $(git -C "$3" log -1 --format='%H %s')"
