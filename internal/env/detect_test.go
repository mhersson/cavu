package env

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDetect(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		files      map[string]string
		overrides  map[string]string
		wantTools  []Tool
		wantEco    []string
		wantErrHas string
	}{
		{name: "no files", files: nil, wantTools: nil, wantEco: nil},
		{
			name:      "go directive",
			files:     map[string]string{"go.mod": "module x\n\ngo 1.27.4\n"},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:      "go toolchain wins",
			files:     map[string]string{"go.mod": "module x\n\ngo 1.27.4 // note\n\ntoolchain go1.27.5\n"},
			wantTools: []Tool{{"go", "1.27.5"}}, wantEco: []string{"go"},
		},
		{
			name:      "go toolchain default ignored",
			files:     map[string]string{"go.mod": "module x\ngo 1.27.4\ntoolchain default\n"},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:      "go prerelease",
			files:     map[string]string{"go.mod": "module x\ngo 1.28rc1\n"},
			wantTools: []Tool{{"go", "1.28rc1"}}, wantEco: []string{"go"},
		},
		{
			name:       "go bad version",
			files:      map[string]string{"go.mod": "module x\ngo banana\n"},
			wantErrHas: "go.mod",
		},
		{
			name:      "nvmrc",
			files:     map[string]string{".nvmrc": "v22.3.0\n"},
			wantTools: []Tool{{"node", "22.3.0"}}, wantEco: []string{"node"},
		},
		{
			name:      "nvmrc comments",
			files:     map[string]string{".nvmrc": "# pinned\n\nv22.3.0 # lts\n"},
			wantTools: []Tool{{"node", "22.3.0"}}, wantEco: []string{"node"},
		},
		{
			name:      "nvmrc lts alias",
			files:     map[string]string{".nvmrc": "lts/*\n"},
			wantTools: []Tool{{"node", "lts"}}, wantEco: []string{"node"},
		},
		{
			name:      "nvmrc beats engines",
			files:     map[string]string{".nvmrc": "20.1.0", "package.json": `{"engines":{"node":"^22"}}`},
			wantTools: []Tool{{"node", "20.1.0"}}, wantEco: []string{"node"},
		},
		{
			name:      "engines range",
			files:     map[string]string{"package.json": `{"engines":{"node":">=20 <23"}}`},
			wantTools: []Tool{{"node", "lts"}}, wantEco: []string{"node"},
		},
		{
			name:      "engines caret",
			files:     map[string]string{"package.json": `{"engines":{"node":"^22"}}`},
			wantTools: []Tool{{"node", "22"}}, wantEco: []string{"node"},
		},
		{
			name:      "engines x",
			files:     map[string]string{"package.json": `{"engines":{"node":"20.x"}}`},
			wantTools: []Tool{{"node", "20"}}, wantEco: []string{"node"},
		},
		{
			name:      "engines exact",
			files:     map[string]string{"package.json": `{"engines":{"node":"20.11.1"}}`},
			wantTools: []Tool{{"node", "20.11.1"}}, wantEco: []string{"node"},
		},
		{
			name:      "node default",
			files:     map[string]string{"package.json": `{}`},
			wantTools: []Tool{{"node", "lts"}}, wantEco: []string{"node"},
		},
		{
			name:      "pnpm package manager",
			files:     map[string]string{"package.json": `{"packageManager":"pnpm@9.1.0+sha512.abc"}`},
			wantTools: []Tool{{"node", "lts"}, {"pnpm", "9.1.0"}}, wantEco: []string{"node"},
		},
		{
			name:      "yarn package manager",
			files:     map[string]string{"package.json": `{"packageManager":"yarn@4.2.1"}`},
			wantTools: []Tool{{"node", "lts"}, {"yarn", "4.2.1"}}, wantEco: []string{"node"},
		},
		{
			name:      "other package manager ignored",
			files:     map[string]string{"package.json": `{"packageManager":"bun@1.0.0"}`},
			wantTools: []Tool{{"node", "lts"}}, wantEco: []string{"node"},
		},
		{
			name:       "package.json not json",
			files:      map[string]string{"package.json": `not json`},
			wantErrHas: "package.json",
		},
		{
			name:      "python version file",
			files:     map[string]string{".python-version": "# c\n3.11.4\n"},
			wantTools: []Tool{{"python", "3.11.4"}}, wantEco: []string{"python"},
		},
		{
			name:      "pyproject requires-python",
			files:     map[string]string{"pyproject.toml": "[project]\nrequires-python = \">=3.12\"\n"},
			wantTools: []Tool{{"python", "3.12"}}, wantEco: []string{"python"},
		},
		{
			name:      "pyproject other form",
			files:     map[string]string{"pyproject.toml": "[project]\nrequires-python = \"~=3.12\"\n"},
			wantTools: []Tool{{"python", "3"}}, wantEco: []string{"python"},
		},
		{
			name:       "pyproject syntax error",
			files:      map[string]string{"pyproject.toml": "[project\n"},
			wantErrHas: "pyproject.toml",
		},
		{
			name:      "python default from requirements",
			files:     map[string]string{"requirements.txt": "flask\n"},
			wantTools: []Tool{{"python", "3"}}, wantEco: []string{"python"},
		},
		{
			name:      "python version beats default",
			files:     map[string]string{"requirements.txt": "flask\n", ".python-version": "3.10.2\n"},
			wantTools: []Tool{{"python", "3.10.2"}}, wantEco: []string{"python"},
		},
		{
			name:      "rust channel",
			files:     map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"1.99.0\"\n"},
			wantTools: []Tool{{"rust", "1.99.0"}}, wantEco: []string{"rust"},
		},
		{
			name:      "rust default",
			files:     map[string]string{"Cargo.toml": "[package]\n"},
			wantTools: []Tool{{"rust", "stable"}}, wantEco: []string{"rust"},
		},
		{
			name:      "rust channel beats default",
			files:     map[string]string{"Cargo.toml": "[package]\n", "rust-toolchain.toml": "[toolchain]\nchannel = \"1.99.0\"\n"},
			wantTools: []Tool{{"rust", "1.99.0"}}, wantEco: []string{"rust"},
		},
		{
			name:       "rust toolchain syntax error",
			files:      map[string]string{"rust-toolchain.toml": "[toolchain\n"},
			wantErrHas: "rust-toolchain.toml",
		},
		{
			name:      "tool-versions",
			files:     map[string]string{".tool-versions": "# c\ngolang 1.26.1 1.25.0\nnodejs 20.1.0 # trailing\n\n"},
			wantTools: []Tool{{"go", "1.26.1"}, {"node", "20.1.0"}}, wantEco: []string{"go", "node"},
		},
		{
			name:      "bom package.json",
			files:     map[string]string{"package.json": "\xef\xbb\xbf{\"engines\":{\"node\":\"^22\"}}"},
			wantTools: []Tool{{"node", "22"}}, wantEco: []string{"node"},
		},
		{
			name:      "bom tool-versions",
			files:     map[string]string{".tool-versions": "\xef\xbb\xbfgolang 1.27.4\n"},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:      "crlf tool-versions",
			files:     map[string]string{".tool-versions": "golang 1.27.4\r\nnodejs 20.1.0\r\n"},
			wantTools: []Tool{{"go", "1.27.4"}, {"node", "20.1.0"}}, wantEco: []string{"go", "node"},
		},
		{
			name:      "crlf go.mod",
			files:     map[string]string{"go.mod": "module x\r\n\r\ngo 1.27.4\r\n"},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:       "tool-versions name without version",
			files:      map[string]string{".tool-versions": "golang\n"},
			wantErrHas: ".tool-versions",
		},
		{
			name: "mise toml only tools",
			files: map[string]string{"mise.toml": "[env]\nX = \"1\"\n[tasks.a]\nrun = \"echo\"\n" +
				"[tools]\ngo = \"1.26.0\"\nnodejs = [\"20\", \"18\"]\npython = { version = \"3.11\" }\n"},
			wantTools: []Tool{{"go", "1.26.0"}, {"node", "20"}, {"python", "3.11"}}, wantEco: []string{"go", "node", "python"},
		},
		{
			name:       "mise toml bad shape",
			files:      map[string]string{"mise.toml": "[tools]\ngo = 3\n"},
			wantErrHas: "mise.toml",
		},
		{
			name:       "mise toml syntax error",
			files:      map[string]string{"mise.toml": "[tools\n"},
			wantErrHas: "mise.toml",
		},
		{
			name: "tool-versions beats mise beats own file",
			files: map[string]string{
				"go.mod":         "module x\ngo 1.20\n",
				"mise.toml":      "[tools]\ngo = \"1.21\"\n",
				".tool-versions": "golang 1.22\n",
			},
			wantTools: []Tool{{"go", "1.22"}}, wantEco: []string{"go"},
		},
		{
			name: "mise beats own file",
			files: map[string]string{
				"go.mod":    "module x\ngo 1.20\n",
				"mise.toml": "[tools]\ngo = \"1.21\"\n",
			},
			wantTools: []Tool{{"go", "1.21"}}, wantEco: []string{"go"},
		},
		{
			name:      "tool implies ecosystem",
			files:     map[string]string{".tool-versions": "golang 1.27.4\n"},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:      "override implies ecosystem without default",
			overrides: map[string]string{"rust": "1.99.0", "node": "22.1.0"},
			wantTools: []Tool{{"node", "22.1.0"}, {"rust", "1.99.0"}}, wantEco: []string{"node", "rust"},
		},
		{
			name:      "implied python adds no default beyond its version",
			files:     map[string]string{".tool-versions": "python 3.11.2\n"},
			wantTools: []Tool{{"python", "3.11.2"}}, wantEco: []string{"python"},
		},
		{
			name:      "override replaces and adds",
			files:     map[string]string{"go.mod": "module x\ngo 1.20\n"},
			overrides: map[string]string{"go": "1.30.0", "zig": "0.13"},
			wantTools: []Tool{{"go", "1.30.0"}, {"zig", "0.13"}}, wantEco: []string{"go"},
		},
		{
			name:      "override beats default",
			files:     map[string]string{"package.json": `{}`},
			overrides: map[string]string{"node": "22.1.0"},
			wantTools: []Tool{{"node", "22.1.0"}}, wantEco: []string{"node"},
		},
		{
			name: "sorted and ecosystems sorted",
			files: map[string]string{
				"Cargo.toml": "", "package.json": "{}", "go.mod": "module x\ngo 1.20\n", "requirements.txt": "",
			},
			wantTools: []Tool{{"go", "1.20"}, {"node", "lts"}, {"python", "3"}, {"rust", "stable"}},
			wantEco:   []string{"go", "node", "python", "rust"},
		},
	}

	known := map[string]bool{}
	for _, f := range VersionFiles() {
		known[f] = true
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := map[string][]byte{}
			for k, v := range tt.files {
				require.True(t, known[k], "fixture file %s missing from VersionFiles", k)
				files[k] = []byte(v)
			}

			got, err := Detect(files, nil, tt.overrides)
			if tt.wantErrHas != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrHas)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantTools, got.Tools)
			assert.Equal(t, tt.wantEco, got.Ecosystems)
			assert.Empty(t, got.Ignored)
		})
	}
}

