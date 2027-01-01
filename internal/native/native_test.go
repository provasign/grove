package native

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/provasign/astkit/textmask"
	"github.com/provasign/grove/internal/core"
)

// TestGoAnalyzerEnvDoesNotRedirectIntoRepo guards against the regression
// where HOME/GOCACHE were pointed at <repo>/.grove, causing a full per-repo
// module-cache download and breaking GOPRIVATE auth.
func TestGoAnalyzerEnvDoesNotRedirectIntoRepo(t *testing.T) {
	root := t.TempDir()
	env := goAnalyzerEnv(root)
	for _, e := range env {
		if strings.HasPrefix(e, "HOME="+root) || strings.HasPrefix(e, "GOCACHE="+root) {
			t.Fatalf("goAnalyzerEnv redirects into the repo: %v", e)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".grove", "go-build")); !os.IsNotExist(err) {
		t.Fatalf("goAnalyzerEnv must not create .grove/go-build (err=%v)", err)
	}
}

func TestCleanupLegacyGoCaches(t *testing.T) {
	root := t.TempDir()
	modDir := filepath.Join(root, ".grove", "home", "go", "pkg", "mod", "example.com", "m@v1")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "f.go"), []byte("package m"), 0o444); err != nil {
		t.Fatal(err)
	}
	// Module caches are written with read-only directories.
	if err := os.Chmod(modDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".grove", "go-build"), 0o755); err != nil {
		t.Fatal(err)
	}

	CleanupLegacyCaches(root)

	for _, dir := range []string{
		filepath.Join(root, ".grove", "home"),
		filepath.Join(root, ".grove", "go-build"),
	} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after cleanup (err=%v)", dir, err)
		}
	}
}

func TestPackageFilesRelativesGoFiles(t *testing.T) {
	root := t.TempDir()
	pkg := goListPackage{
		Dir:     filepath.Join(root, "auth"),
		GoFiles: []string{"auth.go", "login.go"},
	}
	got := packageFiles(root, pkg)
	if len(got) != 2 {
		t.Fatalf("got %d files, want 2: %v", len(got), got)
	}
	for _, f := range got {
		if filepath.IsAbs(f) {
			t.Fatalf("expected relative path, got %q", f)
		}
	}
}

func TestIsFalseValues(t *testing.T) {
	for _, v := range []string{"0", "false", "no", "off", "disabled", "FALSE", "OFF"} {
		if !isFalse(v) {
			t.Errorf("isFalse(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"1", "true", "yes", "on", "enabled", ""} {
		if isFalse(v) {
			t.Errorf("isFalse(%q) = true, want false", v)
		}
	}
}

func TestLanguageSetParsesCSV(t *testing.T) {
	got := languageSet("go, rust, python")
	if !got["go"] || !got["rust"] || !got["python"] || got["java"] {
		t.Fatalf("unexpected language set: %v", got)
	}
}

func TestFileSetBuildsMap(t *testing.T) {
	got := fileSet([]string{"src/main.go", "auth/login.go"})
	if !got["src/main.go"] || !got["auth/login.go"] || got["missing.go"] {
		t.Fatalf("unexpected file set: %v", got)
	}
}

func TestNativeImportEdge(t *testing.T) {
	edge := nativeImportEdge("src/main.go", "include/auth.h", 0.95)
	if edge.Type != core.EdgeImports || edge.Confidence != 0.95 || edge.Source != core.EvidenceSourceNative {
		t.Fatalf("unexpected edge: %#v", edge)
	}
}

func TestCountNativeEdges(t *testing.T) {
	edges := []core.Edge{
		{Type: core.EdgeCalls, Source: core.EvidenceSourceNative},
		{Type: core.EdgeCalls, Source: core.EvidenceSourceNative},
		{Type: core.EdgeUsesType, Source: core.EvidenceSourceNative},
	}
	if countNativeEdges(edges, core.EdgeCalls) != 2 {
		t.Fatal("expected 2 call edges")
	}
	if countNativeEdges(edges, core.EdgeUsesType) != 1 {
		t.Fatal("expected 1 type-use edge")
	}
}

func TestFirstExistingExecutable(t *testing.T) {
	got := firstExistingExecutable("no-such-tool-xyz", "go")
	if got != "go" {
		t.Fatalf("expected go, got %q", got)
	}
	if firstExistingExecutable("no-such-tool-xyz") != "" {
		t.Fatal("expected empty when nothing found")
	}
}

func TestBytesReader(t *testing.T) {
	r := bytesReader([]byte("hello"))
	if r.Len() != 5 {
		t.Fatal("unexpected reader length")
	}
}

func TestStringTrim(t *testing.T) {
	if got := stringTrim([]byte("  hi  ")); got != "hi" {
		t.Fatalf("got %q", got)
	}
}

func TestJsonMarshalAndUnmarshal(t *testing.T) {
	v := map[string]int{"a": 1}
	data, err := jsonMarshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	if err := unmarshalJSON(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["a"] != 1 {
		t.Fatalf("unexpected %v", got)
	}
}

func TestOsReadFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := osReadFile(f)
	if err != nil || string(got) != "data" {
		t.Fatalf("got %q, err %v", got, err)
	}
}

func TestDecodeJSON(t *testing.T) {
	data, _ := json.Marshal(map[string]string{"k": "v"})
	got, err := decodeJSON[map[string]string](data)
	if err != nil || got["k"] != "v" {
		t.Fatalf("got %v, err %v", got, err)
	}
}

func TestSymbolByFileAndName(t *testing.T) {
	syms := []core.SymbolRecord{
		{ID: "1", FilePath: "auth/login.go", Name: "Login", Language: "go"},
		{ID: "2", FilePath: "auth/login.go", Name: "Check", Language: "go", ParentSymbol: "Auth"},
	}
	m := symbolByFileAndName(syms, map[string]bool{"go": true})
	if _, ok := m["auth/login.go\x00Login"]; !ok {
		t.Fatal("missing Login key")
	}
	if _, ok := m["auth/login.go\x00Auth.Check"]; !ok {
		t.Fatal("missing qualified Auth.Check key")
	}
	// non-matching language filtered out
	m2 := symbolByFileAndName(syms, map[string]bool{"rust": true})
	if len(m2) != 0 {
		t.Fatalf("expected empty for rust: %v", m2)
	}
}

// Same name declared twice in one file (a method and the function nested in
// it): the name map must pick deterministically regardless of input order,
// and the line-aware locator must pick by containing span.
func TestSymbolLocator_SameNameTwice(t *testing.T) {
	method := core.SymbolRecord{ID: "socket.ts::Socket.run@871", FilePath: "socket.ts", Name: "run", ParentSymbol: "Socket", Language: "typescript", Span: core.LineRange{Start: 871, End: 890}}
	nested := core.SymbolRecord{ID: "socket.ts::run@876", FilePath: "socket.ts", Name: "run", Language: "typescript", Span: core.LineRange{Start: 876, End: 887}}
	langs := map[string]bool{"typescript": true}
	for _, order := range [][]core.SymbolRecord{{method, nested}, {nested, method}} {
		m := symbolByFileAndName(order, langs)
		if got := m["socket.ts\x00run"].ID; got != method.ID {
			t.Fatalf("name map order-dependent: got %s", got)
		}
		loc := newSymbolLocator(order, langs)
		if s, ok := loc.at("socket.ts", "run", 876); !ok || s.ID != nested.ID {
			t.Fatalf("line 876 should be the nested run, got %v %v", s.ID, ok)
		}
		if s, ok := loc.at("socket.ts", "run", 871); !ok || s.ID != method.ID {
			t.Fatalf("line 871 should be Socket.run, got %v %v", s.ID, ok)
		}
		if s, ok := loc.at("socket.ts", "run", 0); !ok || s.ID != method.ID {
			t.Fatalf("line 0 falls back to the name map, got %v %v", s.ID, ok)
		}
	}
}

func TestGlobAndFilesWithExt(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "main.go"), []byte(""), 0o644)
	_ = os.WriteFile(filepath.Join(root, "auth.go"), []byte(""), 0o644)
	_ = os.WriteFile(filepath.Join(root, "notes.txt"), []byte(""), 0o644)

	matches := glob(root, "*.go")
	if len(matches) != 2 {
		t.Fatalf("glob: expected 2 .go files, got %v", matches)
	}

	goFiles := filesWithExt(root, ".go")
	if len(goFiles) != 2 {
		t.Fatalf("filesWithExt: expected 2 .go files, got %v", goFiles)
	}
	txtFiles := filesWithExt(root, ".txt")
	if len(txtFiles) != 1 {
		t.Fatalf("filesWithExt: expected 1 .txt file, got %v", txtFiles)
	}
}

func TestFilesUnderDir(t *testing.T) {
	files := []string{"src/auth.cs", "src/login.cs", "test/unit.cs", "README.md"}
	got := filesUnderDir("src", files, ".cs")
	if len(got) != 2 {
		t.Fatalf("expected 2 cs files under src, got %v", got)
	}
	// dot dir means no prefix filter
	all := filesUnderDir(".", files, ".cs")
	if len(all) != 3 {
		t.Fatalf("expected 3 cs files total, got %v", all)
	}
}

func TestResolveAgainst(t *testing.T) {
	if got := resolveAgainst("/base", "include/foo.h"); got != filepath.Join("/base", "include/foo.h") {
		t.Fatalf("got %q", got)
	}
	// absolute path passes through
	abs := "/abs/foo.h"
	if runtime.GOOS == "windows" {
		abs = `C:\abs\foo.h`
	}
	if got := resolveAgainst("/base", abs); got != abs {
		t.Fatalf("got %q", got)
	}
}

func TestAddPSR4(t *testing.T) {
	out := map[string][]string{}
	addPSR4(out, map[string]any{
		"App\\":  "src/",
		"Test\\": []any{"tests/", "extra/"},
	})
	if len(out["App\\"]) != 1 || out["App\\"][0] != "src/" {
		t.Fatalf("unexpected App key: %v", out["App\\"])
	}
	if len(out["Test\\"]) != 2 {
		t.Fatalf("unexpected Test key: %v", out["Test\\"])
	}
}

func TestRustModuleEdgesResolvesModDecl(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "src/main.rs"), []byte("mod auth;\nmod utils;\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "src/auth.rs"), []byte(""), 0o644)
	// utils.rs intentionally absent — edge should not be emitted

	edges := rustModuleEdges(root, []string{"src/main.rs", "src/auth.rs"})
	if len(edges) != 1 {
		t.Fatalf("expected 1 edge for resolved auth, got %d: %v", len(edges), edges)
	}
	if edges[0].Type != core.EdgeImports {
		t.Fatalf("expected EdgeImports, got %v", edges[0].Type)
	}
}

func TestGoExprTypeName(t *testing.T) {
	cases := []struct {
		expr ast.Expr
		want string
	}{
		{&ast.Ident{Name: "User"}, "User"},
		{&ast.StarExpr{X: &ast.Ident{Name: "Repo"}}, "Repo"},
		{&ast.SelectorExpr{Sel: &ast.Ident{Name: "Client"}}, "Client"},
		{&ast.IndexExpr{X: &ast.Ident{Name: "Set"}}, "Set"},
		{&ast.BasicLit{}, ""},
	}
	for _, tc := range cases {
		if got := goExprTypeName(tc.expr); got != tc.want {
			t.Errorf("goExprTypeName(%T) = %q, want %q", tc.expr, got, tc.want)
		}
	}
}

