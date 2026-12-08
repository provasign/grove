package grove

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/manifest"
	"github.com/provasign/grove/internal/native"
)

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Each reference is answered from its own build unit: the nested Go module
// pins another version than the root module, and Node resolution picks the
// copy a file loads.
func TestDependencyOfPerBuildUnit(t *testing.T) {
	root := t.TempDir()
	put(t, root, "go.mod", "module example.com/app\n\ngo 1.22\n\nrequire (\n\texample.com/a v1.0.0\n\texample.com/a/b v1.2.0\n)\n")
	put(t, root, "tools/go.mod", "module example.com/app/tools\n\ngo 1.22\n\nrequire example.com/a v1.1.0\n")
	put(t, root, "web/package.json", `{"name":"web","dependencies":{"left-pad":"^1","wrap":"1"}}`)
	put(t, root, "web/package-lock.json", `{"lockfileVersion":3,"packages":{"":{},
"node_modules/left-pad":{"version":"1.3.0"},"node_modules/wrap":{"version":"1.0.0"},
"node_modules/wrap/node_modules/left-pad":{"version":"1.1.0"}}}`)
	deps := ResolvedDependencies(root)

	for _, c := range []struct{ file, key, name, version string }{
		{"main.go", "go:example.com/a/b/pkg#F", "example.com/a/b", "v1.2.0"},
		{"main.go", "go:example.com/a/x#F", "example.com/a", "v1.0.0"},
		{"tools/gen/main.go", "go:example.com/a/x#F", "example.com/a", "v1.1.0"},
		{"web/src/index.ts", "npm:left-pad#default", "left-pad", "1.3.0"},
		{"web/node_modules/wrap/index.js", "npm:left-pad#default", "left-pad", "1.1.0"},
	} {
		d, ok := DependencyOf(root, deps, c.file, c.key)
		if !ok || d.Name != c.name || d.Version != c.version || d.Evidence != EvidenceLocked {
			t.Errorf("DependencyOf(%s, %s) = %+v %v, want %s %s", c.file, c.key, d, ok, c.name, c.version)
		}
	}
	if _, ok := DependencyOf(root, deps, "main.go", "go:example.com/zzz#F"); ok {
		t.Error("a module the go.mod does not require was given a version")
	}
	if _, ok := DependencyOf(root, deps, "web/src/index.ts", "npm:not-installed#x"); ok {
		t.Error("a package the lockfile does not list was given a version")
	}
}

func TestDependencyOfJava(t *testing.T) {
	root := t.TempDir()
	jar := filepath.Join(t.TempDir(), "repository/example/lib/codec/1.0/codec-1.0.jar")
	writeJar(t, jar, []string{"example/lib/Codec.class"}, "groupId=example.lib\nartifactId=codec\nversion=1.0\n")
	writeUsed(t, root, native.JavaClasspathUsed{Classpath: []string{jar}})
	d, ok := DependencyOf(root, nil, "src/main/java/App.java", "jvm:example.lib#Codec.parse")
	if !ok || d.Ecosystem != "maven" || d.Name != "example.lib:codec" || d.Version != "1.0" || d.Evidence != EvidenceLocked {
		t.Errorf("java dependency = %+v %v", d, ok)
	}
}

