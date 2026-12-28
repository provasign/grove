package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resolvedNames(t *testing.T, files map[string]string) (all []Resolved, names string) {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	all = ScanResolvedRepository(root)
	var out []string
	for _, r := range all {
		out = append(out, r.Name+"@"+r.Version)
	}
	return all, strings.Join(out, " ")
}

func utf16le(s string) string {
	b := []byte("\xff\xfe")
	for _, r := range s {
		b = append(b, byte(r), byte(r>>8))
	}
	return string(b)
}

// Build files with a byte order mark, in UTF-16 or in Latin-1 are read.
func TestBuildFileEncodings(t *testing.T) {
	const mark = "\xef\xbb\xbf"
	pom := `<project><modelVersion>4.0.0</modelVersion><groupId>g</groupId><artifactId>a</artifactId><version>1</version><name>caf%</name><dependencies><dependency><groupId>o.s</groupId><artifactId>api</artifactId><version>2.0.9</version></dependency></dependencies></project>`
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"package.json": {map[string]string{"package.json": mark + `{"name":"app","dependencies":{"left-pad":"1.3.0"}}`,
			"package-lock.json": mark + `{"lockfileVersion":3,"packages":{"":{"dependencies":{"left-pad":"1.3.0"}},"node_modules/left-pad":{"version":"1.3.0"}}}`}, "left-pad@1.3.0"},
		"requirements":        {map[string]string{"requirements.txt": mark + "flask==2.0.1\n"}, "flask@2.0.1"},
		"requirements UTF-16": {map[string]string{"requirements.txt": utf16le("flask==2.0.1\r\nrequests==2.31.0\r\n")}, "flask@2.0.1 requests@2.31.0"},
		"go.mod":              {map[string]string{"go.mod": mark + "module x\n\ngo 1.22\n\nrequire a.b/c v1.0.0\n"}, "a.b/c@v1.0.0"},
		"pom Latin-1":         {map[string]string{"pom.xml": `<?xml version="1.0" encoding="ISO-8859-1"?>` + strings.Replace(pom, "%", "\xe9", 1)}, "o.s:api@2.0.9"},
		"pom with a mark":     {map[string]string{"pom.xml": mark + `<?xml version="1.0" encoding="UTF-8"?>` + pom}, "o.s:api@2.0.9"},
	} {
		if _, got := resolvedNames(t, tc.files); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A replaced module is known by both names: the one the code imports, and
// the one the build fetches.
func TestReplacedModule(t *testing.T) {
	all, _ := resolvedNames(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n\nrequire (\n\ta.b/old v1.0.0\n\ta.b/same v1.0.0\n\ta.b/dir v1.0.0\n)\n\nreplace a.b/old => a.b/fork v1.2.3\n\nreplace a.b/same => a.b/same v1.5.0\n\nreplace a.b/dir => ./dir\n"})
	var got []string
	for _, r := range all {
		got = append(got, r.Name+" "+r.Version+" "+r.Fetched)
	}
	if s := strings.Join(got, "|"); s != "a.b/dir v1.0.0 |a.b/old v1.2.3 a.b/fork|a.b/same v1.5.0 " {
		t.Errorf("%s", s)
	}
}

func TestPNPMKeys(t *testing.T) {
	for key, want := range map[string]string{
		"/react-dom/17.0.2_react@17.0.2":           "react-dom 17.0.2",
		"/@s/ui/1.0.0_@babel+core@7.1.0":           "@s/ui 1.0.0",
		"/a/1.0.0-beta.1_p@2.0.0+q@3.0.0":          "a 1.0.0-beta.1",
		"/a/1.0.0":                                 "a 1.0.0",
		"/a@1.0.0(p@2.0.0)":                        "a 1.0.0",
		"/@s/ui@1.0.0":                             "@s/ui 1.0.0",
		"a@1.0.0(@s/p@2.0.0)":                      "a 1.0.0",
		"github.com/user/repo/0123456789abcdef012": "github.com/user/repo 0123456789abcdef012",
	} {
		if n, v := pnpmPackageKey(key); n+" "+v != want {
			t.Errorf("%s: %s %s, want %s", key, n, v, want)
		}
	}
}

// In a workspace the highest version its members require is selected, and a
// member's replacement is for the version it names.
func TestReplacedModuleInAWorkspace(t *testing.T) {
	outer := t.TempDir()
	t.Setenv("GOWORK", "")
	write := func(name, text string) {
		p := filepath.Join(outer, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.work", "go 1.22\n\nuse (\n\t./a\n\t./b\n)\n")
	write("b/go.mod", "module x/b\n\ngo 1.22\n\nrequire old/x v1.1.0\n")
	for rep, want := range map[string]string{
		"replace old/x v1.0.0 => fork/x v1.0.0": "old/x v1.1.0 ",
		"replace old/x => fork/x v1.0.0":        "old/x v1.0.0 fork/x",
		"replace old/x v1.1.0 => fork/x v9.0.0": "old/x v9.0.0 fork/x",
		"replace old/x => old/x v1.0.5":         "old/x v1.0.5 ",
		"":                                      "old/x v1.1.0 ",
	} {
		write("a/go.mod", "module x/a\n\ngo 1.22\n\nrequire old/x v1.0.0\n\n"+rep+"\n")
		got := ""
		for _, r := range ScanResolved(filepath.Join(outer, "a")) {
			if r.Name == "old/x" {
				got = r.Name + " " + r.Version + " " + r.Fetched
			}
		}
		if got != want {
			t.Errorf("%q: %q, want %q", rep, got, want)
		}
	}
	write("go.work", "go 1.22\n\nuse (\n\t./a\n\t./b\n)\n\nreplace old/x => w/x v2.0.0\n")
	for _, r := range ScanResolved(filepath.Join(outer, "a")) {
		if r.Name == "old/x" && (r.Fetched != "w/x" || r.Version != "v2.0.0") {
			t.Errorf("replaced in go.work: %+v", r)
		}
	}
}