func TestConfigFromEnvAppliesOverrides(t *testing.T) {
	t.Setenv("GROVE_NATIVE", "false")
	t.Setenv("GROVE_NATIVE_LANGUAGES", "go,rust")
	t.Setenv("GROVE_NATIVE_DISABLED_LANGUAGES", "php")
	t.Setenv("GROVE_NATIVE_TIMEOUT", "5s")
	cfg := ConfigFromEnv()
	if cfg.Enabled {
		t.Fatal("expected Enabled=false")
	}
	if !cfg.Languages["go"] || !cfg.Languages["rust"] {
		t.Fatalf("unexpected languages: %v", cfg.Languages)
	}
	if !cfg.DisabledLanguages["php"] {
		t.Fatalf("expected php disabled: %v", cfg.DisabledLanguages)
	}
	if cfg.Timeout != 5*time.Second {
		t.Fatalf("unexpected timeout: %v", cfg.Timeout)
	}

	// test TIMEOUT_MS branch
	t.Setenv("GROVE_NATIVE_TIMEOUT", "")
	t.Setenv("GROVE_NATIVE_TIMEOUT_MS", "2000")
	cfg2 := ConfigFromEnv()
	if cfg2.Timeout != 2000*time.Millisecond {
		t.Fatalf("unexpected timeout from ms: %v", cfg2.Timeout)
	}
}

func TestGoTypeBaseNameCoversTypes(t *testing.T) {
	pkg := types.NewPackage("example", "example")
	named := types.NewNamed(types.NewTypeName(0, pkg, "User", nil), nil, nil)
	if got := goTypeBaseName(named); got != "User" {
		t.Fatalf("Named: got %q", got)
	}
	if got := goTypeBaseName(types.NewPointer(named)); got != "User" {
		t.Fatalf("Pointer: got %q", got)
	}
	if got := goTypeBaseName(types.Typ[types.Int]); got != "" {
		t.Fatalf("basic type: got %q, want empty", got)
	}
}

func TestGoObjectDirsAllBranches(t *testing.T) {
	pkg := types.NewPackage("github.com/example/auth", "auth")
	m := map[string][]string{"github.com/example/auth": {"src/auth"}}

	// pkg == nil: a universe-scope builtin (len, append, ...).
	if got := goObjectDirs("src", nil, m, nil); len(got) != 1 || got[0] != "src" {
		t.Fatalf("nil pkg: got %v", got)
	}
	// pkg found in map
	if got := goObjectDirs("src", pkg, m, nil); len(got) != 1 || got[0] != "src/auth" {
		t.Fatalf("found in map: got %v", got)
	}
	// pkg not found anywhere, and not the package under analysis: external
	// (stdlib/third-party) — unresolved, not a currentDir guess.
	if got := goObjectDirs("src", pkg, map[string][]string{}, nil); got != nil {
		t.Fatalf("external pkg: expected nil, got %v", got)
	}
	// pkg not found in the map, but IS the package under analysis (selfPkg):
	// falls back to currentDir — a synthetic/no-go.mod analysis, or a
	// types.Package path that doesn't match go list's naming for the SAME
	// package under analysis.
	if got := goObjectDirs("src", pkg, map[string][]string{}, pkg); len(got) != 1 || got[0] != "src" {
		t.Fatalf("self pkg not in map: got %v", got)
	}
}

func TestGoContainsTypeQualifiedName(t *testing.T) {
	// The regex branch fires when the type appears only as pkg.TypeName.
	if !goContainsType("func f() { var x auth.User }", "User") {
		t.Fatal("expected qualified auth.User to match")
	}
	if goContainsType("func f() { var x int }", "User") {
		t.Fatal("expected no match for absent type")
	}
}

// ---- Available/Analyze methods that require no external tools ----

func TestCFamilyAvailableChecksCompileCommands(t *testing.T) {
	root := t.TempDir()
	a := cFamilyAnalyzer{}
	if a.Available(context.Background(), root).Available {
		t.Fatal("expected not available without compile_commands.json")
	}
	_ = os.WriteFile(filepath.Join(root, "compile_commands.json"), []byte("[]"), 0o644)
	if !a.Available(context.Background(), root).Available {
		t.Fatal("expected available with compile_commands.json")
	}
}

