#!/bin/sh
# Tests affected.sh on real git diffs in a scratch repository. Each change is
# committed on a branch off a base and merged into the base with --no-ff, as
# GitHub's merge ref is, and the answer for the merge's parents must match; a
# diff git cannot list must answer true for both and exit 0.
set -u
export LC_ALL=C

script=$(cd "$(dirname "$0")" && pwd)/affected.sh || exit 1
repo=$(mktemp -d "${TMPDIR:-/tmp}/affected-test.XXXXXX") || exit 1
trap 'rm -rf "$repo"' EXIT

# Neither the user's nor the system's git config, so no signing or hooks.
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com

must() {
	"$@" >/dev/null 2>&1 || { echo "affected-test: cannot set up: $*"; exit 1; }
}

cd "$repo" || exit 1
must git -c init.defaultBranch=main init
must mkdir -p docs internal/engine web/src
for f in README.md Makefile docs/run.md internal/engine/flags.go web/handler.go web/package.json web/src/App.tsx; do
	echo "$f" > "$f" || exit 1
done
must git add -A
must git commit -m base
must git tag base

fail=0

# answer NAME WANT BASE HEAD: the script exits 0 and prints WANT, on one line.
answer() {
	out=$(sh "$script" "$3" "$4" 2>/dev/null) && rc=0 || rc=$?
	got=$(printf '%s' "$out" | tr '\n' ' ')
	[ "$rc $got" = "0 $2" ] || { echo "affected-test: $1: exit $rc and '$got', want exit 0 and '$2'"; fail=1; }
}

# merged NAME WANT CHANGE [MAIN]: CHANGE is committed off base and MAIN, when
# given, on base; the first is merged into the second.
merged() {
	must git checkout -q --detach base
	must sh -c "$3"
	must git add -A
	must git commit -q --allow-empty -m "$1"
	pr=$(git rev-parse HEAD) || exit 1
	must git checkout -q --detach base
	if [ $# -ge 4 ]; then
		must sh -c "$4"
		must git add -A
		must git commit -q -m main
	fi
	must git merge -q --no-ff -m merge "$pr"
	answer "$1" "$2" HEAD^1 HEAD^2
}

merged 'docs only' 'go=false web=false' 'echo x >> docs/run.md && echo x >> README.md'
merged 'backend only' 'go=true web=false' 'echo x >> internal/engine/flags.go'
merged 'frontend only' 'go=false web=true' 'echo x >> web/src/App.tsx'
merged 'frontend file in the web package' 'go=false web=true' 'echo x >> web/package.json'
merged 'module file in the web package' 'go=true web=false' 'echo "module x" > web/go.mod'
merged 'mixed' 'go=true web=true' 'echo x >> internal/engine/flags.go && echo x >> web/src/App.tsx'
merged 'Makefile' 'go=true web=true' 'echo x >> Makefile'
merged 'added' 'go=false web=true' 'echo x > web/src/New.tsx'
merged 'deleted' 'go=true web=false' 'git rm -q internal/engine/flags.go'
merged 'renamed out of internal' 'go=true web=false' 'git mv internal/engine/flags.go docs/flags.txt'
merged 'Go in an earlier commit' 'go=true web=false' \
	'echo x >> internal/engine/flags.go && git add -A && git commit -q -m go && echo x >> docs/run.md'
merged 'docs while the base changed Go' 'go=false web=false' 'echo x >> docs/run.md' 'echo y >> internal/engine/flags.go'
merged 'no change' 'go=false web=false' ':'

answer 'a missing ref' 'go=true web=true' 0000000000000000000000000000000000000000 base
must git checkout -q --detach base
must git commit -q --allow-empty -m single
answer 'no second parent' 'go=true web=true' HEAD^1 HEAD^2
must git checkout -q --orphan lone
must git commit -q -m lone
answer 'no merge base' 'go=true web=true' base lone

[ "$fail" = 0 ] && echo "affected-test: every case passes"
exit "$fail"
