package grove

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// A Snapshot of what an index holds answers as the index's Reader does.
// GROVE_SNAPSHOT_ROOTS names further indexed repositories to compare on.
func TestSnapshotAnswersAsReader(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod":        "module example.com/app\n\ngo 1.22\n",
		"app.go":        "package app\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\ntype Store interface{ Get(id string) string }\n\ntype Disk struct{}\n\nfunc (Disk) Get(id string) string { return strings.ToUpper(id) }\n\nfunc Show(s Store) { fmt.Println(s.Get(\"a\")) }\n",
		"empty.go":      "package app\n",
		"A.java":        "package p;\nimport q.Base;\npublic class A extends Base {\n  public void run() { step(); }\n  protected void step() {}\n}\n",
		"B.java":        "package p;\npublic class B extends A {\n  protected void step() { helper(); }\n  void helper() {}\n}\n",
		"web/a.ts":      "import { map } from 'lodash';\nexport class T { go() { return map([1], x => x); } }\nexport class U extends T { go() { return super.go(); } }\nexport const f = (t: T) => t.go();\n",
		"web/empty.ts":  "// nothing\n",
		"tool/main.py":  "import requests\n\nclass C:\n    def get(self):\n        return requests.get('x')\n\nclass D(C):\n    def get(self):\n        return super().get()\n\ndef run(c: C):\n    return c.get()\n",
		"tool/rust.rs":  "use serde::Serialize;\nfn main() { run(); }\nfn run() {}\n",
		"tool/Foo.kt":   "package p\nfun foo() = bar()\nfun bar() = 1\n",
		"tool/Foo.cs":   "using Newtonsoft.Json;\nclass Foo { void A() { B(); } void B() {} }\n",
		"tool/index.js": "const x = require('express');\nfunction a() { return x(); }\nmodule.exports = a;\n",
	})
	indexRepo(t, root)
	roots := append([]string{root}, filepath.SplitList(os.Getenv("GROVE_SNAPSHOT_ROOTS"))...)
	for i, root := range roots {
		r, err := OpenReader(root)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		ctx := context.Background()
		syms, err := r.AllSymbols(ctx)
		must(t, err)
		edges, err := r.st.AllEdges(ctx)
		must(t, err)
		imports, err := r.FileImports(ctx)
		must(t, err)
		order := slices.Clone(syms)
		slices.Reverse(order)
		s := NewSnapshot(slices.Collect(maps.Keys(imports)), order, edges)

		same := func(what string, want, got any, err1, err2 error) {
			t.Helper()
			must(t, err1)
			must(t, err2)
			if !reflect.DeepEqual(want, got) {
				t.Errorf("repository %d: %s differ", i, what)
			}
		}
		refs, e1 := r.AllExternalRefs(ctx)
		got, e2 := s.AllExternalRefs(ctx)
		same("references", refs, got, e1, e2)
		all, e2 := s.AllSymbols(ctx)
		same("symbols", syms, all, nil, e2)
		im, e1 := r.InheritedMappings(ctx)
		gm, e2 := s.InheritedMappings(ctx)
		same("inherited mappings", im, gm, e1, e2)
		gi, e2 := s.FileImports(ctx)
		for f := range imports {
			if len(imports[f]) != len(gi[f]) || len(gi[f]) > 0 && !reflect.DeepEqual(imports[f], gi[f]) {
				t.Errorf("repository %d: imports of %s: %v, want %v", i, f, gi[f], imports[f])
			}
		}
		same("number of files", len(imports), len(gi), nil, e2)
		var ids []string
		for _, sym := range syms {
			ids = append(ids, sym.ID)
		}
		calls, e1 := r.CallersInto(ctx, ids)
		gc, e2 := s.CallersInto(ctx, ids)
		same("callers", calls, gc, e1, e2)
		t.Logf("repository %d: %d symbols, %d references, %d callers", i, len(syms), len(refs), len(calls))
		if i == 0 && (len(refs) == 0 || !slices.ContainsFunc(calls, func(c CallEdge) bool { return c.Reason == "override" })) {
			t.Errorf("the fixture shows too little: %d references, %d callers", len(refs), len(calls))
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
