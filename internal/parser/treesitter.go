// Package parser bridges Grove's storage-aware projection to the shared
// astkit tree-sitter extraction layer. The actual per-language extraction
// logic lives in astkit/strategies; this file only:
//
//  1. Maps Grove's language strings (e.g. "javascript") → astkit.LanguageKey.
//  2. Drives the shared parser/registry.
//  3. Projects each astkit.Symbol → core.SymbolRecord, attaching Grove-only
//     fields (ID, FilePath, BlobSHA, Language, Imports, TokenEstimate) and
//     renaming Body→RawText, Exported→Exports, ParentName→ParentSymbol.
package parser

import (
	"bytes"
	"context"
	"fmt"
	sitter "github.com/smacker/go-tree-sitter"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/provasign/astkit"
	"github.com/provasign/astkit/strategies"
	"github.com/provasign/astkit/textmask"
	"github.com/provasign/grove/internal/core"
)

// parseTimeout is how long reading a file of n bytes may take. It is there
// for input that a grammar does not get through, and must not be near what a
// large file needs: with 5 seconds for any file, simdjson.h (7.7 MB) gave
// 1,100 symbols fewer when the machine was busy.
func parseTimeout(n int) time.Duration {
	return 30*time.Second + time.Duration(n>>20)*30*time.Second
}

// parseWithin parses src with the time a file of its size may take.
func parseWithin(eng *astkit.Engine, key astkit.LanguageKey, src []byte) (*sitter.Tree, error) {
	ctx, cancel := context.WithTimeout(context.Background(), parseTimeout(len(src)))
	defer cancel()
	return parseTree(ctx, eng, key, src)
}

var (
	sharedEngineOnce sync.Once
	sharedEngine     *astkit.Engine
	sharedRegistry   *astkit.Registry
)

func bridge() (*astkit.Engine, *astkit.Registry) {
	sharedEngineOnce.Do(func() {
		// astkit stops a parse after 2 seconds of its own, whatever the
		// caller allows. parseTimeout is the limit here: with astkit's in
		// force it never applied, and a large file on a busy machine still
		// lost what it declares.
		sharedEngine = astkit.NewEngine().WithTimeout(parseTimeout(int(MaxFileSizeBytes)))
		sharedRegistry = strategies.Default()
	})
	return sharedEngine, sharedRegistry
}

// languageToKey maps Grove's language string convention to astkit.LanguageKey.
// Unknown languages return ("", false).
func languageToKey(language string) (astkit.LanguageKey, bool) {
	switch language {
	case "go":
		return astkit.LangGo, true
	case "python":
		return astkit.LangPython, true
	case "javascript":
		return astkit.LangJavaScript, true
	case "typescript":
		return astkit.LangTypeScript, true
	case "tsx":
		return astkit.LangTSX, true
	case "java":
		return astkit.LangJava, true
	case "rust":
		return astkit.LangRust, true
	case "c":
		return astkit.LangC, true
	case "cpp", "c++":
		return astkit.LangCPP, true
	case "csharp", "c#":
		return astkit.LangCSharp, true
	case "php":
		return astkit.LangPHP, true
	case "swift":
		return astkit.LangSwift, true
	case "kotlin":
		return astkit.LangKotlin, true
	case "objc":
		return astkit.LangObjC, true
	case "cobol":
		return astkit.LangCOBOL, true
	case "jcl":
		return astkit.LangJCL, true
	}
	return "", false
}

// ParseTree validates that src is syntactically valid for the given language.
// Returns nil on success, a wrapped error if the language is unsupported or
// the parser reported syntax errors.
func (e *Engine) ParseTree(language string, src []byte) error {
	key, ok := languageToKey(language)
	if !ok {
		return fmt.Errorf("unsupported language: %s", language)
	}
	eng, _ := bridge()
	ctx, cancel := context.WithTimeout(context.Background(), parseTimeout(len(src)))
	defer cancel()
	tree, err := parseTree(ctx, eng, key, src)
	if err != nil {
		return err
	}
	if tree == nil {
		// No grammar (text-strategy language): nothing to validate.
		return nil
	}
	defer tree.Close()
	if tree.RootNode().HasError() {
		return fmt.Errorf("tree-sitter reported syntax errors for %s", language)
	}
	return nil
}

// extractSymbolsFromAST parses src via astkit and projects the resulting
// astkit.Symbol values onto core.SymbolRecord, attaching Grove-only fields.
//
// Returns (nil, false, false) when the language is unsupported (caller falls
// back to regex extraction). When tree-sitter produces a partial parse with
// syntax errors, the extracted symbols are returned with hasErrors=true so the
// caller may merge them with regex-extracted ones.
func extractSymbolsFromAST(language, filePath, blobSHA string, src []byte, fileImports []string) (syms []core.SymbolRecord, ok bool, hasErrors bool) {
	r := extractASTForMerge(language, filePath, blobSHA, src, fileImports)
	return r.syms, r.ok, r.hasErrors
}

// astResult is extractSymbolsFromAST's result plus what the regex recovery
// pass needs from the partial tree.
type astResult struct {
	syms          []core.SymbolRecord
	ok, hasErrors bool
	// opaque holds the byte ranges of JSX text when the tree has errors:
	// prose the textmask lexer reads as code (`class names are applied`
	// became a class named names).
	opaque [][2]int
}

func extractASTForMerge(language, filePath, blobSHA string, src []byte, fileImports []string) (res astResult) {
	syms, ok, hasErrors, opaque := extractASTSymbols(language, filePath, blobSHA, src, fileImports)
	return astResult{syms: syms, ok: ok, hasErrors: hasErrors, opaque: opaque}
}

