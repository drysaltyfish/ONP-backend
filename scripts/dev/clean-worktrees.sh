#!/usr/bin/env bash
# Clean up the worktrees left behind by parallel agents.
#
#   bash scripts/dev/clean-worktrees.sh
#
# Windows keeps a directory handle open for a moment after the process holding
# it exits, so "git worktree remove --force" can fail on the first try even
# though nothing else is using the tree (retro 2026-12-02-refactor-07 section
# 11.8). This script removes every linked worktree, prunes stale registrations,
# retries the failures three times with a short sleep, and finally reports the
# directories that are still there.
#
# It only cleans worktrees: it never deletes a branch, never touches the main
# worktree, and never removes the worktree it is running from. Uncommitted work
# in the listed worktrees is discarded, because that is what --force means; land
# or stash your changes before running it.
#
# Exit status: 0 nothing left, 1 leftovers reported, 2 the script could not run.
set -uo pipefail

RETRIES=3
SLEEP=${CLEAN_WORKTREES_SLEEP:-2}

ROOT=$(git rev-parse --show-toplevel 2>/dev/null) || {
  echo 'clean-worktrees: not inside a git worktree' >&2
  exit 2
}
cd "$ROOT" || exit 2

# Compare paths through the filesystem while the directory exists, and as the
# literal string once it is gone (a deleted worktree has no canonical path).
canonical() {
  if [ -d "$1" ]; then
    (cd "$1" && pwd -P)
  else
    printf '%s' "$1"
  fi
}

CURRENT=$(canonical "$ROOT")
mapfile -t WORKTREES < <(git worktree list --porcelain | sed -n 's/^worktree //p')
if [ ${#WORKTREES[@]} -eq 0 ]; then
  echo 'clean-worktrees: git worktree list returned nothing' >&2
  exit 2
fi
MAIN=${WORKTREES[0]}
REMOVED=0
PENDING=()

# Pass 1: remove each linked worktree. Failures are retried after the prune,
# because a stale entry whose directory is already gone also fails here and is
# cleaned by the prune instead.
for ((i = 1; i < ${#WORKTREES[@]}; i++)); do
  path=${WORKTREES[$i]}
  if [ "$(canonical "$path")" = "$CURRENT" ]; then
    echo "skip  $path (the worktree this script runs in)"
    continue
  fi
  if git worktree remove --force "$path" 2>/dev/null; then
    echo "gone  $path"
    REMOVED=$((REMOVED + 1))
  else
    PENDING+=("$path")
  fi
done
git worktree prune

# Pass 2: retry the failures; a handle that failed pass 1 is usually gone by the
# second or third attempt.
if [ ${#PENDING[@]} -gt 0 ]; then
  for path in "${PENDING[@]}"; do
    attempt=0
    while [ "$attempt" -lt "$RETRIES" ]; do
      attempt=$((attempt + 1))
      sleep "$SLEEP"
      if git worktree remove --force "$path" 2>/dev/null; then
        echo "gone  $path (retry $attempt)"
        REMOVED=$((REMOVED + 1))
        break
      fi
      git worktree prune
    done
  done
  git worktree prune
fi

# Report what is left. Nothing is silenced: a surviving directory is named here
# and the exit status is non-zero.
registered=$(git worktree list --porcelain | sed -n 's/^worktree //p')
LEFT=0
for ((i = 1; i < ${#WORKTREES[@]}; i++)); do
  path=${WORKTREES[$i]}
  [ "$(canonical "$path")" = "$CURRENT" ] && continue
  [ -e "$path" ] || continue
  if printf '%s\n' "$registered" | grep -qxF "worktree $path"; then
    echo "left  $path (still registered: another process may be using it)"
  else
    echo "left  $path (directory left behind, remove it by hand)"
  fi
  LEFT=$((LEFT + 1))
done

echo "clean-worktrees: removed $REMOVED, residual $LEFT; branches and the main worktree ($MAIN) untouched"
if [ "$LEFT" -ne 0 ]; then
  exit 1
fi
exit 0
