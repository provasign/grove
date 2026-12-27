package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactURLs(t *testing.T) {
	for in, want := range map[string]string{
		"git+https://bob:PW@git.example.com/o/r.git#v1":      "git+https://git.example.com/o/r.git#v1",
		"https://ghp_TOKEN@github.com/o/r":                   "https://github.com/o/r",
		"git+ssh://git@github.com/o/r.git#1":                 "git+ssh://git@github.com/o/r.git#1",
		"ssh://bob:PW@git.example.com/o/r":                   "ssh://bob@git.example.com/o/r",
		"https://f.example.com/a.zip?v=1&access_token=T&x=2": "https://f.example.com/a.zip?v=1&access_token=REDACTED&x=2",
		"https://f.example.com/a.zip?sv=1&sig=S%2F#frag":     "https://f.example.com/a.zip?sv=1&sig=REDACTED#frag",
		"https://bob:p@ss@h.example.com/x":                   "https://h.example.com/x",
		"from git: git+https://b:P@h/x and https://c:Q@i/y":  "from git: git+https://h/x and https://i/y",
		"@scope/pkg@1.2.3":                                   "@scope/pkg@1.2.3",
		"https://registry.example.com/@scope/pkg":            "https://registry.example.com/@scope/pkg",
		"https://h.example.com/x?monkey=1&key=K":             "https://h.example.com/x?monkey=1&key=REDACTED",
	} {
		if got := redactURLs(in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
}

func writeManifests(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// Whatever a build file writes in a dependency's URL, no credential leaves
// this package.
func TestNoCredentialsInDependencies(t *testing.T) {
	const url = "git+https://bob:SECRETPW@git.example.com/o/corp.git"
	root := writeManifests(t, map[string]string{
		"npm/package.json":     `{"name":"a","version":"1.0.0","dependencies":{"corp":"` + url + `#v1"}}`,
		"npmlock/package.json": `{"name":"a","version":"1.0.0","dependencies":{"corp":"` + url + `#v1"}}`,
		"npmlock/package-lock.json": `{"name":"a","lockfileVersion":3,"packages":{"":{"dependencies":{"corp":"` + url + `#v1"}},` +
			`"node_modules/corp":{"version":"` + url + `#aaaa","resolved":"` + url + `#aaaa"}}}`,
		"pnpm/package.json":   `{"name":"b","dependencies":{"corp":"` + url + `#v1"}}`,
		"pnpm/pnpm-lock.yaml": "lockfileVersion: '9.0'\nimporters:\n  .:\n    dependencies:\n      corp:\n        specifier: " + url + "#v1\n        version: " + url + "#aaaa\npackages:\n  corp@" + url + "#aaaa:\n    resolution: {commit: aaaa, repo: " + url + ", type: git}\n    version: 1.0.0\nsnapshots:\n  corp@" + url + "#aaaa: {}\n",
		"rs/Cargo.toml":       "[package]\nname = \"c\"\nversion = \"0.1.0\"\n[dependencies]\ncorp = { git = \"https://bob:SECRETPW@git.example.com/o/corp.git\" }\n",
		"rs/Cargo.lock":       "[[package]]\nname = \"c\"\nversion = \"0.1.0\"\ndependencies = [\"corp\"]\n\n[[package]]\nname = \"corp\"\nversion = \"1.0.0\"\nsource = \"" + url + "?tag=v1#aaaa\"\n",
		"py/requirements.txt": "corp @ " + url + "@v1\n" + url + "@v1#egg=other==1\n",
		"toml/pyproject.toml": "[project]\nname = \"d\"\ndependencies = [\"corp @ " + url + "@v1\"]\n",
		"cc/CMakeLists.txt":   "include(FetchContent)\nFetchContent_Declare(bar URL https://bob:SECRETPW@files.example.com/bar.tgz)\nFetchContent_Declare(foo GIT_REPOSITORY https://bob:SECRETPW@git.example.com/foo.git GIT_TAG v1)\n",
		"php/composer.json":   `{"require":{"corp/x":"dev-main"},"repositories":[{"type":"vcs","url":"https://bob:SECRETPW@git.example.com/x"}]}`,
	})
	edges, gaps := ScanGraphRepository(root)
	for name, v := range map[string]any{"ScanResolvedRepository": ScanResolvedRepository(root), "ScanResolved": ScanResolved(root), "Scan": Scan(root), "edges": edges, "gaps": gaps} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if i := strings.Index(string(b), "SECRETPW"); i >= 0 {
			t.Errorf("%s: %s", name, b[max(0, i-120):min(len(b), i+40)])
		}
	}
}

// A package a lockfile takes from a directory or a file is the project's
// own: nothing may ask a public service about it.
func TestLockedLocalPackagesAreLocal(t *testing.T) {
	root := writeManifests(t, map[string]string{
		"uv/pyproject.toml": "[project]\nname = \"app\"\n",
		"uv/uv.lock": "version = 1\n[[package]]\nname = \"own-dir\"\nversion = \"2.0\"\nsource = { directory = \"libs/own\" }\n" +
			"[[package]]\nname = \"own-whl\"\nversion = \"2.2\"\nsource = { path = \"wheels/own.whl\" }\n" +
			"[[package]]\nname = \"requests\"\nversion = \"2.31.0\"\nsource = { registry = \"https://pypi.org/simple\" }\n",
		"poetry/pyproject.toml": "[tool.poetry]\nname = \"app\"\n",
		"poetry/poetry.lock": "[[package]]\nname = \"own-dir\"\nversion = \"2.0\"\n[package.source]\ntype = \"directory\"\nurl = \"libs/own\"\n" +
			"[[package]]\nname = \"own-whl\"\nversion = \"2.0\"\n[package.source]\ntype = \"file\"\nurl = \"libs/own.whl\"\n" +
			"[[package]]\nname = \"requests\"\nversion = \"2.31.0\"\n[package.dependencies]\nidna = \"*\"\n",
		"pipenv/Pipfile":      "[packages]\n",
		"pipenv/Pipfile.lock": `{"default":{"own-dir":{"editable":true,"path":"./own","version":"==1.0"},"requests":{"version":"==2.31.0"}}}`,
		"php/composer.json":   `{"require":{"own/lib":"*","monolog/monolog":"*"}}`,
		"php/composer.lock":   `{"packages":[{"name":"own/lib","version":"1.2.0","dist":{"type":"path","url":"../own"}},{"name":"monolog/monolog","version":"3.0.0","dist":{"type":"zip"}}]}`,
	})
	n := 0
	for _, r := range ScanResolvedRepository(root) {
		own := strings.HasPrefix(r.Name, "own")
		if own {
			n++
		}
		if r.Local != own {
			t.Errorf("%s %s: local = %v", r.Scope, r.Name, r.Local)
		}
	}
	if n != 6 {
		t.Errorf("%d local packages listed, want 6", n)
	}
}
