#!/bin/sh
# Lend an unmerged commit of a sibling repository to the go-live workflow, whose
# token reads only this one: push-source.sh CHECKOUT COMMIT
# It pushes one commit without history or workflows. Delete the branch after the run.
set -eu
cd "$(dirname "$0")"
source=$(git -C "$1" rev-parse --verify "$2^{commit}")
ref=live-src/$(basename "$(git -C "$1" remote get-url origin)" .git)/$source
git fetch --quiet --no-tags "$(cd "$1" && pwd)" "$source"
index=$(git rev-parse --absolute-git-dir)/live-src-index
trap 'rm -f "$index"' EXIT
export GIT_INDEX_FILE="$index"
git read-tree "$source"
git rm -r --quiet --force --cached --ignore-unmatch :/.github
commit=$(git commit-tree "$(git write-tree)" -m "Snapshot of $source")
git push --quiet origin "$commit:refs/heads/$ref"
echo "$ref"
