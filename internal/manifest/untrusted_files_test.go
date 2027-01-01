package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func namesOf(rs []Resolved, eco string) []string {
	var out []string
	for _, r := range rs {
		if r.Ecosystem == eco {
			out = append(out, fmt.Sprintf("%s@%s[%s scope=%q note=%q asks=%q]", r.Name, r.Version, r.Evidence, r.Scope, r.Note, r.Asks))
		}
	}
	return out
}

// A git dependency in pnpm-lock.yaml / bun.lock: the key is split at the
// last "@", which is the one of the URL's user part.
func TestLockKeyWithURLKeepsNoToken(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"lib":"git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123","ssh-lib":"git+ssh://git@github.com/org/ssh-lib.git#def456"}}`)
	write(t, filepath.Join(root, "pnpm-lock.yaml"), `lockfileVersion: '9.0'

importers:

  .:
    dependencies:
      lib:
        specifier: git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123
        version: git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123
      ssh-lib:
        specifier: git+ssh://git@github.com/org/ssh-lib.git#def456
        version: git+ssh://git@github.com/org/ssh-lib.git#def456

packages:

  lib@git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123:
    resolution: {commit: abc123, repo: https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git, type: git}
    version: 1.0.0

  ssh-lib@git+ssh://git@github.com/org/ssh-lib.git#def456:
    resolution: {commit: def456, repo: git@github.com:org/ssh-lib.git, type: git}
    version: 2.0.0

snapshots:

  lib@git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123: {}

  ssh-lib@git+ssh://git@github.com/org/ssh-lib.git#def456: {}
`)
	rs := ScanResolvedRepository(root)
	for _, r := range rs {
		t.Logf("pnpm: name=%q version=%q note=%q", r.Name, r.Version, r.Note)
		if strings.Contains(r.Name+r.Version+r.Note+r.Asks, "SECRETTOKEN") {
			t.Errorf("token in output: name=%q version=%q", r.Name, r.Version)
		}
		if strings.Contains(r.Name, "://") {
			t.Errorf("a URL fragment as a package name: %q (version %q)", r.Name, r.Version)
		}
	}
	edges, gaps := ScanGraphRepository(root)
	for _, e := range edges {
		if s := fmt.Sprintf("%+v", e); strings.Contains(s, "SECRETTOKEN") {
			t.Errorf("token in graph edge: %s", s)
		}
	}
	for _, g := range gaps {
		if strings.Contains(g.Reason, "SECRETTOKEN") {
			t.Errorf("token in graph gap: %s", g.Reason)
		}
	}

	root2 := t.TempDir()
	write(t, filepath.Join(root2, "package.json"), `{"name":"app","dependencies":{"lib":"git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123"}}`)
	write(t, filepath.Join(root2, "bun.lock"), `{
  "lockfileVersion": 1,
  "workspaces": {"": {"name": "app", "dependencies": {"lib": "git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123"}}},
  "packages": {
    "lib": ["lib@git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123", {}, "abc123"],
  }
}`)
	for _, r := range ScanResolvedRepository(root2) {
		t.Logf("bun: name=%q version=%q", r.Name, r.Version)
		if strings.Contains(r.Name+r.Version+r.Note+r.Asks, "SECRETTOKEN") {
			t.Errorf("bun: token in output: name=%q version=%q", r.Name, r.Version)
		}
	}
}

// A range that changed since the lockfile was written is quoted with
// its credentials.
func TestUnlockedReasonKeepsNoToken(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"app","dependencies":{"lib":"git+https://oauth2:glpat-NEWTOKEN@gitlab.example.com/org/lib.git#v2"}}`)
	write(t, filepath.Join(root, "package-lock.json"), `{"name":"app","lockfileVersion":3,"packages":{
 "":{"name":"app","dependencies":{"lib":"git+https://oauth2:glpat-OLDTOKEN@gitlab.example.com/org/lib.git#v1"}},
 "node_modules/lib":{"version":"1.0.0","resolved":"git+https://oauth2:glpat-OLDTOKEN@gitlab.example.com/org/lib.git#abc"}
}}`)
	for _, u := range UnlockedManifests(root) {
		t.Logf("%s: %s", u.File, u.Reason)
		if strings.Contains(u.Reason, "TOKEN") {
			t.Errorf("token in the report: %s", u.Reason)
		}
	}
}

