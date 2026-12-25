package grove

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReaderAnswersWithoutTouchingTheRepository(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := OpenReader(root); err == nil {
		t.Fatal("OpenReader succeeded on a repository with no index")
	}
	if _, err := os.Stat(filepath.Join(root, ".grove")); err == nil {
		t.Fatal("OpenReader created .grove in an unindexed repository")
	}

	src := "package lib\n\ntype Box struct{}\n\nfunc (b *Box) Open() {}\n\nfunc Helper() {}\n"
	if err := os.WriteFile(filepath.Join(root, "lib.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := Open(ctx, Config{RepoRoot: root, OneShot: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Index(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	syms, err := r.SymbolsNamed(ctx, []string{"Helper", "Box.Open", "Absent"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range syms {
		got[s.QualifiedName] = s.FilePath
	}
	if got["Helper"] != "lib.go" || got["Box.Open"] != "lib.go" || len(got) != 2 {
		t.Fatalf("SymbolsNamed = %v; want Helper and Box.Open in lib.go", got)
	}
	if sha, ok, err := r.FileBlobSHA(ctx, "lib.go"); err != nil || !ok || sha == "" {
		t.Fatalf("FileBlobSHA = %q, %v, %v", sha, ok, err)
	}
}

// FileImports gives each file's import paths, with the parser's alias
// annotations reduced to the path.
func TestReaderFileImports(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod":         "module example.com/app\n\ngo 1.22\n",
		"main.go":        "package main\n\nimport (\n\t\"fmt\"\n\tg \"example.com/app/inner\"\n)\n\nfunc main() { fmt.Println(g.X) }\n",
		"inner/inner.go": "package inner\n\nconst X = 1\n",
		"web/a.ts":       "import { map } from 'lodash';\nimport type { T } from '@scope/types';\nexport const f = (t: T) => map([t], x => x);\n",
	})
	indexRepo(t, root)
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	imps, err := r.FileImports(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	has := func(file, imp string) bool {
		for _, i := range imps[file] {
			if i == imp {
				return true
			}
		}
		return false
	}
	for _, c := range [][2]string{{"main.go", "fmt"}, {"main.go", "example.com/app/inner"}, {"web/a.ts", "lodash"}, {"web/a.ts", "@scope/types"}} {
		if !has(c[0], c[1]) {
			t.Errorf("%s: missing import %s in %v", c[0], c[1], imps[c[0]])
		}
	}
	for f, list := range imps {
		for _, i := range list {
			if strings.HasPrefix(i, "@go-alias:") || strings.HasPrefix(i, "@js-package:") {
				t.Errorf("%s: annotation kept: %s", f, i)
			}
		}
	}
}

// CallersInto lists the callers of a symbol from every evidence source:
// a direct call, and a call through an interface that reaches an
// implementation. CallSitesInto leaves the second out.
func TestReaderCallersInto(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/reach\n\ngo 1.22\n")
	write("svc.go", "package reach\n\ntype Sender interface{ Send() }\n\ntype HTTPSender struct{}\n\nfunc (HTTPSender) Send() { post() }\n\nfunc post() {}\n\nfunc Handle(s Sender) {\n\ts.Send()\n}\n")
	eng, err := Open(ctx, Config{RepoRoot: root, OneShot: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Index(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	syms, err := r.SymbolsNamed(ctx, []string{"post", "HTTPSender.Send"})
	if err != nil || len(syms) != 2 {
		t.Fatalf("SymbolsNamed = %v, %v", syms, err)
	}
	id := map[string]string{}
	for _, s := range syms {
		id[s.QualifiedName] = s.ID
	}
	override := map[string]bool{}
	callers := func(target string) map[string][]int {
		t.Helper()
		edges, err := r.CallersInto(ctx, []string{id[target]})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]int{}
		for _, e := range edges {
			if e.To != id[target] || e.File != "svc.go" {
				t.Fatalf("edge %+v is not into %s from svc.go", e, target)
			}
			_, name := splitSymbolID(e.From)
			if e.Reason == "override" {
				override[name] = true
				continue
			}
			out[name] = append(out[name], e.Lines...)
		}
		return out
	}
	if got := callers("post"); len(got) != 1 || len(got["HTTPSender.Send"]) != 1 || got["HTTPSender.Send"][0] != 7 {
		t.Fatalf("callers of post = %v; want HTTPSender.Send at line 7", got)
	}
	// Handle calls Send on the interface: the graph holds an edge to the
	// one implementation, with the line of the call.
	if got := callers("HTTPSender.Send"); len(got["Handle"]) != 1 || got["Handle"][0] != 12 {
		t.Fatalf("callers of HTTPSender.Send = %v; want Handle at line 12", got)
	}
	// The call is written on Sender.Send, which HTTPSender.Send implements:
	// it is also returned as a call that may run the implementation. Java's
	// compiler records only this form.
	if !override["Handle"] || len(override) != 1 {
		t.Fatalf("calls on a declaration HTTPSender.Send implements: from %v; want Handle", override)
	}
}