func extractASTSymbols(language, filePath, blobSHA string, src []byte, fileImports []string) (syms []core.SymbolRecord, ok bool, hasErrors bool, opaque [][2]int) {
	key, supported := languageToKey(language)
	if !supported {
		return nil, false, false, nil
	}
	eng, reg := bridge()
	ctx, cancel := context.WithTimeout(context.Background(), parseTimeout(len(src)))
	defer cancel()
	// text is what symbol bodies and signatures are cut from. Blanking
	// macro lines keeps every byte offset, so the tree parsed from the
	// blanked copy still addresses the original text.
	text := src
	// The grammar parses `#if 0` / `#if false` branches as live code; dead
	// code there (often unfinished, `int ghost(int a) {` with no close)
	// became symbols and its errors swallowed the real declarations after
	// the #endif. The parse sees those branches blanked (offsets kept).
	// live is the source with only that masking, for the alt parse below.
	live := text
	// Set when a broken C-family file is parsed with its comments cut:
	// uncutText is what text was before the cut.
	var commentCuts *commentCuts
	var uncutText []byte
	if preprocessedLanguage(language) || key == astkit.LangObjC {
		if masked := textmask.MaskInactivePreprocessor(language, string(src)); masked != string(src) {
			src = []byte(masked)
			live = src
		}
	}
	if cFamilyKey(key) {
		if blanked := blankCFamilyMacroLines(language, src); blanked != nil {
			src = blanked
		}
	}
	tree, err := parseTree(ctx, eng, key, src)
	if err != nil {
		return nil, false, false, nil
	}
	if tree == nil {
		// No grammar for this language. Text-capable strategies (astkit
		// TextStrategy) extract from src alone; everything else has no
		// AST path. Unreachable for grammar-backed languages.
		if !reg.TextCapable(key) {
			return nil, false, false, nil
		}
	} else {
		hasErrors = tree.RootNode().HasError()
		if hasErrors && cFamilyKey(key) {
			// Error recovery prices the bytes and lines it skips,
			// comments included: a comment line inside a broken region
			// changed which declarations the recovered tree kept (a whole
			// AFNetworking .m file flipped between two different ERROR
			// soups). A broken file is parsed from code alone (see
			// parseBrokenCFamily); restore maps lines back and puts the
			// comments back into symbol bodies. A file that parses
			// cleanly keeps its comment nodes, which signatures cut.
			if b := parseBrokenCFamily(ctx, eng, key, language, src, text, live, true); b != nil {
				tree.Close()
				tree, src, text = b.tree, b.src, b.text
				hasErrors = tree.RootNode().HasError()
				commentCuts, uncutText = b.cuts, b.uncutText
			}
		}
		defer func() { tree.Close() }()
		if hasErrors && preprocessedLanguage(language) && commentCuts == nil {
			// `#if A ... else ... #else ... else ... #endif` hands the
			// grammar two else branches; tree-sitter recovers with ERROR
			// nodes that swallow call sites. Re-parse with the directives
			// blanked and every #else/#elif branch blanked (the #if branch
			// is kept, line numbers untouched); keep it only when it
			// parses cleaner.
			if alt := blankPreprocessorBranches(src); alt != nil {
				if altTree, err := parseTree(ctx, eng, key, alt); err == nil && altTree != nil {
					if altErrs := countErrorNodes(altTree.RootNode()); altErrs < countErrorNodes(tree.RootNode()) {
						tree.Close()
						tree, src = altTree, alt
						// Same line lengths as alt: macro blanking
						// never touches a directive line, and live has
						// the same directive lines as src.
						text = blankPreprocessorBranches(live)
						hasErrors = altErrs > 0
					} else {
						altTree.Close()
					}
				}
			}
		}
	}
	akSyms, err := reg.Extract(key, tree, text)
	if err != nil {
		return nil, false, false, nil
	}
	if commentCuts != nil {
		commentCuts.restore(akSyms, text, uncutText)
	}
	syms = make([]core.SymbolRecord, 0, len(akSyms))
	var jsCode []string
	if (key == astkit.LangJavaScript || key == astkit.LangTypeScript || key == astkit.LangTSX) &&
		bytes.Contains(src, []byte("export default")) {
		jsCode = strings.Split(textmask.Mask(language, string(src)), "\n")
	}
	for _, s := range akSyms {
		projected := projectSymbol(s, filePath, blobSHA, language, fileImports)
		if jsCode != nil && jsDefaultExportAt(jsCode, s.Span.Start) {
			projected.Modifiers = append(projected.Modifiers, "default-export")
		}
		syms = append(syms, projected)
	}
	if tree != nil && (key == astkit.LangTypeScript || key == astkit.LangTSX) {
		tsExtendOverloadSpans(syms, tree.RootNode(), string(text))
	}
	if tree != nil && hasErrors && (key == astkit.LangJavaScript || key == astkit.LangTSX) {
		opaque = jsxTextRanges(tree.RootNode())
	}
	if tree != nil && (key == astkit.LangJavaScript || key == astkit.LangTypeScript || key == astkit.LangTSX) {
		if topLevel := jsTopLevelSymbol(tree.RootNode(), src, filePath, blobSHA, language, fileImports); topLevel != nil {
			syms = append(syms, *topLevel)
		}
	}
	if len(syms) == 0 && (len(fileImports) > 0 || tree != nil && jsAnonymousDefaultExport(tree.RootNode())) &&
		(key == astkit.LangJavaScript || key == astkit.LangTypeScript || key == astkit.LangTSX) {
		// A pure barrel (`export * from './x'`) or side-effect-only module has
		// no declaration for Astkit to return. Keep a lightweight module record
		// so the file-level import survives projection into the graph. A file
		// whose only code is `export default (alg, key) => {...}` gets one
		// too: the references in that function need an owner (jose's
		// check_key_length.ts read CryptoKey.algorithm with none).
		const moduleName = "<module>"
		syms = append(syms, core.SymbolRecord{
			ID:            symID(filePath, moduleName, blobSHA),
			FilePath:      filePath,
			BlobSHA:       blobSHA,
			Language:      language,
			Kind:          core.KindModule,
			Name:          moduleName,
			QualifiedName: moduleName,
			Imports:       append([]string(nil), fileImports...),
		})
	}
	return syms, true, hasErrors, opaque
}