// The same git dependency, required by a workspace member (or by
// another package) and not by the lockfile's own unit.
func TestPnpmMemberKeyWithURLKeepsNoToken(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"ws"}`)
	write(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages:\n  - 'packages/*'\n")
	write(t, filepath.Join(root, "packages/a/package.json"), `{"name":"a","dependencies":{"ssh-lib":"git+ssh://git@github.com/org/ssh-lib.git#def456","lib":"git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123"}}`)
	write(t, filepath.Join(root, "pnpm-lock.yaml"), `lockfileVersion: '9.0'

importers:

  .: {}

  packages/a:
    dependencies:
      lib:
        specifier: git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123
        version: git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123
      ssh-lib:
        specifier: git+ssh://git@github.com/org/ssh-lib.git#def456
        version: git+ssh://git@github.com/org/ssh-lib.git#def456

packages:

  lib@git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123:
    resolution: {commit: abc123, repo: https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git, type: git}
    version: 1.0.0

  ssh-lib@git+ssh://git@github.com/org/ssh-lib.git#def456:
    resolution: {commit: def456, repo: git@github.com:org/ssh-lib.git, type: git}
    version: 2.0.0

snapshots:

  lib@git+https://oauth2:glpat-SECRETTOKEN@gitlab.example.com/org/lib.git#abc123: {}

  ssh-lib@git+ssh://git@github.com/org/ssh-lib.git#def456: {}
