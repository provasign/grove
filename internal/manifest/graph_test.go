package manifest

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// edgeSet renders edges as "from -> to [kind]" for comparison.
func edgeSet(edges []GraphEdge, eco string) []string {
	key := func(n GraphNode) string {
		if n.Unit != "" {
			return "unit:" + n.Unit
		}
		return n.Name + "@" + n.Version
	}
	var out []string
	for _, e := range edges {
		if e.From.Ecosystem != eco {
			continue
		}
		s := key(e.From) + " -> " + key(e.To)
		if e.Kind != "" {
			s += " [" + e.Kind + "]"
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func wantEdges(t *testing.T, got []GraphEdge, eco string, want ...string) {
	t.Helper()
	g := edgeSet(got, eco)
	sort.Strings(want)
	if strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s edges:\n got  %q\n want %q", eco, g, want)
	}
}

func noGaps(t *testing.T, gaps []GraphGap) {
	t.Helper()
	if len(gaps) > 0 {
		t.Errorf("unexpected gaps: %+v", gaps)
	}
}

func TestGraphNPMNestedAliasWorkspace(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"a":"^1","w":"*"},"devDependencies":{"d":"^1"},"workspaces":["pkgs/w"]}`)
	write(t, filepath.Join(root, "pkgs/w/package.json"), `{"name":"w","dependencies":{"b":"^2"}}`)
	write(t, filepath.Join(root, "package-lock.json"), `{"lockfileVersion":3,"packages":{
	  "": {"name":"app","dependencies":{"a":"^1","w":"*"},"devDependencies":{"d":"^1"}},
	  "pkgs/w": {"name":"w","version":"0.1.0","dependencies":{"b":"^2"}},
	  "node_modules/w": {"resolved":"pkgs/w","link":true},
	  "node_modules/a": {"version":"1.0.0","dependencies":{"b":"^1","b-cjs":"npm:b@^1"},"optionalDependencies":{"fsevents":"^2"}},
	  "node_modules/a/node_modules/b": {"version":"1.5.0"},
	  "node_modules/b": {"version":"2.0.0"},
	  "node_modules/b-cjs": {"name":"b","version":"1.4.0"},
	  "node_modules/d": {"version":"1.0.0","dev":true}
	}}`)
	edges, gaps := ScanGraphRepository(root)
	noGaps(t, gaps)
	wantEdges(t, edges, "npm",
		"unit:. -> a@1.0.0",
		"unit:. -> d@1.0.0 [dev]",
		"unit:. -> unit:pkgs/w",
		"unit:pkgs/w -> b@2.0.0", // hoisted copy, found from the workspace directory
		"a@1.0.0 -> b@1.5.0",     // the nested copy shadows the hoisted one
		"a@1.0.0 -> b@1.4.0",     // the alias installs b
	)
}

func TestGraphNPMMissingIsGap(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"dependencies":{"a":"1"}}`)
	write(t, filepath.Join(root, "package-lock.json"), `{"lockfileVersion":3,"packages":{
	  "": {"dependencies":{"a":"1"}},
	  "node_modules/a": {"version":"1.0.0","dependencies":{"gone":"1"},"peerDependencies":{"p":"1"}}
	}}`)
	_, gaps := ScanGraphRepository(root)
	if len(gaps) != 1 || !strings.Contains(gaps[0].Reason, "node_modules/a -> gone") {
		t.Fatalf("an unmet runtime dependency is a gap naming it, an unmet peer is not: %+v", gaps)
	}
}

// The first document is pnpm's env lockfile (the package manager itself):
// not a package of the project, as pnpm list has it.
func TestGraphPNPM(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"dependencies":{"a":"^1"}}`)
	write(t, filepath.Join(root, "pkgs/w/package.json"), `{"name":"w"}`)
	write(t, filepath.Join(root, "pnpm-lock.yaml"), `---
lockfileVersion: '9.0'

importers:

  .:
    packageManagerDependencies:
      pnpm:
        specifier: 10.0.0
        version: 10.0.0

packages:

  pnpm@10.0.0:
    resolution: {integrity: sha512-y}

snapshots:

  pnpm@10.0.0: {}

---
lockfileVersion: '9.0'

importers:

  .:
    dependencies:
      a:
        specifier: ^1
        version: 1.0.0(p@2.0.0)
      w:
        specifier: workspace:*
        version: link:pkgs/w
    devDependencies:
      s:
        specifier: ^1
        version: real@1.2.0

  pkgs/w: {}

