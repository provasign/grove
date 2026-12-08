package native

import (
	"context"
	"encoding/xml"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/provasign/grove/internal/core"
	"sort"
)

type csharpAnalyzer struct{}

func (csharpAnalyzer) Name() string { return "csharp" }

func (csharpAnalyzer) Languages() []string { return []string{"csharp"} }

func (csharpAnalyzer) Available(_ context.Context, root string) Availability {
	if len(filesWithExt(root, ".csproj")) == 0 {
		return Availability{Reason: "no .csproj file"}
	}
	return Availability{Available: true}
}

type csProject struct {
	Items []struct {
		Compile []struct {
			Include string `xml:"Include,attr"`
			Remove  string `xml:"Remove,attr"`
		} `xml:"Compile"`
		ProjectReference []struct {
			Include string `xml:"Include,attr"`
		} `xml:"ProjectReference"`
	} `xml:"ItemGroup"`
}

func (csharpAnalyzer) Analyze(ctx context.Context, req Request) Result {
	_ = ctx
	projects := filesWithExt(req.Root, ".csproj")
	projectFiles := map[string][]string{}
	projectRefs := map[string][]string{}
	fileScope := fileSet(req.Files)
	for _, project := range projects {
		data, err := osReadFile(filepath.Join(req.Root, project))
		if err != nil {
			continue
		}
		var parsed csProject
		if err := xml.Unmarshal(data, &parsed); err != nil {
			continue
		}
		projectDir := packageDir(project)
		files := explicitCSharpFiles(projectDir, parsed, fileScope)
		if len(files) == 0 {
			files = filesUnderDir(projectDir, req.Files, ".cs")
		}
		projectFiles[project] = files
		for _, group := range parsed.Items {
			for _, ref := range group.ProjectReference {
				refPath := filepath.ToSlash(filepath.Clean(filepath.Join(projectDir, ref.Include)))
				projectRefs[project] = append(projectRefs[project], refPath)
			}
		}
	}

	var edges []core.Edge
	for project, refs := range projectRefs {
		for _, ref := range refs {
			for _, from := range projectFiles[project] {
				for _, to := range projectFiles[ref] {
					if from != to {
						edges = append(edges, nativeImportEdge(from, to, 0.94))
					}
				}
			}
		}
	}
	projectRefCount := len(edges)
	semanticEdges := csharpSemanticEdges(req.Symbols)
	edges = append(edges, semanticEdges...)
	refEdges, refNote := csharpExternalRefEdges(req.Root, req.Symbols)
	edges = append(edges, refEdges...)
	return Result{
		Edges: edges,
		Diagnostics: []string{
			refNote,
			"loaded " + itoa(len(projects)) + " csproj file(s)",
			"resolved " + itoa(projectRefCount) + " native project-reference edge(s)",
			"resolved " + itoa(countNativeEdges(semanticEdges, core.EdgeCalls)) + " native call edge(s)",
			"resolved " + itoa(countNativeEdges(semanticEdges, core.EdgeUsesType)) + " native type-use edge(s)",
			"resolved " + itoa(countNativeEdges(semanticEdges, core.EdgeExtends)) + " native extends edge(s)",
			"resolved " + itoa(countNativeEdges(semanticEdges, core.EdgeImplements)) + " native implements edge(s)",
		},
	}
}

func explicitCSharpFiles(projectDir string, project csProject, fileScope map[string]bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, group := range project.Items {
		for _, compile := range group.Compile {
			if compile.Include == "" || strings.ContainsAny(compile.Include, "*?") {
				continue
			}
			path := filepath.ToSlash(filepath.Clean(filepath.Join(projectDir, compile.Include)))
			if fileScope[path] && !seen[path] {
				seen[path] = true
				out = append(out, path)
			}
		}
	}
	return out
}

type csharpIndex struct {
	typesByName  map[string][]core.SymbolRecord
	methods      map[string][]core.SymbolRecord
	ctors        map[string][]core.SymbolRecord
	methodsByCls map[string][]core.SymbolRecord
}