func TestCFamilyAnalyzeWithLocalFiles(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "include"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "include/auth.h"), []byte("struct Auth {};\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "src/main.c"), []byte(`#include "auth.h"
void login() {}
`), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "src/main.c"), []byte(`#include "auth.h"
void login() {}
`), 0o644)
	cmds := `[{"directory":"` + root + `","file":"` + root + `/src/main.c","arguments":["cc","-I","` + root + `/include","` + root + `/src/main.c"]}]`
	_ = os.WriteFile(filepath.Join(root, "compile_commands.json"), []byte(cmds), 0o644)

	a := cFamilyAnalyzer{}
	result := a.Analyze(context.Background(), Request{
		Root:  root,
		Files: []string{"src/main.c", "include/auth.h"},
	})
	if len(result.Diagnostics) == 0 {
		t.Fatal("expected diagnostics from cfamily analyze")
	}
}

func TestCIncludeDirsParsesMixedFormats(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "include"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "extra"), 0o755)
	commands := []compileCommand{
		{Directory: root, Arguments: []string{"cc", "-I", "include", "-Iextra", "-isystem", "include"}},
		{Directory: root, Command: "cc -I include src/main.c"},
	}
	dirs := cIncludeDirs(root, commands)
	if len(dirs) == 0 {
		t.Fatal("expected some include dirs")
	}
}

func TestCSharpAvailableChecksCsproj(t *testing.T) {
	root := t.TempDir()
	a := csharpAnalyzer{}
	if a.Available(context.Background(), root).Available {
		t.Fatal("expected not available without .csproj")
	}
	_ = os.WriteFile(filepath.Join(root, "App.csproj"), []byte("<Project/>"), 0o644)
	if !a.Available(context.Background(), root).Available {
		t.Fatal("expected available with .csproj")
	}
}

func TestCSharpAnalyzeWithCsproj(t *testing.T) {
	root := t.TempDir()
	csproj := `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup>
    <Compile Include="Auth.cs" />
  </ItemGroup>
</Project>`
	_ = os.WriteFile(filepath.Join(root, "App.csproj"), []byte(csproj), 0o644)
	_ = os.WriteFile(filepath.Join(root, "Auth.cs"), []byte("class Auth {}"), 0o644)

	a := csharpAnalyzer{}
	result := a.Analyze(context.Background(), Request{
		Root:  root,
		Files: []string{"Auth.cs"},
	})
	if len(result.Diagnostics) == 0 {
		t.Fatal("expected diagnostics from csharp analyze")
	}
}

func TestJavaAvailableNeedsJDKOrProjectFiles(t *testing.T) {
	root := t.TempDir()
	a := javaAnalyzer{}
	av := a.Available(context.Background(), root)
	if findJDK() != nil {
		if !av.Available {
			t.Fatalf("a JDK is enough for javac, got: %q", av.Reason)
		}
		return
	}
	if av.Available || !strings.Contains(av.Reason, "no JDK") {
		t.Fatalf("expected unavailable with a no-JDK reason, got: %+v", av)
	}
}

func TestJavaInheritanceAndGenericConstructionParsing(t *testing.T) {
	refs := javaInheritanceRefs("interface Repo<T>\n extends Crud<User, Long>,\n Query<User> {")
	if len(refs) != 2 || refs[0].Name != "Crud" || refs[1].Name != "Query" {
		t.Fatalf("Java interface bases: %#v", refs)
	}
	refs = javaInheritanceRefs("class Item<T extends Base> extends Parent<T> implements Comparable<Item<T>>, java.io.Serializable {")
	if len(refs) != 3 || refs[0].Name != "Parent" || refs[1].Name != "Comparable" || refs[2].Name != "java.io.Serializable" {
		t.Fatalf("Java class ancestry: %#v", refs)
	}
	refs = javaInheritanceRefs("public sealed interface IntBlock extends Block permits IntArrayBlock, IntVectorBlock {")
	if len(refs) != 1 || refs[0].Name != "Block" {
		t.Fatalf("the types a sealed one permits are not its parents: %#v", refs)
	}
	refs = javaInheritanceRefs("abstract sealed class Lazy implements Evaluator permits Lazy.One, Lazy.Two {")
	if len(refs) != 1 || refs[0].Name != "Evaluator" {
		t.Fatalf("the types a sealed class permits are not its parents: %#v", refs)
	}
	refs = javaInheritanceRefs("final class Suggest implements Iterable<Part<? extends Entry<? extends Option>>>, Writeable {")
	if len(refs) != 2 || refs[0].Name != "Iterable" || refs[1].Name != "Writeable" {
		t.Fatalf("a bound in type arguments is not a parent: %#v", refs)
	}
	refs = javaInheritanceRefs("record Batch<T extends L>(List<? extends Task<T>> tasks) implements Work {")
	if len(refs) != 1 || refs[0].Name != "Work" {
		t.Fatalf("a bound in a record's parts is not a parent: %#v", refs)
	}
	var got []string
	for _, n := range javaNames("new ArrayList<>(); new HashMap<String, List<Integer>>(); of(1);") {
		if n.made {
			got = append(got, strings.Join(n.parts, "."))
		}
	}
	if !reflect.DeepEqual(got, []string{"ArrayList", "HashMap"}) {
		t.Fatalf("Java generic constructions: %v", got)
	}
}

func TestCSharpModernInheritanceAndGenericConstructionParsing(t *testing.T) {
	refs := csharpInheritanceRefs("class Repository<T> : Base<T>, Contract where T : class", core.KindClass)
	if len(refs) != 2 || refs[0].Name != "Base" || refs[1].Name != "Contract" {
		t.Fatalf("C# constrained bases: %#v", refs)
	}
	refs = csharpInheritanceRefs("record Person(string Name) : Entity(Name), IPerson", core.KindClass)
	if len(refs) != 2 || refs[0].Name != "Entity" || refs[1].Name != "IPerson" {
		t.Fatalf("C# primary-constructor bases: %#v", refs)
	}
	refs = csharpInheritanceRefs("public record Plain(string Name) : IPerson;", core.KindClass)
	if len(refs) != 1 || refs[0].Name != "IPerson" {
		t.Fatalf("C# semicolon record bases: %#v", refs)
	}
	got := csharpConstructedTypes("new Repository<User>(); new Dictionary<string, List<User>>();")
	if !reflect.DeepEqual(got, []string{"Repository", "Dictionary"}) {
		t.Fatalf("C# generic constructions: %v", got)
	}
	symbols := []core.SymbolRecord{
		{ID: "ItemBase", FilePath: "types.cs", Language: "csharp", Kind: core.KindClass, Name: "ItemBase"},
		{ID: "Contract", FilePath: "types.cs", Language: "csharp", Kind: core.KindInterface, Name: "Contract"},
		{ID: "Child", FilePath: "types.cs", Language: "csharp", Kind: core.KindClass, Name: "Child", Signature: "class Child : ItemBase, Contract"},
	}
	edges := csharpSemanticEdges(symbols)
	assertNativeEdge(t, edges, "Child", "ItemBase", core.EdgeExtends)
	assertNativeEdge(t, edges, "Child", "Contract", core.EdgeImplements)
}

func TestJavaAnalyzeNoExternalTool(t *testing.T) {
	a := javaAnalyzer{}
	result := a.Analyze(context.Background(), Request{
		Root:    t.TempDir(),
		Symbols: []core.SymbolRecord{{ID: "1", Name: "Login", Language: "java", FilePath: "Auth.java", Kind: core.KindMethod, ParentSymbol: "Auth"}},
		Files:   []string{"Auth.java"},
	})
	if len(result.Diagnostics) == 0 {
		t.Fatal("expected diagnostics from java analyze")
	}
}

func TestRustAvailableNeedsCargoToml(t *testing.T) {
	root := t.TempDir()
	a := rustAnalyzer{}
	av := a.Available(context.Background(), root)
	if av.Available {
		t.Fatalf("expected not available without Cargo.toml, got: %q", av.Reason)
	}
}

func TestJsTSAvailableNeedsProjectConfig(t *testing.T) {
	root := t.TempDir()
	a := jsTSAnalyzer{}
	av := a.Available(context.Background(), root)
	if av.Available {
		t.Fatalf("expected not available without package.json/tsconfig.json, got: %q", av.Reason)
	}
}

func linkTypeScriptForTest(t *testing.T, root string) {
	t.Helper()
	probeScript := `const path = require('path');
const roots = [process.env.GROVE_TEST_TYPESCRIPT_ROOT, process.cwd()].filter(Boolean);
for (const candidate of roots) {
  try { console.log(require.resolve('typescript', {paths: [candidate]})); process.exit(0); } catch (_) {}
}
process.exit(1);`
	probe := exec.Command("node", "-e", probeScript)
	probe.Env = os.Environ()
	if pkg := os.Getenv("GROVE_TEST_TYPESCRIPT"); pkg != "" && os.Getenv("GROVE_TEST_TYPESCRIPT_ROOT") == "" {
		// CI exports the package dir (…/node_modules/typescript); resolve
		// from the project that holds it.
		probe.Env = append(probe.Env, "GROVE_TEST_TYPESCRIPT_ROOT="+filepath.Dir(filepath.Dir(pkg)))
	}
	resolved, err := probe.Output()
	if err != nil {
		if os.Getenv("GROVE_TEST_REQUIRE_TS") == "1" {
			t.Fatal("GROVE_TEST_REQUIRE_TS=1 but typescript is not available to node")
		}
		t.Skip("typescript module is not available to node; set GROVE_TEST_TYPESCRIPT_ROOT to a project that installs it")
	}
	typescriptDir := filepath.Dir(filepath.Dir(strings.TrimSpace(string(resolved))))
	nodeModules := filepath.Join(root, "node_modules")
	if err := os.MkdirAll(nodeModules, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(typescriptDir, filepath.Join(nodeModules, "typescript")); err != nil {
		t.Skipf("cannot link temporary TypeScript toolchain: %v", err)
	}
	// The analyzer requires a project marker before attempting to resolve the
	// repository-local TypeScript installation.
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestJsTSAnalyzeCommonJSAndDynamicImports(t *testing.T) {
	root := t.TempDir()
	linkTypeScriptForTest(t, root)
	for name, content := range map[string]string{
		"tsconfig.json": `{"compilerOptions":{"module":"commonjs"},"files":["main.ts","common.ts","dynamic.ts","overload.ts","arrow.ts"]}`,
		"main.ts":       `const common = require('./common'); async function load() { return import('./dynamic'); }`,
		"common.ts":     `export const value = 1;`,
		"dynamic.ts":    `export const value = 2;`,
		"overload.ts":   "export function pick(x: string): string;\nexport function pick(x: number): number;\nexport function pick(x: unknown) { return x; }\nexport function call() { return pick('x'); }\n",
		"arrow.ts":      "function helper() {}\nclass Widget {\n  field = () => helper();\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	result := (jsTSAnalyzer{}).Analyze(context.Background(), Request{
		Root: root, Files: []string{"main.ts", "common.ts", "dynamic.ts", "overload.ts", "arrow.ts"},
		Symbols: []core.SymbolRecord{
			{ID: "pick-decl-1", FilePath: "overload.ts", Language: "typescript", Kind: core.KindFunction, Name: "pick", Span: core.LineRange{Start: 1, End: 1}},
			{ID: "pick-decl-2", FilePath: "overload.ts", Language: "typescript", Kind: core.KindFunction, Name: "pick", Span: core.LineRange{Start: 2, End: 2}},
			{ID: "pick-implementation", FilePath: "overload.ts", Language: "typescript", Kind: core.KindFunction, Name: "pick", Span: core.LineRange{Start: 3, End: 3}},
			{ID: "call", FilePath: "overload.ts", Language: "typescript", Kind: core.KindFunction, Name: "call", Span: core.LineRange{Start: 4, End: 4}},
			{ID: "helper", FilePath: "arrow.ts", Language: "typescript", Kind: core.KindFunction, Name: "helper", Span: core.LineRange{Start: 1, End: 1}},
			{ID: "widget", FilePath: "arrow.ts", Language: "typescript", Kind: core.KindClass, Name: "Widget", Span: core.LineRange{Start: 2, End: 4}},
			{ID: "field", FilePath: "arrow.ts", Language: "typescript", Kind: core.KindField, Name: "field", ParentSymbol: "Widget", Span: core.LineRange{Start: 3, End: 3}},
		},
	})
	want := map[string]bool{"common.ts": false, "dynamic.ts": false}
	for _, edge := range result.Edges {
		if edge.From == "file:main.ts" && edge.Type == core.EdgeImports {
			want[strings.TrimPrefix(edge.To, "file:")] = true
		}
	}
	for target, found := range want {
		if !found {
			t.Fatalf("missing main.ts import edge to %s: edges=%#v diagnostics=%v", target, result.Edges, result.Diagnostics)
		}
	}
	assertNativeEdge(t, result.Edges, "call", "pick-implementation", core.EdgeCalls)
	assertNativeEdge(t, result.Edges, "field", "helper", core.EdgeCalls)
	for _, edge := range result.Edges {
		if edge.From == "widget" && edge.To == "helper" && edge.Type == core.EdgeCalls {
			t.Fatalf("arrow-field call was attributed to class: %#v", edge)
		}
	}
}

func TestJsTSSolutionReferencesLoadEveryProject(t *testing.T) {
	root := t.TempDir()
	linkTypeScriptForTest(t, root)
	for name, content := range map[string]string{
		"tsconfig.json":      `{"files":[],"references":[{"path":"./tsconfig.app.json"},{"path":"./tsconfig.node.json"}]}`,
		"tsconfig.app.json":  `{"compilerOptions":{"composite":true,"strict":true},"files":["app.ts"]}`,
		"tsconfig.node.json": `{"compilerOptions":{"composite":true,"strict":false},"files":["node.ts"]}`,
		"app.ts":             "function appHelper() {}\nclass App {\n  onClose() {}\n  run() { const onClose = () => appHelper(); onClose(); }\n}\n",
		"node.ts":            "function nodeHelper() {}\nexport function nodeRun() { nodeHelper(); }\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	result := (jsTSAnalyzer{}).Analyze(context.Background(), Request{
		Root:  root,
		Files: []string{"app.ts", "node.ts"},
		Symbols: []core.SymbolRecord{
			{ID: "app-helper", FilePath: "app.ts", Language: "typescript", Kind: core.KindFunction, Name: "appHelper", Span: core.LineRange{Start: 1, End: 1}},
			{ID: "app-class", FilePath: "app.ts", Language: "typescript", Kind: core.KindClass, Name: "App", Span: core.LineRange{Start: 2, End: 5}},
			{ID: "app-close", FilePath: "app.ts", Language: "typescript", Kind: core.KindMethod, Name: "onClose", ParentSymbol: "App", Span: core.LineRange{Start: 3, End: 3}},
			{ID: "app-run", FilePath: "app.ts", Language: "typescript", Kind: core.KindMethod, Name: "run", ParentSymbol: "App", Span: core.LineRange{Start: 4, End: 4}},
			{ID: "node-helper", FilePath: "node.ts", Language: "typescript", Kind: core.KindFunction, Name: "nodeHelper", Span: core.LineRange{Start: 1, End: 1}},
			{ID: "node-run", FilePath: "node.ts", Language: "typescript", Kind: core.KindFunction, Name: "nodeRun", Span: core.LineRange{Start: 2, End: 2}},
		},
	})
	assertNativeEdge(t, result.Edges, "app-run", "app-helper", core.EdgeCalls)
	assertNativeEdge(t, result.Edges, "node-run", "node-helper", core.EdgeCalls)
	for _, edge := range result.Edges {
		if edge.From == "app-run" && edge.To == "app-close" && edge.Type == core.EdgeCalls {
			t.Fatalf("local closure call fell back to an unrelated same-name method: %#v", edge)
		}
		if edge.From == "app-close" && edge.To == "app-helper" && edge.Type == core.EdgeCalls {
			t.Fatalf("local closure body was attributed to an unrelated same-name method: %#v", edge)
		}
	}
	wantDiagnostic := "typescript projects loaded 3 config(s), including 1 solution config(s), and 2 indexed file(s)"
	if !slices.ContainsFunc(result.Diagnostics, func(d string) bool { return strings.HasPrefix(d, wantDiagnostic) }) {
		t.Fatalf("missing project-reference diagnostic %q: %v", wantDiagnostic, result.Diagnostics)
	}
}

func TestJsTSFindsNestedProjectWithoutRootConfig(t *testing.T) {
	root := t.TempDir()
	linkTypeScriptForTest(t, root)
	projectDir := filepath.Join(root, "packages", "api")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "tsconfig.json"), []byte(`{"compilerOptions":{"strict":true},"files":["service.ts"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "service.ts"), []byte("function helper() {}\nexport function serve() { helper(); }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result := (jsTSAnalyzer{}).Analyze(context.Background(), Request{
		Root:  root,
		Files: []string{"packages/api/service.ts"},
		Symbols: []core.SymbolRecord{
			{ID: "helper", FilePath: "packages/api/service.ts", Language: "typescript", Kind: core.KindFunction, Name: "helper", Span: core.LineRange{Start: 1, End: 1}},
			{ID: "serve", FilePath: "packages/api/service.ts", Language: "typescript", Kind: core.KindFunction, Name: "serve", Span: core.LineRange{Start: 2, End: 2}},
		},
	})
	assertNativeEdge(t, result.Edges, "serve", "helper", core.EdgeCalls)
	wantDiagnostic := "typescript projects loaded 1 config(s), including 0 solution config(s), and 1 indexed file(s)"
	if !slices.ContainsFunc(result.Diagnostics, func(d string) bool { return strings.HasPrefix(d, wantDiagnostic) }) {
		t.Fatalf("missing nested-project diagnostic %q: %v", wantDiagnostic, result.Diagnostics)
	}
}

func TestPHPAvailableChecksComposerJSON(t *testing.T) {
	root := t.TempDir()
	a := phpAnalyzer{}
	if a.Available(context.Background(), root).Available {
		t.Fatal("expected not available without composer.json")
	}
	_ = os.WriteFile(filepath.Join(root, "composer.json"), []byte("{}"), 0o644)
	if !a.Available(context.Background(), root).Available {
		t.Fatal("expected available with composer.json")
	}
}