packages:

  a@1.0.0:
    resolution: {integrity: sha512-x}

snapshots:

  a@1.0.0(p@2.0.0):
    dependencies:
      p: 2.0.0
    optionalDependencies:
      o: 1.0.0

  p@2.0.0: {}
`)
	edges, gaps := ScanGraphRepository(root)
	noGaps(t, gaps)
	for _, r := range ScanResolvedRepository(root) {
		if r.Name == "pnpm" {
			t.Errorf("the package manager is listed: %+v", r)
		}
	}
	wantEdges(t, edges, "npm",
		"unit:. -> a@1.0.0",
		"unit:. -> unit:pkgs/w",
		"unit:. -> real@1.2.0 [dev]",
		"a@1.0.0 -> p@2.0.0",
		"a@1.0.0 -> o@1.0.0 [optional]",
	)
}

func TestGraphYarnBerryResolutionsWorkspace(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"a":"^1","w":"workspace:*"},"resolutions":{"trim":"1.0.1"}}`)
	write(t, filepath.Join(root, "pkgs/w/package.json"), `{"name":"w","dependencies":{"a":"^1"}}`)
	write(t, filepath.Join(root, "yarn.lock"), `__metadata:
  version: 8

"a@npm:^1":
  version: 1.2.0
  resolution: "a@npm:1.2.0"
  dependencies:
    trim: "npm:0.0.1"
    b-alias: "npm:b@^2"

"b-alias@npm:b@^2":
  version: 2.1.0
  resolution: "b@npm:2.1.0"

"trim@npm:1.0.1":
  version: 1.0.1
  resolution: "trim@npm:1.0.1"

"w@workspace:*, w@workspace:pkgs/w":
  version: 0.0.0-use.local
  resolution: "w@workspace:pkgs/w"
`)
	edges, gaps := ScanGraphRepository(root)
	noGaps(t, gaps)
	wantEdges(t, edges, "npm",
		"unit:. -> a@1.2.0",
		"unit:. -> unit:pkgs/w",
		"unit:pkgs/w -> a@1.2.0",
		"a@1.2.0 -> trim@1.0.1", // forced by resolutions
		"a@1.2.0 -> b@2.1.0",    // the alias installs b
	)
}

func TestGraphCargoFuzzPathParent(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Cargo.toml"), "[package]\nname = \"top\"\nversion = \"0.1.0\"\n[dependencies]\nlog = \"0.4\"\n")
	write(t, filepath.Join(root, "Cargo.lock"), `version = 4

[[package]]
name = "log"
version = "0.4.20"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "top"
version = "0.1.0"
dependencies = [
 "log",
]
`)
	write(t, filepath.Join(root, "fuzz/Cargo.toml"), "[package]\nname = \"top-fuzz\"\nversion = \"0.0.0\"\n[dependencies]\ntop = { path = \"..\" }\n")
	write(t, filepath.Join(root, "fuzz/Cargo.lock"), `version = 4

[[package]]
name = "log"
version = "0.4.19"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "log"
version = "0.4.20"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "top"
version = "0.1.0"
dependencies = [
 "log 0.4.20",
]

[[package]]
name = "top-fuzz"
version = "0.0.0"
dependencies = [
 "log 0.4.19",
 "top",
]
`)
	edges, gaps := ScanGraphRepository(root)
	noGaps(t, gaps)
	wantEdges(t, edges, "cargo",
		"unit:. -> log@0.4.20",
		"unit:. -> log@0.4.20", // the same edge, from the fuzz lock's scope
		"unit:fuzz -> log@0.4.19",
		"unit:fuzz -> unit:.",
	)
}

func TestGraphComposerReplaceAndPlatform(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "composer.json"), `{"require":{"php":"^8","laravel/framework":"^11"},"require-dev":{"phpunit/phpunit":"^10","larastan/larastan":"^2"}}`)
	write(t, filepath.Join(root, "composer.lock"), `{"packages":[
	  {"name":"laravel/framework","version":"v11.0.0","require":{"php":"^8","ext-json":"*"},"replace":{"illuminate/support":"self.version"}},
	  {"name":"larastan/larastan","version":"2.0.0","require":{"illuminate/support":"^11"}}
	],"packages-dev":[
	  {"name":"phpunit/phpunit","version":"10.0.0","require":{}}
	]}`)
	edges, gaps := ScanGraphRepository(root)
	noGaps(t, gaps)
	wantEdges(t, edges, "composer",
		"unit:. -> laravel/framework@11.0.0",
		"unit:. -> phpunit/phpunit@10.0.0 [dev]",
		"unit:. -> larastan/larastan@2.0.0 [dev]",
		"larastan/larastan@2.0.0 -> laravel/framework@11.0.0",
	)
}

