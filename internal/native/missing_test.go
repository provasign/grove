package native

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// A pass that finishes without some of its types has to say so, whatever the
// wording of its diagnostics: a caller decides by it whether an answer is
// complete.
func TestMissingTypes(t *testing.T) {
	reasons := func(t *testing.T, root, analyzer, language, file string) []string {
		t.Helper()
		cfg := DefaultConfig()
		cfg.Languages = map[string]bool{analyzer: true}
		cfg.RunToCompletion = cfg.Languages
		symbols := []core.SymbolRecord{{ID: file + "::f@b", FilePath: file, BlobSHA: "b", Language: language, Kind: core.KindFunction, Name: "f", QualifiedName: "f", Span: core.LineRange{Start: 3, End: 3}}}
		res := AnalyzeChangedFiles(t.Context(), root, symbols, cfg, nil, nil, []string{file})
		for name := range res.MissingTypes {
			if name != analyzer {
				t.Errorf("reason for %s", name)
			}
		}
		if len(res.Incomplete) > 0 {
			t.Errorf("not finished: %v", res.Incomplete)
		}
		return res.MissingTypes[analyzer]
	}
	check := func(t *testing.T, got []string, want string) {
		t.Helper()
		if text := strings.Join(got, "\n"); want == "" && text != "" || !strings.Contains(text, want) {
			t.Errorf("got %q, want %q", text, want)
		}
	}
	t.Run("go", func(t *testing.T) {
		t.Setenv("GOWORK", "off")
		root := t.TempDir()
		source(t, root, map[string]string{"go.mod": "module m.test/m\n\ngo 1.23\n", "m.go": "package m\n\nfunc f() { }\n"})
		check(t, reasons(t, root, "go", "go", "m.go"), "")
		source(t, root, map[string]string{"m.go": "package m\n\nfunc f() { gone() }\n"})
		check(t, reasons(t, root, "go", "go", "m.go"), "undefined: gone")
	})
	t.Run("gradle", func(t *testing.T) {
		if findJDK() == nil {
			t.Skip("requires a JDK")
		}
		root := t.TempDir()
		source(t, root, map[string]string{"build.gradle": "", "A.java": "class A {\n  // f\n  void f() {}\n}\n"})
		// Gradle exits 0 offline and online, and says what it did not find.
		script(t, filepath.Join(root, "gradlew"), "for a in \"$@\"; do case \"$a\" in -Dgrove.cp.out=*) printf '#grove-failed\\t%s\\tcompileClasspath\\tnot found\\n' \""+root+"\" > \"${a#*=}~x\";; esac; done\n")
		check(t, reasons(t, root, "java", "java", "A.java"), "the build tool could not resolve the classpath of the root build (not found)")
		script(t, filepath.Join(root, "gradlew"), "exit 0\n")
		if err := os.RemoveAll(filepath.Join(root, ".grove")); err != nil {
			t.Fatal(err)
		}
		check(t, reasons(t, root, "java", "java", "A.java"), "")
		source(t, root, map[string]string{"A.java": "class A {\n  // f\n  void f() { gone(); }\n}\n"})
		check(t, reasons(t, root, "java", "java", "A.java"), "1 compile error")
	})
	t.Run("typescript", func(t *testing.T) {
		root := t.TempDir()
		linkTypeScriptForTest(t, root)
		source(t, root, map[string]string{"tsconfig.json": "{}", "a.ts": "import fs from 'fs';\nimport './a.css';\nexport function f() { return fs; }\n"})
		check(t, reasons(t, root, "js-ts", "typescript", "a.ts"), "")
		source(t, root, map[string]string{"a.ts": "import { x } from '@scope/gone/sub';\n\nexport function f() { return x; }\n"})
		check(t, reasons(t, root, "js-ts", "typescript", "a.ts"), "not installed: @scope/gone")
	})
}
