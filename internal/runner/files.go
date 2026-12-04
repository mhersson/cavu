package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/env"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/verify"
)

const (
	maxFilesSize = 8 << 20
	filesTimeout = time.Minute
)

// errFilesTooLarge is a repository whose root files and manifest paths the
// read takes are too large together: a fact about the repository, not a fault
// of the sandbox.
var errFilesTooLarge = fmt.Errorf("the repository's root version and build files and the paths of its %s files are larger than %d MiB together",
	env.NodeManifest, maxFilesSize>>20)

var errMalformedFiles = errors.New("read the root files: the listing is malformed")

var commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// readScript prints, for each regular file at the root of commit $1 whose
// name matches one of the patterns after $3, a "<size> <name>" line and the
// file's bytes. Then it prints a "-" line and, each ended by a NUL, the paths
// of the commit's regular files named $2 at any depth, but those below a
// directory whose whole name the ERE $3 matches. It reads git's objects, so
// the files are the commit's whatever the working tree holds, and reads no
// manifest's bytes. Only ls-tree's default format leaves a path unquoted
// under -z.
const readScript = `set -o pipefail
c=$1
m=$2
x=$3
shift 3
git -C /workspace ls-tree --format='%(objectmode) %(objectsize) %(path)' --end-of-options "$c" |
while IFS= read -r line; do
  mode=${line%% *}
  rest=${line#* }
  size=${rest%% *}
  name=${rest#* }
  case $mode in 100644 | 100755) ;; *) continue ;; esac
  for p in "$@"; do
    case $name in
    $p)
      printf '%s %s\n' "$size" "$name"
      git -C /workspace cat-file blob "$c:$name" || exit 1
      break
      ;;
    esac
  done
done || exit 1
printf '%s\n' -
git -C /workspace ls-tree -r -z --end-of-options "$c" |
  sed -z -E -e '/^100(644|755) blob [0-9a-f]+\t/!d' -e 's/^[0-7]+ blob [0-9a-f]+\t//' -e "\#(^|/)($x)/#d" -e "\#(^|/)$m\$#!d"`

// filePatterns are the root files detection and the verify suggestion read;
// some are path.Match patterns.
func filePatterns() []string {
	out := append(env.VersionFiles(), verify.SuggestFiles()...)
	slices.Sort(out)

	return slices.Compact(out)
}

// readArgv is the read of the files at commit: the root files, and the paths
// of the Node manifests outside the dependency directories.
func readArgv(commit string) []string {
	dirs := make([]string, len(env.DependencyDirs()))
	for i, d := range env.DependencyDirs() {
		dirs[i] = regexp.QuoteMeta(d)
	}

	return append([]string{"bash", "-c", readScript, "bash", commit, regexp.QuoteMeta(env.NodeManifest), strings.Join(dirs, "|")}, filePatterns()...)
}

// readFiles reads the root files detection and the verify suggestion need,
// and the paths of the Node manifests below the root, as they are at commit,
// in one command. A file the commit lacks is absent.
func readFiles(ctx context.Context, c container, commit string) (map[string][]byte, []string, error) {
	if !commitID.MatchString(commit) {
		return nil, nil, errors.New("read the root files: the base commit is not a full commit id")
	}

	ctx, cancel := context.WithTimeout(ctx, filesTimeout)
	defer cancel()

	out := proc.NewBuffer(maxFilesSize)

	if err := proc.Run(ctx, c, proc.Command{Argv: readArgv(commit), Stdout: out}, nil); err != nil {
		return nil, nil, fmt.Errorf("read the root files: %w", err)
	}

	if out.Dropped() {
		return nil, nil, errFilesTooLarge
	}

	return parseFiles(out.Bytes())
}

// parseFiles reads what readScript prints.
func parseFiles(b []byte) (map[string][]byte, []string, error) {
	files := map[string][]byte{}

	for {
		header, rest, ok := bytes.Cut(b, []byte("\n"))
		if ok && string(header) == "-" {
			manifests, err := parsePaths(rest)

			return files, manifests, err
		}

		sizeText, name, named := strings.Cut(string(header), " ")
		size, err := strconv.Atoi(sizeText)

		if !ok || !named || name == "" || err != nil || size < 0 || size > len(rest) {
			return nil, nil, errMalformedFiles
		}

		files[name] = rest[:size:size]
		b = rest[size:]
	}
}

// parsePaths reads paths each ended by a NUL.
func parsePaths(b []byte) ([]string, error) {
	if len(b) == 0 {
		return nil, nil
	}

	body, ok := bytes.CutSuffix(b, []byte{0})
	if !ok {
		return nil, errMalformedFiles
	}

	paths := strings.Split(string(body), "\x00")
	if slices.Contains(paths, "") {
		return nil, errMalformedFiles
	}

	return paths, nil
}