func newCSharpIndex(symbols []core.SymbolRecord) csharpIndex {
	idx := csharpIndex{
		typesByName:  map[string][]core.SymbolRecord{},
		methods:      map[string][]core.SymbolRecord{},
		ctors:        map[string][]core.SymbolRecord{},
		methodsByCls: map[string][]core.SymbolRecord{},
	}
	for _, symbol := range symbols {
		if symbol.Language != "csharp" {
			continue
		}
		if typeKind(symbol.Kind) {
			idx.typesByName[symbol.Name] = append(idx.typesByName[symbol.Name], symbol)
		}
		switch symbol.Kind {
		case core.KindMethod, core.KindFunction:
			key := symbol.ParentSymbol + "." + symbol.Name
			idx.methods[key] = append(idx.methods[key], symbol)
			idx.methodsByCls[symbol.ParentSymbol] = append(idx.methodsByCls[symbol.ParentSymbol], symbol)
		case core.KindConstructor:
			idx.ctors[symbol.ParentSymbol] = append(idx.ctors[symbol.ParentSymbol], symbol)
		}
	}
	return idx
}

func csharpSemanticEdges(symbols []core.SymbolRecord) []core.Edge {
	idx := newCSharpIndex(symbols)
	slowNames := slowTypeNames(idx.typesByName)
	var edges []core.Edge
	seen := map[string]bool{}
	add := func(edge core.Edge) {
		key := edge.From + "\x00" + string(edge.Type) + "\x00" + edge.To
		if seen[key] {
			return
		}
		seen[key] = true
		edges = append(edges, edge)
	}
	for _, symbol := range symbols {
		if symbol.Language != "csharp" {
			continue
		}
		if typeKind(symbol.Kind) {
			for _, ref := range csharpInheritanceRefs(maskedDeclHeader("csharp", symbol), symbol.Kind) {
				if target, ok := csharpBestType(idx, ref.Name, symbol.FilePath); ok && target.ID != symbol.ID {
					edgeType := ref.EdgeType
					if symbol.Kind != core.KindInterface {
						if target.Kind == core.KindInterface {
							edgeType = core.EdgeImplements
						} else {
							edgeType = core.EdgeExtends
						}
					}
					add(symbolEdge(symbol, target, edgeType, 0.96))
				}
			}
		}
		if !callableKind(symbol.Kind) || symbol.RawText == "" {
			continue
		}
		// Call edges intentionally NOT emitted here (same lesson as the Java
		// and Rust native passes): text matching edged every same-named
		// method/overload it saw, exploding precision on overload-heavy
		// libraries (Newtonsoft: P 0.20). The graph layer's call-site
		// resolution owns calls; this pass keeps only the type-usage
		// evidence text matching is still reliable for.
		masked := maskCode("csharp", symbol.RawText)
		for _, className := range csharpConstructedTypes(masked) {
			if target, ok := csharpBestType(idx, className, symbol.FilePath); ok && target.ID != symbol.ID {
				add(symbolEdge(symbol, target, core.EdgeUsesType, 0.95))
			}
		}
		names := make([]string, 0, 8)
		for t := range typeTokensIn(masked) {
			if _, ok := idx.typesByName[t]; ok {
				names = append(names, t)
			}
		}
		sort.Strings(names)
		for _, name := range slowNames {
			if containsTypeToken(masked, name) {
				names = append(names, name)
			}
		}
		for _, name := range names {
			if target, ok := csharpBestType(idx, name, symbol.FilePath); ok && target.ID != symbol.ID {
				add(symbolEdge(symbol, target, core.EdgeUsesType, 0.93))
			}
		}
	}
	return edges
}

type csharpInheritanceRef struct {
	Name     string
	EdgeType core.EdgeType
}

// csharpDeclHeadPattern runs on maskedDeclHeader output (one line, comments
// and strings masked) with leading attribute sections skipped, so `class`
// inside an attribute argument (`[Description("class Y : Fake")]`) is never
// taken for the declaration. The base list still stops at a newline, `{` or
// `;` for callers passing raw multi-line text.
var csharpDeclHeadPattern = regexp.MustCompile(`\b(?:class|struct|interface|record(?:\s+(?:class|struct))?)\s+[A-Za-z_][A-Za-z0-9_]*`)

