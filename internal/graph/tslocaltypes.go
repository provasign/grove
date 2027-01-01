package graph

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/provasign/grove/internal/core"
	"sync"
)

// TS/JS local type inference: typed class fields (already indexed as field
// symbols with "public transport: Transport" signatures), constructor
// parameter properties, parameter annotations, and new-expression
// assignments. Same shallow, harness-bounded philosophy as Go and Python.

var (
	// field signature: "public transport: Transport = default"
	tsFieldSigRe = regexp.MustCompile(`(\w+)[?!]?\s*:\s*([^=;]+?)\s*(?:=|;|$)`)
	// constructor parameter property: "private readonly opts: Options"
	tsCtorPropRe = regexp.MustCompile(`(?:public|private|protected)\s+(?:readonly\s+)?(\w+)[?!]?\s*:\s*([A-Za-z_][\w.<>\[\]| ]*)`)
	// x = new Type(...) / this.x = new pkg.Type(...)
	tsNewAssignRe = regexp.MustCompile(`(?:this\.)?(\w+)\s*=\s*new\s+(?:\w+\.)*([A-Z]\w*)`)
	// const x: Type = ... / let x: Type = ...
	tsVarAnnRe = regexp.MustCompile(`(?:const|let|var)\s+(\w+)\s*:\s*([^=\n]+?)\s*=`)
	// this.x = y (plain field assignment from a constructor parameter)
	tsSelfAssignRe = regexp.MustCompile(`this\.(\w+)\s*=\s*(\w+)\s*;`)
	// class-body field declaration: "protected readonly driver: Driver" —
	// applied to one class-body statement already stripped of any initializer
	// and known not to contain '(' (which would make it a method).
	tsBodyFieldRe = regexp.MustCompile(`^(?:(?:public|private|protected|readonly|static|declare|abstract|override|async)\s+)*(\w+)[?!]?\s*:\s*(.+)$`)
	// `children.forEach((child) => child.run())`: infer the callback parameter
	// from a Set/Array-like field's element annotation.
	tsForEachParamRe    = regexp.MustCompile(`(?:this\.)?(\w+)\.forEach\s*\(\s*\(?\s*(\w+)\s*\)?\s*=>`)
	tsCollectionFieldRe = regexp.MustCompile(`(?s)\b(\w+)[?!]?\s*:\s*(?:Readonly)?(?:Set|Array|Iterable)<\s*([A-Z]\w*)`)
)

// tsBareType reduces a TS annotation to one indexable class name.
// Arrays, generics with arguments, unions, and primitives return "".
func tsBareType(ann string) string {
	ann = strings.TrimSpace(ann)
	// Strip a generic argument list: Namespace<A, B> is still a
	// Namespace. The list may continue on later lines (a multi-line
	// field annotation reaches here as "Namespace<"), so the head is
	// taken whenever it is a plain identifier followed by '<'.
	if i := strings.IndexByte(ann, '<'); i > 0 && !strings.ContainsAny(ann[:i], "<>[]|&(){}, ") {
		ann = ann[:i]
	}
	if head := strings.TrimSuffix(ann, "[]"); head != ann && !strings.ContainsAny(head, "<>[]|&(){}, ") {
		return "extern:Array" // xs: Foo[] — its methods are Array's
	}
	if strings.ContainsAny(ann, "<>[]|&(){}, ") {
		return ""
	}
	if i := strings.LastIndexByte(ann, '.'); i >= 0 {
		ann = ann[i+1:]
	}
	switch ann {
	case "any", "unknown", "object", "string", "number", "boolean", "void", "never", "symbol", "bigint":
		// Declared as a non-class: a call through it can never reach an
		// indexed method. The marker lets narrowing DROP instead of
		// fanning out to every same-named method.
		return "extern:" + ann
	}
	if ann == "" || ann[0] < 'A' || ann[0] > 'Z' {
		return ""
	}
	return ann
}

// tsBaseClasses parses nominal ancestors from class/interface declarations.
// Despite the historical name, Java and PHP use this helper too. Implemented
// interfaces participate because callers use this ancestry for inherited
// members and dynamic-dispatch expansion, not only class inheritance.
func tsBaseClasses(idx *edgeIndex, className, preferDir string) []string {
	chosen := tsChosenTypeDecl(idx, className, preferDir)
	if chosen == nil {
		return nil
	}
	// Strip the declaration's own generic parameter list before locating
	// inheritance clauses:
	// in `class X<Entity extends Base> extends Y` the CONSTRAINT's "extends"
	// wins a plain Index search and the real base class is lost (typeorm's
	// TreeRepository chain miss). The first top-level <...> group before any
	// "extends"/"{" is the parameter list; the base's own generic arguments
	// come after "extends" and are untouched (tsBareType strips them later).
	sig := stripLeadingGenericParams(chosen.Signature)
	if chosen.Language == "java" {
		sig = javaWithoutPermits(sig)
	}
	if chosen.Language == "cpp" {
		bases := cppBaseClasses(sig)
		if split := strings.LastIndex(chosen.QualifiedName, "::"); split >= 0 {
			namespace := chosen.QualifiedName[:split]
			for i, base := range bases {
				if strings.Contains(base, "::") {
					continue
				}
				candidate := namespace + "::" + base
				if len(namedSymbols(idx, candidate)) > 0 {
					bases[i] = candidate
				}
			}
		}
		return bases
	}
	if chosen.Language == "rust" {
		return rustBaseClasses(chosen)
	}
	if chosen.Language == "go" {
		return goEmbeddedTypes(chosen.RawText)
	}
	var out []string
	out = append(out, inheritanceClauseTypes(sig, "extends", "implements")...)
	out = append(out, inheritanceClauseTypes(sig, "implements")...)
	if tsFamilyLang(chosen.Language) {
		// A base imported from an npm package is that package's class, not
		// a same-named one of ours (socket.io Transport extends the
		// component-emitter Emitter, oracle review 2026-10-15).
		kept := out[:0]
		for _, base := range out {
			if !idx.tsBaseFromPackage(chosen.FilePath, base) {
				kept = append(kept, base)
			}
		}
		out = kept
	}
	return uniqueStrings(out)
}

