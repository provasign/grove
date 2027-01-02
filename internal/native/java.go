package native

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/provasign/grove/internal/core"
)

type javaAnalyzer struct{}

func (javaAnalyzer) Name() string { return "java" }

func (javaAnalyzer) Languages() []string { return []string{"java"} }

// Budget: javac starts a JVM and attributes the scoped packages; the 5s
// default killed it under load and the run lost every stored call edge
// (fuzz, 2026-10-15).
func (javaAnalyzer) Budget(files int) time.Duration { return compilerBudget(files) }

// Available: javac needs only a JDK, not a build system (a plain-javac
// project has no pom.xml); jdtls/Maven/Gradle alone still run the
// tool-free inheritance and type-use pass. Neither means no compiler facts,
// and the reason says so in terms readiness can alert on.
func (javaAnalyzer) Available(_ context.Context, root string) Availability {
	if findJDK() != nil {
		return Availability{Available: true}
	}
	if !anyFile(root, "pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts") {
		return Availability{Reason: "no JDK 11+ found and no Maven or Gradle project config"}
	}
	if firstExistingExecutable("jdtls", "mvn", "gradle") == "" {
		return Availability{Reason: "no JDK 11+ found (JAVA_HOME, PATH, java_home, Homebrew openjdk) and no jdtls, mvn, or gradle"}
	}
	return Availability{Available: true}
}

func (javaAnalyzer) Analyze(ctx context.Context, req Request) Result {
	diags := []string{"project tooling detected"}
	// Compiler-resolved calls and field references: javac attributes the
	// project's sources (with its Maven classpath when resolvable) and names
	// the exact declaration of every call, constructor call, method
	// reference and field access -- overloads included. An incremental run
	// attributes only the affected packages; the text pass below follows the
	// same scope so every other package's stored edges carry forward whole.
	javacEdges, javacDiags, scopedDirs, declared, failure := javacResolveScoped(ctx, req)
	if req.ChangedFiles != nil && failure != "" {
		// An incremental run whose javac pass failed reports nothing, so the
		// indexer carries every stored Java edge forward instead of replacing
		// them with the text pass alone.
		return Result{Failed: failure, NoTool: failure == noJDKReason, Diagnostics: append(diags, javacDiags...)}
	}
	semanticSymbols := req.Symbols
	if len(declared) > 0 {
		// Compiler-declared symbols take part in the text passes too: an
		// anonymous adapter's `extends TypeAdapter` is its family edge.
		semanticSymbols = append(append(make([]core.SymbolRecord, 0, len(req.Symbols)+len(declared)), req.Symbols...), declared...)
	}
	var inScope func(file string) bool
	if scopedDirs != nil {
		dirs := map[string]bool{}
		for _, d := range scopedDirs {
			dirs[d] = true
		}
		inScope = func(file string) bool { return dirs[packageDir(file)] }
	}
	edges := javaSemanticEdgesIn(semanticSymbols, newJavaTypes(req.Root, semanticSymbols, javaPackages(req.Root, filesOfLanguage(req.Files, ".java"))), inScope)
	edges = append(edges, javacEdges...)
	diags = append(diags, javacDiags...)
	diags = append(diags,
		"resolved "+itoa(countNativeEdges(edges, core.EdgeCalls))+" native call edge(s)",
		"resolved "+itoa(countNativeEdges(edges, core.EdgeReads)+countNativeEdges(edges, core.EdgeWrites))+" native field-reference edge(s)",
		"resolved "+itoa(countNativeEdges(edges, core.EdgeUsesType))+" native type-use edge(s)",
		"resolved "+itoa(countNativeEdges(edges, core.EdgeExtends))+" native extends edge(s)",
		"resolved "+itoa(countNativeEdges(edges, core.EdgeImplements))+" native implements edge(s)",
	)
	res := Result{Edges: edges, Diagnostics: diags, Symbols: declared}
	if scopedDirs != nil {
		res.Partial = map[string][]string{"java": scopedDirs}
	}
	if failure != "" {
		// A full run: what the text pass found, beside the compiler's edges
		// of an earlier run, and another full run when one is due.
		res.Unfinished, res.NoTool = failure, failure == noJDKReason
		if req.CompilerFacts == nil || req.CompilerFacts("java") {
			res.Partial = map[string][]string{"java": {}}
		}
	}
	return res
}

// noJDKReason is the failure of a Java pass that found no JDK.
const noJDKReason = "no JDK 11+ found"

