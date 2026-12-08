package manifest

import (
	"path/filepath"
	"testing"
)

func findResolved(rs []Resolved, scope, name, p string) *Resolved {
	for i := range rs {
		if rs[i].Scope == scope && rs[i].Name == name && (p == "" || rs[i].Path == p) {
			return &rs[i]
		}
	}
	return nil
}

// go.mod lists indirect modules too; replace changes the version or makes
// the module local; a nested module is its own build unit.
func TestResolvedGoModule(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "go.mod"), `module example.com/app

go 1.22

require (
	example.com/a v1.2.0
	example.com/b v0.3.0 // indirect
	example.com/c v1.0.0
	example.com/d v1.0.0
)

replace example.com/c => example.com/c-fork v1.0.5

replace example.com/d => ../d
`)
	write(t, filepath.Join(root, "tools/go.mod"), "module example.com/app/tools\n\ngo 1.22\n\nrequire example.com/a v1.1.0\n")
	rs := ScanResolved(root)
	a := findResolved(rs, "", "example.com/a", "")
	if a == nil || a.Version != "v1.2.0" || !a.Direct || a.Evidence != EvidenceLocked || a.Source != "go.mod" {
		t.Fatalf("a = %+v", a)
	}
	if b := findResolved(rs, "", "example.com/b", ""); b == nil || b.Direct || b.Version != "v0.3.0" {
		t.Errorf("indirect b = %+v", b)
	}
	if c := findResolved(rs, "", "example.com/c", ""); c == nil || c.Version != "v1.0.5" || c.Note == "" {
		t.Errorf("replaced c = %+v", c)
	}
	if d := findResolved(rs, "", "example.com/d", ""); d == nil || !d.Local {
		t.Errorf("directory-replaced d = %+v", d)
	}
	if ta := findResolved(rs, "tools", "example.com/a", ""); ta == nil || ta.Version != "v1.1.0" || ta.Source != "tools/go.mod" {
		t.Errorf("nested module's a = %+v", ta)
	}
}

// In a go.work, the highest version any member requires is selected, and
// members are built from their directories.
func TestResolvedGoWork(t *testing.T) {
	parent := t.TempDir()
	write(t, filepath.Join(parent, "go.work"), "go 1.22\n\nuse (\n\t./app\n\t./lib\n\t./other\n)\n")
	write(t, filepath.Join(parent, "app/go.mod"), "module example.com/app\n\ngo 1.22\n\nrequire (\n\texample.com/lib v1.0.0\n\texample.com/x v1.1.0\n)\n")
	write(t, filepath.Join(parent, "lib/go.mod"), "module example.com/lib\n\ngo 1.22\n")
	write(t, filepath.Join(parent, "other/go.mod"), "module example.com/other\n\ngo 1.22\n\nrequire example.com/x v1.4.0\n")
	rs := ScanResolved(filepath.Join(parent, "app"))
	if lib := findResolved(rs, "", "example.com/lib", ""); lib == nil || !lib.Local {
		t.Errorf("workspace member lib = %+v", lib)
	}
	x := findResolved(rs, "", "example.com/x", "")
	if x == nil || x.Version != "v1.4.0" || x.Source != "../go.work" {
		t.Errorf("x = %+v, want v1.4.0 selected by ../go.work", x)
	}
}