// tsBaseFromPackage reports whether file imports name from a package that
// is not one of this repository's workspace packages declaring it.
func (idx *edgeIndex) tsBaseFromPackage(file, name string) bool {
	mod, _, ok := idx.jsImportAlias(file, name)
	if !ok {
		mod, ok = idx.jsPackageImports[file][name]
	}
	if !ok || mod == "" || mod[0] == '.' || mod[0] == '/' {
		return false
	}
	files := idx.jsWorkspaceFiles(mod)
	for _, c := range namedSymbols(idx, name) {
		if files[c.FilePath] {
			return false
		}
	}
	return true
}

func rustBaseClasses(chosen *core.SymbolRecord) []string {
	if chosen.Kind == core.KindTrait {
		sig := stripLeadingGenericParams(chosen.Signature)
		if i := strings.IndexByte(sig, ':'); i >= 0 {
			rest := sig[i+1:]
			for _, stop := range []string{" where ", "{"} {
				if j := strings.Index(rest, stop); j >= 0 {
					rest = rest[:j]
				}
			}
			var out []string
			for _, part := range strings.Split(rest, "+") {
				if typ := rustBareType(part); typ != "" {
					out = append(out, typ)
				}
			}
			return uniqueStrings(out)
		}
		return nil
	}
	var out []string
	for _, annotation := range chosen.Annotations {
		if trait := strings.TrimPrefix(annotation, "implements:"); trait != annotation {
			if trait = rustBareType(trait); trait != "" {
				out = append(out, trait)
			}
		}
	}
	for _, match := range rustImplForRe.FindAllStringSubmatch(chosen.RawText, -1) {
		if len(match) == 3 && rustBareType(match[2]) == chosen.Name {
			if trait := rustBareType(match[1]); trait != "" {
				out = append(out, trait)
			}
		}
	}
	return uniqueStrings(out)
}

// inheritanceClauseTypes returns every top-level type in one extends or
// implements clause. Commas inside generic arguments do not split the list.
func inheritanceClauseTypes(sig, keyword string, stopKeywords ...string) []string {
	clause, ok := inheritanceClauseText(sig, keyword, stopKeywords...)
	if !ok {
		return nil
	}
	return nominalTypeList(clause, false)
}

// inheritanceClauseText is the raw text of sig's keyword clause (after the
// keyword, up to a top-level stop keyword or '{'); ok is false when sig has
// no such clause.
func inheritanceClauseText(sig, keyword string, stopKeywords ...string) (string, bool) {
	start := inheritanceKeyword(sig, keyword)
	if start < 0 {
		return "", false
	}
	rest := sig[start+len(keyword):]
	end := len(rest)
	depth := 0
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			if depth > 0 {
				depth--
			}
		case '{':
			if depth == 0 {
				end = i
				i = len(rest)
			}
		default:
			if depth != 0 {
				continue
			}
			for _, stop := range stopKeywords {
				if wordAt(rest, i, stop) {
					end = i
					i = len(rest)
					break
				}
			}
		}
	}
	return rest[:end], true
}

// inheritanceKeyword finds a keyword of the declaration itself, not one in
// type arguments or parameters.
func inheritanceKeyword(sig, keyword string) int {
	depth := 0
	for i := 0; i+len(keyword) <= len(sig); i++ {
		switch sig[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			depth = max(depth-1, 0)
		}
		if depth == 0 && wordAt(sig, i, keyword) {
			return i
		}
	}
	return -1
}

func wordAt(s string, i int, word string) bool {
	if i < 0 || i+len(word) > len(s) || s[i:i+len(word)] != word {
		return false
	}
	isIdent := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
	}
	return (i == 0 || !isIdent(s[i-1])) && (i+len(word) == len(s) || !isIdent(s[i+len(word)]))
}

func cppBaseClasses(sig string) []string {
	depth := 0
	for i := 0; i < len(sig); i++ {
		switch sig[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			if depth > 0 {
				depth--
			}
		case ':':
			if depth != 0 || i+1 < len(sig) && sig[i+1] == ':' || i > 0 && sig[i-1] == ':' {
				continue
			}
			rest := sig[i+1:]
			if j := strings.IndexByte(rest, '{'); j >= 0 {
				rest = rest[:j]
			}
			return nominalTypeList(rest, true)
		}
	}
	return nil
}