// jsAnonymousDefaultExport reports whether the file exports an unnamed
// function, arrow function or class as its default.
func jsAnonymousDefaultExport(root *sitter.Node) bool {
	for i := 0; i < int(root.NamedChildCount()); i++ {
		n := root.NamedChild(i)
		if n == nil || n.Type() != "export_statement" {
			continue
		}
		v := n.ChildByFieldName("value")
		if v == nil {
			v = n.ChildByFieldName("declaration")
		}
		if v == nil {
			continue
		}
		switch v.Type() {
		case "arrow_function", "function_expression", "function", "class", "parenthesized_expression":
			return true
		}
	}
	return false
}

// jsxTextRanges returns the byte ranges of every jsx_text node under n.
func jsxTextRanges(n *sitter.Node) [][2]int {
	var out [][2]int
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		if n.Type() == "jsx_text" {
			out = append(out, [2]int{int(n.StartByte()), int(n.EndByte())})
			return
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			if c := n.Child(i); c != nil {
				walk(c)
			}
		}
	}
	walk(n)
	return out
}

var jsCallableContainers = map[string]bool{
	"function_declaration":           true,
	"generator_function_declaration": true,
	"function_expression":            true,
	"generator_function":             true,
	"arrow_function":                 true,
	"method_definition":              true,
	"class_declaration":              true,
	"class":                          true,
}

var jsTopLevelCalleeRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(?:\??\.[A-Za-z_$][A-Za-z0-9_$]*)*$`)

// jsAnonymousCallable reports whether a function-like node is an anonymous
// callback passed as an argument -- describe('x', () => {...}),
// arr.map(function (v) {...}). No symbol is extracted for it, so its calls
// belong to the enclosing <top-level>.
func jsAnonymousCallable(node *sitter.Node) bool {
	switch node.Type() {
	case "arrow_function", "function_expression", "function", "generator_function":
		parent := node.Parent()
		return parent != nil && parent.Type() == "arguments"
	case "method_definition":
		// A method of an object literal passed as an argument
		// (zod: `core.$constructor("ZodType", init, { meta() {...} })`) is
		// not extracted either; its calls were blanked and lost.
		obj := node.Parent()
		return obj != nil && obj.Type() == "object" && obj.Parent() != nil && obj.Parent().Type() == "arguments"
	}
	return false
}

func jsTopLevelSymbol(root *sitter.Node, src []byte, filePath, blobSHA, language string, imports []string) *core.SymbolRecord {
	if root == nil {
		return nil
	}
	var calls []core.CallSite
	// Source with every separately extracted container blanked: what remains
	// is the file's own top-level code, including anonymous callbacks, so
	// local type inference sees `const app = new Hono()` before
	// app.basePath(...) (hono wide bed 2026-09-27: calls inside
	// describe/it callbacks were dropped entirely -- hono.test.ts kept 44 of
	// its call sites, none of 6 basePath uses).
	masked := append([]byte(nil), src...)
	blank := func(n *sitter.Node) {
		start, end := int(n.StartByte()), int(n.EndByte())
		if start < 0 {
			start = 0
		}
		if end > len(masked) {
			end = len(masked)
		}
		for i := start; i < end; i++ {
			if masked[i] != '\n' && masked[i] != '\r' {
				masked[i] = ' '
			}
		}
	}
	var walk func(node *sitter.Node, inCallback bool)
	walk = func(node *sitter.Node, inCallback bool) {
		if node == nil {
			return
		}
		if jsCallableContainers[node.Type()] {
			switch {
			case jsAnonymousCallable(node):
				inCallback = true
			case inCallback && (node.Type() == "arrow_function" || node.Type() == "function_expression"):
				// a helper defined inside a callback is not extracted either
			default:
				blank(node)
				return
			}
		}
		if node.Type() == "call_expression" {
			calleeNode := node.ChildByFieldName("function")
			if calleeNode != nil {
				callee := strings.ReplaceAll(strings.TrimSpace(calleeNode.Content(src)), "?.", ".")
				if calleeNode.Type() == "member_expression" {
					// `new Hono<Env>().basePath('/api')`: the receiver is a
					// construction. astkit writes that receiver as `Hono()`
					// inside function bodies; use the same form so the
					// constructed-receiver rule resolves it by type.
					obj, prop := calleeNode.ChildByFieldName("object"), calleeNode.ChildByFieldName("property")
					if obj != nil && prop != nil && obj.Type() == "new_expression" {
						if ctor := obj.ChildByFieldName("constructor"); ctor != nil {
							callee = strings.TrimSpace(ctor.Content(src)) + "()." + strings.TrimSpace(prop.Content(src))
						}
					}
				}
				if jsTopLevelCalleeRe.MatchString(strings.Replace(callee, "().", ".", 1)) {
					argc := 0
					if args := node.ChildByFieldName("arguments"); args != nil {
						argc = int(args.NamedChildCount())
					}
					calls = append(calls, core.CallSite{Callee: callee, Line: int(node.StartPoint().Row) + 1, Argc: argc})
				}
			}
		}
		for child := 0; child < int(node.NamedChildCount()); child++ {
			walk(node.NamedChild(child), inCallback)
		}
	}
	walk(root, false)
	if len(calls) == 0 {
		return nil
	}
	lineCount := bytes.Count(src, []byte{'\n'}) + 1
	const name = "<top-level>"
	return &core.SymbolRecord{
		ID:            symID(filePath, name, blobSHA),
		FilePath:      filePath,
		BlobSHA:       blobSHA,
		Language:      language,
		Kind:          core.KindFunction,
		Name:          name,
		QualifiedName: name,
		Span:          core.LineRange{Start: 1, End: lineCount},
		RawText:       string(masked),
		Imports:       append([]string(nil), imports...),
		CallSites:     calls,
		TokenEstimate: len(calls) * 3,
	}
}

// extractImportsFromAST parses imports through astkit when a strategy exists.
// Regex extraction remains the fallback for unsupported languages or parse
// failures.
// dropComments removes comment text from an import path. Astkit takes a
// grouped import's path from the source (`use std::{ // note\n io, }`), and a
// comment there became part of the import string and of the crate heads
// read from it. Each comment goes with the blanks after it (or, at a line
// end, before it), and a line left empty is dropped, so the result matches
// the same import written without comments. Text without comments comes
// back unchanged.
func dropComments(language, s string) string {
	masked := textmask.MaskComments(language, s)
	if masked == s {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if masked[i] == s[i] {
			b.WriteByte(s[i])
			i++
			continue
		}
		// A comment run: masked bytes, then the blanks that follow it.
		for i < len(s) && masked[i] != s[i] {
			i++
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
	}
	lines := strings.Split(b.String(), "\n")
	orig := strings.Split(s, "\n")
	kept := lines[:0]
	for i, line := range lines {
		if line == orig[i] {
			kept = append(kept, line)
			continue
		}
		trimmed := strings.TrimRight(line, " \t")
		if trimmed != strings.TrimRight(orig[i], " \t") && strings.TrimSpace(trimmed) == "" {
			continue // the line held only a comment
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, "\n")
}

func extractImportsFromAST(language string, src []byte) ([]string, bool) {
	key, supported := languageToKey(language)
	if !supported {
		return nil, false
	}
	eng, reg := bridge()
	ctx, cancel := context.WithTimeout(context.Background(), parseTimeout(len(src)))
	defer cancel()
	tree, err := parseTree(ctx, eng, key, src)
	if err != nil || (tree == nil && !reg.TextCapable(key)) {
		return nil, false
	}
	if tree != nil && cFamilyKey(key) && tree.RootNode().HasError() {
		// Read a broken file's includes from code alone, as its symbols
		// are (see extractASTSymbols): `#include` lines inside an ERROR
		// region came and went with nearby comments. The candidates that
		// blank directives would blank the includes.
		if b := parseBrokenCFamily(ctx, eng, key, language, src, src, src, false); b != nil {
			tree.Close()
			tree, src = b.tree, b.text
		}
	}
	if tree != nil {
		defer tree.Close()
	}
	akImports, err := reg.ExtractImports(key, tree, src)
	if err != nil {
		return nil, false
	}
	seen := make(map[string]bool, len(akImports))
	imports := make([]string, 0, len(akImports))
	for _, imp := range akImports {
		if imp.Path == "" {
			continue
		}
		importPath := dropComments(language, imp.Path)
		if key == astkit.LangRust && strings.HasPrefix(strings.TrimSpace(imp.Raw), "pub ") {
			// Astkit intentionally normalizes Path to the imported target, but
			// Grove also needs to know that the dependency is re-exported. Rust
			// scope traversal follows dependencies transitively only across public
			// facade edges; losing `pub` here made `grep::printer::X` stop at the
			// grep facade instead of reaching grep_printer.
			importPath = "pub use " + importPath
		}
		if key == astkit.LangGo && imp.Alias != "" && imp.Alias != "_" && imp.Alias != "." {
			alias := core.GoImportAlias(imp.Alias, imp.Path)
			if !seen[alias] {
				seen[alias] = true
				imports = append(imports, alias)
			}
			continue
		}
		if seen[importPath] {
			continue
		}
		seen[importPath] = true
		imports = append(imports, importPath)
		if key == astkit.LangKotlin && imp.Alias != "" {
			imports = append(imports, core.KotlinImportAlias(dropComments(language, imp.Alias), importPath))
		}
	}
	if key == astkit.LangPython {
		// From-import members as "module#name" candidates: a member that
		// resolves to a file is a submodule import (`from . import cli`),
		// which the edge index rewrites into a plain module path; the rest
		// are dropped there. The "#" form never reaches consumers.
		for _, imp := range akImports {
			aliases := map[string]string{}
			// Raw is the statement's source text; a comment inside a
			// parenthesized import (`# b as c`) is not an alias.
			for _, match := range pythonAliasedImportRE.FindAllStringSubmatch(textmask.Mask(language, imp.Raw), -1) {
				aliases[match[1]] = match[2]
			}
			if len(imp.Names) == 0 {
				local := imp.Alias
				if local == "" {
					local = strings.Split(imp.Path, ".")[0]
				}
				encoded := core.PythonImportBinding(imp.Line, local, imp.Path)
				if !seen[encoded] {
					seen[encoded] = true
					imports = append(imports, encoded)
				}
			}
			for _, name := range imp.Names {
				cand := imp.Path + "#" + name
				if imp.Path == "" || seen[cand] {
					continue
				}
				seen[cand] = true
				imports = append(imports, cand)
				local := name
				if alias := aliases[name]; alias != "" {
					local = alias
				}
				encoded := core.PythonImportBinding(imp.Line, local, cand)
				if !seen[encoded] {
					seen[encoded] = true
					imports = append(imports, encoded)
				}
			}
		}
	}
	if key == astkit.LangJavaScript || key == astkit.LangTypeScript || key == astkit.LangTSX {
		for _, imp := range akImports {
			// The alias patterns read imp.Raw with comments and strings
			// masked: `import { a, /* b as c */ } from "x"` binds no c.
			raw := textmask.Mask(language, imp.Raw)
			if strings.HasPrefix(strings.TrimSpace(raw), "export ") {
				encoded := core.JSImportReExport(imp.Path)
				if !seen[encoded] {
					seen[encoded] = true
					imports = append(imports, encoded)
				}
			}
			if match := jsDefaultImportRE.FindStringSubmatch(raw); len(match) == 2 {
				encoded := core.JSImportAlias(match[1], imp.Path+"#default")
				if !seen[encoded] {
					seen[encoded] = true
					imports = append(imports, encoded)
				}
			}
			if match := jsNamespaceImportRE.FindStringSubmatch(raw); len(match) == 2 {
				encoded := core.JSImportAlias(match[1], imp.Path)
				if !seen[encoded] {
					seen[encoded] = true
					imports = append(imports, encoded)
				}
			}
			match := jsNamedImportRE.FindStringSubmatch(raw)
			if len(match) != 2 {
				continue
			}
			bare := imp.Path != "" && imp.Path[0] != '.' && imp.Path[0] != '/'
			for _, item := range strings.Split(match[1], ",") {
				item = strings.TrimSpace(item)
				item = strings.TrimSpace(strings.TrimPrefix(item, "type "))
				parts := strings.Fields(item)
				if bare && (len(parts) == 1 || len(parts) == 3 && parts[1] == "as") {
					encoded := core.JSImportPackage(parts[len(parts)-1], imp.Path)
					if encoded != "" && !seen[encoded] {
						seen[encoded] = true
						imports = append(imports, encoded)
					}
				}
				if len(parts) != 3 || parts[1] != "as" {
					continue
				}
				encoded := core.JSImportAlias(parts[2], imp.Path+"#"+parts[0])
				if !seen[encoded] {
					seen[encoded] = true
					imports = append(imports, encoded)
				}
			}
		}
	}
	return imports, true
}

var pythonAliasedImportRE = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_\.]*)\s+as\s+([A-Za-z_][A-Za-z0-9_]*)`)
var jsNamespaceImportRE = regexp.MustCompile(`\*\s+as\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
var jsNamedImportRE = regexp.MustCompile(`(?s)\{([^}]*)\}`)
var jsDefaultImportRE = regexp.MustCompile(`(?s)^\s*import\s+([A-Za-z_$][A-Za-z0-9_$]*)(?:\s*,.*?)?\s+from\b`)

func lastDottedSegment(value string) string {
	if i := strings.LastIndexByte(value, '.'); i >= 0 {
		return value[i+1:]
	}
	return value
}

// jsDefaultExportAt reports whether the symbol starting on line is the
// default export: `export default` on its line or alone on the line above.
// code is the file's lines with comments and literals masked, so
// `return "export default"` does not count.
func jsDefaultExportAt(code []string, line int) bool {
	if line < 1 || line > len(code) {
		return false
	}
	if strings.Contains(code[line-1], "export default") {
		return true
	}
	for previous := line - 2; previous >= 0; previous-- {
		trimmed := strings.TrimSpace(code[previous])
		if len(trimmed) == 0 {
			continue
		}
		return trimmed == "export default" || trimmed == "export default;"
	}
	return false
}

// projectSymbol converts an astkit.Symbol into a Grove SymbolRecord by adding
// storage-aware identifiers and per-file import context.
//
// astkit reports QualifiedName as the bare member name; Grove qualifies it
// with the parent (receiver/class) so that two same-named members in one file
// (e.g. `(*A).Close` and `(*B).Close`, or `__init__` on two classes) produce
// distinct symbol IDs instead of silently collapsing into one record.
func projectSymbol(s astkit.Symbol, filePath, blobSHA, language string, fileImports []string) core.SymbolRecord {
	qualifiedName := s.QualifiedName
	if s.ParentName != "" && qualifiedName == s.Name {
		qualifiedName = s.ParentName + "." + s.Name
	}
	return core.SymbolRecord{
		ID:             symID(filePath, qualifiedName, blobSHA),
		FilePath:       filePath,
		BlobSHA:        blobSHA,
		Language:       language,
		Kind:           core.SymbolKind(s.Kind),
		Name:           s.Name,
		QualifiedName:  qualifiedName,
		ParentSymbol:   s.ParentName,
		Signature:      s.Signature,
		Docstring:      s.Docstring,
		RawText:        s.Body,
		Span:           core.LineRange{Start: s.Span.Start, End: s.Span.End},
		Exports:        s.Exported,
		Imports:        append([]string(nil), fileImports...),
		Modifiers:      append([]string(nil), s.Modifiers...),
		TypeParameters: append([]string(nil), s.TypeParameters...),
		Annotations:    append([]string(nil), s.Annotations...),
		CallSites:      projectCallSites(s.CallSites),
		AttrSites:      projectCallSites(s.AttrSites),
		TokenEstimate:  estimateTokens(s.Body),
	}
}

func projectCallSites(in []astkit.CallSite) []core.CallSite {
	if len(in) == 0 {
		return nil
	}
	out := make([]core.CallSite, len(in))
	for i, c := range in {
		out[i] = core.CallSite{Callee: c.Callee, Line: c.Line, Col: c.Col, Argc: c.Argc, Args: c.Args, Generic: c.Generic, Write: c.Write, ReferenceOnly: c.ReferenceOnly}
	}
	return out
}

func symID(filePath, qualifiedName, blobSHA string) string {
	return fmt.Sprintf("%s::%s@%s", filePath, qualifiedName, blobSHA)
}

// cFamilyKey reports whether key is C, C++ or Objective-C.
func cFamilyKey(key astkit.LanguageKey) bool {
	return key == astkit.LangC || key == astkit.LangCPP || key == astkit.LangObjC
}

func preprocessedLanguage(language string) bool {
	return language == "csharp" || language == "c" || language == "cpp"
}

// blankPreprocessorBranches returns src with every preprocessor directive
// line and every #else/#elif branch replaced by blank lines (byte offsets
// change, line numbers do not), or nil when src has no #if.
func blankPreprocessorBranches(src []byte) []byte {
	if !bytes.Contains(src, []byte("#if")) {
		return nil
	}
	lines := bytes.Split(src, []byte("\n"))
	out := make([][]byte, len(lines))
	var skipping []bool // per nesting level: are we inside a skipped branch
	inDefine := false
	for i, line := range lines {
		t := bytes.TrimSpace(line)
		// A #define (with its continuation lines) in a skipped branch
		// stays: it is a real definition (`#else` / `#define JSON_CATCH
		// ...`), and a directive line cannot unbalance the code around it.
		keepDefine := inDefine || bytes.HasPrefix(t, []byte("#define"))
		inDefine = keepDefine && bytes.HasSuffix(t, []byte("\\"))
		if keepDefine {
			out[i] = line
			continue
		}
		switch {
		case bytes.HasPrefix(t, []byte("#if")):
			skipping = append(skipping, false)
			out[i] = nil
			continue
		case bytes.HasPrefix(t, []byte("#elif")), bytes.HasPrefix(t, []byte("#else")):
			if len(skipping) > 0 {
				skipping[len(skipping)-1] = true
			}
			out[i] = nil
			continue
		case bytes.HasPrefix(t, []byte("#endif")):
			if len(skipping) > 0 {
				skipping = skipping[:len(skipping)-1]
			}
			out[i] = nil
			continue
		}
		skip := false
		for _, s := range skipping {
			if s {
				skip = true
				break
			}
		}
		if skip {
			out[i] = nil
		} else {
			out[i] = line
		}
	}
	return bytes.Join(out, []byte("\n"))
}

// cMacroLineRe matches a line that is nothing but an upper-case macro name.
// A trailing colon covers an access-specifier macro
// (`JSON_PRIVATE_UNLESS_TESTED:`, expanding to `private:` or `public:`).
var cMacroLineRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*[A-Z][A-Z0-9_]*:?$`)

// cMacroCallLineRe matches a line opening an upper-case macro invocation.
var cMacroCallLineRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_[A-Z0-9_]*\s*\(`)