// package-lock v3 lists every installed copy; Node resolution from a file
// picks the nearest one.
func TestResolvedNPMLockAndCopies(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "web/package.json"), `{"name":"web","dependencies":{"left-pad":"^1.3.0","wrap":"1.0.0"},"devDependencies":{"jest":"29"}}`)
	write(t, filepath.Join(root, "web/package-lock.json"), `{
  "lockfileVersion": 3,
  "packages": {
    "": {"name": "web"},
    "node_modules/left-pad": {"version": "1.3.0"},
    "node_modules/wrap": {"version": "1.0.0"},
    "node_modules/wrap/node_modules/left-pad": {"version": "1.1.0"},
    "node_modules/jest": {"version": "29.7.0", "dev": true},
    "node_modules/@scope/pkg": {"version": "2.0.0"},
    "node_modules/local": {"version": "0.0.1", "link": true}
  }
}`)
	rs := ScanResolved(root)
	top := findResolved(rs, "web", "left-pad", "node_modules/left-pad")
	if top == nil || top.Version != "1.3.0" || !top.Direct || top.Source != "web/package-lock.json" {
		t.Fatalf("top-level left-pad = %+v (all %+v)", top, rs)
	}
	nested := findResolved(rs, "web", "left-pad", "node_modules/wrap/node_modules/left-pad")
	if nested == nil || nested.Version != "1.1.0" || nested.Direct {
		t.Errorf("nested left-pad = %+v", nested)
	}
	if j := findResolved(rs, "web", "jest", ""); j == nil || !j.Dev || !j.Direct {
		t.Errorf("jest = %+v", j)
	}
	if s := findResolved(rs, "web", "@scope/pkg", ""); s == nil || s.Version != "2.0.0" {
		t.Errorf("scoped package = %+v", s)
	}
	if l := findResolved(rs, "web", "local", ""); l == nil || !l.Local {
		t.Errorf("linked package = %+v", l)
	}

	for file, want := range map[string]string{
		"web/src/index.js":                        "1.3.0",
		"web/node_modules/wrap/index.js":          "1.1.0",
		"web/node_modules/wrap/lib/deep/inner.js": "1.1.0",
	} {
		got, ok := NPMCopyFor(rs, "web", file, "left-pad")
		if !ok || got.Version != want {
			t.Errorf("NPMCopyFor(%s) = %+v %v, want %s", file, got, ok, want)
		}
	}
	if _, ok := NPMCopyFor(rs, "web", "other/x.js", "left-pad"); ok {
		t.Error("a file outside the scope resolved a copy")
	}
}