func nominalTypeList(list string, cpp bool) []string {
	var out []string
	start, depth := 0, 0
	for i := 0; i <= len(list); i++ {
		if i < len(list) {
			switch list[i] {
			case '<', '(', '[':
				depth++
			case '>', ')', ']':
				if depth > 0 {
					depth--
				}
			}
		}
		if i < len(list) && (list[i] != ',' || depth != 0) {
			continue
		}
		part := strings.TrimSpace(list[start:i])
		start = i + 1
		if cpp {
			for {
				trimmed := part
				for _, prefix := range []string{"public ", "protected ", "private ", "virtual ", "class ", "struct "} {
					trimmed = strings.TrimPrefix(trimmed, prefix)
				}
				trimmed = strings.TrimSpace(trimmed)
				if trimmed == part {
					break
				}
				part = trimmed
			}
		}
		if j := strings.IndexByte(part, '<'); j >= 0 {
			part = part[:j]
		}
		part = strings.TrimSpace(part)
		if cpp {
			typ := cFamilyBareType(part)
			leaf := typ
			if j := strings.LastIndex(leaf, "::"); j >= 0 {
				leaf = leaf[j+2:]
			}
			if leaf != "" && leaf[0] >= 'A' && leaf[0] <= 'Z' {
				out = append(out, typ)
			}
			continue
		}
		separators := []string{"\\", "."}
		separators = append([]string{"::"}, separators...)
		for _, sep := range separators {
			if j := strings.LastIndex(part, sep); j >= 0 {
				part = part[j+len(sep):]
			}
		}
		if typ := tsBareType(part); typ != "" && !strings.HasPrefix(typ, "extern:") {
			out = append(out, typ)
		}
	}
	return uniqueStrings(out)
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// baseClassesFor dispatches base-class parsing per language.
func baseClassesFor(idx *edgeIndex, language, className, preferDir string) []string {
	switch language {
	case "python":
		return pyBaseClasses(idx, className, preferDir)
	case "typescript", "tsx", "javascript", "java", "php", "cpp", "rust", "go":
		return tsBaseClasses(idx, className, preferDir)
	case "csharp":
		return csBaseClasses(idx, className, preferDir)
	case "swift":
		return swiftBaseClasses(idx, className, preferDir)
	case "kotlin":
		return kotlinBaseClasses(idx, className, preferDir)
	case "objc":
		return objcBaseClasses(idx, className)
	}
	return nil
}

// stripLeadingGenericParams removes the first balanced top-level <...> group
// from a class signature — the class's own type-parameter list. Arrow types in
// parameter defaults (`<T = () => void>`) are handled: a '>' preceded by '='
// is an arrow, not a closer.
func stripLeadingGenericParams(sig string) string {
	i := strings.IndexByte(sig, '<')
	if i < 0 {
		return sig
	}
	depth := 0
	for j := i; j < len(sig); j++ {
		switch sig[j] {
		case '<':
			depth++
		case '>':
			if j > 0 && sig[j-1] == '=' {
				continue // "=>" arrow
			}
			depth--
			if depth == 0 {
				return sig[:i] + sig[j+1:]
			}
		}
	}
	return sig // unbalanced: leave untouched
}

// tsNewInitRe reads a variable or field declaration initialised with
// `new X(...)`, with an optional annotation: `pending = new WeakMap()`,
// `private cache = new Map<string, string>()`, `const x: T = new U()`.
var tsNewInitRe = regexp.MustCompile(`^(?:(?:export|const|let|var|public|private|protected|readonly|static|declare|override)\s+)*(\w+)[?!]?\s*(?::\s*([^=]+?))?\s*=\s*new\s+(?:\w+\.)*([A-Za-z_]\w*)`)

// tsNewType is the type a `new X(...)` value has: X when the repository
// declares it, "extern:X" when nothing in the repository carries the name
// (Map, WeakMap, Set, URL: a call through it never reaches an indexed
// method), "" otherwise (X names a function or variable; unknown).
func tsNewType(idx *edgeIndex, file, name string) string {
	typ := tsAliasType(idx, file, name)
	if typ == "" || strings.HasPrefix(typ, "extern:") || typeSymbolExists(idx, typ) {
		return typ
	}
	if len(namedSymbols(idx, typ)) == 0 {
		return "extern:" + typ
	}
	return ""
}

// tsDeclaredType is the type of a variable or field declaration: its
// annotation, else the class it is constructed from.
func tsDeclaredType(idx *edgeIndex, file, decl string) (name, typ string) {
	m := tsNewInitRe.FindStringSubmatch(strings.TrimSpace(decl))
	if m == nil {
		return "", ""
	}
	if ann := strings.TrimSpace(m[2]); ann != "" {
		return m[1], tsAliasType(idx, file, tsBareType(ann))
	}
	return m[1], tsNewType(idx, file, m[3])
}

// tsAliasArrowRe reads `name: Alias<...> = (a, b) =>`: an arrow function
// whose parameters take their types from a function-type alias
// (zod: `nullableProcessor: Processor<...> = (schema, ctx, json, params) =>`).
var tsAliasArrowRe = regexp.MustCompile(`^(?:export\s+)?(?:const\s+|let\s+)?\w+\s*:\s*(?:\w+\.)*([A-Z]\w*)\s*(?:<[^=]*>)?\s*=\s*(?:async\s+)?\(([^()]*)\)\s*(?::[^=]*)?=>`)

var tsTypeParamNameRe = regexp.MustCompile(`(?:^|[<,])\s*([A-Za-z_]\w*)`)

// tsAliasArrowParamTypes types an arrow function's untyped parameters from
// the function-type alias it is declared with, by position. The alias's own
// type parameters (T) are not types to narrow by and are skipped.
func tsAliasArrowParamTypes(idx *edgeIndex, symbol *core.SymbolRecord, out map[string]string) {
	m := tsAliasArrowRe.FindStringSubmatch(strings.TrimSpace(symbol.Signature))
	if m == nil {
		return
	}
	var alias *core.SymbolRecord
	for _, cand := range namedSymbols(idx, m[1]) {
		if cand.Kind == core.KindType && tsFamilyLang(cand.Language) {
			if alias != nil && alias.Signature != cand.Signature {
				return // two different aliases of that name: no guess
			}
			alias = cand
		}
	}
	if alias == nil {
		return
	}
	decl := alias.Signature
	eq := strings.Index(decl, "=")
	if eq < 0 {
		return
	}
	typeParams := map[string]bool{}
	if lt := strings.IndexByte(decl[:eq], '<'); lt >= 0 {
		for _, tp := range tsTypeParamNameRe.FindAllStringSubmatch(decl[lt:eq], -1) {
			typeParams[tp[1]] = true
		}
	}
	params := tsDeclParams(symbol.Language, decl[eq+1:])
	if params == "" {
		return
	}
	var types []string
	for _, g := range splitParams(symbol.Language, params) {
		_, ann, ok := strings.Cut(g, ":")
		t := ""
		if ok {
			if bare := tsBareType(ann); bare != "" && !typeParams[bare] {
				t = tsAliasType(idx, alias.FilePath, bare)
			}
		}
		types = append(types, t)
	}
	for i, raw := range strings.Split(m[2], ",") {
		name := strings.TrimSpace(raw)
		if j := strings.IndexAny(name, "=:"); j >= 0 {
			continue // annotated or defaulted here: the own text decides
		}
		if i < len(types) && types[i] != "" && name != "" && name != "_" {
			if _, set := out[name]; !set {
				out[name] = types[i]
			}
		}
	}
}

// tsTypeAtLine resolves a "multi:" local type (one name assigned several
// classes in one body) for a call on body line rel (0-based): the closest
// assignment at or above it, "" when there is none or it is unknown.
func tsTypeAtLine(multi string, rel int) string {
	best, bestLine := "", -1
	for _, part := range strings.Split(strings.TrimPrefix(multi, "multi:"), ",") {
		l, typ, ok := strings.Cut(part, "=")
		n, err := strconv.Atoi(l)
		if !ok || err != nil || n > rel || n < bestLine {
			continue
		}
		best, bestLine = typ, n
	}
	return best
}

// tsLocalTypesAt is localTypes for one call: a "multi:" receiver (the first
// segment of callee) takes the type of its closest assignment above the
// call; any other "multi:" entry is left out, never handed to narrowing.
func tsLocalTypesAt(localTypes map[string]string, callee string, rel int) map[string]string {
	hasMulti := false
	for _, t := range localTypes {
		if strings.HasPrefix(t, "multi:") {
			hasMulti = true
			break
		}
	}
	if !hasMulti {
		return localTypes
	}
	head := callee
	if i := strings.IndexAny(head, ".("); i >= 0 {
		head = head[:i]
	}
	out := make(map[string]string, len(localTypes))
	for name, t := range localTypes {
		if !strings.HasPrefix(t, "multi:") {
			out[name] = t
		} else if name == head {
			if at := tsTypeAtLine(t, rel); at != "" {
				out[name] = at
			}
		}
	}
	return out
}

// tsModuleVariableTypes types a file's module-level variables.
func tsModuleVariableTypes(idx *edgeIndex, file string) map[string]string {
	return memoized(idx, "ts-module-variables", file, func() map[string]string {
		out := map[string]string{}
		for _, v := range idx.byFile[file] {
			if v.ParentSymbol != "" || (v.Kind != core.KindVariable && v.Kind != core.KindConst) {
				continue
			}
			if name, typ := tsDeclaredType(idx, v.FilePath, v.Signature); name == v.Name && typ != "" {
				out[name] = typ
			}
		}
		return out
	})
}

// tsLocalTypes infers identifier → type name for one TS/JS callable.
func tsLocalTypes(idx *edgeIndex, symbol *core.SymbolRecord) map[string]string {
	out := map[string]string{}

	// Module-level variables of the caller's file (lowest precedence):
	// `const pending = new WeakMap()` makes pending.get(o) a WeakMap call,
	// not the repository's only get (zod rewriteKeyNames, 2026-10-14).
	if idx != nil {
		for name, typ := range tsModuleVariableTypes(idx, symbol.FilePath) {
			out[name] = typ
		}
	}

	// Class fields, own class then ancestors (lower precedence than locals).
	if symbol.Kind == core.KindMethod || symbol.Kind == core.KindConstructor {
		seen := map[string]bool{}
		classes := []string{symbol.ParentSymbol}
		for level := 0; level < 4 && len(classes) > 0; level++ {
			var next []string
			for _, className := range classes {
				if className == "" || seen[className] {
					continue
				}
				seen[className] = true
				tsClassFieldTypes(idx, className, symbol.FilePath, out)
				next = append(next, tsBaseClasses(idx, className, dirOf(symbol.FilePath))...)
			}
			classes = next
		}
	}

	// Parameter annotations from the declaration's own parens.
	if params := tsDeclParams(symbol.Language, symbol.RawText); params != "" {
		for _, g := range splitParams(symbol.Language, params) {
			g = strings.TrimSpace(g)
			name, ann, ok := strings.Cut(g, ":")
			if !ok {
				continue
			}
			name = strings.TrimSpace(strings.TrimSuffix(strings.TrimLeft(name, ". "), "?"))
			name = strings.TrimSpace(strings.TrimPrefix(name, "readonly "))
			for _, mod := range []string{"public ", "private ", "protected "} {
				name = strings.TrimPrefix(name, mod)
			}
			if eq := strings.Index(ann, "="); eq >= 0 {
				ann = ann[:eq]
			}
			if t := tsAliasType(idx, symbol.FilePath, tsBareType(ann)); t != "" && name != "" && !strings.ContainsAny(name, "{[ ") {
				out[name] = t
			}
		}
	}

	if idx != nil {
		tsAliasArrowParamTypes(idx, symbol, out)
	}

	// Body declarations (highest precedence).
	if symbol.RawText != "" {
		body := maskCode(symbol.Language, symbol.RawText)
		for _, m := range tsVarAnnRe.FindAllStringSubmatch(body, -1) {
			if t := tsAliasType(idx, symbol.FilePath, tsBareType(m[2])); t != "" {
				out[m[1]] = t
			}
		}
		// One name assigned different classes in one body (a benchmark's
		// `router = new RegExpRouter()` / `router = new KoaRouter()` in
		// separate callbacks) has no single type: last-wins typed every
		// router.match external and dropped the real ones.
		// Such a name is recorded per assignment line ("multi:"), and each
		// call takes the closest assignment above it (tsTypeAtLine).
		assigned := map[string]string{}
		conflicted := map[string]bool{}
		var multi = map[string][]string{}
		for _, loc := range tsNewAssignRe.FindAllStringSubmatchIndex(body, -1) {
			name, class := body[loc[2]:loc[3]], body[loc[4]:loc[5]]
			typ := tsNewType(idx, symbol.FilePath, class)
			if prev, ok := assigned[name]; ok && prev != typ {
				conflicted[name] = true
			}
			assigned[name] = typ
			line := strings.Count(body[:loc[0]], "\n")
			multi[name] = append(multi[name], strconv.Itoa(line)+"="+typ)
		}
		for name, typ := range assigned {
			switch {
			case conflicted[name]:
				out[name] = "multi:" + strings.Join(multi[name], ",")
			case typ != "":
				out[name] = typ
			}
		}
		if symbol.ParentSymbol != "" {
			elements := tsCollectionFieldElementTypes(idx, symbol.ParentSymbol, symbol.FilePath)
			for _, m := range tsForEachParamRe.FindAllStringSubmatch(body, -1) {
				if typ := elements[m[1]]; typ != "" {
					out[m[2]] = typ
				}
			}
		}
	}
	delete(out, "this")
	delete(out, "_")
	return out
}

func tsCollectionFieldElementTypes(idx *edgeIndex, className, preferFile string) map[string]string {
	out := map[string]string{}
	classFile := tsResolveClassFile(idx, className, preferFile)
	for _, cand := range idx.byName[strings.ToLower(className)] {
		if cand.Name != className || cand.FilePath != classFile ||
			(cand.Kind != core.KindClass && cand.Kind != core.KindInterface) {
			continue
		}
		// Top-level members only (classBody): a comment or a method-local
		// `items: Set<Bar>` is not the field's declaration.
		for _, match := range classMatches(idx, tsCollectionFieldRe, cand) {
			out[match[1]] = tsAliasType(idx, cand.FilePath, match[2])
		}
		break
	}
	return out
}

func tsAliasType(idx *edgeIndex, file, typ string) string {
	if module, member, ok := idx.jsImportAlias(file, typ); ok && member != "" &&
		!strings.HasPrefix(module, ".") && len(idx.resolveRelativeImport(file, module)) == 0 {
		// A type imported from an external package must not bind by simple
		// name to an unrelated class in this repository. Keep the imported
		// member name for diagnostics, but mark it as externally owned so
		// narrowByLocalType drops local candidates deterministically.
		return "extern:" + member
	}
	symbol := &core.SymbolRecord{FilePath: file}
	if target, ok := idx.jsImportTargetName(symbol, typ); ok && target != "" {
		return target
	}
	return typ
}

// tsResolveClassFile picks the file declaring className, resolved from the
// perspective of preferFile: same file wins, then a file preferFile imports,
// then a same-directory file, then the first candidate. Without the
// import/dir preference, two classes sharing a name in different directories
// resolved to whichever sorted first in byName — misattributing a receiver
// chain (`this.connection.driver.escape`) to an unrelated same-named class.
func tsResolveClassFile(idx *edgeIndex, className, preferFile string) string {
	var first, sameDir, imported string
	var scope map[string]struct{}
	if preferFile != "" {
		scope = idx.importedFiles(preferFile)
	}
	preferDir := dirOf(preferFile)
	for _, cand := range idx.byName[strings.ToLower(className)] {
		if cand.Name != className || (cand.Kind != core.KindClass && cand.Kind != core.KindInterface) {
			continue
		}
		if preferFile != "" && cand.FilePath == preferFile {
			return cand.FilePath
		}
		if imported == "" && scope != nil {
			if _, ok := scope[cand.FilePath]; ok {
				imported = cand.FilePath
			}
		}
		if sameDir == "" && preferFile != "" && dirOf(cand.FilePath) == preferDir {
			sameDir = cand.FilePath
		}
		if first == "" {
			first = cand.FilePath
		}
	}
	switch {
	case imported != "":
		return imported
	case sameDir != "":
		return sameDir
	default:
		return first
	}
}

// tsClassFieldTypes records one class's field types from indexed field
// symbols, its constructor's parameter properties, and this.x = new T()
// assignments. Existing entries win (closer classes shadow ancestors).
// preferFile scopes the className→file resolution (see tsResolveClassFile);
// the resolved file is returned so a receiver-chain walk can use it as the
// scope for the next hop. Pass "" for preferFile when no referencing scope
// is known (falls back to first-match, the historical behavior).
func tsClassFieldTypes(idx *edgeIndex, className, preferFile string, out map[string]string) string {
	record := func(name, typ string) {
		if _, exists := out[name]; !exists && typ != "" {
			out[name] = typ
		}
	}
	// No byParent index exists; class members live in the class's file.
	// Interfaces participate too: a chain hop through an interface-typed
	// field (`this.queryRunner.connection.driver...` where queryRunner is a
	// QueryRunner interface) resolves through the interface's property
	// signatures, which parse exactly like class fields.
	classFile := tsResolveClassFile(idx, className, preferFile)
	if classFile == "" {
		return ""
	}
	// Class-body field declarations (`protected driver: Driver`). astkit does
	// not emit TS class fields as KindField symbols, so the member loop below
	// misses them; scan the class's own source instead. This is the common
	// case for interface-typed fields dispatched via `this.driver.escape(...)`.
	for _, cand := range idx.byName[strings.ToLower(className)] {
		if cand.Name == className && (cand.Kind == core.KindClass || cand.Kind == core.KindInterface) && cand.FilePath == classFile {
			tsClassBodyFieldTypes(cand.RawText, record)
			break
		}
	}
	for _, member := range idx.byFile[classFile] {
		if member.ParentSymbol != className {
			continue
		}
		switch member.Kind {
		case core.KindField:
			if name, typ := tsDeclaredType(idx, member.FilePath, member.Signature); name == member.Name && typ != "" {
				record(member.Name, typ) // private cache = new Map<...>()
			} else if m := tsFieldSigRe.FindStringSubmatch(member.Signature); m != nil && m[1] == member.Name {
				record(member.Name, tsBareType(m[2]))
			}
		case core.KindConstructor:
			body := maskCode(member.Language, member.RawText)
			for _, m := range tsCtorPropRe.FindAllStringSubmatch(body, -1) {
				record(m[1], tsBareType(m[2]))
			}
			for _, m := range tsNewAssignRe.FindAllStringSubmatch(body, -1) {
				record(m[1], tsNewType(idx, member.FilePath, m[2]))
			}
			// this.transport = transport — a plain assignment from a typed
			// constructor parameter carries the parameter's annotation.
			ctorParams := map[string]string{}
			if params := tsDeclParams(member.Language, member.RawText); params != "" {
				for _, g := range splitParams(member.Language, params) {
					name, ann, ok := strings.Cut(strings.TrimSpace(g), ":")
					if !ok {
						continue
					}
					if eq := strings.Index(ann, "="); eq >= 0 {
						ann = ann[:eq]
					}
					if t := tsBareType(ann); t != "" {
						ctorParams[strings.TrimSpace(name)] = t
					}
				}
			}
			for _, m := range tsSelfAssignRe.FindAllStringSubmatch(body, -1) {
				if t, ok := ctorParams[m[2]]; ok {
					record(m[1], t)
				}
			}
		}
	}
	return classFile
}

// tsReceiverChainRe captures a dotted receiver chain immediately before a
// `.<method>(` call, e.g. "this.connection.driver" in
// "this.connection.driver.escape(".
var tsReceiverChainReCache sync.Map // method → *regexp.Regexp; concurrent-safe: buildCalls resolves callers in parallel

func tsReceiverChainRe(method string) *regexp.Regexp {
	if re, ok := tsReceiverChainReCache.Load(method); ok {
		return re.(*regexp.Regexp)
	}
	re := regexp.MustCompile(`([A-Za-z_$][\w$]*(?:\s*\.\s*[A-Za-z_$][\w$]*)*)\s*\.\s*` + regexp.QuoteMeta(method) + `\s*\(`)
	tsReceiverChainReCache.Store(method, re)
	return re
}

// tsReceiverChainAt recovers the full receiver chain of a `.<calleeName>(` call
// from the caller's masked source. relLine is 0-based into the caller's raw
// text. The call's own line wins; a call wrapped over lines is read from a
// small window around it, and a line outside the captured body (astkit line
// vs Span drift) from the whole body, both only when exactly one call
// matches there: a neighbouring line's or another statement's call to the
// same method must not supply the chain. Returns "" if no chain is found.
func tsReceiverChainAt(idx *edgeIndex, symbol *core.SymbolRecord, relLine int, calleeName string) string {
	lines := maskedSymbolLines(idx, symbol)
	if len(lines) == 0 {
		return ""
	}
	re := tsReceiverChainRe(calleeName)
	chainIn := func(s string, unique bool) string {
		ms := re.FindAllStringSubmatch(s, 2)
		if len(ms) == 0 || (unique && len(ms) > 1) {
			return ""
		}
		return strings.Join(strings.FieldsFunc(ms[0][1], func(r rune) bool {
			return r == ' ' || r == '\t'
		}), "")
	}
	if relLine < 0 || relLine >= len(lines) {
		return chainIn(strings.Join(lines, ""), true)
	}
	if chain := chainIn(lines[relLine], false); chain != "" {
		return chain
	}
	lo, hi := relLine-1, relLine+2
	if lo < 0 {
		lo = 0
	}
	if hi > len(lines) {
		hi = len(lines)
	}
	return chainIn(strings.Join(lines[lo:hi], ""), true)
}

// tsFamilyLang reports whether a language uses the TS/JS class-field model.
func tsFamilyLang(language string) bool {
	switch language {
	case "typescript", "tsx", "javascript":
		return true
	}
	return false
}

// tsResolveReceiverChain walks a dotted receiver chain (`this.connection.driver`)
// through field types, one hop per segment, and returns the receiver's type
// name. The first segment resolves against the caller's own local types; each
// later segment against the running type's class fields. "" if any hop fails.
// language selects the per-hop field parser (TS field syntax vs Java's).
func tsResolveReceiverChain(idx *edgeIndex, localTypes map[string]string, chain, startFile, language string) string {
	parts := strings.Split(chain, ".")
	for len(parts) > 0 && (parts[0] == "this" || parts[0] == "self") {
		parts = parts[1:]
	}
	if len(parts) == 0 {
		return ""
	}
	curType, ok := localTypes[parts[0]]
	if !ok {
		return ""
	}
	curType = strings.TrimPrefix(curType, "class:")
	// curFile is the scope in which the next segment's type is resolved: the
	// file of the class reached so far. Starts at the calling method's file
	// and advances to each intermediate class's file, so a field's type
	// binds to the class that file imports, not an arbitrary same-named one.
	curFile := startFile
	for _, seg := range parts[1:] {
		fields := map[string]string{}
		var classFile string
		if language == "java" {
			classFile = javaClassFieldTypes(idx, curType, curFile, fields)
		} else if language == "csharp" {
			classFile = csClassFieldTypes(idx, curType, curFile, fields)
		} else {
			classFile = tsClassFieldTypes(idx, curType, curFile, fields)
		}
		next, ok := fields[seg]
		if !ok {
			return ""
		}
		curType = strings.TrimPrefix(next, "class:")
		if classFile != "" {
			curFile = classFile
		}
	}
	return curType
}

// csClassFieldTypes records a C# class's (and its bases') field and
// property name -> declared type, returning the class's file
// (Serializer._contractResolver.ResolveContract: newtonsoft, oracle review
// 2026-10-15).
func csClassFieldTypes(idx *edgeIndex, className, preferFile string, out map[string]string) string {
	file := ""
	seen := map[string]bool{}
	classes := []string{className}
	for level := 0; level < 4 && len(classes) > 0; level++ {
		var next []string
		for _, c := range classes {
			if c == "" || seen[c] {
				continue
			}
			seen[c] = true
			for _, frag := range csharpTypeFragments(idx, c, dirOf(preferFile)) {
				if file == "" {
					file = frag.FilePath
				}
				for _, m := range classMatches(idx, csharpFieldRe, frag) {
					if t := csBareType(m[1]); t != "" && csTypedLocal(idx, t) {
						if _, exists := out[m[2]]; !exists {
							out[m[2]] = t
						}
					}
				}
			}
			next = append(next, csBaseClasses(idx, c, dirOf(preferFile))...)
		}
		classes = next
	}
	return file
}

// javaClassFieldTypes records one Java class's field name → type from its
// fields (javaClassFields), scoped like tsClassFieldTypes: className resolves to
// one file from preferFile's perspective, and that file is returned so a
// chain walk can scope its next hop.
func javaClassFieldTypes(idx *edgeIndex, className, preferFile string, out map[string]string) string {
	classFile := tsResolveClassFile(idx, className, preferFile)
	if classFile == "" {
		return ""
	}
	for _, cls := range idx.byName[strings.ToLower(className)] {
		if cls.Name != className || cls.FilePath != classFile || cls.RawText == "" {
			continue
		}
		switch cls.Kind {
		case core.KindClass, core.KindInterface:
		default:
			continue
		}
		javaClassFields(idx, cls, className, out)
		break
	}
	return classFile
}

// narrowByChainType resolves a multi-hop TS/JS receiver chain to a type, then
// narrows candidates to that type or dispatches to its interface implementors.
// Mirrors narrowByLocalType's contract (kept, dispatch, decided).
func narrowByChainType(idx *edgeIndex, sat *interfaceSatisfaction, localTypes map[string]string, symbol *core.SymbolRecord, fullChain, calleeName string, cands []*core.SymbolRecord) (kept, dispatch []*core.SymbolRecord, decided bool) {
	typ := tsResolveReceiverChain(idx, localTypes, fullChain, symbol.FilePath, symbol.Language)
	if typ == "" {
		if tsFamilyLang(symbol.Language) {
			// `inst._zod.parse(...)` with inst untyped: the property's
			// project-wide declarations may still pin the member
			// (tspropertytypes.go).
			if targets := tsUntypedPropertyChainTargets(idx, symbol, localTypes, fullChain, calleeName); len(targets) > 0 {
				return targets, nil, true
			}
		}
		return cands, nil, false
	}
	if bare := strings.TrimPrefix(typ, "extern:"); tsFamilyLang(symbol.Language) &&
		(bare != typ || len(namedSymbols(idx, bare)) == 0) &&
		len(subclassOverrides(idx, symbol.Language, bare, calleeName, "")) == 0 {
		// The chain ends on a type nothing in the repository declares
		// (ctx.seen typed Map<...>) and no in-repo subtype overrides the
		// method: no indexed method can be the target (zod ctx.seen.get
		// bound to $ZodRegistry.get, 2026-10-14).
		return nil, nil, true
	}
	if byType := filterByParent(cands, typ); len(byType) > 0 {
		return byType, nil, true
	}
	// The resolved type's own declared member, looked up in the full index:
	// candidate resolution is import-scoped, but a multi-hop chain routinely
	// ends on a type the caller never imports (typeorm's TreeRepository
	// reaches Driver.escape through manager.connection.driver without ever
	// importing Driver). The chain hops themselves are the evidence — each
	// hop resolved through a declared field type — so bind to the type's own
	// member even outside import scope.
	if member := tsTypeOwnMember(idx, typ, calleeName, symbol.FilePath); len(member) > 0 {
		return member, nil, true
	}
	if sat != nil {
		for _, iface := range idx.byName[strings.ToLower(typ)] {
			if iface.Kind != core.KindInterface || iface.Name != typ {
				continue
			}
			if impls := sat.implementorsFor(iface, calleeName); len(impls) > 0 {
				return nil, impls, true
			}
		}
	}
	if symbol.Language == "java" || symbol.Language == "csharp" {
		// A type declared outside the repo (`result.values.size()` on a
		// `Map<String, Integer> values` field) or a member inherited from a
		// base: resolve the last hop exactly as a single-hop receiver of
		// that type (subclass overrides, base walk, fan-out cap). It used to
		// arrive by accident, through an outer-class field map that read
		// nested classes' fields.
		last := fullChain[strings.LastIndexByte(fullChain, '.')+1:]
		if byType, dispatch, _ := narrowByLocalType(idx, sat, symbol, map[string]string{last: typ}, last, calleeName, cands, nil); len(byType) > 0 || len(dispatch) > 0 {
			return byType, dispatch, true
		}
	}
	// The chain resolved to a type we know nothing more about (no candidate
	// on it, no satisfaction entry). Unlike narrowByLocalType's single-hop
	// contract, do NOT claim decided here: chain resolution is heuristic
	// (source-recovered), and a decided-drop would also suppress the blanket
	// dispatch rescue downstream.
	return cands, nil, false
}

// tsTypeOwnMember returns typ's own declared method(s) named calleeName,
// preferring the file tsResolveClassFile binds typ to from the caller's
// perspective (same-named types elsewhere in a monorepo stay excluded when
// the preferred file declares the member).
func tsTypeOwnMember(idx *edgeIndex, typ, calleeName, preferFile string) []*core.SymbolRecord {
	classFile := tsResolveClassFile(idx, typ, preferFile)
	var inFile, anywhere []*core.SymbolRecord
	for _, cand := range idx.byName[strings.ToLower(calleeName)] {
		if cand.Name != calleeName || cand.ParentSymbol != typ {
			continue
		}
		if !graphCallableSymbol(cand) {
			continue
		}
		if cand.FilePath == classFile {
			inFile = append(inFile, cand)
		}
		anywhere = append(anywhere, cand)
	}
	if len(inFile) > 0 {
		return inFile
	}
	return anywhere
}

// tsClassBodyFieldTypes scans a class's source for depth-1 field declarations
// (`name: Type`, with optional modifiers/initializer) and records name→type.
// Member method/constructor bodies (brace depth ≥ 1) and parameter lists are
// skipped, so a statement reaching the field regex has no '(' and is a field,
// not a method signature.
func tsClassBodyFieldTypes(rawText string, record func(name, typ string)) {
	body := maskCode("typescript", rawText)
	open := strings.IndexByte(body, '{')
	if open < 0 {
		return
	}
	body = body[open+1:]

	var stmt strings.Builder
	braceDepth, parenDepth := 0, 0
	sawParen := false // a '(' before '=' → method signature, not a field
	sawEq := false    // past the initializer '=' → later parens are the value
	flush := func() {
		s := strings.TrimSpace(stmt.String())
		stmt.Reset()
		hadParen := sawParen
		sawParen, sawEq = false, false
		if s == "" || hadParen {
			return // a method/constructor signature, not a field
		}
		if eq := strings.IndexByte(s, '='); eq >= 0 {
			s = strings.TrimSpace(s[:eq])
		}
		if s == "" {
			return
		}
		if m := tsBodyFieldRe.FindStringSubmatch(s); m != nil {
			record(m[1], tsBareType(m[2]))
		}
	}
	for i := 0; i < len(body); i++ {
		switch c := body[i]; c {
		case '=':
			if braceDepth == 0 && parenDepth == 0 {
				sawEq = true
			}
			if braceDepth == 0 && parenDepth == 0 {
				stmt.WriteByte(c)
			}
		case '(':
			if braceDepth == 0 && !sawEq {
				sawParen = true
			}
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '{':
			// Opening a member body: the accumulated signature is discarded
			// by flush (it contains '('), then its body is skipped.
			if braceDepth == 0 && parenDepth == 0 {
				flush()
			}
			braceDepth++
		case '}':
			if braceDepth == 0 {
				flush()
				return // end of class body
			}
			braceDepth--
		case ';', '\n':
			if braceDepth == 0 && parenDepth == 0 {
				flush()
			}
		default:
			if braceDepth == 0 && parenDepth == 0 {
				stmt.WriteByte(c)
			}
		}
	}
	flush()
}

// tsDeclParams extracts the parameter list from a declaration's text (TS/JS,
// Java, C#, Python, ...): the first balanced paren group, found in the text
// masked as lang, so a `)` inside a default-value string
// (`close: string = ")"`) or a comment does not end the list. The returned
// slice is the original text (a string annotation such as Python's
// `other: "Node"` is type syntax); split it with splitParams.
func tsDeclParams(lang, text string) string {
	// Masking is a forward pass, so a prefix masks exactly as it would in
	// the whole text; most parameter lists close well inside the first
	// couple of KB of a body.
	const prefix = 2048
	if len(text) > prefix {
		if start, end, ok := declParams(lang, maskCode(lang, text[:prefix])); ok {
			return text[start:end]
		}
	}
	if start, end, ok := declParams(lang, maskCode(lang, text)); ok {
		return text[start:end]
	}
	return ""
}

// declParams is declParamGroup, past a C# result that is a tuple: in
// "(int a, int b) Pair(int x)" and "Task<(int, int)> Pair(int x)" the first
// brackets are not the parameters.
func declParams(lang, masked string) (start, end int, ok bool) {
	start, end, ok = declParamGroup(masked)
	if lang != "csharp" {
		return start, end, ok
	}
	for ok {
		rest := strings.TrimLeft(masked[end+1:], "?[], \t\r\n")
		if rest == "" || rest[0] != '>' && rest[0] != '(' && rest[0] != '_' && rest[0] != '@' && !unicode.IsLetter(firstRune(rest)) ||
			strings.HasPrefix(rest, "where ") {
			return start, end, true
		}
		// The parameters come before any body; without them this is a
		// property or a field of a tuple type.
		at := len(masked) - len(rest)
		next := strings.IndexAny(rest, "({;=")
		if next < 0 || rest[next] != '(' {
			return 0, 0, false
		}
		start, end, ok = declParamGroup(masked[at:])
		start, end = start+at, end+at
	}
	return 0, 0, false
}

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

// declParamGroup returns the bounds of the inside of masked's first balanced
// paren group; ok is false when there is none or it does not close.
func declParamGroup(masked string) (start, end int, ok bool) {
	open := strings.IndexByte(masked, '(')
	if open < 0 {
		return 0, 0, false
	}
	depth := 0
	for k := open; k < len(masked); k++ {
		switch masked[k] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return open + 1, k, true
			}
		}
	}
	return 0, 0, false
}