// The TypeScript pass records a call into an installed package; the
// lockfile's two copies of left-pad are told apart by the calling file:
// the project's own code loads the top-level 1.3.0, code under wrap loads
// wrap's nested 1.1.0.
func TestDependencyOfNPMThroughTypeScriptPass(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	tsDir := findTypeScript()
	if tsDir == "" {
		if os.Getenv("GROVE_TEST_REQUIRE_TS") == "1" {
			t.Fatal("GROVE_TEST_REQUIRE_TS=1 but no typescript package found (GROVE_TEST_TYPESCRIPT)")
		}
		t.Skip("no typescript package found to link into the test project")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	pad := func(v string) map[string]string {
		return map[string]string{
			"package.json": `{"name":"left-pad","version":"` + v + `","types":"index.d.ts","main":"index.js"}`,
			"index.d.ts":   "export declare function leftPad(s: string, n: number): string;\n",
			"index.js":     "exports.leftPad = (s, n) => s.padStart(n);\n",
		}
	}
	files := map[string]string{
		"package.json":  `{"name":"app","dependencies":{"left-pad":"^1.3.0","wrap":"1.0.0"},"devDependencies":{"typescript":"5"}}`,
		"tsconfig.json": `{"compilerOptions":{"strict":true,"module":"commonjs","target":"es2020","moduleResolution":"node"},"include":["src"]}`,
		"package-lock.json": `{"lockfileVersion":3,"packages":{"":{"name":"app"},
"node_modules/left-pad":{"version":"1.3.0"},
"node_modules/wrap":{"version":"1.0.0"},
"node_modules/wrap/node_modules/left-pad":{"version":"1.1.0"},
"node_modules/typescript":{"version":"5.9.3","dev":true}}}`,
		"src/main.ts": "import { leftPad } from 'left-pad'\n\nexport function pad(s: string): string {\n  return leftPad(s, 4)\n}\n",
	}
	for f, c := range pad("1.3.0") {
		files["node_modules/left-pad/"+f] = c
	}
	for f, c := range pad("1.1.0") {
		files["node_modules/wrap/node_modules/left-pad/"+f] = c
	}
	files["node_modules/wrap/package.json"] = `{"name":"wrap","version":"1.0.0","types":"index.d.ts"}`
	files["node_modules/wrap/index.d.ts"] = "export declare function wrap(s: string): string;\n"
	writeTree(t, root, files)
	if err := os.Symlink(tsDir, filepath.Join(root, "node_modules", "typescript")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	indexRepo(t, root)
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	refs, err := r.ExternalRefs(context.Background(), []string{"npm:left-pad#leftPad"})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].File != "src/main.ts" || refs[0].Line != 4 {
		t.Fatalf("left-pad references = %+v", refs)
	}
	deps := ResolvedDependencies(root)
	d, ok := DependencyOf(root, deps, refs[0].File, refs[0].Key)
	if !ok || d.Version != "1.3.0" || d.Path != "node_modules/left-pad" || !d.Direct {
		t.Errorf("project code's left-pad = %+v %v", d, ok)
	}
	d, ok = DependencyOf(root, deps, "node_modules/wrap/index.js", refs[0].Key)
	if !ok || d.Version != "1.1.0" {
		t.Errorf("wrap's left-pad = %+v %v", d, ok)
	}
}

// rs:, php: and cs: keys resolve through Cargo.lock, composer.lock's
// autoload namespaces and NuGet package ids.
func TestDependencyOfImportScopedEcosystems(t *testing.T) {
	root := t.TempDir()
	put(t, root, "Cargo.toml", "[package]\nname = \"app\"\nversion = \"0.1.0\"\n\n[dependencies]\nserde-json = \"1\"\n")
	put(t, root, "Cargo.lock", "[[package]]\nname = \"app\"\nversion = \"0.1.0\"\ndependencies = [\"serde-json\"]\n\n[[package]]\nname = \"serde-json\"\nversion = \"1.0.108\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n")
	put(t, root, "web/composer.json", `{"require":{"monolog/monolog":"^3"}}`)
	put(t, root, "web/composer.lock", `{"packages":[{"name":"monolog/monolog","version":"3.5.0","autoload":{"psr-4":{"Monolog\\":"src/Monolog"}}}]}`)
	put(t, root, "svc/Svc.csproj", `<Project><ItemGroup><PackageReference Include="Newtonsoft.Json" Version="13.0.3" /></ItemGroup></Project>`)
	deps := ResolvedDependencies(root)
	for _, c := range []struct{ file, key, name, version string }{
		{"src/main.rs", "rs:serde_json#to_string", "serde-json", "1.0.108"},
		{"web/src/A.php", `php:Monolog\Handler#StreamHandler.__construct`, "monolog/monolog", "3.5.0"},
		{"svc/A.cs", "cs:Newtonsoft.Json.Linq#JObject.Parse", "Newtonsoft.Json", "13.0.3"},
	} {
		d, ok := DependencyOf(root, deps, c.file, c.key)
		if !ok || d.Name != c.name || d.Version != c.version {
			t.Errorf("DependencyOf(%s, %s) = %+v %v, want %s %s", c.file, c.key, d, ok, c.name, c.version)
		}
	}
}

// Milestone fixture: a package re-exported through another, with two
// installed copies, then a lockfile-only edit. A site re-exported through
// wrap is attributed to the copy that declares it (wrap's nested 1.1.0);
// after the lock changes, each site keeps the version the index was built
// against and the current lock is shown beside it.
func TestNPMReexportAndLockOnlyEdit(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	tsDir := findTypeScript()
	if tsDir == "" {
		if os.Getenv("GROVE_TEST_REQUIRE_TS") == "1" {
			t.Fatal("GROVE_TEST_REQUIRE_TS=1 but no typescript package found (GROVE_TEST_TYPESCRIPT)")
		}
		t.Skip("no typescript package found to link into the test project")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	pad := func(v string) map[string]string {
		return map[string]string{
			"package.json": `{"name":"left-pad","version":"` + v + `","types":"index.d.ts","main":"index.js"}`,
			"index.d.ts":   "export declare function leftPad(s: string, n: number): string;\n",
			"index.js":     "exports.leftPad = (s, n) => s.padStart(n);\n",
		}
	}
	lock := func(top string) string {
		return `{"lockfileVersion":3,"packages":{"":{"name":"app"},
"node_modules/left-pad":{"version":"` + top + `"},
"node_modules/wrap":{"version":"1.0.0"},
"node_modules/wrap/node_modules/left-pad":{"version":"1.1.0"},
"node_modules/typescript":{"version":"5.9.3","dev":true}}}`
	}
	files := map[string]string{
		"package.json":      `{"name":"app","dependencies":{"left-pad":"^1.3.0","wrap":"1.0.0"},"devDependencies":{"typescript":"5"}}`,
		"tsconfig.json":     `{"compilerOptions":{"strict":true,"module":"commonjs","target":"es2020","moduleResolution":"node"},"include":["src"]}`,
		"package-lock.json": lock("1.3.0"),
		"src/direct.ts":     "import { leftPad } from 'left-pad'\n\nexport function a(s: string): string {\n  return leftPad(s, 4)\n}\n",
		"src/through.ts":    "import { leftPad } from 'wrap'\n\nexport function b(s: string): string {\n  return leftPad(s, 2)\n}\n",
	}
	for f, c := range pad("1.3.0") {
		files["node_modules/left-pad/"+f] = c
	}
	for f, c := range pad("1.1.0") {
		files["node_modules/wrap/node_modules/left-pad/"+f] = c
	}
	files["node_modules/wrap/package.json"] = `{"name":"wrap","version":"1.0.0","types":"index.d.ts"}`
	files["node_modules/wrap/index.d.ts"] = "export { leftPad } from 'left-pad';\n"
	writeTree(t, root, files)
	if err := os.Symlink(tsDir, filepath.Join(root, "node_modules", "typescript")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	indexRepo(t, root)
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := r.AllExternalRefs(context.Background())
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	sites := map[string]ExternalRef{}
	for _, x := range refs {
		sites[x.File] = x
	}
	attributed := func(deps []ResolvedDependency, file string) ResolvedDependency {
		t.Helper()
		x, ok := sites[file]
		if !ok {
			t.Fatalf("no reference recorded in %s: %+v", file, refs)
		}
		d, ok := DependencyOfRef(root, deps, x)
		if !ok {
			t.Fatalf("%s %s not attributed", x.File, x.Key)
		}
		return d
	}
	deps := manifest.ResolvedAsIndexed(root)
	if d := attributed(deps, "src/direct.ts"); d.Version != "1.3.0" {
		t.Errorf("direct site = %+v", d)
	}
	if d := attributed(deps, "src/through.ts"); d.Version != "1.1.0" {
		t.Errorf("re-exported site = %+v, want wrap's nested 1.1.0", d)
	}
	// Lock-only edit: no source changes, no re-index.
	writeTree(t, root, map[string]string{"package-lock.json": lock("1.3.1")})
	deps = manifest.ResolvedAsIndexed(root)
	d := attributed(deps, "src/direct.ts")
	if d.Version != "1.3.0" || d.Current != "1.3.1" || !strings.Contains(d.Note, "now says 1.3.1") {
		t.Errorf("after a lock-only edit = %+v, want the indexed 1.3.0 with the current 1.3.1 shown", d)
	}
}