func csharpInheritanceRefs(text string, kind core.SymbolKind) []csharpInheritanceRef {
	baseList := csharpBaseList(text)
	if baseList == "" {
		return nil
	}
	names := splitNominalTypeList(baseList)
	refs := make([]csharpInheritanceRef, 0, len(names))
	for _, name := range names {
		edgeType := core.EdgeImplements
		if kind == core.KindInterface {
			edgeType = core.EdgeExtends
		}
		refs = append(refs, csharpInheritanceRef{Name: lastDottedName(name), EdgeType: edgeType})
	}
	return refs
}

// csharpSkipAttributes drops the `[...]` attribute sections that open a
// declaration header.
func csharpSkipAttributes(text string) string {
	for {
		text = strings.TrimLeft(text, " \t\r\n")
		n := balancedSuffixEnd(text, '[', ']')
		if n == 0 {
			return text
		}
		text = text[n:]
	}
}

func csharpBaseList(text string) string {
	text = csharpSkipAttributes(text)
	loc := csharpDeclHeadPattern.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	tail := strings.TrimLeft(text[loc[1]:], " \t")
	for _, pair := range [][2]byte{{'<', '>'}, {'(', ')'}} {
		if n := balancedSuffixEnd(tail, pair[0], pair[1]); n > 0 {
			tail = strings.TrimLeft(tail[n:], " \t")
		}
	}
	if !strings.HasPrefix(tail, ":") {
		return ""
	}
	tail = strings.TrimLeft(tail[1:], " \t")
	end, depth := len(tail), 0
	for i := 0; i < len(tail); i++ {
		switch tail[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			if depth > 0 {
				depth--
			}
		case '{', ';', '\n', '\r':
			if depth == 0 {
				end = i
				i = len(tail)
			}
		default:
			if depth == 0 && strings.HasPrefix(tail[i:], " where ") {
				end = i
				i = len(tail)
			}
		}
	}
	return strings.TrimSpace(tail[:end])
}

var csharpNewPattern = regexp.MustCompile(`\bnew\s+([A-Za-z_][A-Za-z0-9_.]*)(?:\s*<[^;(){}]*>)?\s*\(`)

// csharpConstructedTypes returns the `new T(` class names of masked (see
// maskCode).
func csharpConstructedTypes(masked string) []string {
	matches := csharpNewPattern.FindAllStringSubmatch(masked, -1)
	seen := map[string]bool{}
	var out []string
	for _, match := range matches {
		if len(match) != 2 {
			continue
		}
		name := lastDottedName(match[1])
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func csharpBestType(idx csharpIndex, name, fromFile string) (core.SymbolRecord, bool) {
	simple := lastDottedName(name)
	candidates := idx.typesByName[simple]
	if len(candidates) == 0 {
		return core.SymbolRecord{}, false
	}
	// Nested-type qualifier scopes resolution; C# shares Java's Outer.Inner
	// convention (see javaBestType).
	if q := nestedQualifierOf(name); q != "" {
		scoped := candidates[:0:0]
		for _, c := range candidates {
			if c.ParentSymbol == q || c.QualifiedName == q+"."+simple ||
				strings.HasSuffix(c.QualifiedName, "."+q+"."+simple) {
				scoped = append(scoped, c)
			}
		}
		candidates = scoped
		if len(candidates) == 0 {
			return core.SymbolRecord{}, false
		}
	}
	for _, candidate := range candidates {
		if candidate.FilePath == fromFile {
			return candidate, true
		}
	}
	fromDir := packageDir(fromFile)
	for _, candidate := range candidates {
		if packageDir(candidate.FilePath) == fromDir {
			return candidate, true
		}
	}
	// Cross-namespace: only an unambiguous name resolves (see javaBestType).
	if len(candidates) == 1 {
		return candidates[0], true
	}
	return core.SymbolRecord{}, false
}

func filesUnderDir(dir string, files []string, ext string) []string {
	if dir == "." {
		dir = ""
	}
	prefix := dir
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	var out []string
	for _, file := range files {
		if strings.HasPrefix(file, prefix) && strings.EqualFold(filepath.Ext(file), ext) {
			out = append(out, file)
		}
	}
	return out
}