// tsChosenTypeDecl picks the declaration that tsBaseClasses reads
// inheritance clauses from: a class/struct/interface/trait named className,
// preferring one in preferDir when the name is declared in several places.
func tsChosenTypeDecl(idx *edgeIndex, className, preferDir string) *core.SymbolRecord {
	var chosen *core.SymbolRecord
	for _, cand := range namedSymbols(idx, className) {
		switch cand.Kind {
		case core.KindClass, core.KindStruct, core.KindInterface, core.KindTrait:
		default:
			continue
		}
		if dirOf(cand.FilePath) == preferDir {
			return cand
		}
		if chosen == nil {
			chosen = cand
		}
	}
	return chosen
}

// constructorBaseClasses is baseClassesFor restricted to the classes a
// `super(...)` constructor call can reach. An implemented interface has no
// constructor, and resolving through its NAME bound commons-lang's
// `CompareToBuilder implements Builder<Integer>` to every nested `Builder`
// class in the package (42 false constructor edges).
func constructorBaseClasses(idx *edgeIndex, language, className, preferDir string) []string {
	switch language {
	case "java", "typescript", "tsx", "javascript", "php":
		chosen := tsChosenTypeDecl(idx, className, preferDir)
		if chosen == nil {
			return nil
		}
		sig := stripLeadingGenericParams(chosen.Signature)
		if chosen.Language == "java" {
			sig = javaWithoutPermits(sig)
		}
		return uniqueStrings(inheritanceClauseTypes(sig, "extends", "implements"))
	}
	return baseClassesFor(idx, language, className, preferDir)
}

