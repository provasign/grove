package grove

import (
	"os"
	"path/filepath"
	"testing"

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
