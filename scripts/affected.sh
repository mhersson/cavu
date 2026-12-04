#!/bin/sh
# Prints go=true|false and web=true|false: whether a file changed in base...head
# can affect CI's Go jobs and its web job. Usage: affected.sh base head. A rename
# counts as both its paths, and a path the table does not name affects both.
# When git cannot list the files, it says why and answers true for both.
set -u
export LC_ALL=C

base=${1:?usage: affected.sh base head}
head=${2:?usage: affected.sh base head}

classify() {
	case $1 in
	*.go | go.mod | */go.mod | go.sum | */go.sum | go.work | */go.work | go.work.sum | */go.work.sum | \
		.golangci.yaml | cmd/* | internal/* | web/dist/*)
		go=true
		;;
	web/src/* | web/public/* | .nvmrc) web=true ;;
	# web/ is itself a Go package, so only the app's own files there skip Go.
	web/*/*) go=true web=true ;;
	web/*.html | web/*.js | web/*.json | web/*.ts) web=true ;;
	web/*) go=true web=true ;;
	docs/* | LICENSE) ;;
	# Any other nested path, under scripts/, .github/ or a new directory.
	*/*) go=true web=true ;;
	*.md) ;;
	*) go=true web=true ;;
	esac
}

# Prove the table on a path of each kind before a skip is trusted.
for c in 'docs/a.md false false' 'README.md false false' 'internal/prompts/a.md true false' \
	'web/handler.go true false' 'web/dist/placeholder.html true false' 'web/src/a.tsx false true' \
	'web/go.mod true false' 'web/a.s true true' 'web/package.json false true' \
	'Makefile true true' 'scripts/affected.sh true true' '.github/workflows/ci.yaml true true'; do
	set -- $c
	go=false web=false
	classify "$1"
	[ "$go $web" = "$2 $3" ] || { echo "affected: the table reads $1 as go=$go web=$web, not go=$2 web=$3" >&2; exit 1; }
done

everything() {
	echo "affected: $1; every job runs" >&2
	printf 'go=true\nweb=true\n'
	exit 0
}

for r in "$base" "$head"; do
	git rev-parse --verify --quiet "$r^{commit}" >/dev/null || everything "no commit $r"
done

files=$(git diff --name-only --no-renames "$base...$head") || everything "git cannot list the files of $base...$head"

go=false web=false
while IFS= read -r f; do
	[ -n "$f" ] || continue
	g=$go w=$web go=false web=false
	classify "$f"
	echo "affected: $f: go=$go web=$web" >&2
	[ "$g" = true ] && go=true
	[ "$w" = true ] && web=true
done <<EOF
$files
EOF

printf 'go=%s\nweb=%s\n' "$go" "$web"
