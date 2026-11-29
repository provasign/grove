package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/scipexport"
)

// Whatever file paths and names an index holds, the SCIP export passes the
// official-type checks: symbols parse with scip's grammar, ranges are valid,
// no duplicate SymbolInformation (ENG-07).
func FuzzExportPassesCheck(f *testing.F) {
	f.Add("a.go", "Run", "helper", "T")
	f.Add("dir with space/x`y.ts", "名前", "back`tick", "Outer.Inner")
	f.Fuzz(func(t *testing.T, file, fn, callee, typ string) {
		if file == "" || fn == "" || callee == "" || typ == "" || filepath.IsAbs(file) || filepath.Clean(file) != file || file == "." || len(file) > 100 {
			return
		}
		for _, s := range []string{file, fn, callee, typ} {
			for _, r := range s {
				if r == 0 || r == '\n' || r == '\r' {
					return
				}
			}
		}
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(file)), 0o755); err != nil {
			return
		}
		src := "func " + fn + "() { " + callee + "() }\nfunc " + callee + "() {}\ntype " + typ + " struct{}\n"
		if err := os.WriteFile(filepath.Join(root, file), []byte(src), 0o644); err != nil {
			return
		}
		mk := func(id, name, qual string, kind core.SymbolKind, line int) core.SymbolRecord {
			return core.SymbolRecord{ID: file + "::" + id, FilePath: filepath.ToSlash(file), Language: "go", Kind: kind, Name: name, QualifiedName: qual, Span: core.LineRange{Start: line, End: line}}
		}
		syms := []core.SymbolRecord{mk("f", fn, fn, core.KindFunction, 1), mk("c", callee, callee, core.KindFunction, 2), mk("t", typ, typ, core.KindStruct, 3)}
		edges := []core.Edge{{From: file + "::f", To: file + "::c", Type: core.EdgeCalls}}
		raw, err := scipexport.Export(syms, edges, scipexport.Options{Root: root, ToolName: "grove", ToolVersion: "fuzz"})
		if err != nil {
			t.Fatal(err)
		}
		if errs, _ := Check(raw); len(errs) > 0 {
			t.Fatalf("file %q fn %q callee %q type %q: %v", file, fn, callee, typ, errs)
		}
	})
}
