#!/usr/bin/env bash
# Flatten and linearize milestone history without squashing.
#
#   scripts/flatten-history.sh --check       # exit 1 when git log --graph has more than 3 columns
#   scripts/flatten-history.sh [root] [tip]  # replay onto root, result stays in branch flatten
#
# The replay keeps every non-merge commit (message, author, author date,
# committer, committer date) and rebuilds each first-parent merge commit from
# the commits of its second parent. A rebuilt merge keeps the original merge
# tree verbatim: the merged result is pinned to the recorded merge tree, so a
# replay can never resurrect a file the original merge resolution deleted or
# drop a hunk the resolution kept. The final tree therefore equals the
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
ELIMINATED=0
PICK=0
CONFLICTS=0
DROPPED=0

meta() {
  AN=$(git log -1 --format=%an "$1")
  AE=$(git log -1 --format=%ae "$1")
  AD=$(git log -1 --format=%aD "$1")
  CN=$(git log -1 --format=%cn "$1")
  CE=$(git log -1 --format=%ce "$1")
  CD=$(git log -1 --format=%cD "$1")
  MSG=$(git log -1 --format=%B "$1")
  export GIT_AUTHOR_NAME="$AN" GIT_AUTHOR_EMAIL="$AE" GIT_AUTHOR_DATE="$AD" \
         GIT_COMMITTER_NAME="$CN" GIT_COMMITTER_EMAIL="$CE" GIT_COMMITTER_DATE="$CD"
}

# pick_one <commit> [resolution-source]: replay one commit. Conflicts resolve
# from the picked commit own tree, so the patch that survives is the patch the
# commit recorded. The identity export is inherited by cherry-pick --continue,
# which otherwise stamps a fresh committer on every conflicted pick.
pick_one() {
  local C=$1 R=${2:-$1} files f before after
  meta "$C"
  before=$(git rev-parse HEAD)
  if ! git cherry-pick --allow-empty "$C" </dev/null >/dev/null 2>&1; then
    files=$(git diff --name-only --diff-filter=U </dev/null)
    CONFLICTS=$((CONFLICTS+1))
    for f in $files; do
      git checkout "$R" -- "$f" </dev/null 2>/dev/null || git rm -q -- "$f" </dev/null
    done
    git add -A </dev/null
    GIT_EDITOR=true git cherry-pick --allow-empty --continue </dev/null >/dev/null 2>&1
  fi
  after=$(git rev-parse HEAD)
  if [ "$before" = "$after" ]; then
    echo "FAIL: picking $C produced no commit (tree unchanged); replay would lose it"
    exit 1
  fi
  PICK=$((PICK+1))
}

for C in "${COMMITS[@]}"; do
  parents=$(git rev-list --parents -n1 "$C" </dev/null | wc -w)
  if [ "$parents" -gt 2 ]; then
    P1=$(git rev-parse "$C^1" </dev/null)
    P2=$(git rev-parse "$C^2" </dev/null)
    mapfile -t BRANCH < <(git rev-list --reverse --topo-order --no-merges "$P1..$P2")
    if [ "${#BRANCH[@]}" -eq 0 ]; then
      # Nothing on the second side: this merge only synchronised the branch.
      ELIMINATED=$((ELIMINATED+1))
      continue
    fi
    git checkout -q -B rb flatten </dev/null || exit 1
    for B in "${BRANCH[@]}"; do
      pick_one "$B" "$B"
    done
    git checkout -q flatten </dev/null
    meta "$C"
    # Rebuild the merge from the recorded merge tree. Object creation, not a
    # three-way merge: the resolution is whatever the original merge recorded.
    NEW=$(printf %s "$MSG" | git commit-tree "$C^{tree}" \
          -p "$(git rev-parse refs/heads/flatten)" -p "$(git rev-parse refs/heads/rb)" -F -) || {
      echo "merge commit-tree failed at $C"
      exit 1
    }
    git update-ref -m "flatten: rebuild merge $C" refs/heads/flatten "$NEW" "$(git rev-parse refs/heads/flatten)" || exit 1
    git reset --hard -q refs/heads/flatten </dev/null || exit 1
    MERGE=$((MERGE+1))
  else
    pick_one "$C"
  fi
done

echo "merges_rebuilt=$MERGE merges_eliminated=$ELIMINATED picks=$PICK conflicts=$CONFLICTS"
echo "tree_new=$(git rev-parse HEAD^{tree})"
echo "tree_old=$(git rev-parse "$TIP^{tree}")"
if [ "$(git rev-parse HEAD^{tree})" != "$(git rev-parse "$TIP^{tree}")" ]; then
  echo "FAIL: tree mismatch; inspect branch flatten, original refs untouched"
  exit 1
fi
echo "tree_match=YES"
check_columns