func TestGraphNuGetProjects(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "src/Api/Api.csproj"), `<Project><ItemGroup><PackageReference Include="Serilog" /><ProjectReference Include="../Core/Core.csproj" /></ItemGroup></Project>`)
	write(t, filepath.Join(root, "src/Core/Core.csproj"), `<Project />`)
	write(t, filepath.Join(root, "src/Api/packages.lock.json"), `{"version":1,"dependencies":{"net8.0":{
	  "Serilog":{"type":"Direct","requested":"[3.1.1, )","resolved":"3.1.1","dependencies":{"System.Memory":"4.5.0"}},
	  "System.Memory":{"type":"Transitive","resolved":"4.5.5"},
	  "core":{"type":"Project","dependencies":{"System.Memory":"4.5.0"}}
	}}}`)
	edges, gaps := ScanGraphRepository(root)
	noGaps(t, gaps)
	wantEdges(t, edges, "nuget",
		"unit:src/Api -> Serilog@3.1.1",
		"unit:src/Api -> unit:src/Core",
		"Serilog@3.1.1 -> System.Memory@4.5.5", // the resolved version, not the floor
	)
}

func TestGraphUVAndPoetry(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "uv.lock"), `version = 1

[[package]]
name = "app"
version = "0.1.0"
source = { editable = "." }
dependencies = [
    { name = "requests" },
]

[package.optional-dependencies]
fast = [
    { name = "ujson", marker = "sys_platform == 'linux'" },
]

[package.dev-dependencies]
dev = [
    { name = "pytest" },
]

[[package]]
name = "requests"
version = "2.31.0"
source = { registry = "https://pypi.org/simple" }
dependencies = [
    { name = "Charset_Normalizer" },
]

[[package]]
name = "charset-normalizer"
version = "3.3.2"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "ujson"
version = "5.0.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "pytest"
version = "8.0.0"
source = { registry = "https://pypi.org/simple" }
`)
	write(t, filepath.Join(root, "lib/pyproject.toml"), "[tool.poetry.dependencies]\npython = \"^3.11\"\nhttpx = \"^0.27\"\n\n[tool.poetry.group.test.dependencies]\npytest = \"*\"\n")
	write(t, filepath.Join(root, "lib/poetry.lock"), `[[package]]
name = "httpx"
version = "0.27.0"
optional = false

[package.dependencies]
anyio = "*"
idna = {version = ">=2.8", markers = "python_version < \"3.12\""}

[[package]]
name = "anyio"
version = "4.0.0"
optional = false

[[package]]
name = "idna"
version = "3.6"
optional = false

[[package]]
name = "pytest"
version = "8.0.0"
optional = false
`)
	edges, gaps := ScanGraphRepository(root)
	noGaps(t, gaps)
	wantEdges(t, edges, "pypi",
		"unit:. -> requests@2.31.0",
		"unit:. -> ujson@5.0.0 [optional]",
		"unit:. -> pytest@8.0.0 [dev]",
		"requests@2.31.0 -> charset-normalizer@3.3.2",
		"unit:lib -> httpx@0.27.0",
		"unit:lib -> pytest@8.0.0 [dev]",
		"httpx@0.27.0 -> anyio@4.0.0",
		"httpx@0.27.0 -> idna@3.6",
	)
	for _, e := range edges {
		if e.To.Name == "idna" && e.Note != `when python_version < "3.12"` {
			t.Errorf("a marker is the edge's note: %+v", e)
		}
	}
}