func TestVersionFilesSortedAndFresh(t *testing.T) {
	t.Parallel()

	a := VersionFiles()
	assert.IsIncreasing(t, a)
	a[0] = "changed"

	assert.NotEqual(t, "changed", VersionFiles()[0])
}

func TestDetectIgnoresBackendsAndPaths(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		".tool-versions": []byte("npm:prettier 3.0.0\nasdf:https://example.test/plugin 1.0\nzig path:/x\nbun ref:main\n"),
		"mise.toml":      []byte("[tools]\n\"cargo:ripgrep\" = \"14\"\nlocal = \"path:/y\"\nsp = \" path:/x\"\ntbl = { version = \" ref:main\" }\n"),
	}
	got, err := Detect(files, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, got.Tools)
	assert.Equal(t, []string{
		".tool-versions: asdf:https://example.test/plugin 1.0",
		".tool-versions: bun ref:main",
		".tool-versions: npm:prettier 3.0.0",
		".tool-versions: zig path:/x",
		"mise.toml: cargo:ripgrep 14",
		"mise.toml: local path:/y",
		"mise.toml: sp  path:/x",
		"mise.toml: tbl  ref:main",
	}, got.Ignored)

	overrides := map[string]string{"npm:prettier": "3.0.0", "zig": "path:/x", "bun": "ref:main"}
	got, err = Detect(files, nil, overrides)
	require.NoError(t, err)
	assert.Equal(t, []Tool{{"bun", "ref:main"}, {"npm:prettier", "3.0.0"}, {"zig", "path:/x"}}, got.Tools)
}

