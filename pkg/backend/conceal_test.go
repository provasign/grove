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
		"go.mod":       "module demo.test/m\n\ngo 1.23\n\nrequire (\n\tdemo.test/lib v0.0.0\n\tdemo.test/private v0.0.0\n)\n\nreplace demo.test/lib => ./lib\n\nreplace demo.test/private => ./private\n",
		"lib/go.mod":   "module demo.test/lib\n\ngo 1.23\n",
		"lib/sub/h.go": held("sub", "ZqOutside"),
		"held/h.go":    held("held", "ZqInside"),
		// An index never enters this module, and the compiler does.
		".gitignore":     "private/\n",
		"private/go.mod": "module demo.test/private\n\ngo 1.23\n",
		"private/p.go":   held("private", "ZqIgnored"),
		// The words of this constant are public, its value is not.
		"held/c.go": "package held\n\nconst Curve = \"cobalt-lime\"\n",
		"m.go": "package m\n\nimport (\n\t\"crypto/rand\"\n\t\"crypto/rsa\"\n\t\"os/exec\"\n\n\t\"demo.test/lib/sub\"\n\t\"demo.test/m/held\"\n\t\"demo.test/private\"\n)\n\n// cobalt and lime are colours, 2048 a number.\n" +
			"type T struct{}\n\nfunc (T) Hit() {}\n\nfunc cb() {}\n\nfunc H() { held.Make().Hit(cb) }\n\nfunc I() { sub.Make().Hit(cb) }\n\n" +
			"func K() { rsa.GenerateKey(rand.Reader, held.Size) }\n\nfunc L() { rsa.GenerateKey(rand.Reader, 4096) }\n\n" +
			"func M() { private.Make().Hit(cb) }\n\nfunc N() { exec.Command(held.Curve, \"plain-word\") }\n\nfunc O() { rsa.GenerateKey(rand.Reader, private.Size) }\n",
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
			args, partly, renamed, joined := false, false, false, 0
			for _, e := range pass.edges {
				if text := e.From + e.To + e.Lines; strings.Contains(text, "Zq") || strings.Contains(text, "2048") || strings.Contains(text, "cobalt") {
					t.Errorf("withheld name or value in the result: %+v", e)
				}
				args = args || e.Type == core.EdgeCapabilityArg && strings.Contains(e.Lines, "4096")
				partly = partly || e.Type == core.EdgeCapabilityArg && strings.Contains(e.Lines, "=&plain-word@")
				renamed = renamed || strings.Contains(e.Lines, "_withheld")
				if e.Type == core.EdgeResolvedCalls && strings.Contains(e.Lines, "Hit@") {
					joined++
				}
			}
			if !args || !partly || !renamed || joined != 3 {
				t.Errorf("lost what is not withheld: args %v %v, stand-in %v, settled %d\n%+v", args, partly, renamed, joined, pass.edges)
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
	source := "Run Hit public unknown 32\nF(x, \"Hit\")\nF(\"un+known\", 1)\nF(unknown)\nF(n[:32], \"a, (b\")\n"
	for name, data := range map[string]string{"a.go": source, "b.go": "17 23 01s 9 Secret Hidden Run"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	arg := func(lines string) Edge {
		return Edge{Type: core.EdgeCapabilityArg, From: "a.go::f@x", To: "a.go::f@x", Lines: lines}
	}
	p := NativePass{edges: []Edge{
		{Type: core.EdgeFuncFieldCall, Lines: "x:Secret.Run@17:23,x:Hidden.Run@1:23"},
		{Type: core.EdgeFuncFieldStore, Lines: "x:<anonymous@17:23>.Hidden.Run"},
		{Type: core.EdgeCalls, Lines: "17:23"},
		arg("go:crypto/rsa#F=Run&Hit@2:1"),                                 // the first is not in the call
		arg("go:crypto/rsa#F=un%2Bknown&1@3:1,go:crypto/rsa#F=Hit@4:1"),    // the second is a constant
		arg("go:crypto/rsa#F=%01n%3A32&a%2C+%28b@5:1"),                     // a byte count can be one
		arg("go:crypto/rsa#F=%01s%3A9%3A9&No@2:1,go:crypto/rsa#F=Hit@9:1"), // an origin, and no such line
		arg("go:crypto/rsa#Secret.F=%01p%3A0@4:1"),
		{Type: core.EdgeInheritedMapping, Lines: `[{"owner":"x.Api","annotations":["Get(\"/public\")"]}]`},
		{Type: core.EdgeInheritedMapping, Lines: `[{"owner":"x.b","annotations":["Get(\"/public\")"]}]`},
		// Every word is public, and the type may be a hidden file's.
		{Type: core.EdgeInheritedMapping, Lines: `[{"owner":"x.Run","annotations":["Get(\"/public\")"]}]`},
	}, Declared: []Symbol{
		{Name: "ok", Signature: "ok() Run"},
		{Name: "no", QualifiedName: "<anonymous@17:23>.no", Signature: "no() Secret"},
		{Name: "v", Signature: "v: \"Hit-public\"", RawText: "const v = pick()\nmore"},
		{Name: "w", Signature: "w: \"Hit\"", RawText: "const w = \"Hit\""},
	}}
	if err := p.conceal(t.Context(), root, []string{"a.go"}, []string{"b.go"}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range p.edges {
		got = append(got, e.Lines)
	}
	for _, d := range p.Declared {
		got = append(got, d.Signature+" "+d.QualifiedName)
	}
	want := []string{
		"x:_withheld1.Run@17:23,x:_withheld2.Run@1:23", "x:<anonymous@17:23>._withheld2.Run", "17:23",
		"go:crypto/rsa#F=&Hit@2:1", "go:crypto/rsa#F=un%2Bknown&1@3:1", "go:crypto/rsa#F=&a%2C+%28b@5:1",
		"go:crypto/rsa#F=%01s%3A9%3A9&@2:1", "go:crypto/rsa#_withheld1.F=%01p%3A0@4:1",
		`[{"owner":"x.Api","annotations":["Get(\"/public\")"]}]`,
		"ok() Run ", "no() _withheld1 <anonymous@17:23>.no", "const v = pick() ", "w: \"Hit\" ",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestSpells(t *testing.T) {
	for _, c := range []struct {
		text, value string
		want        bool
	}{
		{`"AES/GCM"`, "AES/GCM", true}, {` 'md5' `, "md5", true}, {"`a\\b`", `a\b`, true}, {`r"a\b"`, `a\b`, true},
		{`"a\tb"`, "a\tb", true}, {`"""md5"""`, "md5", true}, {`key_size=2048`, "2048", true}, {"0x800", "2048", true},
		{"1_000L", "1000", true}, {"-1", "-1", true}, {"true", "true", true}, {`"it\"s"`, `it"s`, true},
		{"SIZE", "2048", false}, {"held.Name", "Name", false}, {`"a" + B`, "ab", false}, {`"a" + "b"`, `a" + "b`, false},
		{`get("md5")`, "md5", false}, {`x == "md5"`, "md5", false}, {"2 * N", "2048", false}, {"2048 + N", "2048", false},
		{"", "", false}, {`"`, "", false}, {"1.5", "1.5", true}, {"flag", "true", false},
	} {
		if got := spells(c.text, c.value); got != c.want {
			t.Errorf("spells(%q, %q) = %v", c.text, c.value, got)
		}
	}
}
