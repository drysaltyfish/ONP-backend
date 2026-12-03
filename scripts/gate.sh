#!/usr/bin/env bash
# Local merge gate: run this before merging a branch into the integration branch.
#
#   bash scripts/gate.sh          # make gate
#
# The gate answers one question: since the last commit at which the suite was
# green, what could the current HEAD have broken? It keeps its answer in
# .gate/last-green (gitignored, local only), which holds the commit of the last
# green run:
#
#   no green point  -> go test -timeout 30m ./... (the whole suite)
#   green point     -> go vet ./..., go build ./..., then go test -count=1 for
#                      exactly the packages whose .go files changed since it
#
# A change that touches no Go file (docs, Makefile, scripts/*.py, .github) runs
# no package test at all: there is no package that could turn red from it. That
# is also why .scratch/ (gitignored) never triggers a run.
#
# vet and build always run: they cover the whole module, cost a few seconds and
# catch the breakage a package-local test run would miss (a changed signature
# used by a caller). The full-suite path runs them too, so both paths refuse the
# same class of red.
#
# Exit status: 0 green and the state advanced; 1 red (state untouched, so the
# next run retries the same range); 2 the gate could not run (not a git repo,
# unreadable state commit, diff failed).
#
# Windows/MSYS: make is often absent, so run "bash scripts/gate.sh" directly;
# the recipe in the Makefile is the same line.
set -uo pipefail

ROOT=$(git rev-parse --show-toplevel) || exit 2
cd "$ROOT" || exit 2

STATE_DIR="$ROOT/.gate"
STATE="$STATE_DIR/last-green"
HEAD_SHA=$(git rev-parse HEAD) || exit 2
START=$(date +%s)

say() { printf '%s\n' "$*"; }
took() { echo $(( $(date +%s) - START )); }
red() {
	say "gate: RED at step '$1' after $(took)s; green point NOT advanced"
	exit 1
}

# One gate per machine at a time. Two concurrent suites share the
# embedded-postgres instances and the CPU, and the run that loses the race can
# time out in an unrelated package: during the M2 close-out that produced a
# false red (collab i/o timeout at 335s, green at 141s on an idle machine).
# mkdir is the atomic exclusive create that also works under Windows/MSYS;
# flock is not guaranteed there.
LOCK_DIR="$STATE_DIR/lock"
mkdir -p "$STATE_DIR" 2>/dev/null
if ! mkdir "$LOCK_DIR" 2>/dev/null; then
	OWNER=$(head -n 1 "$LOCK_DIR/owner" 2>/dev/null | tr -d '[:space:]')
	if [ -n "$OWNER" ] && kill -0 "$OWNER" 2>/dev/null; then
		say "gate: another gate is running on this machine (pid $OWNER); wait for it or stop it, then retry"
		exit 2
	fi
	say "gate: clearing a stale lock (pid ${OWNER:-unknown}, no live process)"
	rm -rf "$LOCK_DIR"
	mkdir "$LOCK_DIR" 2>/dev/null || { say 'gate: cannot take the gate lock'; exit 2; }
fi
printf '%s\n' "$$" > "$LOCK_DIR/owner"
trap 'rm -rf "$LOCK_DIR"' EXIT INT TERM

LAST=""
if [ -f "$STATE" ]; then
	LAST=$(head -n 1 "$STATE" | tr -d '[:space:]')
fi

FULL=1
if [ -n "$LAST" ]; then
	if ! git cat-file -e "$LAST^{commit}" 2>/dev/null; then
		say "gate: $STATE names a commit this clone cannot read ($LAST); running the full suite"
		LAST=""
	elif ! git merge-base --is-ancestor "$LAST" "$HEAD_SHA" 2>/dev/null; then
		say "gate: $LAST is not an ancestor of $HEAD_SHA (history rewritten?); running the full suite"
		LAST=""
	else
		FULL=0
	fi
fi

say "gate: vet + build the whole module"
go vet ./... || red "go vet ./..."
go build ./... || red "go build ./..."

if [ "$FULL" = "1" ]; then
	say "gate: no usable green point, running the full suite (go test -timeout 30m ./...)"
	go test -timeout 30m ./... || red "go test -timeout 30m ./..."
else
	CHANGED=$(git diff --name-only "$LAST" "$HEAD_SHA") || {
		say "gate: cannot diff $LAST..$HEAD_SHA"
		exit 2
	}
	PKGS=""
	COUNT=0
	for FILE in $CHANGED; do
		case "$FILE" in
			*.go) ;;
			*) continue ;;
		esac
		DIR=$(dirname "$FILE")
		# A package whose files were all deleted has nothing left to test;
		# vet and build above still cover every import that referenced it.
		[ -d "$ROOT/$DIR" ] || continue
		ls "$ROOT/$DIR"/*.go >/dev/null 2>&1 || continue
		go list "./$DIR" >/dev/null 2>&1 || continue
		case " $PKGS " in
			*" ./$DIR "*) ;;
			*) PKGS="$PKGS ./$DIR"; COUNT=$((COUNT + 1));;
		esac
	done
	say "gate: since $LAST ($(git rev-parse --short "$LAST" 2>/dev/null)) $COUNT Go package(s) changed"
	if [ "$COUNT" -eq 0 ]; then
		say "gate: no Go package changed (docs, tooling or config only); no package test to run"
	else
		say "gate: go test -count=1$PKGS"
		go test -count=1 $PKGS || red "go test -count=1$PKGS"
	fi
fi

mkdir -p "$STATE_DIR" || exit 2
printf '%s\n' "$HEAD_SHA" >"$STATE" || exit 2
say "gate: GREEN at $(git rev-parse --short "$HEAD_SHA") in $(took)s; wrote $STATE"