// cMacroEnumRe matches a `typedef NS_ENUM(...) { ... };` (or NS_OPTIONS,
// CF_ENUM, ...) in masked text.
var cMacroEnumRe = regexp.MustCompile(`\btypedef\s+(?:NS|CF)_(?:ENUM|OPTIONS|CLOSED_ENUM|ERROR_ENUM)\s*\([^(){};]*\)\s*\{[^{}]*\}\s*;?`)

// cClassKeyMacroRe matches an upper-case macro between a class key and
// the class name.
var cClassKeyMacroRe = regexp.MustCompile(`(?:^|[\s;{}>])(?:class|struct|union)\s+([A-Z][A-Z0-9]*_[A-Z0-9_]*)\s+[A-Za-z_]\w*\s*(?:[:{]|final\b|$)`)

// cSpecifierKeywordRe matches a leading declaration specifier keyword and
// the blanks after it.
var cSpecifierKeywordRe = regexp.MustCompile(`^(?:static|inline|virtual|explicit|friend|constexpr|extern)\s+`)

// objcTrailingWordMacroRe matches an upper-case macro word ending an
// Objective-C method declaration.
var objcTrailingWordMacroRe = regexp.MustCompile(`[\w)]\s+([A-Z][A-Z0-9]*_[A-Z0-9_]*)\s*;\s*$`)