func TestPHPAnalyzeReadsComposerJSON(t *testing.T) {
	root := t.TempDir()
	composer := `{"autoload":{"psr-4":{"App\\":"src/"}}}`
	_ = os.WriteFile(filepath.Join(root, "composer.json"), []byte(composer), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "src/Auth.php"), []byte("<?php\nuse App\\User;\nclass Auth {}"), 0o644)

	a := phpAnalyzer{}
	result := a.Analyze(context.Background(), Request{
		Root:  root,
		Files: []string{"src/Auth.php"},
	})
	if len(result.Diagnostics) == 0 {
		t.Fatal("expected diagnostics from php analyze")
	}
}

func TestPythonAvailableWithProjectFile(t *testing.T) {
	root := t.TempDir()
	a := pythonAnalyzer{}
	_ = os.WriteFile(filepath.Join(root, "requirements.txt"), []byte(""), 0o644)
	// Covers anyFile() passing + firstExistingExecutable check
	a.Available(context.Background(), root) // result depends on environment
}

func TestPythonAnalyzeWithRealInterpreter(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "requirements.txt"), []byte(""), 0o644)
	_ = os.WriteFile(filepath.Join(root, "auth.py"), []byte(`
class User:
    pass

class Auth:
    def login(self, user: User) -> bool:
        return True
`), 0o644)

	a := pythonAnalyzer{}
	result := a.Analyze(context.Background(), Request{
		Root:  root,
		Files: []string{"auth.py"},
	})
	if len(result.Diagnostics) != 3 {
		t.Fatalf("expected 3 diagnostics, got %d: %v", len(result.Diagnostics), result.Diagnostics)
	}
}

func TestPythonUnionAndSubscriptAnnotationsProduceTypeEdges(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "requirements.txt"), []byte(""), 0o644)
	// PEP 604 unions and parameterized generics are the ordinary way modern
	// Python spells an optional/contained type. Before type_names() walked
	// BinOp and Subscript slices, every one of these annotations resolved to
	// nothing (union) or to the container name (generic), so a widely used
	// type reported only its own declaration under change-impact.
	_ = os.WriteFile(filepath.Join(root, "conn.py"), []byte(`
import typing

class ProxyConfig(typing.NamedTuple):
    host: str

def takes_union(cfg: ProxyConfig | None = None) -> None:
    print(cfg)

def takes_generic(cfgs: list[ProxyConfig]) -> None:
    print(cfgs)

def takes_forward_ref(cfg: "ProxyConfig") -> None:
    print(cfg)
`), 0o644)

	symbols := []core.SymbolRecord{
		{ID: "conn.py::ProxyConfig@1", FilePath: "conn.py", Language: "python", Kind: core.KindClass, Name: "ProxyConfig"},
		{ID: "conn.py::takes_union@1", FilePath: "conn.py", Language: "python", Kind: core.KindFunction, Name: "takes_union"},
		{ID: "conn.py::takes_generic@1", FilePath: "conn.py", Language: "python", Kind: core.KindFunction, Name: "takes_generic"},
		{ID: "conn.py::takes_forward_ref@1", FilePath: "conn.py", Language: "python", Kind: core.KindFunction, Name: "takes_forward_ref"},
	}
	a := pythonAnalyzer{}
	result := a.Analyze(context.Background(), Request{
		Root:    root,
		Files:   []string{"conn.py"},
		Symbols: symbols,
	})
	for _, from := range []string{"conn.py::takes_union@1", "conn.py::takes_generic@1", "conn.py::takes_forward_ref@1"} {
		assertNativeEdge(t, result.Edges, from, "conn.py::ProxyConfig@1", core.EdgeUsesType)
	}
}

func TestPythonImportedUnionAnnotationProducesCrossFileTypeEdge(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "requirements.txt"), []byte(""), 0o644)
	_ = os.WriteFile(filepath.Join(root, "types.py"), []byte(`
class ProxyConfig:
    pass
`), 0o644)
	_ = os.WriteFile(filepath.Join(root, "consumer.py"), []byte(`
from types import ProxyConfig as Config

def connect(config: Config | None = None) -> None:
    print(config)
`), 0o644)

	symbols := []core.SymbolRecord{
		{ID: "types.py::ProxyConfig@1", FilePath: "types.py", Language: "python", Kind: core.KindClass, Name: "ProxyConfig", Span: core.LineRange{Start: 2, End: 3}},
		{ID: "consumer.py::connect@1", FilePath: "consumer.py", Language: "python", Kind: core.KindFunction, Name: "connect", Span: core.LineRange{Start: 4, End: 5}},
	}
	a := pythonAnalyzer{}
	result := a.Analyze(context.Background(), Request{
		Root: root, Files: []string{"types.py", "consumer.py"}, Symbols: symbols,
	})
	assertNativeEdge(t, result.Edges, "consumer.py::connect@1", "types.py::ProxyConfig@1", core.EdgeUsesType)
}

func TestPythonRelativeAndModuleAliasImportsResolveLocally(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"requirements.txt": "",
		"pkg/__init__.py":  "",
		"pkg/thing.py":     "class Thing: pass\n",
		"pkg/other.py":     "class Other: pass\n",
		"pkg/consumer.py": "from . import thing\nimport pkg.other as other\n" +
			"def use_thing(value: thing.Thing): pass\n" +
			"def use_other(value: other.Other): pass\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	symbols := []core.SymbolRecord{
		{ID: "thing", FilePath: "pkg/thing.py", Language: "python", Kind: core.KindClass, Name: "Thing", Span: core.LineRange{Start: 1, End: 1}},
		{ID: "other", FilePath: "pkg/other.py", Language: "python", Kind: core.KindClass, Name: "Other", Span: core.LineRange{Start: 1, End: 1}},
		{ID: "use_thing", FilePath: "pkg/consumer.py", Language: "python", Kind: core.KindFunction, Name: "use_thing", Span: core.LineRange{Start: 3, End: 3}},
		{ID: "use_other", FilePath: "pkg/consumer.py", Language: "python", Kind: core.KindFunction, Name: "use_other", Span: core.LineRange{Start: 4, End: 4}},
	}
	result := (pythonAnalyzer{}).Analyze(context.Background(), Request{
		Root: root, Files: []string{"pkg/__init__.py", "pkg/thing.py", "pkg/other.py", "pkg/consumer.py"}, Symbols: symbols,
	})
	assertNativeEdge(t, result.Edges, "file:pkg/consumer.py", "file:pkg/thing.py", core.EdgeImports)
	assertNativeEdge(t, result.Edges, "file:pkg/consumer.py", "file:pkg/other.py", core.EdgeImports)
	assertNativeEdge(t, result.Edges, "use_thing", "thing", core.EdgeUsesType)
	assertNativeEdge(t, result.Edges, "use_other", "other", core.EdgeUsesType)
}

func TestPythonQuotedQualifiedAnnotationKeepsModuleBinding(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"requirements.txt": "",
		"lib/conf.py":      "class Conf: pass\n",
		"app/shadow.py":    "import lib.conf as pc\nclass Conf: pass\ndef takes(value: \"pc.Conf\"): pass\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	syms := []core.SymbolRecord{
		{ID: "lib-conf", FilePath: "lib/conf.py", Language: "python", Kind: core.KindClass, Name: "Conf", Span: core.LineRange{Start: 1, End: 1}},
		{ID: "local-conf", FilePath: "app/shadow.py", Language: "python", Kind: core.KindClass, Name: "Conf", Span: core.LineRange{Start: 2, End: 2}},
		{ID: "takes", FilePath: "app/shadow.py", Language: "python", Kind: core.KindFunction, Name: "takes", Span: core.LineRange{Start: 3, End: 3}},
	}
	result := (pythonAnalyzer{}).Analyze(context.Background(), Request{
		Root: root, Files: []string{"lib/conf.py", "app/shadow.py"}, Symbols: syms,
	})
	assertNativeEdge(t, result.Edges, "takes", "lib-conf", core.EdgeUsesType)
	for _, edge := range result.Edges {
		if edge.From == "takes" && edge.To == "local-conf" && edge.Type == core.EdgeUsesType {
			t.Fatalf("quoted pc.Conf bound to local homonym: %#v", edge)
		}
	}
}

func TestPythonSiblingDottedImportsDoNotCollide(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"requirements.txt": "",
		"lib/engine.py":    "class Engine: pass\n",
		"lib/conf.py":      "class Conf: pass\n",
		"consumer.py":      "import lib.engine\nimport lib.conf\ndef use(a: lib.engine.Engine, b: lib.conf.Conf): pass\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	syms := []core.SymbolRecord{
		{ID: "engine", FilePath: "lib/engine.py", Language: "python", Kind: core.KindClass, Name: "Engine", Span: core.LineRange{Start: 1, End: 1}},
		{ID: "conf", FilePath: "lib/conf.py", Language: "python", Kind: core.KindClass, Name: "Conf", Span: core.LineRange{Start: 1, End: 1}},
		{ID: "use", FilePath: "consumer.py", Language: "python", Kind: core.KindFunction, Name: "use", Span: core.LineRange{Start: 3, End: 3}},
	}
	result := (pythonAnalyzer{}).Analyze(context.Background(), Request{
		Root: root, Files: []string{"lib/engine.py", "lib/conf.py", "consumer.py"}, Symbols: syms,
	})
	assertNativeEdge(t, result.Edges, "use", "engine", core.EdgeUsesType)
	assertNativeEdge(t, result.Edges, "use", "conf", core.EdgeUsesType)
}

func TestFilesByLanguageIncludesSymbolLessFiles(t *testing.T) {
	got := filesByLanguage([]core.SymbolRecord{
		{FilePath: "src/driver.ts", Language: "typescript"},
	}, []string{"src/driver.ts", "src/index.ts", "src/plain.js"})
	if !reflect.DeepEqual(got["typescript"], []string{"src/driver.ts", "src/index.ts"}) {
		t.Fatalf("typescript files = %v", got["typescript"])
	}
	if !reflect.DeepEqual(got["javascript"], []string{"src/plain.js"}) {
		t.Fatalf("javascript files = %v", got["javascript"])
	}
}

func TestPythonRelativeImportFallsBackToPackageInitType(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"requirements.txt":    "",
		"pkg/__init__.py":     "class Marker: pass\n",
		"pkg/sub/__init__.py": "",
		"pkg/sub/consumer.py": "from .. import Marker\ndef use(value: Marker): pass\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	symbols := []core.SymbolRecord{
		{ID: "marker", FilePath: "pkg/__init__.py", Language: "python", Kind: core.KindClass, Name: "Marker", Span: core.LineRange{Start: 1, End: 1}},
		{ID: "use", FilePath: "pkg/sub/consumer.py", Language: "python", Kind: core.KindFunction, Name: "use", Span: core.LineRange{Start: 2, End: 2}},
	}
	files := []string{"pkg/__init__.py", "pkg/sub/__init__.py", "pkg/sub/consumer.py"}
	result := (pythonAnalyzer{}).Analyze(context.Background(), Request{Root: root, Files: files, Symbols: symbols})
	assertNativeEdge(t, result.Edges, "file:pkg/sub/consumer.py", "file:pkg/__init__.py", core.EdgeImports)
	assertNativeEdge(t, result.Edges, "use", "marker", core.EdgeUsesType)
}