func TestGraphGoFromModuleCache(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("GOMODCACHE", cache)
	write(t, filepath.Join(cache, "cache/download/example.com/a/@v/v1.0.0.mod"), "module example.com/a\n\ngo 1.21\n\nrequire (\n\texample.com/b v1.0.0\n\texample.com/unselected v1.0.0\n)\n")
	write(t, filepath.Join(cache, "cache/download/example.com/b/@v/v1.2.0.mod"), "module example.com/b\n\ngo 1.21\n")
	// Upper-case path letters are escaped in the cache.
	write(t, filepath.Join(cache, "cache/download/example.com/!big/@v/v0.1.0.mod"), "module example.com/Big\n\nrequire example.com/a v0.9.0\n")
	root := t.TempDir()
	write(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.22\n\nrequire (\n\texample.com/a v1.0.0\n\texample.com/Big v0.1.0\n\texample.com/b v1.2.0 // indirect\n\texample.com/missing v1.0.0\n)\n")
	edges, gaps := ScanGraphRepository(root)
	wantEdges(t, edges, "go",
		"unit:. -> example.com/a@v1.0.0",
		"unit:. -> example.com/Big@v0.1.0",
		"unit:. -> example.com/b@v1.2.0 [indirect]",
		"unit:. -> example.com/missing@v1.0.0",
		"example.com/a@v1.0.0 -> example.com/b@v1.2.0", // at the selected version
		"example.com/Big@v0.1.0 -> example.com/a@v1.0.0",
	)
	if len(gaps) != 1 || !strings.Contains(gaps[0].Reason, "example.com/missing@v1.0.0") {
		t.Fatalf("a module whose go.mod is not cached is a gap naming it: %+v", gaps)
	}
}

// A module that go.mod does not list can be replaced too.
func TestGraphGoReplacedBeyondGoMod(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("GOMODCACHE", cache)
	write(t, filepath.Join(cache, "cache/download/example.com/a/@v/v1.0.0.mod"), "module example.com/a\n\nrequire example.com/old v1.0.0\n")
	write(t, filepath.Join(cache, "cache/download/example.com/fork/@v/v1.2.0.mod"), "module example.com/old\n\nrequire example.com/leaf v1.0.0\n")
	write(t, filepath.Join(cache, "cache/download/example.com/leaf/@v/v1.0.0.mod"), "module example.com/leaf\n")
	root := t.TempDir()
	write(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.16\n\nrequire example.com/a v1.0.0\n\nreplace example.com/old => example.com/fork v1.2.0\n")
	write(t, filepath.Join(root, "vendor", "modules.txt"), "# example.com/a v1.0.0\n## explicit\nexample.com/a\n# example.com/leaf v1.0.0\nexample.com/leaf\n# example.com/old v1.0.0 => example.com/fork v1.2.0\nexample.com/old\n")
	edges, gaps := ScanGraphRepository(root)
	wantEdges(t, edges, "go",
		"unit:. -> example.com/a@v1.0.0",
		"example.com/a@v1.0.0 -> example.com/old@v1.2.0",
		"example.com/old@v1.2.0 -> example.com/leaf@v1.0.0",
	)
	if len(gaps) != 0 {
		t.Errorf("%+v", gaps)
	}
}

func TestGraphPythonUnlockedIsGap(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "requirements.txt"), "requests==2.31.0\n")
	_, gaps := ScanGraphRepository(root)
	if len(gaps) != 1 || gaps[0].File != "requirements.txt" {
		t.Fatalf("requirements.txt records no edges: %+v", gaps)
	}
}

// The SBOM's pnpm reader shares the key parser: a v6 key with a peer
// suffix names the package before the parenthesis.
func TestPNPMPackageKeyPeerSuffix(t *testing.T) {
	for k, want := range map[string]string{
		"/a@1.0.0(p@2.0.0)":             "a 1.0.0",
		"@s/a@1.0.0(@s/p@2.0.0)(q@1.0)": "@s/a 1.0.0",
		"/a/1.0.0":                      "a 1.0.0",
	} {
		if n, v := pnpmPackageKey(k); n+" "+v != want {
			t.Errorf("pnpmPackageKey(%q) = %q %q, want %q", k, n, v, want)
		}
	}
}

func TestGraphCoversDeclaredWithoutLock(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "App/App.csproj"), `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><PackageReference Include="Serilog" Version="[3.1.1]" /></ItemGroup></Project>`)
	edges, gaps := ScanGraphRepository(root)
	wantEdges(t, edges, "nuget", "unit:App -> Serilog@3.1.1")
	if len(gaps) != 1 || gaps[0].File != "App/App.csproj" {
		t.Fatalf("a declared package without a lock is an edge and a gap: %+v", gaps)
	}
}