func javaSemanticEdges(symbols []core.SymbolRecord) []core.Edge {
	return javaSemanticEdgesIn(symbols, newJavaTypes("", symbols, nil), nil)
}

// javaSemanticEdgesIn emits edges only from symbols whose file inScope
// accepts (nil: every file); targets still resolve against every symbol.
func javaSemanticEdgesIn(symbols []core.SymbolRecord, types *javaTypes, inScope func(string) bool) []core.Edge {
	var edges []core.Edge
	seen := map[string]bool{}
	add := func(edge core.Edge) {
		key := edge.From + "\x00" + string(edge.Type) + "\x00" + edge.To
		if edge.From == edge.To || seen[key] {
			return
		}
		seen[key] = true
		edges = append(edges, edge)
	}

	for _, symbol := range symbols {
		if symbol.Language != "java" || (inScope != nil && !inScope(symbol.FilePath)) {
			continue
		}
		scope := scopeOf(javaQualified(symbol))
		if typeKind(symbol.Kind) {
			// The masked declaration header only: the raw first line also
			// carried a trailing comment (`class A { // extends Base`).
			for _, ref := range javaInheritanceRefs(maskedDeclHeader("java", symbol)) {
				if target := types.dottedLast(ref.Name, symbol.FilePath, scope, symbol.Span.Start); target != nil {
					add(symbolEdge(symbol, target.SymbolRecord, ref.EdgeType, 0.97))
				}
			}
		}
		if !callableKind(symbol.Kind) || symbol.RawText == "" {
			continue
		}
		// Call edges intentionally NOT emitted here: the text-matching
		// approach edged every overload of every name it saw (a 6x edge
		// explosion on overload-heavy code). astkit emits qualified,
		// arity-tagged call sites for Java, so the graph layer's narrowed
		// resolution is authoritative. This pass keeps what the text is
		// still good for: inheritance and type-usage evidence.
		//
		// The method's own type parameters are in its own scope.
		scope = javaQualified(symbol)
		names := javaNames(maskCode("java", symbol.RawText))
		for _, made := range []bool{true, false} {
			for _, name := range names {
				if name.made != made {
					continue
				}
				if name.called && len(name.parts) == 1 && symbol.Kind == core.KindConstructor && name.parts[0] == symbol.Name {
					name.called = false // a constructor's name is its class's
				}
				found, whole := types.dotted(name.parts, symbol.FilePath, scope, symbol.Span.Start, !name.called)
				for i, target := range found {
					confidence := 0.94
					if made && whole && i == len(found)-1 {
						confidence = 0.96
					}
					add(symbolEdge(symbol, target.SymbolRecord, core.EdgeUsesType, confidence))
				}
			}
		}
	}
	return edges
}

type javaInheritanceRef struct {
	Name     string
	EdgeType core.EdgeType
}

func javaInheritanceRefs(text string) []javaInheritanceRef {
	var refs []javaInheritanceRef
	// Full dotted names pass through: javaBestType uses a Capitalized
	// qualifier ("SettableBeanProperty.Delegating") to scope resolution to
	// the right nested type — stripping it here re-created the bare-name
	// fan-out the scoping exists to prevent.
	tail := javaDeclarationTail(text)
	for _, name := range inheritanceClause(tail, "extends", "implements", "permits") {
		refs = append(refs, javaInheritanceRef{Name: name, EdgeType: core.EdgeExtends})
	}
	for _, name := range inheritanceClause(tail, "implements", "permits") {
		refs = append(refs, javaInheritanceRef{Name: name, EdgeType: core.EdgeImplements})
	}
	return refs
}

var javaDeclarationHead = regexp.MustCompile(`\b(?:class|interface|enum|record)\s+[A-Za-z_][A-Za-z0-9_]*`)

func javaDeclarationTail(text string) string {
	loc := javaDeclarationHead.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	tail := strings.TrimLeft(text[loc[1]:], " \t\r\n")
	if n := balancedSuffixEnd(tail, '<', '>'); n > 0 {
		tail = strings.TrimLeft(tail[n:], " \t\r\n")
	}
	return tail
}

// nestedQualifierOf returns the innermost dotted qualifier when it names a
// nested type (Capitalized, per Java/C# convention), "" otherwise.
func nestedQualifierOf(name string) string {
	name = strings.TrimSpace(name)
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return ""
	}
	q := name[:i]
	if j := strings.LastIndexByte(q, '.'); j >= 0 {
		q = q[j+1:]
	}
	if q == "" || q[0] < 'A' || q[0] > 'Z' {
		return ""
	}
	return q
}

func lastDottedName(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	return name
}