func TestPythonExternalImportedAnnotationDoesNotBindUnrelatedLocalType(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "requirements.txt"), []byte(""), 0o644)
	_ = os.WriteFile(filepath.Join(root, "models.py"), []byte("class User: pass\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "consumer.py"), []byte(`
from third_party import User

def load(user: User | None = None) -> None:
    print(user)
`), 0o644)

	symbols := []core.SymbolRecord{
		{ID: "models.py::User@1", FilePath: "models.py", Language: "python", Kind: core.KindClass, Name: "User", Span: core.LineRange{Start: 1, End: 1}},
		{ID: "consumer.py::load@1", FilePath: "consumer.py", Language: "python", Kind: core.KindFunction, Name: "load", Span: core.LineRange{Start: 4, End: 5}},
	}
	result := (pythonAnalyzer{}).Analyze(context.Background(), Request{
		Root: root, Files: []string{"models.py", "consumer.py"}, Symbols: symbols,
	})
	for _, edge := range result.Edges {
		if edge.From == "consumer.py::load@1" && edge.To == "models.py::User@1" && edge.Type == core.EdgeUsesType {
			t.Fatalf("external User import bound to unrelated local User: %#v", edge)
		}
	}
}

func TestPythonTypeEdgesResolveSameNamedMethodsBySpan(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("python3/python not available")
	}
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "requirements.txt"), []byte(""), 0o644)
	// Two __init__ in one file: only the SECOND references Rule. Keying
	// edges by (file, name) attributed it to the first (werkzeug
	// routing/rules.py has six __init__; the real RuleTemplate site was
	// reported as Subdomain, 82 lines away).
	_ = os.WriteFile(filepath.Join(root, "rules.py"), []byte(`
import typing as t

class Rule:
    pass

class Subdomain:
    def __init__(self, subdomain: str) -> None:
        self.subdomain = subdomain

class RuleTemplate:
    def __init__(self, rules: t.Iterable[Rule]) -> None:
        self.rules = rules
`), 0o644)

	symbols := []core.SymbolRecord{
		{ID: "rules.py::Rule@1", FilePath: "rules.py", Language: "python", Kind: core.KindClass, Name: "Rule", Span: core.LineRange{Start: 4, End: 5}},
		{ID: "rules.py::Subdomain.__init__@1", FilePath: "rules.py", Language: "python", Kind: core.KindMethod, Name: "__init__", ParentSymbol: "Subdomain", Span: core.LineRange{Start: 8, End: 9}},
		{ID: "rules.py::RuleTemplate.__init__@1", FilePath: "rules.py", Language: "python", Kind: core.KindMethod, Name: "__init__", ParentSymbol: "RuleTemplate", Span: core.LineRange{Start: 12, End: 13}},
	}
	a := pythonAnalyzer{}
	result := a.Analyze(context.Background(), Request{Root: root, Files: []string{"rules.py"}, Symbols: symbols})
	assertNativeEdge(t, result.Edges, "rules.py::RuleTemplate.__init__@1", "rules.py::Rule@1", core.EdgeUsesType)
	for _, edge := range result.Edges {
		if edge.From == "rules.py::Subdomain.__init__@1" && edge.To == "rules.py::Rule@1" {
			t.Fatalf("Rule attributed to Subdomain.__init__, which never mentions it: %#v", edge)
		}
	}
}

func TestRustAvailableWithCargoToml(t *testing.T) {
	root := t.TempDir()
	a := rustAnalyzer{}
	_ = os.WriteFile(filepath.Join(root, "Cargo.toml"), []byte("[package]\nname = \"test\"\n"), 0o644)
	// Covers anyFile() passing + commandExists("cargo") check
	a.Available(context.Background(), root) // result depends on environment
}

func TestJavaAvailableWithProjectFiles(t *testing.T) {
	root := t.TempDir()
	a := javaAnalyzer{}
	_ = os.WriteFile(filepath.Join(root, "pom.xml"), []byte("<project/>"), 0o644)
	// Covers anyFile() passing + firstExistingExecutable check
	a.Available(context.Background(), root) // result depends on environment
}

func TestAnalyzeReportsSkippedPriorityAnalyzers(t *testing.T) {
	root := t.TempDir()
	symbols := []core.SymbolRecord{{
		ID: "main.py::main@1", FilePath: "main.py",
		Language: "python", Kind: core.KindFunction, Name: "main",
	}}

	result := Analyze(context.Background(), root, symbols)
	if len(result.Diagnostics) == 0 {
		t.Fatal("expected skipped analyzer diagnostic")
	}
}

func TestAnalyzeWithConfigDisabled(t *testing.T) {
	root := t.TempDir()
	result := AnalyzeWithConfig(context.Background(), root, []core.SymbolRecord{{
		ID: "main.go::main@1", FilePath: "main.go",
		Language: "go", Kind: core.KindFunction, Name: "main",
	}}, Config{Enabled: false})
	if len(result.Edges) != 0 {
		t.Fatalf("got %d edges, want 0", len(result.Edges))
	}
	if len(result.Diagnostics) != 1 || result.Diagnostics[0] != "native analyzers disabled" {
		t.Fatalf("unexpected diagnostics: %#v", result.Diagnostics)
	}
}

func TestAnalyzerEnabledLanguageAllowDeny(t *testing.T) {
	if !analyzerEnabled(rustAnalyzer{}, Config{Enabled: true, Languages: map[string]bool{"rust": true}}) {
		t.Fatal("rust analyzer should be enabled by language allow-list")
	}
	if analyzerEnabled(rustAnalyzer{}, Config{Enabled: true, Languages: map[string]bool{"java": true}}) {
		t.Fatal("rust analyzer should be disabled by allow-list")
	}
	if analyzerEnabled(rustAnalyzer{}, Config{Enabled: true, DisabledLanguages: map[string]bool{"rust": true}}) {
		t.Fatal("rust analyzer should be disabled by deny-list")
	}
}

func TestGoAnalyzerAvailabilityRequiresGoProject(t *testing.T) {
	root := t.TempDir()
	avail := goAnalyzer{}.Available(context.Background(), root)
	if avail.Available {
		t.Fatal("go analyzer should be unavailable without go.mod/go.work")
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	avail = goAnalyzer{}.Available(context.Background(), root)
	if commandExists("go") && !avail.Available {
		t.Fatalf("go analyzer should be available when go exists: %#v", avail)
	}
}

func TestGoSemanticEdgesResolveCallsAndTypeUses(t *testing.T) {
	root := t.TempDir()
	src := `package main

type User struct{}

func Helper(u User) {}

func Map[T any](u T) T { return u }

func Caller() {
	var u User
	Helper(u)
	Map[User](u)
}
`
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	symbols := []core.SymbolRecord{
		{ID: "main.go::User@1", FilePath: "main.go", Language: "go", Kind: core.KindStruct, Name: "User", QualifiedName: "User"},
		{ID: "main.go::Helper@1", FilePath: "main.go", Language: "go", Kind: core.KindFunction, Name: "Helper", QualifiedName: "Helper"},
		{ID: "main.go::Map@1", FilePath: "main.go", Language: "go", Kind: core.KindFunction, Name: "Map", QualifiedName: "Map"},
		{ID: "main.go::Caller@1", FilePath: "main.go", Language: "go", Kind: core.KindFunction, Name: "Caller", QualifiedName: "Caller"},
	}
	edges, _, diagnostics, _ := goSemanticEdges(context.Background(), root, []string{"main.go"}, symbols, nil, goDeps{})
	if len(diagnostics) == 0 {
		t.Fatal("expected diagnostics")
	}
	var foundCall, foundGenericCall, foundType bool
	for _, edge := range edges {
		if edge.From == "main.go::Caller@1" && edge.To == "main.go::Helper@1" && edge.Type == core.EdgeCalls && edge.Source == core.EvidenceSourceNative {
			foundCall = true
		}
		if edge.From == "main.go::Caller@1" && edge.To == "main.go::Map@1" && edge.Type == core.EdgeCalls && edge.Source == core.EvidenceSourceNative {
			foundGenericCall = true
		}
		if edge.From == "main.go::Caller@1" && edge.To == "main.go::User@1" && edge.Type == core.EdgeUsesType && edge.Source == core.EvidenceSourceNative {
			foundType = true
		}
	}
	if !foundCall {
		t.Fatalf("expected native call edge, got %#v", edges)
	}
	if !foundGenericCall {
		t.Fatalf("expected native generic call edge, got %#v", edges)
	}
	if !foundType {
		t.Fatalf("expected native type-use edge, got %#v", edges)
	}
}

func TestGoCallSiteEdgesResolveImportedCalls(t *testing.T) {
	caller := core.SymbolRecord{
		ID: "main.go::main@1", FilePath: "main.go",
		Language: "go", Kind: core.KindFunction, Name: "main",
		Imports:   []string{"example.com/app/auth"},
		CallSites: []core.CallSite{{Callee: "auth.Login", Line: 4}},
		RawText:   "func main() { var u auth.User; auth.Login(u) }",
	}
	callee := core.SymbolRecord{
		ID: "auth/auth.go::Login@1", FilePath: "auth/auth.go",
		Language: "go", Kind: core.KindFunction, Name: "Login",
	}
	user := core.SymbolRecord{
		ID: "auth/auth.go::User@1", FilePath: "auth/auth.go",
		Language: "go", Kind: core.KindStruct, Name: "User",
	}
	pkgDirs := map[string][]string{"example.com/app/auth": {"auth"}}
	edges := goCallSiteEdges([]core.SymbolRecord{caller, callee, user}, []core.SymbolRecord{caller, callee, user}, pkgDirs, nil)
	assertNativeEdge(t, edges, caller.ID, callee.ID, core.EdgeCalls)
	typeEdges := goTypeUseEdges(context.Background(), []core.SymbolRecord{caller, callee, user}, []core.SymbolRecord{caller, callee, user}, pkgDirs, nil)
	assertNativeEdge(t, typeEdges, caller.ID, user.ID, core.EdgeUsesType)
}

func TestGoCallSiteEdgesPreferExactImportedPackage(t *testing.T) {
	caller := core.SymbolRecord{
		ID: "main.go::main@1", FilePath: "main.go",
		Language: "go", Kind: core.KindFunction, Name: "main",
		Imports:   []string{"example.com/app/auth", "example.com/app/other"},
		CallSites: []core.CallSite{{Callee: "auth.Login", Line: 4}},
	}
	authLogin := core.SymbolRecord{
		ID: "auth/auth.go::Login@1", FilePath: "auth/auth.go",
		Language: "go", Kind: core.KindFunction, Name: "Login",
	}
	otherLogin := core.SymbolRecord{
		ID: "other/auth.go::Login@1", FilePath: "other/auth.go",
		Language: "go", Kind: core.KindFunction, Name: "Login",
	}
	pkgDirs := map[string][]string{
		"example.com/app/auth":  {"auth"},
		"example.com/app/other": {"other"},
	}
	edges := goCallSiteEdges([]core.SymbolRecord{caller, authLogin, otherLogin}, []core.SymbolRecord{caller, authLogin, otherLogin}, pkgDirs, nil)
	if len(edges) != 1 {
		t.Fatalf("expected one edge, got %#v", edges)
	}
	assertNativeEdge(t, edges, caller.ID, authLogin.ID, core.EdgeCalls)
}

func TestGoCallSiteEdgesHonorImportAliasMetadata(t *testing.T) {
	caller := core.SymbolRecord{
		ID: "main.go::main@1", FilePath: "main.go", Language: "go", Kind: core.KindFunction, Name: "main",
		Imports:   []string{"example.com/app/auth", core.GoImportAlias("myauth", "example.com/app/auth")},
		CallSites: []core.CallSite{{Callee: "myauth.Login", Line: 4}},
		RawText:   "func main() { var u User; myauth.Login(u) }",
	}
	login := core.SymbolRecord{ID: "auth/login.go::Login@1", FilePath: "auth/login.go", Language: "go", Kind: core.KindFunction, Name: "Login"}
	user := core.SymbolRecord{ID: "auth/user.go::User@1", FilePath: "auth/user.go", Language: "go", Kind: core.KindStruct, Name: "User"}
	all := []core.SymbolRecord{caller, login, user}
	pkgDirs := map[string][]string{"example.com/app/auth": {"auth"}}
	assertNativeEdge(t, goCallSiteEdges([]core.SymbolRecord{caller}, all, pkgDirs, nil), caller.ID, login.ID, core.EdgeCalls)
	assertNativeEdge(t, goTypeUseEdges(context.Background(), []core.SymbolRecord{caller}, all, pkgDirs, nil), caller.ID, user.ID, core.EdgeUsesType)
}

func TestGoTypeUseEdgesPreferExactImportedPackage(t *testing.T) {
	caller := core.SymbolRecord{
		ID: "main.go::main@1", FilePath: "main.go",
		Language: "go", Kind: core.KindFunction, Name: "main",
		Imports: []string{"example.com/app/foo/models"},
		RawText: "func main() { var u User; _ = u }",
	}
	wanted := core.SymbolRecord{
		ID: "foo/models/user.go::User@1", FilePath: "foo/models/user.go",
		Language: "go", Kind: core.KindStruct, Name: "User",
	}
	wrong := core.SymbolRecord{
		ID: "bar/models/user.go::User@1", FilePath: "bar/models/user.go",
		Language: "go", Kind: core.KindStruct, Name: "User",
	}
	pkgDirs := map[string][]string{"example.com/app/foo/models": {"foo/models"}}
	edges := goTypeUseEdges(context.Background(), []core.SymbolRecord{caller}, []core.SymbolRecord{caller, wanted, wrong}, pkgDirs, nil)
	if len(edges) != 1 {
		t.Fatalf("expected one exact-package type edge, got %#v", edges)
	}
	assertNativeEdge(t, edges, caller.ID, wanted.ID, core.EdgeUsesType)
}

func TestGoSymbolForMethodNeverFallsBackToPackageFunction(t *testing.T) {
	pkg := types.NewPackage("example.com/app/g", "g")
	named := types.NewNamed(types.NewTypeName(token.NoPos, pkg, "Job", nil), types.NewStruct(nil, nil), nil)
	recv := types.NewVar(token.NoPos, pkg, "j", named)
	sig := types.NewSignature(recv, types.NewTuple(), types.NewTuple(), false)
	method := types.NewFunc(token.NoPos, pkg, "Run", sig)
	free := core.SymbolRecord{ID: "g.go::Run@1", FilePath: "g.go", Language: "go", Kind: core.KindFunction, Name: "Run"}
	idx := newGoSymbolIndex([]core.SymbolRecord{free})

	if got, ok := goSymbolForFunc(".", method, idx, map[string][]string{pkg.Path(): {"."}}, nil); ok {
		t.Fatalf("method resolved to receiver-less package function: %+v", got)
	}
}

func TestGoDirMatchesImportRequiresExactGoListMapping(t *testing.T) {
	dirs := map[string][]string{"github.com/acme/project/recv": {"recv"}}
	if !goDirMatchesImport("recv", "github.com/acme/project/recv", dirs) {
		t.Fatal("exact local package mapping did not match")
	}
	if goDirMatchesImport("recv", "github.com/other/project/recv", dirs) {
		t.Fatal("foreign module matched a local directory by suffix")
	}
}

func TestRustModuleNames(t *testing.T) {
	mods := rustModuleNames(`mod private;
pub mod public;
pub(crate) mod crate_visible;
pub(super) mod parent_visible;
mod inline {}
mod nested::bad;
`)
	if !reflect.DeepEqual(mods, []string{"private", "public", "crate_visible", "parent_visible"}) {
		t.Fatalf("unexpected module names: %#v", mods)
	}
}

func TestRustGenericImplAndLifetimeTypes(t *testing.T) {
	refs := rustImplRefs("impl<T> From<Result<T>> for crate::Error<T> {}")
	if len(refs) != 1 || refs[0].TraitName != "From" || refs[0].TypeName != "Error" {
		t.Fatalf("generic Rust impl: %#v", refs)
	}
	if got := rustSignatureTypes("fn convert(x: &'a mut Input) -> &'a Output"); !reflect.DeepEqual(got, []string{"Input", "Output"}) {
		t.Fatalf("lifetime-qualified Rust types: %v", got)
	}
}

func TestRustImplRefsNestedGenericsAndReferenceReceiver(t *testing.T) {
	refs := rustImplRefs("impl<'a, T, E> crate::Convert<Result<Vec<T>, E>> for &'a mut crate::Wrapper<Result<T, E>> where T: Clone {}")
	if len(refs) != 1 || refs[0].TraitName != "Convert" || refs[0].TypeName != "Wrapper" {
		t.Fatalf("nested/reference impl refs = %+v", refs)
	}
}

func TestPHPUseAndInheritanceParsing(t *testing.T) {
	uses := phpUseRefs("use Foo\\Bar as Baz;\nuse Vendor\\Pkg\\{One, Two as Second, function helper, const VALUE};")
	wantUses := []phpUseRef{{Name: "Foo\\Bar", Alias: "Baz"}, {Name: "Vendor\\Pkg\\One", Alias: "One"}, {Name: "Vendor\\Pkg\\Two", Alias: "Second"}}
	if !reflect.DeepEqual(uses, wantUses) {
		t.Fatalf("PHP use refs: got %#v, want %#v", uses, wantUses)
	}
	aliases := phpUseAliases([]core.SymbolRecord{{
		FilePath: "src/App.php", Language: "php", Imports: []string{"Foo\\Bar as Baz"},
	}})
	if aliases["src/App.php"]["Baz"] != "Foo\\Bar" {
		t.Fatalf("PHP aliases from symbol imports: %#v", aliases)
	}
	refs := phpInheritanceRefs("interface Child\n extends A, B {}\nclass C implements X, Y {\n use TOne, TTwo { TOne::run insteadof TTwo; }\n}")
	if len(refs) != 6 {
		t.Fatalf("PHP inheritance refs: %#v", refs)
	}
}

func TestPHPInheritanceIgnoresNestedAnonymousClass(t *testing.T) {
	refs := phpInheritanceRefs("class Svc { function make() { return new class extends Model {}; } }")
	for _, ref := range refs {
		if ref.Name == "Model" {
			t.Fatalf("outer class inherited anonymous class base: %+v", refs)
		}
	}
}

func TestRustModuleCandidates(t *testing.T) {
	got := rustModuleCandidates("src/lib.rs", "auth")
	want := []string{"src/auth.rs", "src/auth/mod.rs"}
	if len(got) != len(want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	}
}

func TestRustSemanticEdgesResolveModuleQualifiedSymbols(t *testing.T) {
	symbols := []core.SymbolRecord{
		{
			ID: "src/lib.rs::run@1", FilePath: "src/lib.rs",
			Language: "rust", Kind: core.KindFunction, Name: "run",
			RawText: `pub fn run() { let u: auth::User = auth::save(); }`,
		},
		{
			ID: "src/auth.rs::save@1", FilePath: "src/auth.rs",
			Language: "rust", Kind: core.KindFunction, Name: "save",
		},
		{
			ID: "src/auth.rs::User@1", FilePath: "src/auth.rs",
			Language: "rust", Kind: core.KindStruct, Name: "User",
		},
	}
	edges := rustSemanticEdges(symbols, []string{"src/lib.rs", "src/auth.rs"})
	var foundCall, foundType bool
	for _, edge := range edges {
		if edge.Type == core.EdgeCalls {
			foundCall = true
		}
		if edge.From == "src/lib.rs::run@1" && edge.To == "src/auth.rs::User@1" && edge.Type == core.EdgeUsesType {
			foundType = true
		}
	}
	// Native rust no longer emits call edges (the graph layer's narrowed
	// call-site resolution owns calls); text matching only contributes
	// type-usage and implements evidence.
	if foundCall {
		t.Fatalf("native rust must not emit call edges, got %#v", edges)
	}
	if !foundType {
		t.Fatalf("expected module type edge, got %#v", edges)
	}
}

func TestRustSemanticEdgesResolveImplReceiverAndSignatureTypes(t *testing.T) {
	symbols := []core.SymbolRecord{
		{
			ID: "src/lib.rs::AuthProvider@1", FilePath: "src/lib.rs",
			Language: "rust", Kind: core.KindTrait, Name: "AuthProvider",
		},
		{
			ID: "src/lib.rs::User@1", FilePath: "src/lib.rs",
			Language: "rust", Kind: core.KindStruct, Name: "User",
		},
		{
			ID: "src/lib.rs::Service@1", FilePath: "src/lib.rs",
			Language: "rust", Kind: core.KindStruct, Name: "Service",
			RawText: `impl AuthProvider for Service { fn authenticate(&self) -> User { User {} } }`,
		},
		{
			ID: "src/lib.rs::authenticate@1", FilePath: "src/lib.rs",
			Language: "rust", Kind: core.KindMethod, Name: "authenticate", ParentSymbol: "Service",
		},
		{
			ID: "src/lib.rs::run@1", FilePath: "src/lib.rs",
			Language: "rust", Kind: core.KindFunction, Name: "run",
			Signature: "pub fn run(svc: Service) -> User",
			RawText:   `pub fn run() -> User { let svc: Service = Service {}; svc.authenticate() }`,
		},
	}
	edges := rustSemanticEdges(symbols, []string{"src/lib.rs"})
	assertNativeEdge(t, edges, "src/lib.rs::Service@1", "src/lib.rs::AuthProvider@1", core.EdgeImplements)
	assertNativeEdge(t, edges, "src/lib.rs::run@1", "src/lib.rs::Service@1", core.EdgeUsesType)
	assertNativeEdge(t, edges, "src/lib.rs::run@1", "src/lib.rs::User@1", core.EdgeUsesType)
	// Call edges are owned by the graph layer; the native pass must not
	// emit them (text matching exploded on same-named trait methods).
	for _, edge := range edges {
		if edge.Type == core.EdgeCalls {
			t.Fatalf("native rust must not emit call edges, got %#v", edge)
		}
	}
}

func TestCIncludes(t *testing.T) {
	got := cIncludes(`#include "local.h"
# include <lib/system.hpp>
// #include "ignored.h"
`)
	want := []string{"local.h", "lib/system.hpp"}
	if len(got) != len(want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	}
}

func TestCFamilySemanticEdgesUseIncludedHeaderScope(t *testing.T) {
	symbols := []core.SymbolRecord{
		{
			ID: "src/main.c::run@1", FilePath: "src/main.c",
			Language: "c", Kind: core.KindFunction, Name: "run",
			RawText: `void run() { User u; save(&u); }`,
		},
		{
			ID: "include/auth.h::User@1", FilePath: "include/auth.h",
			Language: "c", Kind: core.KindStruct, Name: "User",
		},
		{
			ID: "include/auth.h::save@1", FilePath: "include/auth.h",
			Language: "c", Kind: core.KindFunction, Name: "save",
		},
	}
	edges := cFamilySemanticEdges(symbols, map[string][]string{"src/main.c": {"include/auth.h"}})
	assertNativeEdge(t, edges, "src/main.c::run@1", "include/auth.h::User@1", core.EdgeUsesType)
	// Call edges are owned by the graph layer; the native pass must not emit
	// them (text matching exploded on same-named callables).
	for _, edge := range edges {
		if edge.Type == core.EdgeCalls {
			t.Fatalf("native c/c++ must not emit call edges, got %#v", edge)
		}
	}
}

func TestCFamilySemanticEdgesResolveCppQualifiedCallsAndConstructors(t *testing.T) {
	symbols := []core.SymbolRecord{
		{
			ID: "src/main.cpp::run@1", FilePath: "src/main.cpp",
			Language: "cpp", Kind: core.KindFunction, Name: "run",
			RawText: `void run() { Repo::Save(); Repo repo = Repo(); }`,
		},
		{
			ID: "include/repo.hpp::Repo@1", FilePath: "include/repo.hpp",
			Language: "cpp", Kind: core.KindClass, Name: "Repo",
		},
		{
			ID: "include/repo.hpp::Repo_ctor@1", FilePath: "include/repo.hpp",
			Language: "cpp", Kind: core.KindConstructor, Name: "Repo", ParentSymbol: "Repo",
		},
		{
			ID: "include/repo.hpp::Save@1", FilePath: "include/repo.hpp",
			Language: "cpp", Kind: core.KindMethod, Name: "Save", ParentSymbol: "Repo",
		},
	}
	edges := cFamilySemanticEdges(symbols, map[string][]string{"src/main.cpp": {"include/repo.hpp"}})
	assertNativeEdge(t, edges, "src/main.cpp::run@1", "include/repo.hpp::Repo@1", core.EdgeUsesType)
	for _, edge := range edges {
		if edge.Type == core.EdgeCalls {
			t.Fatalf("native c/c++ must not emit call edges, got %#v", edge)
		}
	}
}

func TestCFamilyTypeUseIgnoresComments(t *testing.T) {
	caller := core.SymbolRecord{ID: "src/main.cpp::run@1", FilePath: "src/main.cpp", Language: "cpp", Kind: core.KindFunction, Name: "run", RawText: "void run() { // LegacyType was removed\n /* LegacyType old; */ }"}
	target := core.SymbolRecord{ID: "src/main.cpp::LegacyType@1", FilePath: "src/main.cpp", Language: "cpp", Kind: core.KindClass, Name: "LegacyType"}
	if edges := cFamilySemanticEdges([]core.SymbolRecord{caller, target}, nil); len(edges) != 0 {
		t.Fatalf("comment-only C++ type produced edges: %#v", edges)
	}
	caller.RawText = "void run() { LegacyType value; }"
	assertNativeEdge(t, cFamilySemanticEdges([]core.SymbolRecord{caller, target}, nil), caller.ID, target.ID, core.EdgeUsesType)
}

func TestCFamilyTypeUseHonorsCppNamespace(t *testing.T) {
	caller := core.SymbolRecord{ID: "src/main.cpp::run@1", FilePath: "src/main.cpp", Language: "cpp", Kind: core.KindFunction, Name: "run", RawText: "void run() { net::Handle value; }"}
	netHandle := core.SymbolRecord{ID: "src/main.cpp::net.Handle@1", FilePath: "src/main.cpp", Language: "cpp", Kind: core.KindClass, Name: "Handle", QualifiedName: "net::Handle"}
	fsHandle := core.SymbolRecord{ID: "src/main.cpp::fs.Handle@1", FilePath: "src/main.cpp", Language: "cpp", Kind: core.KindClass, Name: "Handle", QualifiedName: "fs::Handle"}
	edges := cFamilySemanticEdges([]core.SymbolRecord{caller, netHandle, fsHandle}, nil)
	if len(edges) != 1 {
		t.Fatalf("expected one namespace-qualified type edge, got %#v", edges)
	}
	assertNativeEdge(t, edges, caller.ID, netHandle.ID, core.EdgeUsesType)

	caller.QualifiedName = "net::run"
	caller.RawText = "void run() { Handle value; }"
	edges = cFamilySemanticEdges([]core.SymbolRecord{caller, netHandle, fsHandle}, nil)
	if len(edges) != 1 {
		t.Fatalf("expected one same-namespace type edge, got %#v", edges)
	}
	assertNativeEdge(t, edges, caller.ID, netHandle.ID, core.EdgeUsesType)

	caller.QualifiedName = "run"
	caller.Annotations = []string{core.CppUsingNamespace("net")}
	caller.RawText = "void run() { Handle value; new Handle(); }"
	edges = cFamilySemanticEdges([]core.SymbolRecord{caller, netHandle, fsHandle}, nil)
	if len(edges) != 1 {
		t.Fatalf("expected one using-namespace type edge, got %#v", edges)
	}
	assertNativeEdge(t, edges, caller.ID, netHandle.ID, core.EdgeUsesType)

	caller.Annotations = []string{core.CppNamespaceAlias("network", "net")}
	caller.RawText = "void run() { network::Handle value; }"
	edges = cFamilySemanticEdges([]core.SymbolRecord{caller, netHandle, fsHandle}, nil)
	if len(edges) != 1 {
		t.Fatalf("expected one namespace-alias type edge, got %#v", edges)
	}
	assertNativeEdge(t, edges, caller.ID, netHandle.ID, core.EdgeUsesType)
}

func TestResolveCIncludeUsesFileDirAndIncludeDirs(t *testing.T) {
	scope := map[string]bool{
		"src/local.h":      true,
		"include/shared.h": true,
	}
	if got, ok := resolveCInclude("/repo", "src/main.c", "local.h", nil, scope); !ok || got != "src/local.h" {
		t.Fatalf("got %q/%v, want src/local.h/true", got, ok)
	}
	if got, ok := resolveCInclude("/repo", "src/main.c", "shared.h", []string{"include"}, scope); !ok || got != "include/shared.h" {
		t.Fatalf("got %q/%v, want include/shared.h/true", got, ok)
	}
}

func TestExplicitCSharpFiles(t *testing.T) {
	project := csProject{Items: []struct {
		Compile []struct {
			Include string `xml:"Include,attr"`
			Remove  string `xml:"Remove,attr"`
		} `xml:"Compile"`
		ProjectReference []struct {
			Include string `xml:"Include,attr"`
		} `xml:"ProjectReference"`
	}{{
		Compile: []struct {
			Include string `xml:"Include,attr"`
			Remove  string `xml:"Remove,attr"`
		}{
			{Include: "Program.cs"},
			{Include: "**/*.cs"},
		},
	}}}
	got := explicitCSharpFiles("src/App", project, map[string]bool{"src/App/Program.cs": true})
	if len(got) != 1 || got[0] != "src/App/Program.cs" {
		t.Fatalf("unexpected C# files: %#v", got)
	}
}

func TestPHPReferencedClassesAndPSR4Resolution(t *testing.T) {
	classes := phpReferencedClasses(`<?php
use App\Service\UserService;
$x = new \App\Model\User();
`)
	if len(classes) != 2 {
		t.Fatalf("unexpected classes: %#v", classes)
	}
	psr4 := map[string][]string{"App\\": {"src"}}
	scope := map[string]bool{
		"src/Service/UserService.php": true,
		"src/Model/User.php":          true,
	}
	if got, ok := resolvePHPClass("App\\Service\\UserService", psr4, scope); !ok || got != "src/Service/UserService.php" {
		t.Fatalf("got %q/%v, want src/Service/UserService.php/true", got, ok)
	}
}

func TestPHPSemanticEdgesResolveClassAwareBindings(t *testing.T) {
	psr4 := map[string][]string{"App\\": {"src"}}
	scope := map[string]bool{
		"src/Service/AuthService.php": true,
		"src/Service/BaseService.php": true,
		"src/Contract/Loginable.php":  true,
		"src/Support/Loggable.php":    true,
		"src/Repo/UserRepo.php":       true,
	}
	symbols := []core.SymbolRecord{
		{
			ID: "src/Service/BaseService.php::BaseService@1", FilePath: "src/Service/BaseService.php",
			Language: "php", Kind: core.KindClass, Name: "BaseService",
		},
		{
			ID: "src/Contract/Loginable.php::Loginable@1", FilePath: "src/Contract/Loginable.php",
			Language: "php", Kind: core.KindInterface, Name: "Loginable",
		},
		{
			ID: "src/Support/Loggable.php::Loggable@1", FilePath: "src/Support/Loggable.php",
			Language: "php", Kind: core.KindTrait, Name: "Loggable",
		},
		{
			ID: "src/Repo/UserRepo.php::UserRepo@1", FilePath: "src/Repo/UserRepo.php",
			Language: "php", Kind: core.KindClass, Name: "UserRepo",
		},
		{
			ID: "src/Repo/UserRepo.php::__construct@1", FilePath: "src/Repo/UserRepo.php",
			Language: "php", Kind: core.KindMethod, Name: "__construct", ParentSymbol: "UserRepo",
		},
		{
			ID: "src/Repo/UserRepo.php::create@1", FilePath: "src/Repo/UserRepo.php",
			Language: "php", Kind: core.KindMethod, Name: "create", ParentSymbol: "UserRepo",
		},
		{
			ID: "src/Service/AuthService.php::AuthService@1", FilePath: "src/Service/AuthService.php",
			Language: "php", Kind: core.KindClass, Name: "AuthService",
			RawText: `class AuthService extends BaseService implements Loginable { use Loggable; }`,
		},
		{
			ID: "src/Service/AuthService.php::login@1", FilePath: "src/Service/AuthService.php",
			Language: "php", Kind: core.KindMethod, Name: "login", ParentSymbol: "AuthService",
			RawText: `public function login(): UserRepo { $repo = new UserRepo(); UserRepo::create(); return $repo; }`,
		},
	}
	edges := phpSemanticEdges(symbols, psr4, scope)
	assertNativeEdge(t, edges, "src/Service/AuthService.php::AuthService@1", "src/Service/BaseService.php::BaseService@1", core.EdgeExtends)
	assertNativeEdge(t, edges, "src/Service/AuthService.php::AuthService@1", "src/Contract/Loginable.php::Loginable@1", core.EdgeImplements)
	assertNativeEdge(t, edges, "src/Service/AuthService.php::AuthService@1", "src/Support/Loggable.php::Loggable@1", core.EdgeImplements)
	assertNativeEdge(t, edges, "src/Service/AuthService.php::login@1", "src/Repo/UserRepo.php::UserRepo@1", core.EdgeUsesType)
	// Call edges are owned by the graph layer; the native pass must not emit
	// them (text matching exploded on same-named methods).
	for _, edge := range edges {
		if edge.Type == core.EdgeCalls {
			t.Fatalf("native php must not emit call edges, got %#v", edge)
		}
	}
}

func TestLexicalSemanticEdgesResolveSameFileCallsAndTypes(t *testing.T) {
	symbols := []core.SymbolRecord{
		{
			ID: "src/App.java::Controller@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindClass, Name: "Controller",
		},
		{
			ID: "src/App.java::save@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindMethod, Name: "save",
		},
		{
			ID: "src/App.java::handle@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindMethod, Name: "handle",
			RawText: `void handle(Controller c) { save(); String ignored = "save("; }`,
		},
	}
	edges := lexicalSemanticEdges(symbols, map[string]bool{"java": true}, 0.93, 0.9)
	var foundCall, foundType bool
	for _, edge := range edges {
		if edge.From == "src/App.java::handle@1" && edge.To == "src/App.java::save@1" && edge.Type == core.EdgeCalls {
			foundCall = true
		}
		if edge.From == "src/App.java::handle@1" && edge.To == "src/App.java::Controller@1" && edge.Type == core.EdgeUsesType {
			foundType = true
		}
	}
	if !foundCall || !foundType {
		t.Fatalf("expected call and type edges, got %#v", edges)
	}
}

func TestJavaSemanticEdgesResolveClassAwareBindings(t *testing.T) {
	symbols := []core.SymbolRecord{
		{
			ID: "src/App.java::Runnable@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindInterface, Name: "Runnable",
		},
		{
			ID: "src/App.java::BaseController@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindClass, Name: "BaseController",
		},
		{
			ID: "src/App.java::Controller@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindClass, Name: "Controller",
			Signature: "public class Controller extends BaseController implements Runnable",
		},
		{
			ID: "src/App.java::Repo@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindClass, Name: "Repo",
		},
		{
			ID: "src/App.java::Repo_ctor@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindConstructor, Name: "Repo", ParentSymbol: "Repo",
		},
		{
			ID: "src/App.java::save@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindMethod, Name: "save", ParentSymbol: "Repo",
		},
		{
			ID: "src/App.java::helper@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindMethod, Name: "helper", ParentSymbol: "Controller",
		},
		{
			ID: "src/App.java::handle@1", FilePath: "src/App.java",
			Language: "java", Kind: core.KindMethod, Name: "handle", ParentSymbol: "Controller",
			RawText: `void handle() { helper(); Repo.save(); Repo repo = new Repo(); }`,
		},
	}
	edges := javaSemanticEdges(symbols)
	assertNativeEdge(t, edges, "src/App.java::Controller@1", "src/App.java::BaseController@1", core.EdgeExtends)
	assertNativeEdge(t, edges, "src/App.java::Controller@1", "src/App.java::Runnable@1", core.EdgeImplements)
	assertNativeEdge(t, edges, "src/App.java::handle@1", "src/App.java::Repo@1", core.EdgeUsesType)
	// Calls edges are deliberately NOT native anymore: text matching edged
	// every overload (6x explosion on commons-lang). The graph layer's
	// arity- and type-narrowed resolution of astkit call sites owns calls.
	for _, e := range edges {
		if e.Type == core.EdgeCalls {
			t.Fatalf("native java pass must not emit calls edges, got %+v", e)
		}
	}
}

func TestCSharpSemanticEdgesResolveClassAwareBindings(t *testing.T) {
	symbols := []core.SymbolRecord{
		{
			ID: "src/App.cs::IRunnable@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindInterface, Name: "IRunnable",
		},
		{
			ID: "src/App.cs::BaseController@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindClass, Name: "BaseController",
		},
		{
			ID: "src/App.cs::Controller@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindClass, Name: "Controller",
			Signature: "public class Controller : BaseController, IRunnable",
		},
		{
			ID: "src/App.cs::Repo@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindClass, Name: "Repo",
		},
		{
			ID: "src/App.cs::Repo_ctor@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindConstructor, Name: "Repo", ParentSymbol: "Repo",
		},
		{
			ID: "src/App.cs::Save@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindMethod, Name: "Save", ParentSymbol: "Repo",
		},
		{
			ID: "src/App.cs::Helper@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindMethod, Name: "Helper", ParentSymbol: "Controller",
		},
		{
			ID: "src/App.cs::Handle@1", FilePath: "src/App.cs",
			Language: "csharp", Kind: core.KindMethod, Name: "Handle", ParentSymbol: "Controller",
			RawText: `void Handle() { Helper(); Repo.Save(); Repo repo = new Repo(); }`,
		},
	}
	edges := csharpSemanticEdges(symbols)
	assertNativeEdge(t, edges, "src/App.cs::Controller@1", "src/App.cs::BaseController@1", core.EdgeExtends)
	assertNativeEdge(t, edges, "src/App.cs::Controller@1", "src/App.cs::IRunnable@1", core.EdgeImplements)
	assertNativeEdge(t, edges, "src/App.cs::Handle@1", "src/App.cs::Repo@1", core.EdgeUsesType)
	// Call edges are owned by the graph layer; the native pass must not
	// emit them (text matching exploded on overloads — Newtonsoft P 0.20).
	for _, edge := range edges {
		if edge.Type == core.EdgeCalls {
			t.Fatalf("native csharp must not emit call edges, got %#v", edge)
		}
	}
}

func assertNativeEdge(t *testing.T, edges []core.Edge, from, to string, edgeType core.EdgeType) {
	t.Helper()
	for _, edge := range edges {
		if edge.From == from && edge.To == to && edge.Type == edgeType && edge.Source == core.EvidenceSourceNative {
			return
		}
	}
	t.Fatalf("missing %s edge %s -> %s in %#v", edgeType, from, to, edges)
}

func TestTSPayloadSkipsStrayStdout(t *testing.T) {
	out := []byte("=== warning printed by a tsconfig plugin ===\n" + tsPayloadSentinel + `{"files":2}` + "\n")
	var payload struct {
		Files int `json:"files"`
	}
	if err := unmarshalJSON(tsPayload(out), &payload); err != nil || payload.Files != 2 {
		t.Fatalf("payload after stray stdout: files=%d err=%v", payload.Files, err)
	}
	if got := string(tsPayload([]byte(`{"files":1}`))); got != `{"files":1}` {
		t.Fatalf("output without sentinel must pass through, got %q", got)
	}
}

// Comment/string-as-code audit (2026-10-10), native text passes: every scan
// runs on textmask output, and declaration clauses come from the masked
// header only.
func TestNativeTextPassesIgnoreCommentsAndStrings(t *testing.T) {
	names := func(refs []phpInheritanceRef) []string {
		var out []string
		for _, r := range refs {
			out = append(out, r.Name)
		}
		return out
	}
	php := "class A {\n  public function run() {\n    $f = function () use ($x) { return 1; };\n    // we no longer use Loggable;\n    $s = \"use Other;\";\n  }\n  use RealTrait;\n}"
	if got := names(phpInheritanceRefs(maskCode("php", php))); !reflect.DeepEqual(got, []string{"RealTrait"}) {
		t.Errorf("PHP trait uses: got %v, want [RealTrait]", got)
	}
	if got := phpReferencedClasses(textmask.MaskFile("php", "<p>new \\App\\Html()</p>\n<?php\n// use App\\Dead;\n$s = \"new \\App\\Fake()\";\n$x = new \\App\\Real();\n")); !reflect.DeepEqual(got, []string{"App\\Real"}) {
		t.Errorf("PHP referenced classes: got %v, want [App\\Real]", got)
	}
	if got := rustModuleNames(maskCode("rust", "/*\nmod dead;\n*/\n// mod gone;\nmod live;\n")); !reflect.DeepEqual(got, []string{"live"}) {
		t.Errorf("Rust modules: got %v, want [live]", got)
	}
	if got := rustSignatureTypes(maskCode("rust", "fn convert<'a>(x: &'a mut Input) -> &'a Output {\n    let c = 'x';\n    let m = \"err: Config\"; // y: Shape\n}")); !reflect.DeepEqual(got, []string{"Input", "Output"}) {
		t.Errorf("Rust signature types: got %v, want [Input Output]", got)
	}
	if got := rustImplRefs(maskCode("rust", "fn f() {\n    // impl Shape for Wrapper {}\n    let s = \"impl Shape for Other {}\";\n}")); len(got) != 0 {
		t.Errorf("Rust impl refs from comment/string: %v", got)
	}
	if got := javaPackageOf([]byte("/*\npackage wrong;\n*/\n// package gone;\npackage right.one;\n")); got != "right.one" {
		t.Errorf("Java package: got %q", got)
	}
	java := core.SymbolRecord{RawText: "@Ann({\"x\"})\npublic class A<T extends Comparable<T>>\n    extends Base\n    implements I, J { // extends Fake implements K\n  void m() { /* extends Q */ }\n}"}
	var java2 []string
	for _, r := range javaInheritanceRefs(maskedDeclHeader("java", java)) {
		java2 = append(java2, string(r.EdgeType)+" "+r.Name)
	}
	if want := []string{"extends Base", "implements I", "implements J"}; !reflect.DeepEqual(java2, want) {
		t.Errorf("Java inheritance: got %v, want %v", java2, want)
	}
	for _, raw := range []string{
		"class A extends B {" + strings.Repeat("\n  int x;", 1000) + "\n}",
		"@Ann(\"" + strings.Repeat("x", 5000) + "\") class A extends B {}",
	} {
		if got := maskedDeclHeader("java", core.SymbolRecord{RawText: raw}); !strings.HasSuffix(got, "class A extends B") {
			t.Errorf("long Java header: got %q", clipTail(got))
		}
	}
	cs := core.SymbolRecord{RawText: "[Description(\"e.g. class Y : Fake, IOther\")]\n[Obsolete]\npublic class A<T> : // not Fake\n  Base,\n  IReal where T : new() {\n  void M() {}\n}"}
	var csNames []string
	for _, r := range csharpInheritanceRefs(maskedDeclHeader("csharp", cs), core.KindClass) {
		csNames = append(csNames, r.Name)
	}
	if want := []string{"Base", "IReal"}; !reflect.DeepEqual(csNames, want) {
		t.Errorf("C# bases: got %v, want %v", csNames, want)
	}
	cSrc := "#include \"a.h\"\n/*\n#include \"dead.h\"\n*/\n#if 0\n#include \"off.h\"\n#else\n#include <on.h>\n#endif\n// #include \"c.h\"\nconst char *s = \"#include \\\"q.h\\\"\";\n"
	if got := cIncludes(cIncludeScanText("a.c", cSrc)); !reflect.DeepEqual(got, []string{"a.h", "on.h"}) {
		t.Errorf("C includes: got %v, want [a.h on.h]", got)
	}
	if got := cFamilyConstructedTypes(maskCode("cpp", "void f() {\n  // Widget(arg) is legacy\n  auto s = \"Gadget(1)\";\n  Real r = Real(2);\n}")); !reflect.DeepEqual(got, []string{"Real"}) {
		t.Errorf("C++ constructed types: got %v, want [Real]", got)
	}
	if goContainsType("func f() int { // auth.User\n\ts := \"User\"\n\treturn len(s)\n}", "User") {
		t.Error("Go type token from comment/string")
	}
	// An apostrophe in a comment no longer blanks the code after it.
	if got := csharpConstructedTypes(maskCode("csharp", "void M() {\n  // don't use Real yet\n  var r = new Real(); var c = 'x';\n}")); !reflect.DeepEqual(got, []string{"Real"}) {
		t.Errorf("C# constructed types after apostrophe: got %v", got)
	}
}

func clipTail(s string) string {
	if len(s) > 80 {
		return "..." + s[len(s)-80:]
	}
	return s
}