// fileLocalTypeName reports whether className is a name the parser made up
// for an anonymous class (`<anonymous@193:9>`). Its line and column are
// unique only inside its own file and move with every line above it, so
// looked up by name it binds whichever other file has a class at the same
// position (guava: AbstractIteratorTest's and ImmutableSortedMapTest's
// `<anonymous@193:9>` share a directory).
func fileLocalTypeName(className string) bool {
	return strings.HasPrefix(className, "<")
}

// baseClassesInFileFor is baseClassesFor for a class declared in file: a
// file-local (anonymous) class is read from its declaration in that file,
// any other name resolves as baseClassesFor does from file's directory.
func baseClassesInFileFor(idx *edgeIndex, language, className, file string) []string {
	if fileLocalTypeName(className) {
		bases, _ := tsBaseClassesInFile(idx, className, file)
		return bases
	}
	return baseClassesFor(idx, language, className, dirOf(file))
}

// tsBaseClassesInFile reads the inheritance clauses of the class-like
// declaration named className in file (ok=false when file declares none).
func tsBaseClassesInFile(idx *edgeIndex, className, file string) ([]string, bool) {
	for _, cand := range namedSymbols(idx, className) {
		if cand.FilePath != file {
			continue
		}
		switch cand.Kind {
		case core.KindClass, core.KindStruct, core.KindInterface, core.KindTrait:
		default:
			continue
		}
		sig := stripLeadingGenericParams(cand.Signature)
		var out []string
		out = append(out, inheritanceClauseTypes(sig, "extends", "implements")...)
		out = append(out, inheritanceClauseTypes(sig, "implements")...)
		return uniqueStrings(out), true
	}
	return nil, false
}
