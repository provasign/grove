package backend

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// Code that uses a withheld type does not name it, but the compiler knows
// its name, and the value of a withheld constant. Neither may be recorded,
// whether the type is in the same module or in another one of the repository.
func TestAnalyzeCheckoutConcealsNames(t *testing.T) {
	t.Setenv("GOWORK", "off")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	held := func(pkg, typ string) string {
		return "package " + pkg + "\n\ntype " + typ + " struct{ Run" + typ + " func() }\n\nfunc (*" + typ + ") Hit(f func()) { f() }\n\nfunc Make() *" + typ + " { return nil }\n\nconst Size" + " = 20" + "47 + 1\n"
	}
	for name, data := range map[string]string{
		"go.mod":       "module demo.test/m\n\ngo 1.23\n\nrequire demo.test/lib v0.0.0\n\nreplace demo.test/lib => ./lib\n",
		"lib/go.mod":   "module demo.test/lib\n\ngo 1.23\n",
		"lib/sub/h.go": held("sub", "ZqOutside"),
		"held/h.go":    held("held", "ZqInside"),
		"m.go": "package m\n\nimport (\n\t\"crypto/rand\"\n\t\"crypto/rsa\"\n\n\t\"demo.test/lib/sub\"\n\t\"demo.test/m/held\"\n)\n\n" +
			"type T struct{}\n\nfunc (T) Hit() {}\n\nfunc cb() {}\n\nfunc H() { held.Make().Hit(cb) }\n\nfunc I() { sub.Make().Hit(cb) }\n\n" +
			"func K() { rsa.GenerateKey(rand.Reader, held.Size) }\n\nfunc L() { rsa.GenerateKey(rand.Reader, 4096) }\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	err = IndexBatch(t.Context(), Batch{Count: 1, Root: root, Path: func(int) string { return filepath.Join(root, "m.go") },
		Prepare: func(rows []Extraction) (*Resolution, error) {
			pass, err := AnalyzeCheckout(t.Context(), root, rows[0].Symbols, []string{"go.mod", "lib/go.mod", "m.go"}, Analyzers())
			if err != nil {
				t.Fatal(err)
			}
			args, renamed, joined := false, false, 0
			for _, e := range pass.edges {
				if text := e.From + e.To + e.Lines; strings.Contains(text, "Zq") || strings.Contains(text, "2048") {
					t.Errorf("withheld name or value in the result: %+v", e)
				}
				args = args || e.Type == core.EdgeCapabilityArg && strings.Contains(e.Lines, "4096")
				renamed = renamed || strings.Contains(e.Lines, "_withheld")
				if e.Type == core.EdgeResolvedCalls && strings.Contains(e.Lines, "Hit@") {
					joined++
				}
			}
			if !args || !renamed || joined != 2 {
				t.Errorf("lost what is not withheld: args %v, stand-in %v, settled %d\n%+v", args, renamed, joined, pass.edges)
			}
			plan := &Resolution{Symbols: append(rows[0].Symbols, pass.Declared...), Files: 1}
			pass.Apply(plan)
			plan.Store = func(g *CodeGraph, _ *DeltaMeta) error {
				for _, e := range g.EdgesSnapshot() {
					if e.Type == "calls" && strings.Contains(e.To, "T.Hit") {
						t.Errorf("guess where the compiler knew better: %+v", e)
					}
				}
				return nil
			}
			return plan, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcealKeepsPositions(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{"a.go": "Run Hit public", "b.go": "17 23 01s 9 Secret Hidden Run"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := NativePass{edges: []Edge{
		{Type: core.EdgeFuncFieldCall, Lines: "x:Secret.Run@17:23,x:Hidden.Run@1:23"},
		{Type: core.EdgeFuncFieldStore, Lines: "x:<anonymous@17:23>.Hidden.Run"},
		{Type: core.EdgeCalls, Lines: "17:23"},
		{Type: core.EdgeCapabilityArg, Lines: "go:crypto/rsa#F=&Hit@17:23"},
		{Type: core.EdgeCapabilityArg, Lines: "go:crypto/rsa#F=&Hit,go:crypto/rsa#F=un%2Bknown@17:23"},
		{Type: core.EdgeCapabilityArg, Lines: "go:crypto/rsa#F=%01n%3A32@17:23"},
		{Type: core.EdgeCapabilityArg, Lines: "go:crypto/rsa#F=%01s%3A9%3A9&Hit@1:2,go:crypto/rsa#F=unknown@1:3,go:crypto/rsa#Secret.F=%01p%3A0@1:4"},
		{Type: core.EdgeInheritedMapping, Lines: `[{"owner":"x.Api","annotations":["Get(\"/public\")"]}]`},
		{Type: core.EdgeInheritedMapping, Lines: `[{"owner":"x.b","annotations":["Get(\"/public\")"]}]`},
	}, Declared: []Symbol{{Name: "ok", Signature: "ok() Run"}, {Name: "no", QualifiedName: "<anonymous@17:23>.no", Signature: "no() Secret"}}}
	if err := p.conceal(t.Context(), root, []string{"a.go"}, []string{"b.go"}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range p.edges {
		got = append(got, e.Lines)
	}
	want := []string{"x:_withheld1.Run@17:23,x:_withheld2.Run@1:23", "x:<anonymous@17:23>._withheld2.Run", "17:23", "go:crypto/rsa#F=&Hit@17:23", "go:crypto/rsa#F=%01s%3A9%3A9&Hit@1:2,go:crypto/rsa#_withheld1.F=%01p%3A0@1:4", `[{"owner":"x.Api","annotations":["Get(\"/public\")"]}]`}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || len(p.Declared) != 2 || p.Declared[0].Signature != "ok() Run" || p.Declared[1].Signature != "no() _withheld1" || p.Declared[1].QualifiedName != "<anonymous@17:23>.no" {
		t.Errorf("got\n%s\nwant\n%s\n%v", strings.Join(got, "\n"), strings.Join(want, "\n"), p.Declared)
	}
}
