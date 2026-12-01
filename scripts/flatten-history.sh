#!/usr/bin/env bash
# Flatten and linearize milestone history without squashing.
#
#   scripts/flatten-history.sh --check       # exit 1 when git log --graph has more than 3 columns
#   scripts/flatten-history.sh [root] [tip]  # replay onto root, result stays in branch flatten
#
# The replay keeps every non-merge commit (message, author, author date and
# committer date) and recreates merge commits from their branch commits.
# Conflicts resolve from the original merge tree, so the final tree equals the
# pre-rewrite tip. Always back up first:
#
#   git tag -a pre-flatten/YYYY-MM-DD <tip>
#   git branch history/pre-flatten <tip>
#
# After the script reports tree_match=YES, move the milestone branch to the
# flatten tip (git branch -f <branch> flatten) and delete the temporary branch.

set -uo pipefail

check_columns() {
  local cols
  cols=$(git log --graph --oneline | awk '{ n=gsub(/\|/,"|"); if (n>m) m=n } END { print m+1 }')
  echo "graph_columns=$cols"
  if [ "$cols" -gt 3 ]; then
    echo "FAIL: git log --graph has $cols parallel columns (limit 3)"
    return 1
  fi
  return 0
}

if [ "$#" -eq 1 ] && [ "$1" = "--check" ]; then
  check_columns
  exit $?
fi

TIP=${2:-$(git rev-parse HEAD)}
ROOT=${1:-$(git rev-list --max-parents=0 "$TIP" | head -1)}
mapfile -t COMMITS < <(git rev-list --first-parent --reverse "$ROOT..$TIP")

git checkout -q -B flatten "$ROOT" || exit 1
MERGE=0
PICK=0
CONFLICTS=0

meta() {
  AN=$(git log -1 --format=%an "$1")
  AE=$(git log -1 --format=%ae "$1")
  AD=$(git log -1 --format=%aD "$1")
  CN=$(git log -1 --format=%cn "$1")
  CE=$(git log -1 --format=%ce "$1")
  CD=$(git log -1 --format=%cD "$1")
  MSG=$(git log -1 --format=%B "$1")
}

pick_one() {
  local C=$1 R=$2 files f
  meta "$C"
  if ! GIT_AUTHOR_NAME="$AN" GIT_AUTHOR_EMAIL="$AE" GIT_AUTHOR_DATE="$AD" \
       GIT_COMMITTER_NAME="$CN" GIT_COMMITTER_EMAIL="$CE" GIT_COMMITTER_DATE="$CD" \
       git cherry-pick "$C" </dev/null >/dev/null 2>&1; then
    files=$(git diff --name-only --diff-filter=U </dev/null)
    CONFLICTS=$((CONFLICTS+1))
    for f in $files; do
      git checkout "$R" -- "$f" </dev/null 2>/dev/null || git rm -q -- "$f" </dev/null
    done
    git add -A </dev/null
    GIT_EDITOR=true git cherry-pick --continue </dev/null >/dev/null 2>&1 || true
  fi
}

for C in "${COMMITS[@]}"; do
  parents=$(git rev-list --parents -n1 "$C" </dev/null | wc -w)
  if [ "$parents" -gt 2 ]; then
    P1=$(git rev-parse "$C^1" </dev/null)
    P2=$(git rev-parse "$C^2" </dev/null)
    mapfile -t BRANCH < <(git rev-list --reverse --topo-order --no-merges "$P1..$P2")
    git checkout -q -B rb flatten </dev/null || exit 1
    for B in "${BRANCH[@]}"; do
      pick_one "$B" "$C"
      PICK=$((PICK+1))
    done
    git checkout -q flatten </dev/null
    meta "$C"
    if ! GIT_AUTHOR_NAME="$AN" GIT_AUTHOR_EMAIL="$AE" GIT_AUTHOR_DATE="$AD" \
         GIT_COMMITTER_NAME="$CN" GIT_COMMITTER_EMAIL="$CE" GIT_COMMITTER_DATE="$CD" \
         git merge --no-ff -m "$MSG" rb </dev/null >/dev/null 2>&1; then
      echo "merge failed at $C"
      exit 1
    fi
    MERGE=$((MERGE+1))
  else
    pick_one "$C" "$C"
    PICK=$((PICK+1))
  fi
done

echo "merges=$MERGE picks=$PICK conflicts=$CONFLICTS"
echo "tree_new=$(git rev-parse HEAD^{tree})"
echo "tree_old=$(git rev-parse "$TIP^{tree}")"
if [ "$(git rev-parse HEAD^{tree})" != "$(git rev-parse "$TIP^{tree}")" ]; then
  echo "FAIL: tree mismatch; inspect branch flatten, original refs untouched"
  exit 1
fi
check_columns