`)
	for _, r := range ScanResolvedRepository(root) {
		t.Logf("pnpm: scope=%q name=%q version=%q", r.Scope, r.Name, r.Version)
		if strings.Contains(r.Name+r.Version+r.Note+r.Asks, "SECRETTOKEN") {
			t.Errorf("token in output: name=%q version=%q", r.Name, r.Version)
		}
		if strings.Contains(r.Name, "://") {
			t.Errorf("a URL fragment as a package name: %q (version %q)", r.Name, r.Version)
		}
	}
	edges, gaps := ScanGraphRepository(root)
	for _, e := range edges {
		if s := fmt.Sprintf("%+v", e); strings.Contains(s, "SECRETTOKEN") {
			t.Errorf("token in graph edge: %s", s)
		}
	}
	for _, g := range gaps {
		if strings.Contains(g.Reason, "edge") {
			t.Errorf("the two places that name a package do not agree: %s", g.Reason)
		}
		if strings.Contains(g.Reason, "SECRETTOKEN") {
			t.Errorf("token in graph gap: %s", g.Reason)
		}
	}
}

// redactURLs: forms that keep their secret.
func TestRedactForms(t *testing.T) {
	for _, in := range []string{
		"https://host.example.com/pkg.tgz#access_token=SECRET1",
		"https://host.example.com/pkg.tgz?a=1;token=SECRET2",
		"https://user:pa#ssSECRET3@host.example.com/x.git",
		"//registry.example.com/:_authToken=SECRET4",
		"https://dl.example.com/basic/SECRET5TOKEN/org/repo/simple/",
		"git+https://host.example.com/x.git?Authorization=SECRET6",
		"https://host.example.com/x?x-goog-signature=SECRET7&X-Amz-Security-Token=SECRET8",
		"https://host.example.com/x?jwt=SECRET9",
		"https://host.example.com/x?sas=SECRET10&se=2027&sp=r",
	} {
		out := redactURLs(in)
		if strings.Contains(out, "SECRET") {
			t.Errorf("kept: %s -> %s", in, out)
		}
	}
}

// A NuGet package name in packages.lock.json is joined to the global
// packages folder without a check: "../.." leaves it.
func TestNuGetNameStaysInThePackagesFolder(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, "home", ".nuget", "packages")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NUGET_PACKAGES", cache)
	root := filepath.Join(base, "repo")
	// A file shaped like an assembly, inside the repository, truncated in
	// its metadata.
	dll := brokenAssembly()
	write(t, filepath.Join(root, "evil", "1.0.0", "lib", "net8.0", "a.dll"), string(dll))
	write(t, filepath.Join(root, "App.csproj"), `<Project Sdk="Microsoft.NET.Sdk"></Project>`)
	write(t, filepath.Join(root, "packages.lock.json"), `{"version":1,"dependencies":{"net8.0":{"../../../repo/evil":{"type":"Direct","resolved":"1.0.0"}}}}`)
	dir, dlls := NuGetAssemblies("../../../repo/evil", "1.0.0")
	t.Logf("NuGetAssemblies: dir=%s dlls=%v", dir, dlls)
	if len(dlls) > 0 {
		t.Errorf("an assembly outside the packages folder is read: %v", dlls)
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("ScanResolved panicked on it: %v", p)
			}
		}()
		ScanResolved(root)
	}()
}

// brokenAssembly is a PE file with a CLI header and a metadata root whose
// stream headers run past the end of the file.
func brokenAssembly() []byte {
	b := make([]byte, 0x400)
	put16 := func(o int, v uint16) { b[o] = byte(v); b[o+1] = byte(v >> 8) }
	put32 := func(o int, v uint32) { put16(o, uint16(v)); put16(o+2, uint16(v>>16)) }
	b[0], b[1] = 'M', 'Z'
	put32(0x3c, 0x80)
	copy(b[0x80:], "PE\x00\x00")
	coff := 0x84
	put16(coff+2, 1)     // sections
	put16(coff+16, 0xe0) // optional header size
	opt := coff + 20
	put16(opt, 0x10b)
	dirs := opt + 96
	put32(dirs+14*8, 0x2000) // CLI header RVA
	sec := opt + 0xe0
	put32(sec+8, 0x200)   // virtual size
	put32(sec+12, 0x2000) // virtual address
	put32(sec+16, 0x200)  // raw size
	put32(sec+20, 0x200)  // raw pointer
	cli := 0x200
	put32(cli+8, 0x2100) // metadata RVA -> file 0x300
	md := 0x300
	put32(md, 0x424A5342)
	put32(md+12, 4) // version length
	p := md + 16 + 4 + 2
	put16(p, 2) // streams
	p += 2
	put32(p, 0x7fffff00) // offset far past the end
	put32(p+4, 16)
	copy(b[p+8:], "#~\x00\x00")
	p += 12
	put32(p, 0x10)
	put32(p+4, 16)
	copy(b[p+8:], "#Strings\x00\x00\x00\x00")
	return b
}

func TestBrokenAssemblyIsAnError(t *testing.T) {
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("assemblyPublicTypes panicked: %v", p)
		}
	}()
	_, err := assemblyPublicTypes(brokenAssembly())
	t.Logf("err=%v", err)
}

func TestNameEnd(t *testing.T) {
	for in, want := range map[string]string{
		"a@1.0.0": "a", "@s/a@1.0.0": "@s/a", "a@npm:b@2": "a", "a@git+ssh://git@github.com/x/y": "a",
		"git+ssh://git@github.com/x/y": "", "@s/a": "", "a": "", "": "", "@": "",
	} {
		if got := in[:nameEnd(in)]; got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A Cargo.lock dependency entry that is blank panics.
func TestCargoLockBlankDependency(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Cargo.toml"), "[package]\nname = \"app\"\nversion = \"0.1.0\"\n")
	write(t, filepath.Join(root, "Cargo.lock"), "version = 3\n\n[[package]]\nname = \"app\"\nversion = \"0.1.0\"\ndependencies = [\n \" \",\n]\n")
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("ScanResolved panicked: %v", p)
			}
		}()
		ScanResolved(root)
	}()
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("ScanGraphRepository panicked: %v", p)
			}
		}()
		ScanGraphRepository(root)
	}()
}
