package codex

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proc"
)

const (
	stageLimit = 16 << 20
	skillDir   = "cavu-skills"
)

//go:embed skills.txt
var skillHeader string

func readInstructions(ctx context.Context, s driver.Spec) (string, map[string]driver.File, error) {
	var base map[string]driver.File

	if s.BaseCommit != "" {
		if s.BaseSource == nil {
			return "", nil, errors.New("cannot read the base commit without the project mirror")
		}

		err := s.BaseSource(ctx, func(mirror proc.Target) error {
			if mirror == nil {
				return errors.New("cannot open the project mirror")
			}

			var err error

			base, err = baseFiles(ctx, mirror, s.BaseCommit)

			return err
		})
		if err != nil {
			return "", nil, err
		}

		if base == nil {
			return "", nil, errors.New("the project mirror did not supply the base tree")
		}
	}

	skills := make(map[string]driver.File)
	maps.Copy(skills, s.InstanceSkills)

	for _, prefix := range []string{".codex/skills/", ".agents/skills/"} {
		for name, file := range base {
			if p, ok := strings.CutPrefix(name, prefix); ok {
				skills[p] = file
			}
		}
	}

	root := string(base["AGENTS.override.md"].Data)
	if strings.TrimSpace(root) == "" {
		root = string(base["AGENTS.md"].Data)
	}

	var sections []string

	for _, text := range []string{s.Instructions, s.InstanceInstructions, root} {
		if text != "" {
			sections = append(sections, text)
		}
	}

	var index strings.Builder

	for _, p := range slices.Sorted(maps.Keys(skills)) {
		if !fs.ValidPath(p) || p == "." || strings.ContainsRune(p, 0) {
			return "", nil, errors.New("invalid skill path, check the skills directory")
		}

		if path.Base(p) == "SKILL.md" {
			fmt.Fprintf(&index, "\n- %q %s", path.Join(s.ConfigDir, skillDir, p), description(skills[p].Data))
		}
	}

	if index.Len() != 0 {
		sections = append(sections, strings.TrimSpace(skillHeader)+index.String())
	}

	return strings.Join(sections, "\n\n"), skills, nil
}

// Only advertise the short description. The complete file stays in the
// sandbox for the agent to read when the skill applies.
func description(data []byte) string {
	first, header, _ := strings.Cut(string(data), "\n")
	if strings.TrimSpace(first) != "---" {
		return ""
	}

	for line := range strings.Lines(header) {
		if strings.TrimSpace(line) == "---" {
			break
		}

		if text, ok := strings.CutPrefix(line, "description:"); ok {
			return strings.TrimSpace(text)
		}
	}

	return ""
}

// Only the mirror can supply regular blobs. The workspace can replace even
// the objects stored under a known commit ID.
func baseFiles(ctx context.Context, mirror proc.Target, commit string) (map[string]driver.File, error) {
	git := func(stdin string, args ...string) ([]byte, error) {
		out := proc.NewBuffer(stageLimit)
		cmd := proc.Command{
			Dir: "/mirror", Stdout: out,
			Argv: append([]string{"bash", "-c", proc.SandboxOnly(`exec git "$@"`), "bash"}, args...),
			Env: []string{
				"PATH=/usr/bin:/bin", "HOME=/run/cavu", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0",
			},
		}

		// Diagnostics may include arbitrary content from the repository.
		if err := proc.Run(ctx, mirror, cmd, strings.NewReader(stdin)); err != nil {
			return nil, fmt.Errorf("git %s failed, check the stored base commit and sandbox image", args[0])
		}

		if out.Dropped() {
			return nil, errors.New("base instructions and skills exceed 16 MiB")
		}

		return out.Bytes(), nil
	}

	listing, err := git("", "ls-tree", "-r", "-z", commit, "--", "AGENTS.md", "AGENTS.override.md", ".codex/skills", ".agents/skills")
	if err != nil {
		return nil, err
	}

	type entry struct{ path, id, mode string }

	var (
		entries []entry
		ids     strings.Builder
	)

	for rec := range strings.SplitSeq(string(listing), "\x00") {
		if rec == "" {
			continue
		}

		meta, p, ok := strings.Cut(rec, "\t")

		f := strings.Fields(meta)
		if !ok || len(f) != 3 || !objectID.MatchString(f[2]) {
			return nil, errors.New("invalid base tree listing")
		}

		if f[1] == "blob" && (f[0] == "100644" || f[0] == "100755") {
			entries = append(entries, entry{p, f[2], f[0]})
			ids.WriteString(f[2] + "\n")
		}
	}

	files := make(map[string]driver.File, len(entries))
	if len(entries) == 0 {
		return files, nil
	}

	data, err := git(ids.String(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}

	for _, e := range entries {
		head, body, _ := bytes.Cut(data, []byte("\n"))
		size, ok := strings.CutPrefix(string(head), e.id+" blob ")

		n, err := strconv.Atoi(size)
		if !ok || err != nil || n < 0 || n >= len(body) || body[n] != '\n' {
			return nil, errors.New("missing or invalid base instruction blob")
		}

		files[e.path] = driver.File{Data: body[:n], Executable: e.mode == "100755"}
		data = body[n+1:]
	}

	return files, nil
}

// The task home persists across processes. Do not follow a link in the
// config directory or let one redirect a resume outside the retained tree.
const stageScript = `set -eu
mkdir -p -- "$1"
cd -P -- "$1"
[ "$(pwd -P)" = "$1" ] || { echo "unsafe Codex home" >&2; exit 1; }
if [ -e sessions ] || [ -L sessions ]; then
    bad=$(find sessions ! \( -type d -o \( -type f -links 1 \) \) -print -quit)
    [ -d sessions ] && [ -z "$bad" ] || { echo "unsafe Codex session tree" >&2; exit 1; }
fi
find . -mindepth 1 -maxdepth 1 ! -name sessions -exec rm -rf -- {} +
tar -x -m -k -f -`

func stage(ctx context.Context, t proc.Target, dir string, config []byte, skills map[string]driver.File) error {
	// Include tar headers and padding in the cap, even for empty files.
	stream := proc.NewBuffer(4 * stageLimit)
	tw := tar.NewWriter(stream)
	add := func(p string, f driver.File) error {
		mode := int64(0o600)
		if f.Executable {
			mode = 0o700
		}

		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Size: int64(len(f.Data)), Mode: mode}); err != nil {
			return err
		}

		_, err := tw.Write(f.Data)

		return err
	}

	if err := add("config.toml", driver.File{Data: config}); err != nil {
		return err
	}

	for _, p := range slices.Sorted(maps.Keys(skills)) {
		if err := add(skillDir+"/"+p, skills[p]); err != nil {
			return err
		}
	}

	if err := tw.Close(); err != nil {
		return err
	}

	if stream.Dropped() {
		return errors.New("skill archive exceeds 64 MiB")
	}

	cmd := proc.Command{
		Argv: []string{"bash", "-c", proc.SandboxOnly(stageScript), "bash", dir},
		Env:  []string{"PATH=/usr/bin:/bin"}, Dir: "/tmp", Stdout: io.Discard,
	}
	if err := proc.Run(ctx, t, cmd, bytes.NewReader(stream.Bytes())); err != nil {
		return errors.New("cannot stage files, check the sandbox image, free space and links in the task home")
	}

	return nil
}