func TestDetectIgnoredShadowsNothing(t *testing.T) {
	t.Parallel()

	got, err := Detect(map[string][]byte{
		".tool-versions": []byte("nodejs ref:main\n"),
		"package.json":   []byte(`{"engines":{"node":"^22"}}`),
	}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []Tool{{"node", "22"}}, got.Tools)
	assert.Len(t, got.Ignored, 1)
	assert.Contains(t, got.Ignored[0], ".tool-versions")
	assert.Contains(t, got.Ignored[0], "nodejs")
}

func TestDetectNonUTF8IsAnError(t *testing.T) {
	t.Parallel()

	tests := []struct{ name, file, content string }{
		{"tool-versions name", ".tool-versions", "go\xff 1.0\n"},
		{"tool-versions version", ".tool-versions", "go 1\xff\n"},
		{"mise name", "mise.toml", "[tools]\n\"g\xffo\" = \"1\"\n"},
		{"python-version", ".python-version", "3\xff\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := Detect(map[string][]byte{tt.file: []byte(tt.content)}, nil, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.file)
		})
	}

	got, err := Detect(nil, nil, map[string]string{"g\xffo": "1\xff"})
	require.NoError(t, err)
	assert.Len(t, got.Tools, 1)
}

func TestDetectRejectsEmptyOverrides(t *testing.T) {
	t.Parallel()

	for name, overrides := range map[string]map[string]string{
		"empty name":    {"": "1"},
		"empty version": {"go": ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Detect(nil, nil, overrides)
			require.Error(t, err)
		})
	}
}

