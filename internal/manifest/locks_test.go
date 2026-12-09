package manifest

import (
	"path/filepath"
	"strings"
	"testing"
)

// pnpm v9 workspace: each importer's direct dependencies, at the version it
// links; the lockfile's packages are listed once, under the root unit.
func TestResolvedPNPM(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"ws","devDependencies":{"typescript":"^5"}}`)
	write(t, filepath.Join(root, "packages/a/package.json"), `{"name":"a","dependencies":{"left-pad":"^1.3.0","b":"workspace:*"}}`)
	write(t, filepath.Join(root, "pnpm-lock.yaml"), `lockfileVersion: '9.0'

importers:

  .:
    devDependencies:
      typescript:
        specifier: ^5
        version: 5.4.5

  packages/a:
    dependencies:
      b:
        specifier: workspace:*
        version: link:../b
      left-pad:
        specifier: ^1.3.0
        version: 1.3.0(react@18.2.0)

packages:

  left-pad@1.3.0:
    resolution: {integrity: sha512-x}

  left-pad@1.1.0:
    resolution: {integrity: sha512-y}

  '@scope/x@2.0.0':
    resolution: {integrity: sha512-z}

  typescript@5.4.5:
    resolution: {integrity: sha512-t}
`)
	rs := ScanResolved(root)
	if ts := findResolved(rs, "", "typescript", "node_modules/typescript"); ts == nil || ts.Version != "5.4.5" || !ts.Dev || !ts.Direct {
		t.Errorf("root typescript = %+v", ts)
	}
	if lp := findResolved(rs, "packages/a", "left-pad", "node_modules/left-pad"); lp == nil || lp.Version != "1.3.0" || lp.Source != "pnpm-lock.yaml" {
		t.Errorf("a's left-pad = %+v (all %+v)", lp, rs)
	}
	if b := findResolved(rs, "packages/a", "b", ""); b == nil || !b.Local {
		t.Errorf("workspace link b = %+v", b)
	}
	if old := findResolved(rs, "", "left-pad", ""); old == nil || old.Version != "1.1.0" && old.Version != "1.3.0" {
		t.Errorf("inventory left-pad = %+v", old)
	}
	if s := findResolved(rs, "", "@scope/x", ""); s == nil || s.Version != "2.0.0" {
		t.Errorf("scoped package = %+v", s)
	}
}

// pnpm v5 single project: "name: version" under dependencies.
func TestResolvedPNPMv5(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"left-pad":"^1"}}`)
	write(t, filepath.Join(root, "pnpm-lock.yaml"), "lockfileVersion: 5.4\n\nspecifiers:\n  left-pad: ^1\n\ndependencies:\n  left-pad: 1.3.0\n\npackages:\n\n  /left-pad/1.3.0:\n    resolution: {integrity: x}\n")
	rs := ScanResolved(root)
	if lp := findResolved(rs, "", "left-pad", "node_modules/left-pad"); lp == nil || lp.Version != "1.3.0" || !lp.Direct {
		t.Errorf("left-pad = %+v (all %+v)", lp, rs)
	}
}

// yarn classic and berry: the entry for the exact range package.json gives.
func TestResolvedYarn(t *testing.T) {
	for name, lock := range map[string]string{
		"classic": "# yarn lockfile v1\n\n\nleft-pad@^1.1.0:\n  version \"1.1.0\"\n\n\"left-pad@^1.3.0\", left-pad@~1.3:\n  version \"1.3.0\"\n  resolved \"https://x\"\n\n\"@scope/x@^2\":\n  version \"2.0.1\"\n",
		"berry":   "__metadata:\n  version: 6\n\n\"left-pad@npm:^1.1.0\":\n  version: 1.1.0\n\n\"left-pad@npm:^1.3.0, left-pad@npm:~1.3\":\n  version: 1.3.0\n  resolution: \"left-pad@npm:1.3.0\"\n\n\"@scope/x@npm:^2\":\n  version: 2.0.1\n\n\"app@workspace:.\":\n  version: 0.0.0-use.local\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"left-pad":"^1.3.0"},"devDependencies":{"@scope/x":"^2"}}`)
			write(t, filepath.Join(root, "yarn.lock"), lock)
			rs := ScanResolved(root)
			if lp := findResolved(rs, "", "left-pad", "node_modules/left-pad"); lp == nil || lp.Version != "1.3.0" || !lp.Direct || lp.Source != "yarn.lock" {
				t.Errorf("left-pad = %+v (all %+v)", lp, rs)
			}
			if x := findResolved(rs, "", "@scope/x", "node_modules/@scope/x"); x == nil || x.Version != "2.0.1" || !x.Dev {
				t.Errorf("@scope/x = %+v", x)
			}
			if old := findResolved(rs, "", "left-pad", ""); old == nil {
				t.Error("the other left-pad copy is not in the inventory")
			}
			for _, r := range rs {
				if r.Name == "app" {
					t.Errorf("the workspace itself listed: %+v", r)
				}
			}
		})
	}
}