// cTrailingMacroRe matches an upper-case macro call after a name or `)`.
var cTrailingMacroRe = regexp.MustCompile(`[A-Za-z0-9_)]\s+([A-Z][A-Z0-9]*_[A-Z0-9_]*)\s*\(`)

// cClassHeaderRe matches a masked line opening a class, struct or union
// body, brace on it or on the next line; cNamespaceHeaderRe one opening a
// namespace or an
// `extern "C"` block (the string is blanked), brace on it or on the next
// line.
var cClassHeaderRe = regexp.MustCompile(`^(?:template\s*<.*>\s*)?(?:class|struct|union)\s+[^;()=]*(?:\{|$)`)

var cNamespaceHeaderRe = regexp.MustCompile(`^(?:(?:inline\s+)?namespace(?:\s+[A-Za-z_][\w:]*)?|extern\s+"\s*")\s*(?:\{|$)`)

// cMacroSpecifierRe matches an upper-case specifier macro in front of a
// declaration: `FMT_CONSTEXPR auto f()`, `FMT_API void g()`,
// `FMT_CONSTEXPR typed_node(const Arg& arg)`, `DOCTEST_CONSTEXPR
// size_type len = 24;` (a type and a declarator after it: a macro there
// cannot be a type itself).
var cMacroSpecifierRe = regexp.MustCompile(`^([A-Z][A-Z0-9]*_[A-Z0-9_]*)\s+(?:auto|void|bool|char|int|long|short|unsigned|signed|float|double|const|constexpr|static|inline|virtual|explicit|friend|typename|struct|class|enum|template|extern|~?[A-Za-z_][A-Za-z0-9_]*\s*\(|[A-Za-z_][\w:]*(?:<[^;{}()]*>)?[\s*&]+(?:operator\b|[A-Za-z_]\w*\s*[=;({\[,]))`)