func TestDetectUv(t *testing.T) {
	t.Parallel()

	const pyproject = "[project]\nrequires-python = \">=3.12\"\n"

	tests := []struct {
		name      string
		files     map[string]string
		overrides map[string]string
		wantTools []Tool
	}{
		{
			name:      "lock adds uv",
			files:     map[string]string{"pyproject.toml": pyproject, "uv.lock": "version = 1\n"},
			wantTools: []Tool{{"python", "3.12"}, {"uv", "latest"}},
		},
		{
			name:      "lock alone is a python project",
			files:     map[string]string{"uv.lock": "version = 1\n"},
			wantTools: []Tool{{"python", "3"}, {"uv", "latest"}},
		},
		{
			name:      "tool-versions pins uv",
			files:     map[string]string{"uv.lock": "", ".tool-versions": "uv 0.13.1\n"},
			wantTools: []Tool{{"python", "3"}, {"uv", "0.13.1"}},
		},
		{
			name:      "override pins uv",
			files:     map[string]string{"pyproject.toml": pyproject, "uv.lock": "", "mise.toml": "[tools]\nuv = \"0.13.1\"\n"},
			overrides: map[string]string{"uv": "0.13.8"},
			wantTools: []Tool{{"python", "3.12"}, {"uv", "0.13.8"}},
		},
		{
			name:      "no lock, no uv",
			files:     map[string]string{"pyproject.toml": pyproject},
			wantTools: []Tool{{"python", "3.12"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := map[string][]byte{}
			for k, v := range tt.files {
				require.Contains(t, VersionFiles(), k)
				files[k] = []byte(v)
			}

			got, err := Detect(files, nil, tt.overrides)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTools, got.Tools)
			assert.Equal(t, []string{"python"}, got.Ecosystems)
		})
	}
}

