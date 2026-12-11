package manifest

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		f := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnlockedManifests(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		// covered: its own lock; an npm workspace member of the root lock;
		// a cargo workspace member; a package.json without dependencies.
		"package.json":             `{"workspaces":["pkgs/*"],"dependencies":{"a":"1"}}`,
		"package-lock.json":        `{"lockfileVersion":3,"packages":{"":{},"node_modules/a":{"version":"1.0.0"},"pkgs/m":{"version":"0.0.0"}}}`,
		"pkgs/m/package.json":      `{"dependencies":{"a":"1"}}`,
		"tools/empty/package.json": `{"name":"x","scripts":{}}`,
		"rs/Cargo.toml":            "[workspace]\nmembers=[\"c\"]\n",
		"rs/Cargo.lock":            "version = 3\n\n[[package]]\nname = \"serde\"\nversion = \"1.0.200\"\n",
		"rs/c/Cargo.toml":          "[package]\nname=\"c\"\n[dependencies]\nserde=\"1\"\n",
		"py/ok/pyproject.toml":     "[project]\ndependencies = [\n  \"requests\"]\n",
		"py/ok/uv.lock":            "version = 1\n",
		"php/ok/composer.json":     `{"require":{"php":">=8","ext-json":"*"}}`,
		"cs/ok/App.csproj":         `<Project><ItemGroup><PackageReference Include="A" Version="1.0.0" /></ItemGroup></Project>`,
		"cs/ok/packages.lock.json": `{"version":1,"dependencies":{}}`,
		// not covered, deeper than the index's bounded walk reaches.
		"a/b/c/d/e/web/package.json":  `{"devDependencies":{"b":"2"}}`,
		"lib/Cargo.toml":              "[package]\nname=\"l\"\n[target.'cfg(unix)'.dependencies]\nlibc=\"0.2\"\n",
		"php/app/composer.json":       `{"require":{"monolog/monolog":"^3"}}`,
		"cs/app/App.csproj":           `<Project><ItemGroup><PackageReference Include="A" Version="1.0.0" /></ItemGroup></Project>`,
		"py/app/pyproject.toml":       "[tool.poetry.dependencies]\npython=\"^3.11\"\n",
		"py/req/requirements.txt":     "requests==2.31.0\n",
		"node_modules/x/package.json": `{"dependencies":{"y":"1"}}`, // installed, not the repository's
	})
	var got []string
	for _, u := range UnlockedManifests(root) {
		got = append(got, u.File)
	}
	want := []string{"a/b/c/d/e/web/package.json", "cs/app/App.csproj", "lib/Cargo.toml", "php/app/composer.json",
		"py/app/pyproject.toml", "py/req/requirements.txt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unlocked:\n got %v\nwant %v", got, want)
	}
}

// A bill of materials reads every build unit, however deep: the index's
// bounded walk stops at depth 4.
func TestScanResolvedRepositoryUnbounded(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"a/b/c/d/e/f/package.json":      `{"dependencies":{"left-pad":"1"}}`,
		"a/b/c/d/e/f/package-lock.json": `{"lockfileVersion":3,"packages":{"":{},"node_modules/left-pad":{"version":"1.3.0"}}}`,
	})
	n := 0
	for _, r := range ScanResolvedRepository(root) {
		if r.Name == "left-pad" && r.Scope == "a/b/c/d/e/f" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("deep unit: %d records, want 1", n)
	}
	for _, r := range ScanResolved(root) {
		if r.Name == "left-pad" {
			t.Fatalf("the index's bounded view reached depth 6")
		}
	}
}

func TestYarnAliasAndPatch(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"package.json": `{"dependencies":{"react-loadable":"npm:@docusaurus/react-loadable@6.0.0","fsevents":"~2.3.3"}}`,
		"yarn.lock": `__metadata:
  version: 8

"react-loadable@npm:@docusaurus/react-loadable@6.0.0":
  version: 6.0.0
  resolution: "@docusaurus/react-loadable@npm:6.0.0"

"@jest/react-is-18@npm:react-is@^18.3.1":
  version: 18.3.1
  resolution: "react-is@npm:18.3.1"

"fsevents@npm:~2.3.3":
  version: 2.3.3
  resolution: "fsevents@npm:2.3.3"

"fsevents@patch:fsevents@npm%3A~2.3.3#optional!builtin<compat/fsevents>":
  version: 2.3.3
  resolution: "fsevents@patch:fsevents@npm%3A2.3.3#optional!builtin<compat/fsevents>::version=2.3.3&hash=df0bf1"

"@scope/pkg@npm:^1.0.0":
  version: 1.2.0
  resolution: "@scope/pkg@npm:1.2.0"
`,
	})
	got := map[string]string{}
	for _, r := range ScanResolvedRepository(root) {
		got[r.Name+"@"+r.Version] = r.Note
	}
	for _, want := range []string{"@docusaurus/react-loadable@6.0.0", "react-is@18.3.1", "fsevents@2.3.3", "@scope/pkg@1.2.0"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	for k := range got {
		if strings.Contains(k, "npm:") || strings.Contains(k, "patch:") {
			t.Errorf("descriptor left in a name: %s", k)
		}
	}
}

