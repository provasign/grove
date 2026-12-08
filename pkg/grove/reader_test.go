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
