package runner

import (
	"bytes"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/env"
	"github.com/mhersson/cavu/internal/testkit/gitrepo"
	"github.com/mhersson/cavu/internal/verify"
)

func TestParseFiles(t *testing.T) {
	files := map[string]string{
		"go.mod":       "module x\n",
		"package.json": "{}",
		"Makefile":     "",
		"My App.sln":   "\x00binary\n7 not a header\n-\n",
	}
	manifests := []string{"package.json", "apps/my site/package.json", "odd\ndir/package.json"}

	got, gotManifests, err := parseFiles(frame(files, manifests...))
	require.NoError(t, err)
	require.Len(t, got, len(files))
	assert.Equal(t, manifests, gotManifests)

	for name, content := range files {
		assert.Equal(t, content, string(got[name]), name)
	}

	got, gotManifests, err = parseFiles(frame(nil))
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, gotManifests)

	for name, stream := range map[string]string{
		"nothing":              "",
		"no newline":           "3 go.mod",
		"no name":              "3\nabc",
		"a size past the end":  "9 go.mod\nabc",
		"a negative size":      "-1 go.mod\n",
		"a size not a number":  "x go.mod\nabc",
		"no manifests' line":   "3 go.mod\nabc",
		"a path without a NUL": "-\napps/package.json",
		"an empty path":        "-\na/package.json\x00\x00",
	} {
		_, _, err := parseFiles([]byte(stream))
		assert.Error(t, err, name)
	}
}

func TestReadFiles(t *testing.T) {
	t.Run("the files at the commit", func(t *testing.T) {
		f := newFake()
		f.nested = []string{"apps/my site/package.json"}

		got, manifests, err := readFiles(t.Context(), fakeContainer{f: f}, baseCommit)
		require.NoError(t, err)
		assert.Equal(t, map[string][]byte{"go.mod": []byte(rootFiles()["go.mod"]), "Makefile": []byte(rootFiles()["Makefile"])}, got)
		assert.Equal(t, []string{"apps/my site/package.json"}, manifests)
		assert.Equal(t, []string{baseCommit}, f.reads)
	})

	t.Run("too large", func(t *testing.T) {
		f := newFake()
		f.files["package.json"] = strings.Repeat("x", maxFilesSize)

		_, _, err := readFiles(t.Context(), fakeContainer{f: f}, baseCommit)
		require.ErrorIs(t, err, errFilesTooLarge)
	})

	t.Run("a command that fails", func(t *testing.T) {
		f := newFake()
		f.readCode = 1

		_, _, err := readFiles(t.Context(), fakeContainer{f: f}, baseCommit)
		require.Error(t, err)
	})

	t.Run("a commit that is not a full id", func(t *testing.T) {
		for _, commit := range []string{"", "HEAD", "--output=/tmp/x", baseCommit[:12], strings.ToUpper(baseCommit)} {
			f := newFake()

			_, _, err := readFiles(t.Context(), fakeContainer{f: f}, commit)
			require.Error(t, err, commit)
			assert.Empty(t, f.calls(), "nothing ran for %q", commit)
		}
	})
}

// The read covers every file detection and the verify suggestion use.
func TestFilePatterns(t *testing.T) {
	patterns := filePatterns()

	for _, name := range append(env.VersionFiles(), verify.SuggestFiles()...) {
		assert.True(t, slices.ContainsFunc(patterns, func(p string) bool {
			ok, _ := path.Match(p, name)

			return ok || p == name
		}), name)
	}
}

// The read, run with the host's git on a repository, reads the root files and
// lists the commit's tracked package.json files at any depth, whatever their
// folders are named and wherever they move, but none a dependency directory
// holds, no other file and no link. It needs the GNU tools the sandbox image has.
func TestReadScriptOnARepository(t *testing.T) {
	for _, tool := range []string{"bash", "git", "sed"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this host", tool)
		}
	}

	if out, err := exec.Command("sed", "--version").Output(); err != nil || !bytes.Contains(out, []byte("GNU")) {
		t.Skip("the read uses GNU sed, as the sandbox image has")
	}

	gitrepo.Isolate(t)

	ran := filepath.Join(t.TempDir(), "ran")
	dir := gitrepo.New(t, map[string]string{
		"go.mod":                             rootFiles()["go.mod"],
		"Makefile":                           rootFiles()["Makefile"],
		"notes.txt":                          "not read\n",
		"apps/my site/package.json":          `{"scripts":{"preinstall":"touch ` + ran + `"}}`,
		"apps/café/package.json":             "{}",
		"odd\ndir/package.json":              "{}",
		"web/index.html":                     "<p>no package here</p>\n",
		"web/tsconfig.json":                  "{}",
		"docs/my-package.json":               "{}",
		"docs/package.json.bak":              "{}",
		"node_modules/left-pad/package.json": "{}",
		"apps/my site/node_modules/react/package.json": "{}",
		"vendor/github.com/acme/ui/package.json":       "{}",
		"static/bower_components/jquery/package.json":  "{}",
	})
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "linked"), 0o750))
	require.NoError(t, os.Symlink("../apps/café/package.json", filepath.Join(dir, "linked", "package.json")))
	first := gitrepo.Commit(t, dir, nil, "link a manifest")

	gitrepo.Git(t, dir, "mv", "apps/my site", "apps/www")
	renamed := gitrepo.Commit(t, dir, nil, "rename the site's folder")

	read := func(commit string) (map[string][]byte, []string) {
		argv := readArgv(commit)
		argv[2] = strings.ReplaceAll(readScript, "/workspace", dir)

		out, err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).Output()
		require.NoError(t, err)

		files, manifests, err := parseFiles(out)
		require.NoError(t, err)

		return files, manifests
	}

	files, manifests := read(first)
	assert.Equal(t, map[string][]byte{"go.mod": []byte(rootFiles()["go.mod"]), "Makefile": []byte(rootFiles()["Makefile"])}, files)
	assert.ElementsMatch(t, []string{"apps/my site/package.json", "apps/café/package.json", "odd\ndir/package.json"}, manifests)

	_, manifests = read(renamed)
	assert.ElementsMatch(t, []string{"apps/www/package.json", "apps/café/package.json", "odd\ndir/package.json"}, manifests)

	_, err := os.Stat(ran)
	assert.ErrorIs(t, err, os.ErrNotExist, "no package script ran")
}