// Lockfile v1 nests dependencies.
func TestResolvedNPMLockV1(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"a":"^1"}}`)
	write(t, filepath.Join(root, "package-lock.json"), `{"lockfileVersion":1,"dependencies":{
  "a":{"version":"1.2.0","dependencies":{"b":{"version":"0.1.0"}}},
  "b":{"version":"0.2.0","dev":true}}}`)
	rs := ScanResolved(root)
	if a := findResolved(rs, "", "a", "node_modules/a"); a == nil || a.Version != "1.2.0" || !a.Direct {
		t.Errorf("a = %+v", a)
	}
	if b := findResolved(rs, "", "b", "node_modules/a/node_modules/b"); b == nil || b.Version != "0.1.0" {
		t.Errorf("nested b = %+v", b)
	}
	if b := findResolved(rs, "", "b", "node_modules/b"); b == nil || !b.Dev || b.Direct {
		t.Errorf("top b = %+v", b)
	}
}

// A go.work inside the repository is part of it and not followed; a record
// that the Go pass ran without the workspace above wins over the file.
func TestResolvedGoWorkScope(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "go.work"), "go 1.22\n\nuse (\n\t.\n\t./other\n)\n")
	write(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.22\n\nrequire example.com/x v1.1.0\n")
	write(t, filepath.Join(root, "other/go.mod"), "module example.com/other\n\ngo 1.22\n\nrequire example.com/x v1.4.0\n")
	if x := findResolved(ScanResolved(root), "", "example.com/x", ""); x == nil || x.Version != "v1.1.0" {
		t.Errorf("a go.work inside the repository changed the version: %+v", x)
	}

	parent := t.TempDir()
	write(t, filepath.Join(parent, "go.work"), "go 1.22\n\nuse (\n\t./app\n\t./other\n)\n")
	write(t, filepath.Join(parent, "app/go.mod"), "module example.com/app\n\ngo 1.22\n\nrequire example.com/x v1.1.0\n")
	write(t, filepath.Join(parent, "other/go.mod"), "module example.com/other\n\ngo 1.22\n\nrequire example.com/x v1.4.0\n")
	app := filepath.Join(parent, "app")
	WriteGoWorkspaceUsed(app, "") // the pass fell back to the module alone
	if x := findResolved(ScanResolved(app), "", "example.com/x", ""); x == nil || x.Version != "v1.1.0" || x.Source != "go.mod" {
		t.Errorf("recorded no-workspace mode ignored: %+v", x)
	}
	WriteGoWorkspaceUsed(app, filepath.Join(parent, "go.work"))
	if x := findResolved(ScanResolved(app), "", "example.com/x", ""); x == nil || x.Version != "v1.4.0" {
		t.Errorf("recorded workspace not followed: %+v", x)
	}
}

// ScanResolvedRepository reads nothing outside the repository: a go.work
// above it leaves each module's own versions, and its members are not
// marked local.
func TestScanResolvedRepositoryIgnoresOuterWork(t *testing.T) {
	parent := t.TempDir()
	write(t, filepath.Join(parent, "go.work"), "go 1.22\n\nuse (\n\t./app\n\t./lib\n\t./other\n)\n")
	write(t, filepath.Join(parent, "app/go.mod"), "module example.com/app\n\ngo 1.22\n\nrequire (\n\texample.com/lib v1.0.0\n\texample.com/x v1.1.0\n)\n")
	write(t, filepath.Join(parent, "lib/go.mod"), "module example.com/lib\n\ngo 1.22\n")
	write(t, filepath.Join(parent, "other/go.mod"), "module example.com/other\n\ngo 1.22\n\nrequire example.com/x v1.4.0\n")
	app := filepath.Join(parent, "app")
	WriteGoWorkspaceUsed(app, filepath.Join(parent, "go.work"))
	rs := ScanResolvedRepository(app)
	if x := findResolved(rs, "", "example.com/x", ""); x == nil || x.Version != "v1.1.0" || x.Source != "go.mod" {
		t.Errorf("x = %+v, want v1.1.0 from go.mod", x)
	}
	if lib := findResolved(rs, "", "example.com/lib", ""); lib == nil || lib.Local || lib.Version != "v1.0.0" {
		t.Errorf("lib = %+v, want v1.0.0 from go.mod", lib)
	}
	if x := findResolved(ScanResolved(app), "", "example.com/x", ""); x == nil || x.Version != "v1.4.0" {
		t.Errorf("ScanResolved no longer follows the recorded go.work: %+v", x)
	}
}

// An npm alias ("x": "npm:real@^1") is the real package, installed under
// the alias's name, which is what package.json names: lockfile v3 and v1.
func TestResolvedNPMAlias(t *testing.T) {
	for _, lock := range []string{
		`{"lockfileVersion":3,"packages":{"":{"name":"app"},
"node_modules/sw-cjs":{"name":"string-width","version":"4.2.3"},
"node_modules/string-width":{"version":"5.1.2"}}}`,
		`{"lockfileVersion":1,"dependencies":{
"sw-cjs":{"version":"npm:string-width@4.2.3"},
"string-width":{"version":"5.1.2"}}}`,
	} {
		root := t.TempDir()
		write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"sw-cjs":"npm:string-width@^4","string-width":"^5"}}`)
		write(t, filepath.Join(root, "package-lock.json"), lock)
		rs := ScanResolved(root)
		if a := findResolved(rs, "", "string-width", "node_modules/sw-cjs"); a == nil || a.Version != "4.2.3" || !a.Direct {
			t.Errorf("alias = %+v", a)
		}
		if b := findResolved(rs, "", "string-width", "node_modules/string-width"); b == nil || b.Version != "5.1.2" || !b.Direct {
			t.Errorf("plain = %+v", b)
		}
		if findResolved(rs, "", "sw-cjs", "") != nil {
			t.Error("the alias listed as a package")
		}
	}
}