// Cargo.lock: the member's own dependency list decides direct, a name with
// two versions is told apart by the version in that list; members and
// path crates are not listed.
func TestResolvedCargo(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Cargo.toml"), "[package]\nname = \"app\"\nversion = \"0.1.0\"\n\n[dependencies]\nrand = \"0.8\"\nserde = \"1\"\n")
	write(t, filepath.Join(root, "Cargo.lock"), `version = 3

[[package]]
name = "app"
version = "0.1.0"
dependencies = [
 "rand 0.8.5",
 "serde",
]

[[package]]
name = "rand"
version = "0.7.3"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "rand"
version = "0.8.5"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = ["rand_core"]

[[package]]
name = "serde"
version = "1.0.200"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)
	rs := ScanResolved(root)
	var rand []Resolved
	for _, r := range rs {
		if r.Name == "rand" {
			rand = append(rand, r)
		}
		if r.Name == "app" {
			t.Errorf("the member itself listed: %+v", r)
		}
	}
	if len(rand) != 2 {
		t.Fatalf("rand = %+v", rand)
	}
	for _, r := range rand {
		if (r.Version == "0.8.5") != r.Direct {
			t.Errorf("rand %s direct = %v", r.Version, r.Direct)
		}
	}
	if s := findResolved(rs, "", "serde", ""); s == nil || s.Version != "1.0.200" || !s.Direct || s.Ecosystem != "cargo" || s.Source != "Cargo.lock" {
		t.Errorf("serde = %+v", s)
	}
}

func TestResolvedComposer(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "composer.json"), `{"require":{"monolog/monolog":"^3"},"require-dev":{"phpunit/phpunit":"^10"}}`)
	write(t, filepath.Join(root, "composer.lock"), `{"packages":[{"name":"monolog/monolog","version":"3.5.0"},{"name":"psr/log","version":"v3.0.0"}],"packages-dev":[{"name":"phpunit/phpunit","version":"10.5.1"}]}`)
	rs := ScanResolved(root)
	if m := findResolved(rs, "", "monolog/monolog", ""); m == nil || m.Version != "3.5.0" || !m.Direct || m.Ecosystem != "composer" {
		t.Errorf("monolog = %+v", m)
	}
	if p := findResolved(rs, "", "psr/log", ""); p == nil || p.Version != "3.0.0" || p.Direct {
		t.Errorf("psr/log = %+v", p)
	}
	if u := findResolved(rs, "", "phpunit/phpunit", ""); u == nil || !u.Dev || !u.Direct {
		t.Errorf("phpunit = %+v", u)
	}
}

// Python: a lockfile gives versions; an installed virtual environment gives
// each distribution's import names, and flags a version that differs.
func TestResolvedPython(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "pyproject.toml"), "[project]\nname = \"app\"\ndependencies = [\"PyYAML>=6\", \"requests\"]\n")
	write(t, filepath.Join(root, "uv.lock"), `version = 1

[[package]]
name = "app"
version = "0.1.0"
source = { editable = "." }

[[package]]
name = "pyyaml"
version = "6.0.1"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "requests"
version = "2.31.0"
source = { registry = "https://pypi.org/simple" }
`)
	sp := filepath.Join(root, ".venv/lib/python3.12/site-packages")
	write(t, filepath.Join(sp, "PyYAML-6.0.2.dist-info/METADATA"), "Metadata-Version: 2.1\nName: PyYAML\nVersion: 6.0.2\n\nbody\n")
	write(t, filepath.Join(sp, "PyYAML-6.0.2.dist-info/top_level.txt"), "_yaml\nyaml\n")
	write(t, filepath.Join(sp, "six-1.16.0.dist-info/METADATA"), "Name: six\nVersion: 1.16.0\n\n")
	write(t, filepath.Join(sp, "six-1.16.0.dist-info/RECORD"), "six.py,sha256=x,1\nsix-1.16.0.dist-info/METADATA,,\n")
	rs := ScanResolved(root)
	y := findResolved(rs, "", "pyyaml", "")
	if y == nil || y.Version != "6.0.1" || !y.Direct || y.Evidence != EvidenceLocked || strings.Join(y.Provides, ",") != "yaml" || !strings.Contains(y.Note, "installed 6.0.2") {
		t.Errorf("pyyaml = %+v", y)
	}
	if s := findResolved(rs, "", "six", ""); s == nil || s.Evidence != EvidenceObserved || strings.Join(s.Provides, ",") != "six" {
		t.Errorf("six = %+v", s)
	}
	if a := findResolved(rs, "", "app", ""); a != nil {
		t.Errorf("the project itself listed: %+v", a)
	}
	// The repository's own view: the lockfile is the project's set, so a
	// distribution only installed (six here; pip in every environment) is not in it.
	repo := ScanResolvedRepository(root)
	if s := findResolved(repo, "", "six", ""); s != nil {
		t.Errorf("installed but not locked, listed for the repository: %+v", s)
	}
	if y := findResolved(repo, "", "pyyaml", ""); y == nil || strings.Join(y.Provides, ",") != "yaml" {
		t.Errorf("repository pyyaml = %+v", y)
	}

	req := t.TempDir()
	write(t, filepath.Join(req, "requirements.txt"), "requests==2.31.0  # pinned\nflask>=2\n-e .\nDjango[argon2]==4.2.7 ; python_version>'3.8'\n")
	rs = ScanResolved(req)
	if r := findResolved(rs, "", "requests", ""); r == nil || r.Version != "2.31.0" || r.Evidence != EvidenceDeclared || !r.Direct {
		t.Errorf("requests = %+v", r)
	}
	if d := findResolved(rs, "", "django", ""); d == nil || d.Version != "4.2.7" {
		t.Errorf("django = %+v (all %+v)", d, rs)
	}
	if f := findResolved(rs, "", "flask", ""); f != nil {
		t.Errorf("an unpinned requirement got a version: %+v", f)
	}
}

func TestPythonDistFor(t *testing.T) {
	deps := []Resolved{
		{Ecosystem: "pypi", Name: "pyyaml", Version: "6.0.1"},
		{Ecosystem: "pypi", Name: "typing-extensions", Version: "4.9.0"},
		{Ecosystem: "pypi", Name: "beautifulsoup4", Version: "4.12.2", Provides: []string{"bs4"}},
		{Ecosystem: "pypi", Name: "six", Version: "1.16.0", Provides: []string{"six"}},
		{Scope: "svc", Ecosystem: "pypi", Name: "pyyaml", Version: "5.4.1"},
	}
	for module, want := range map[string]string{
		"yaml":              "pyyaml 6.0.1",
		"typing_extensions": "typing-extensions 4.9.0",
		"bs4":               "beautifulsoup4 4.12.2",
		"six":               "six 1.16.0",
		"requests":          "",
	} {
		d, ok := PythonDistFor(deps, "", module)
		got := ""
		if ok {
			got = d.Name + " " + d.Version
		}
		if got != want {
			t.Errorf("PythonDistFor(%s) = %q, want %q", module, got, want)
		}
	}
	if d, ok := PythonDistFor(deps, "svc", "yaml"); !ok || d.Version != "5.4.1" {
		t.Errorf("svc's yaml = %+v %v", d, ok)
	}
}

func TestResolvedNuGet(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Directory.Packages.props"), `<Project><ItemGroup><PackageVersion Include="Serilog" Version="3.1.1" /></ItemGroup></Project>`)
	write(t, filepath.Join(root, "src/Api/Api.csproj"), `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup>
  <PackageReference Include="Newtonsoft.Json" Version="13.0.3" />
  <PackageReference Include="Serilog" />
  <PackageReference Include="Polly"><Version>[8.0,9.0)</Version></PackageReference>
  <PackageReference Include="Aspire.Hosting" Version="[13.6.5]" />
</ItemGroup></Project>`)
	write(t, filepath.Join(root, "src/Worker/Worker.csproj"), `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><PackageReference Include="Newtonsoft.Json" Version="12.0.1" /></ItemGroup></Project>`)
	write(t, filepath.Join(root, "src/Worker/packages.lock.json"), `{"version":1,"dependencies":{"net8.0":{
  "Newtonsoft.Json":{"type":"Direct","requested":"[12.0.1, )","resolved":"12.0.3"},
  "System.Memory":{"type":"Transitive","resolved":"4.5.5"},
  "Api":{"type":"Project"}}}}`)
	rs := ScanResolved(root)
	if n := findResolved(rs, "src/Api", "Newtonsoft.Json", ""); n == nil || n.Version != "13.0.3" || n.Evidence != EvidenceDeclared || !n.Direct {
		t.Errorf("Api Newtonsoft.Json = %+v (all %+v)", n, rs)
	}
	if s := findResolved(rs, "src/Api", "Serilog", ""); s == nil || s.Version != "3.1.1" || s.Source != "Directory.Packages.props" {
		t.Errorf("central Serilog = %+v", s)
	}
	if p := findResolved(rs, "src/Api", "Polly", ""); p == nil || p.Note == "" {
		t.Errorf("ranged Polly = %+v", p)
	}
	if a := findResolved(rs, "src/Api", "Aspire.Hosting", ""); a == nil || a.Version != "13.6.5" || a.Note != "" {
		t.Errorf("exact Aspire.Hosting = %+v", a)
	}
	if w := findResolved(rs, "src/Worker", "Newtonsoft.Json", ""); w == nil || w.Version != "12.0.3" || w.Evidence != EvidenceLocked || !w.Direct {
		t.Errorf("Worker Newtonsoft.Json = %+v", w)
	}
	if m := findResolved(rs, "src/Worker", "System.Memory", ""); m == nil || m.Direct {
		t.Errorf("transitive System.Memory = %+v", m)
	}
	if a := findResolved(rs, "src/Worker", "Api", ""); a != nil {
		t.Errorf("a project reference listed: %+v", a)
	}
	for ns, want := range map[string]string{"Newtonsoft.Json.Linq": "13.0.3", "Newtonsoft.Json": "13.0.3", "Newtonsoft": "", "Serilog.Events": "3.1.1"} {
		d, ok := NuGetPackageFor(rs, "src/Api", ns)
		if (want == "") == ok || ok && d.Version != want {
			t.Errorf("NuGetPackageFor(%s) = %+v %v, want %q", ns, d, ok, want)
		}
	}
}

func TestComposerAndCargoLookups(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "composer.json"), `{"require":{"monolog/monolog":"^3"}}`)
	write(t, filepath.Join(root, "composer.lock"), `{"packages":[
 {"name":"monolog/monolog","version":"3.5.0","autoload":{"psr-4":{"Monolog\\":"src/Monolog"}}},
 {"name":"monolog/extras","version":"1.0.0","autoload":{"psr-4":{"Monolog\\Handler\\Extra\\":"src"}}}]}`)
	rs := ScanResolved(root)
	for ns, want := range map[string]string{`Monolog`: "monolog/monolog", `Monolog\Handler`: "monolog/monolog", `Monolog\Handler\Extra`: "monolog/extras", `Other`: ""} {
		d, ok := ComposerPackageFor(rs, "", ns)
		if (want == "") == ok || ok && d.Name != want {
			t.Errorf("ComposerPackageFor(%s) = %+v %v, want %q", ns, d.Name, ok, want)
		}
	}
	deps := []Resolved{
		{Ecosystem: "cargo", Name: "serde-json", Version: "1.0.1", Direct: true},
		{Ecosystem: "cargo", Name: "rand", Version: "0.7.3"},
		{Ecosystem: "cargo", Name: "rand", Version: "0.8.5", Direct: true},
		{Ecosystem: "cargo", Name: "syn", Version: "1.0.0"},
		{Ecosystem: "cargo", Name: "syn", Version: "2.0.0"},
	}
	if d, ok := CargoCrateFor(deps, "", "serde_json"); !ok || d.Version != "1.0.1" {
		t.Errorf("serde_json = %+v %v", d, ok)
	}
	if d, ok := CargoCrateFor(deps, "", "rand"); !ok || d.Version != "0.8.5" {
		t.Errorf("rand = %+v %v", d, ok)
	}
	if d, ok := CargoCrateFor(deps, "", "syn"); !ok || d.Evidence != EvidenceUnknown {
		t.Errorf("syn = %+v %v", d, ok)
	}
}