func TestDetectGolangci(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		files      map[string]string
		overrides  map[string]string
		wantTools  []Tool
		wantErrHas string
	}{
		{name: "yaml", files: map[string]string{".golangci.yaml": "version: \"2\"\nlinters:\n  default: none\n"}, wantTools: []Tool{{"golangci-lint", "2"}}},
		{name: "yml unquoted with comment", files: map[string]string{".golangci.yml": "version: 2 # v2\n"}, wantTools: []Tool{{"golangci-lint", "2"}}},
		{name: "yaml single quotes", files: map[string]string{".golangci.yaml": "version: '2'\n"}, wantTools: []Tool{{"golangci-lint", "2"}}},
		{name: "toml", files: map[string]string{".golangci.toml": "version = \"2\"\n\n[linters]\ndefault = \"none\"\n"}, wantTools: []Tool{{"golangci-lint", "2"}}},
		{name: "toml number", files: map[string]string{".golangci.toml": "version = 2\n"}, wantTools: []Tool{{"golangci-lint", "2"}}},
		{name: "json", files: map[string]string{".golangci.json": `{"version": "2", "linters": {}}`}, wantTools: []Tool{{"golangci-lint", "2"}}},
		{name: "json number", files: map[string]string{".golangci.json": `{"version": 2}`}, wantTools: []Tool{{"golangci-lint", "2"}}},
		{name: "yaml without version is 1", files: map[string]string{".golangci.yml": "linters:\n  enable:\n    - govet\n"}, wantTools: []Tool{{"golangci-lint", "1"}}},
		{name: "yaml nested version is not the field", files: map[string]string{".golangci.yml": "run:\n  version: 2\n"}, wantTools: []Tool{{"golangci-lint", "1"}}},
		{name: "toml without version is 1", files: map[string]string{".golangci.toml": "[linters]\n"}, wantTools: []Tool{{"golangci-lint", "1"}}},
		{name: "json without version is 1", files: map[string]string{".golangci.json": "{}"}, wantTools: []Tool{{"golangci-lint", "1"}}},
		{
			name:      "tool-versions wins",
			files:     map[string]string{".golangci.yml": "version: \"2\"\n", ".tool-versions": "golangci-lint 2.5.0\n"},
			wantTools: []Tool{{"golangci-lint", "2.5.0"}},
		},
		{
			name:      "mise wins",
			files:     map[string]string{".golangci.yml": "version: \"2\"\n", "mise.toml": "[tools]\ngolangci-lint = \"2.4.0\"\n"},
			wantTools: []Tool{{"golangci-lint", "2.4.0"}},
		},
		{
			name:      "override wins",
			files:     map[string]string{".golangci.yml": "version: \"2\"\n", ".tool-versions": "golangci-lint 2.5.0\n"},
			overrides: map[string]string{"golangci-lint": "2.6.1"},
			wantTools: []Tool{{"golangci-lint", "2.6.1"}},
		},
		{name: "toml that does not parse", files: map[string]string{".golangci.toml": "version = "}, wantErrHas: ".golangci.toml"},
		{name: "json that does not parse", files: map[string]string{".golangci.json": "{"}, wantErrHas: ".golangci.json"},
		{name: "no configuration adds nothing", files: nil, wantTools: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := map[string][]byte{}
			for k, v := range tt.files {
				require.Contains(t, VersionFiles(), k)
				files[k] = []byte(v)
			}

			got, err := Detect(files, nil, tt.overrides)
			if tt.wantErrHas != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrHas)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantTools, got.Tools)
			assert.Empty(t, got.Ecosystems)
		})
	}
}