// blankCFamilyMacroLines returns src with the macro uses tree-sitter cannot
// expand replaced by spaces, or nil when there is none. Line numbers and
// byte offsets are unchanged. Seven shapes are blanked:
//
//   - a line that is a lone upper-case identifier
//     (`NLOHMANN_JSON_NAMESPACE_BEGIN`, `G_BEGIN_DECLS`, `Q_OBJECT`,
//     `NS_ASSUME_NONNULL_BEGIN`);
//   - an upper-case macro invocation that is a whole line with no `;`, at
//     file or class scope or right after a `template<...>` header
//     (`FMT_PRAGMA_GCC(push_options)`, a multi-line
//     `GTEST_DISABLE_MSC_WARNINGS_PUSH_(...)`, `JSON_HEDLEY_NON_NULL(1)`,
//     `NS_EXTENSION_UNAVAILABLE_IOS("...")` before `@interface`),
//     followed by a declaration, not by `{` or an operator
//     (`GTEST_CHECK_(x)` / `<< "msg";` is an expression whose call must
//     stay);
//   - an upper-case macro statement (`FOO_(a, b);`) at file or namespace
//     scope, where no call can stand;
//   - an upper-case macro call ending a declaration there
//     (`... *metrics AF_API_AVAILABLE(ios(10));`);
//   - an upper-case specifier macro before a declaration (`FMT_CONSTEXPR`)
//     or between a class key and its name (`class GTEST_API_ RE {`);
//   - a whole `typedef NS_ENUM(T, Name) { ... };`.
//
// nlohmann/json opens every header with a namespace macro, and the grammar
// read the macro, `namespace` and the whole namespace body as one function
// named `namespace`, so every class and member inside vanished; one inside a
// class body (`NLOHMANN_BASIC_JSON_TPL_DECLARATION` before `friend class
// basic_json;`) cut the class short. An enumerator or initializer on its own
// line looks the same, so inside braces a line qualifies only when the
// previous code line does not end with `,` and the next one does not start
// with `}`. Preprocessor lines (with continuations) never qualify.
func blankCFamilyMacroLines(language string, src []byte) []byte {
	clean := textmask.Mask(language, string(src))
	var out []byte
	// `typedef NS_ENUM(NSUInteger, Mode) { ... };` is unknown to the
	// grammar, and recovering from it lost the @interface after it.
	// astkit reads these enums from the text (objcMacroEnums); the parse
	// sees the whole typedef blanked.
	if enums := cMacroEnumRe.FindAllStringIndex(clean, -1); enums != nil {
		out = append([]byte(nil), src...)
		cleanBytes := []byte(clean)
		for _, m := range enums {
			for k := m[0]; k < m[1]; k++ {
				if out[k] != '\n' && out[k] != '\r' {
					out[k], cleanBytes[k] = ' ', ' '
				}
			}
		}
		clean = string(cleanBytes)
	}
	lines := strings.Split(clean, "\n")
	starts := make([]int, len(lines))
	for i, off := 0, 0; i < len(lines); i++ {
		starts[i] = off
		off += len(lines[i]) + 1
	}
	blank := func(from, to int) {
		if out == nil {
			out = append([]byte(nil), src...)
		}
		for k := from; k < to && k < len(out); k++ {
			if out[k] != '\n' && out[k] != '\r' {
				out[k] = ' '
			}
		}
	}
	// scopes holds one entry per open brace: a namespace or `extern "C"`
	// block, whose body is declarations like file scope, a class body, or
	// anything else.
	const (
		otherScope = iota
		namespaceScope
		classScope
	)
	var scopes []int
	declScope := func() bool {
		for _, kind := range scopes {
			if kind != namespaceScope {
				return false
			}
		}
		return true
	}
	parens := 0
	continued, objcMemberHeader := false, false
	pending := otherScope // the kind of a header line whose `{` is on the next line
	prevCode := ""
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		directive := continued || strings.HasPrefix(trimmed, "#")
		continued = directive && strings.HasSuffix(trimmed, "\\")
		if directive {
			continue
		}
		braces := len(scopes)
		standalone := braces == 0 || (!strings.HasSuffix(prevCode, ",") && !strings.HasPrefix(nextCodeLine(lines, i+1), "}"))
		if parens == 0 && standalone {
			if cMacroLineRe.MatchString(trimmed) {
				blank(starts[i], starts[i]+len(line))
				continue
			}
			if cMacroCallLineRe.MatchString(trimmed) {
				if end, ok := cMacroCallEnd(clean, starts[i]+strings.Index(line, "(")); ok {
					endLine := i
					for endLine+1 < len(lines) && starts[endLine+1] <= end {
						endLine++
					}
					rest := strings.TrimSpace(clean[end+1 : starts[endLine]+len(lines[endLine])])
					next := nextCodeLine(lines, endLine+1)
					// A macro statement where only declarations may stand
					// (`GMOCK_DEFINE_DEFAULT_ACTION_FOR_RETURN_TYPE_(float,
					// 0);` in a namespace) is no call; the grammar read
					// `float` as a parameter, and recovering from a run of
					// them folded all of gmock.h into one ERROR.
					statement := rest == ";" && declScope()
					// One in a class body (`DOCTEST_DECLARE_INTERFACE(X)`
					// before `virtual void f() = 0;`) declares members.
					inClass := braces > 0 && scopes[braces-1] == classScope
					declaration := rest == "" && (braces == 0 || inClass || strings.HasSuffix(prevCode, ">")) &&
						(next == "" || cIdentStartByte(next[0]) || next[0] == '}' || next[0] == '@')
					if statement || declaration {
						blank(starts[i], starts[endLine]+len(lines[endLine]))
						if endLine > i {
							prevCode = strings.TrimSpace(lines[endLine])
						}
						i = endLine
						continue
					}
				}
			}
		}
		objcMethod := language == "objc" && declScope() && (strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "+"))
		objcMember := objcMethod || (language == "objc" && declScope() && strings.HasPrefix(trimmed, "@property"))
		if parens == 0 && declScope() {
			// A trailing attribute macro on a declaration or definition
			// header (`@property NSURLSessionTaskMetrics *metrics
			// AF_API_AVAILABLE(ios(10));`, `- (void)f:(id)x
			// AF_API_AVAILABLE(ios(10)) {`, `void f(void)
			// FOO_DEPRECATED("x");`) is unknown to the grammar;
			// recovering from a run of them folded a whole .m file into
			// one ERROR. After a `)` the call ends a declarator; after a
			// name only in an Objective-C member (`int FOO_F(int);`
			// declares FOO_F, `typedef NS_ENUM(...)` is a type).
			if m := cTrailingMacroRe.FindAllStringSubmatchIndex(line, -1); m != nil {
				last := m[len(m)-1]
				open := starts[i] + strings.IndexByte(line[last[2]:], '(') + last[2]
				if end, ok := cMacroCallEnd(clean, open); ok && end < starts[i]+len(line) && (line[last[0]] == ')' || objcMember || objcMemberHeader) {
					if rest := strings.TrimSpace(clean[end+1 : starts[i]+len(line)]); rest == ";" || rest == "{" || (rest == "" && strings.HasPrefix(nextCodeLine(lines, i+1), "{")) {
						blank(starts[i]+last[2], end+1)
					}
				}
			}
		}
		// `- (instancetype)initWithURL:(NSURL *)url
		// NS_DESIGNATED_INITIALIZER;`: an argument-less attribute macro
		// read as one more selector part.
		if objcMethod || objcMemberHeader {
			if m := objcTrailingWordMacroRe.FindStringSubmatchIndex(line); m != nil {
				blank(starts[i]+m[2], starts[i]+m[3])
			}
		}
		// A method header continues over lines until its `;` or `{`.
		if objcMember || objcMemberHeader {
			objcMemberHeader = !strings.HasSuffix(trimmed, ";") && !strings.HasSuffix(trimmed, "{")
		}
		if parens == 0 {
			// `class GTEST_API_ RE {`, `struct DOCTEST_INTERFACE
			// AssertData`: an export macro between the key and the name.
			if m := cClassKeyMacroRe.FindStringSubmatchIndex(line); m != nil {
				blank(starts[i]+m[2], starts[i]+m[3])
			}
			lead := len(line) - len(strings.TrimLeft(line, " \t"))
			for {
				// Specifier keywords may come first
				// (`static DOCTEST_CONSTEXPR size_type len = 24;`).
				if k := cSpecifierKeywordRe.FindStringIndex(line[lead:]); k != nil {
					lead += k[1]
					continue
				}
				m := cMacroSpecifierRe.FindStringSubmatchIndex(line[lead:])
				if m == nil {
					break
				}
				blank(starts[i]+lead+m[2], starts[i]+lead+m[3])
				lead += m[3]
				lead += len(line[lead:]) - len(strings.TrimLeft(line[lead:], " \t"))
			}
		}
		header := otherScope
		if cNamespaceHeaderRe.MatchString(trimmed) {
			header = namespaceScope
		} else if cClassHeaderRe.MatchString(trimmed) {
			header = classScope
		}
		for k := 0; k < len(line); k++ {
			switch line[k] {
			case '{':
				scopes = append(scopes, max(header, pending))
				header, pending = otherScope, otherScope
			case '}':
				if len(scopes) > 0 {
					scopes = scopes[:len(scopes)-1]
				}
			case '(':
				parens++
			case ')':
				if parens > 0 {
					parens--
				}
			}
		}
		if trimmed != "" {
			prevCode = trimmed
			pending = header
		}
	}
	return out
}

func cIdentStartByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// cMacroCallEnd returns the offset of the parenthesis closing the one at
// open in clean (comments and literals already blanked).
func cMacroCallEnd(clean string, open int) (int, bool) {
	depth := 0
	for k := open; k < len(clean); k++ {
		switch clean[k] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return k, true
			}
		case '#':
			// A directive inside the argument list: give up.
			if k == 0 || clean[k-1] == '\n' || strings.TrimSpace(clean[strings.LastIndexByte(clean[:k], '\n')+1:k]) == "" {
				return 0, false
			}
		}
	}
	return 0, false
}

// nextCodeLine returns the next non-blank, non-directive line from i on.
func nextCodeLine(lines []string, i int) string {
	for ; i < len(lines); i++ {
		if t := strings.TrimSpace(lines[i]); t != "" && !strings.HasPrefix(t, "#") {
			return t
		}
	}
	return ""
}

func countErrorNodes(root *sitter.Node) int {
	c := 0
	eachNode(root, func(n *sitter.Node) { // before the depth of the tree is checked
		if n.Type() == "ERROR" || n.IsMissing() {
			c++
		}
	})
	return c
}

// tsExtendOverloadSpans widens a TS function or method to cover the
// overload signatures stacked directly above its implementation. They are
// part of its declaration -- renaming the member renames them too (h3
// EventStream.push has four) -- but carry no body, so Astkit does not
// extract them. An overload is a bodiless signature node
// (function_signature, method_signature, abstract_method_signature) that
// declares the same name and ends on the line directly above; a call
// statement `foo(1);` above `function foo` is not one.
func tsExtendOverloadSpans(syms []core.SymbolRecord, root *sitter.Node, src string) {
	type signature struct {
		name  string
		start int
	}
	byEnd := map[int][]signature{} // 1-based end line -> signatures ending there
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		switch n.Type() {
		case "function_signature", "method_signature", "abstract_method_signature":
			if name := n.ChildByFieldName("name"); name != nil {
				outer := n
				for p := n.Parent(); p != nil && (p.Type() == "export_statement" || p.Type() == "ambient_declaration"); p = p.Parent() {
					outer = p
				}
				end := int(outer.EndPoint().Row) + 1
				byEnd[end] = append(byEnd[end], signature{name.Content([]byte(src)), int(outer.StartPoint().Row) + 1})
			}
			return
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			if c := n.Child(i); c != nil {
				walk(c)
			}
		}
	}
	if root == nil {
		return
	}
	walk(root)
	if len(byEnd) == 0 {
		return
	}
	lines := strings.Split(src, "\n")
	for i := range syms {
		s := &syms[i]
		if (s.Kind != core.KindMethod && s.Kind != core.KindFunction) || s.Name == "" || s.Span.Start < 2 {
			continue
		}
		start := s.Span.Start
	stack:
		for start > 1 {
			for _, sig := range byEnd[start-1] {
				if sig.name == s.Name && sig.start < start {
					start = sig.start
					continue stack
				}
			}
			break
		}
		if start < s.Span.Start && s.Span.Start-1 <= len(lines) {
			// Keep RawText aligned with Span: line offsets into the body are
			// computed as line - Span.Start everywhere.
			s.RawText = strings.Join(lines[start-1:s.Span.Start-1], "\n") + "\n" + s.RawText
			s.Span.Start = start
		}
	}
}