func TestPNPMAlias(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"package.json": `{"devDependencies":{"vite":"npm:@voidzero-dev/vite-plus-core@1.3.0"}}`,
		"pnpm-lock.yaml": `lockfileVersion: '9.0'

importers:

  .:
    devDependencies:
      vite:
        specifier: npm:@voidzero-dev/vite-plus-core@1.3.0
        version: '@voidzero-dev/vite-plus-core@1.3.0(@types/node@24.0.7)'

packages:

  '@voidzero-dev/vite-plus-core@1.3.0':
    resolution: {integrity: sha512-x}
`,
	})
	var got []string
	for _, r := range ScanResolvedRepository(root) {
		got = append(got, r.Name+"@"+r.Version)
	}
	if !reflect.DeepEqual(got, []string{"@voidzero-dev/vite-plus-core@1.3.0"}) {
		t.Fatalf("got %v", got)
	}
}

// Test fixtures' manifests are left out of a bill of materials, not out of
// the index: a unit under fixtures still attributes its files' references.
func TestFixturesSkippedOnlyForRepository(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"fixtures/app/package.json":      `{"dependencies":{"left-pad":"1"}}`,
		"fixtures/app/package-lock.json": `{"lockfileVersion":3,"packages":{"":{},"node_modules/left-pad":{"version":"1.3.0"}}}`,
	})
	in := func(rs []Resolved) bool {
		for _, r := range rs {
			if r.Name == "left-pad" && r.Scope == "fixtures/app" {
				return true
			}
		}
		return false
	}
	if !in(ScanResolved(root)) {
		t.Error("the index's view dropped the fixtures unit")
	}
	if in(ScanResolvedRepository(root)) {
		t.Error("the repository's view (a bill of materials) kept the fixtures unit")
	}
	if got := SkippedManifestDirs(root); len(got) != 1 || got[0].Dir != "fixtures" {
		t.Errorf("skipped = %v, want fixtures", got)
	}
	// Asked for, the repository's view reads them and no longer lists
	// the directory as skipped.
	ReadFixtures(root, true)
	if !in(ScanResolvedRepository(root)) {
		t.Error("ReadFixtures: the repository's view left the fixtures unit out")
	}
	if got := SkippedManifestDirs(root); len(got) != 0 {
		t.Errorf("ReadFixtures: skipped = %v, want none", got)
	}
	found := false
	for _, d := range RepositoryManifestDirs(root) {
		found = found || d == filepath.Join(root, "fixtures", "app")
	}
	if !found {
		t.Error("ReadFixtures: fixtures/app is not a build directory")
	}
	ReadFixtures(root, false)
	if in(ScanResolvedRepository(root)) {
		t.Error("ReadFixtures off: the fixtures unit stayed")
	}
}

// A directory with two JavaScript lockfiles: the one read is listed, and
// the other is named with what it alone pins.
func TestSupersededNodeLocks(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"package.json":           `{"name":"app","dependencies":{"left-pad":"^1.0.0","is-odd":"^3.0.0"}}`,
		"package-lock.json":      `{"name":"app","lockfileVersion":3,"packages":{"":{"name":"app","dependencies":{"left-pad":"^1.0.0","is-odd":"^3.0.0"}},"node_modules/left-pad":{"version":"1.3.0"},"node_modules/is-odd":{"version":"3.0.1"}}}`,
		"yarn.lock":              "# yarn lockfile v1\n\n\nis-odd@^3.0.0:\n  version \"3.0.1\"\n  resolved \"https://registry.yarnpkg.com/is-odd/-/is-odd-3.0.1.tgz\"\n\nleft-pad@^1.0.0:\n  version \"1.1.3\"\n  resolved \"https://registry.yarnpkg.com/left-pad/-/left-pad-1.1.3.tgz\"\n",
		"same/package.json":      `{"name":"same","dependencies":{"left-pad":"^1.0.0"}}`,
		"same/package-lock.json": `{"name":"same","lockfileVersion":3,"packages":{"":{"name":"same","dependencies":{"left-pad":"^1.0.0"}},"node_modules/left-pad":{"version":"1.3.0"}}}`,
		"same/yarn.lock":         "# yarn lockfile v1\n\n\nleft-pad@^1.0.0:\n  version \"1.3.0\"\n  resolved \"https://registry.yarnpkg.com/left-pad/-/left-pad-1.3.0.tgz\"\n",
	})
	var got []string
	for _, s := range SkippedManifestDirs(root) {
		got = append(got, s.Dir+": "+s.Reason)
	}
	want := "yarn.lock: package-lock.json is read in its place; it alone pins left-pad 1.1.3"
	if len(got) != 1 || got[0] != want {
		t.Errorf("skipped = %q, want [%q]", got, want)
	}
	for _, r := range ScanResolvedRepository(root) {
		if r.Name == "left-pad" && r.Version == "1.1.3" {
			t.Error("yarn.lock's version is listed beside package-lock.json's")
		}
	}
}