// A package.json anywhere in the tree selects node once, named by its path,
// and gets its version as a root package.json would: from the overrides, the
// root's files, else the default. A dependency's selects nothing.
func TestDetectNodeManifests(t *testing.T) {
	t.Parallel()

	const goMod = "module example.com/site\n\ngo 1.27.4\n"

	tests := []struct {
		name          string
		files         map[string]string
		manifests     []string
		overrides     map[string]string
		wantTools     []Tool
		wantEco       []string
		wantManifests []string
	}{
		{
			name:      "a package below a Go module",
			files:     map[string]string{"go.mod": goMod},
			manifests: []string{"apps/my site/package.json"},
			wantTools: []Tool{{"go", "1.27.4"}, {"node", "lts"}}, wantEco: []string{"go", "node"},
			wantManifests: []string{"apps/my site/package.json"},
		},
		{
			name:      "the same package in a renamed folder",
			files:     map[string]string{"go.mod": goMod},
			manifests: []string{"frontend/package.json"},
			wantTools: []Tool{{"go", "1.27.4"}, {"node", "lts"}}, wantEco: []string{"go", "node"},
			wantManifests: []string{"frontend/package.json"},
		},
		{
			name:      "a deep package",
			manifests: []string{"a/b/c/d/e/f/package.json"},
			wantTools: []Tool{{"node", "lts"}}, wantEco: []string{"node"},
			wantManifests: []string{"a/b/c/d/e/f/package.json"},
		},
		{
			name:      "no manifest",
			files:     map[string]string{"go.mod": goMod},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:  "files that are no package.json",
			files: map[string]string{"go.mod": goMod},
			manifests: []string{
				"web/index.html", "web/tsconfig.json", "web/package.json5", "web/my-package.json", "web/package.json/x",
			},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:  "only dependencies' manifests",
			files: map[string]string{"go.mod": goMod},
			manifests: []string{
				"node_modules/left-pad/package.json", "apps/site/node_modules/react/package.json",
				"vendor/github.com/acme/ui/package.json", "static/bower_components/jquery/package.json",
				"jspm_packages/npm/lodash/package.json",
			},
			wantTools: []Tool{{"go", "1.27.4"}}, wantEco: []string{"go"},
		},
		{
			name:      "paths that are no path from the root",
			manifests: []string{"/package.json", "../package.json", "a/../package.json", "./package.json", "a//package.json", ""},
		},
		{
			name:      "the root package alone",
			files:     map[string]string{"package.json": `{"engines":{"node":"20"}}`},
			manifests: []string{"package.json", "node_modules/x/package.json"},
			wantTools: []Tool{{"node", "20"}}, wantEco: []string{"node"},
			wantManifests: []string{"package.json"},
		},
		{
			name:      "the root package read without a listing",
			files:     map[string]string{"package.json": `{}`},
			wantTools: []Tool{{"node", "lts"}}, wantEco: []string{"node"},
			wantManifests: []string{"package.json"},
		},
		{
			name:  "many packages select node once, the shallowest named first",
			files: map[string]string{"go.mod": goMod, "package.json": `{"engines":{"node":"^22"}}`},
			manifests: []string{
				"packages/z/package.json", "package.json", "apps/b/package.json", "apps/a/package.json",
				"apps/a/sub/package.json", "packages/y/deeper/still/package.json", "tools/package.json", "apps/a/package.json",
			},
			wantTools: []Tool{{"go", "1.27.4"}, {"node", "22"}}, wantEco: []string{"go", "node"},
			wantManifests: []string{
				"package.json", "tools/package.json", "apps/a/package.json", "apps/b/package.json", "packages/z/package.json",
			},
		},
		{
			name:      "an override sets the version of a package below the root",
			files:     map[string]string{"go.mod": goMod, ".nvmrc": "20\n"},
			manifests: []string{"apps/my site/package.json"},
			overrides: map[string]string{"node": "22.11.0"},
			wantTools: []Tool{{"go", "1.27.4"}, {"node", "22.11.0"}}, wantEco: []string{"go", "node"},
			wantManifests: []string{"apps/my site/package.json"},
		},
		{
			name:      "a root pin sets the version of a package below the root",
			files:     map[string]string{"go.mod": goMod, ".tool-versions": "nodejs 20.18.0\n", ".nvmrc": "22\n"},
			manifests: []string{"apps/my site/package.json"},
			wantTools: []Tool{{"go", "1.27.4"}, {"node", "20.18.0"}}, wantEco: []string{"go", "node"},
			wantManifests: []string{"apps/my site/package.json"},
		},
		{
			name:      "the root's other ecosystems stay",
			files:     map[string]string{"pyproject.toml": "[project]\nrequires-python = \">=3.12\"\n", "Cargo.toml": ""},
			manifests: []string{"ui/package.json"},
			wantTools: []Tool{{"node", "lts"}, {"python", "3.12"}, {"rust", "stable"}}, wantEco: []string{"node", "python", "rust"},
			wantManifests: []string{"ui/package.json"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := map[string][]byte{}
			for k, v := range tt.files {
				require.Contains(t, VersionFiles(), k)
				files[k] = []byte(v)
			}

			got, err := Detect(files, tt.manifests, tt.overrides)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTools, got.Tools)
			assert.Equal(t, tt.wantEco, got.Ecosystems)
			assert.Equal(t, tt.wantManifests, got.NodeManifests)
		})
	}
}
