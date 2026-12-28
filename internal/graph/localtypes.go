package graph

import (
	"regexp"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// Local type inference, Go-only and deliberately shallow: it learns variable
// types from the three places that are cheap and reliable without a type
// checker — signature parameters, explicit declarations in the body, and the
// receiver type's struct fields. Reassignment and shadowing are ignored; a
// wrong guess is bounded by the harness numbers, not by hope.

var (
	// x := Type{...} / x := &Type{...} / x := pkg.Type{...}
	goCompositeLitRe = regexp.MustCompile(`(?m)\b([a-zA-Z_]\w*)\s*:=\s*&?(?:\w+\.)?([A-Za-z_]\w*)\{`)
	// x := NewType(...) / x, err := pkg.NewType(...)
	goNewCtorRe = regexp.MustCompile(`(?m)\b([a-zA-Z_]\w*)(?:\s*,\s*\w+)?\s*:=\s*(?:\w+\.)?New([A-Z]\w*)\(`)
	// var x Type / var x *Type / var x []Type / var x pkg.Type
	goVarDeclRe = regexp.MustCompile(`(?m)\bvar\s+([a-zA-Z_]\w*)\s+\*?(?:\[\])?(?:\w+\.)?([A-Za-z_]\w*)`)

	// goConvRe: `w := ResponseWriter(writer)` — a type CONVERSION binds the
	// variable to the named type. Textually identical to a function call, so
	// the match is gated on the captured name resolving to an INDEXED TYPE
	// (typeSymbolExists), exactly like the New-ctor heuristic below.
	goConvRe = regexp.MustCompile(`(?m)\b([a-zA-Z_]\w*)\s*:?=\s*(?:\w+\.)?([A-Z]\w*)\(`)

	// goCallResultRe: `c, _ := CreateTestContext(w)` — the FIRST variable of
	// a call-result assignment binds to the called function's first return
	// type, when that function is indexed and its return parses.
	goCallResultRe = regexp.MustCompile(`(?m)\b([a-zA-Z_]\w*)(?:\s*,\s*[a-zA-Z_]\w*)*\s*:=\s*(?:\w+\.)?([A-Za-z_]\w*)\(`)

	// goClosureParamRe: `func(c *Context) {` — closure-literal parameter
	// lists. Scoped narrower than the whole function, so these bind at the
	// LOWEST precedence and never overwrite an existing entry.
	goClosureParamRe = regexp.MustCompile(`func\(([^()]*)\)`)
	// struct field line: "Name Type" (embedded fields are single-token and
	// don't match; func/map/chan/interface types are rejected below)
	goStructFieldRe = regexp.MustCompile(`(?m)^\s*([A-Za-z_]\w*)\s+\*?(?:\[\])?(?:\w+\.)?([A-Za-z_]\w*)`)
)

// goTypeBlocklist rejects pseudo-type tokens the regexes can capture.
var goTypeBlocklist = map[string]bool{
	"func": true, "map": true, "chan": true, "interface": true,
	"struct": true, "range": true, "return": true,
}

// goLocalTypes infers identifier → bare type name for one callable symbol.
func goLocalTypes(idx *edgeIndex, symbol *core.SymbolRecord) map[string]string {
	out := map[string]string{}

	// Receiver struct fields (lowest precedence: locals shadow fields).
	if symbol.Kind == core.KindMethod && symbol.ParentSymbol != "" {
		if t := findTypeSymbol(idx, symbol); t != nil {
			// Top-level struct fields only (classBody): a commented-out
			// field or a nested anonymous struct's field is not one.
			for _, m := range classMatches(idx, goStructFieldRe, t) {
				if typ := m[2]; !goTypeBlocklist[typ] && !goTypeBlocklist[m[1]] {
					out[m[1]] = typ
				}
			}
		}
	}

	// Signature parameters.
	for name, typ := range goParamTypes(symbol.Signature) {
		out[name] = typ
	}

	// Body declarations (highest precedence).
	if symbol.RawText != "" {
		body := maskCode(symbol.Language, symbol.RawText)
		for _, re := range []*regexp.Regexp{goVarDeclRe, goCompositeLitRe} {
			for _, m := range re.FindAllStringSubmatch(body, -1) {
				if typ := m[2]; !goTypeBlocklist[typ] {
					out[m[1]] = typ
				}
			}
		}
		// Constructor names are a convention, not a declaration: NewHandler
		// returns a Handler, but NewHandlerWithLedger also returns a Handler.
		// Record the guess only when it resolves to a type we actually index
		// (longest camel-case prefix wins) — a wrong guess here would turn
		// into a confident wrong drop downstream.
		for _, m := range goNewCtorRe.FindAllStringSubmatch(body, -1) {
			if typ := resolveCtorType(idx, m[2]); typ != "" {
				out[m[1]] = typ
			}
		}
		// Type conversions: only when the name IS an indexed type — a plain
		// function call never binds here.
		for _, m := range goConvRe.FindAllStringSubmatch(body, -1) {
			if typeSymbolExists(idx, m[2]) {
				out[m[1]] = m[2]
			}
		}
		// Call results: first variable takes the called function's first
		// return type, when the callee is indexed and its return parses.
		for _, m := range goCallResultRe.FindAllStringSubmatch(body, -1) {
			if _, exists := out[m[1]]; exists {
				continue
			}
			if typ := goFirstReturnType(idx, m[2]); typ != "" {
				out[m[1]] = typ
			}
		}
		// Closure params, lowest precedence: never overwrite.
		for _, m := range goClosureParamRe.FindAllStringSubmatch(body, -1) {
			// goParamList requires the named form ("func name(params)") —
			// a bare closure literal reads its params as a receiver.
			for name, typ := range goParamTypes("func closure(" + m[1] + ")") {
				if _, exists := out[name]; !exists {
					out[name] = typ
				}
			}
		}
	}
	delete(out, "_")
	return out
}

// goReturnType parses one Go function/method symbol's declared first
// return value to a bare, indexed type name; "" when it has no return, the
// signature doesn't parse, or the return isn't an indexed type (including
// a stdlib type that happens to share a bare name with one of ours, like
// context.Context vs a package's own Context — the qualifier is stripped
// only after confirming the SAME bare name resolves to something we
// actually declared, via typeSymbolExists).
func goReturnType(idx *edgeIndex, f *core.SymbolRecord) string {
	sig := f.Signature
	// A method signature opens with its receiver list: skip it, or the
	// receiver's ")" is mistaken for the end of the parameter list and the
	// last PARAMETER's type ("uint16") is read as the return type —
	// `c := router.allocateContext(0)` then never typed c as *Context.
	if rest, ok := strings.CutPrefix(sig, "func ("); ok {
		if end := strings.IndexByte(rest, ')'); end >= 0 {
			sig = "func " + strings.TrimSpace(rest[end+1:])
		}
	}
	close := strings.IndexByte(sig, ')')
	if close < 0 {
		return ""
	}
	// A parenthesized result list: "(c *Context, r *Engine)".
	rest := strings.TrimSpace(sig[close+1:])
	if strings.HasPrefix(rest, "(") {
		rest = strings.TrimPrefix(rest, "(")
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || rest == "{" {
		return ""
	}
	first := rest
	if i := strings.IndexAny(first, ",)"); i >= 0 {
		first = first[:i]
	}
	// "c *Context" or "*Context" — take the last token, strip decorations.
	fields := strings.Fields(first)
	if len(fields) == 0 {
		return ""
	}
	tok := fields[len(fields)-1]
	tok = strings.TrimLeft(tok, "*&[]")
	if i := strings.LastIndexByte(tok, '.'); i >= 0 {
		tok = tok[i+1:]
	}
	tok = strings.TrimRight(tok, "{")
	if tok != "" && typeSymbolExists(idx, tok) {
		return tok
	}
	return ""
}

// goFirstReturnType resolves an indexed Go FUNCTION's first return type to a
// bare, indexed type name; "" when the callee is unknown, not a function, or
// the return does not parse to an indexed type.
func goFirstReturnType(idx *edgeIndex, fnName string) string {
	for _, f := range idx.byName[strings.ToLower(fnName)] {
		if f.Name != fnName || f.Language != "go" {
			continue
		}
		switch f.Kind {
		case core.KindFunction, core.KindMethod:
		default:
			continue
		}
		if t := goReturnType(idx, f); t != "" {
			return t
		}
	}
	return ""
}

// resolveCtorType maps a New<X> constructor suffix to an indexed type name:
// exact match first, then progressively shorter camel-case prefixes
// ("HandlerWithLedger" → "HandlerWith" → "Handler").
func resolveCtorType(idx *edgeIndex, captured string) string {
	if typeSymbolExists(idx, captured) {
		return captured
	}
	for i := len(captured) - 1; i > 0; i-- {
		if captured[i] >= 'A' && captured[i] <= 'Z' {
			if prefix := captured[:i]; typeSymbolExists(idx, prefix) {
				return prefix
			}
		}
	}
	return ""
}

func typeSymbolExists(idx *edgeIndex, name string) bool {
	for _, cand := range namedSymbols(idx, name) {
		switch cand.Kind {
		case core.KindStruct, core.KindClass, core.KindType, core.KindInterface:
			return true
		}
	}
	return false
}

// goParamTypes parses "func (recv) Name(a, b Type, c *pkg.Other) ..." into
// {a: Type, b: Type, c: Other}. Parameter groups share the type of the next
// typed group ("a, b Type"). Function-typed and other composite parameters
// are skipped.
func goParamTypes(signature string) map[string]string {
	out := map[string]string{}
	params, ok := goParamList(signature)
	if !ok {
		return out
	}
	groups := splitTopLevel(params, ',')
	pendingNames := []string{}
	for _, g := range groups {
		fields := strings.Fields(strings.TrimSpace(g))
		if len(fields) == 0 {
			continue
		}
		if len(fields) == 1 {
			// Either an unnamed type or a name sharing a later group's type.
			pendingNames = append(pendingNames, fields[0])
			continue
		}
		name := fields[0]
		typ := bareTypeName(strings.Join(fields[1:], " "))
		if typ == "" {
			pendingNames = nil
			continue
		}
		out[name] = typ
		for _, p := range pendingNames {
			out[p] = typ
		}
		pendingNames = nil
	}
	return out
}

// goParamList extracts the parameter list of the declared function itself,
// skipping a method's receiver parens.
func goParamList(signature string) (string, bool) {
	rest, found := strings.CutPrefix(signature, "func ")
	if !found {
		return "", false
	}
	if strings.HasPrefix(rest, "(") {
		// Receiver — skip its balanced parens.
		depth, i := 0, 0
		for ; i < len(rest); i++ {
			if rest[i] == '(' {
				depth++
			} else if rest[i] == ')' {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if i >= len(rest) {
			return "", false
		}
		rest = rest[i+1:]
	}
	start := strings.IndexByte(rest, '(')
	if start < 0 {
		return "", false
	}
	depth := 0
	for i := start; i < len(rest); i++ {
		if rest[i] == '(' {
			depth++
		} else if rest[i] == ')' {
			depth--
			if depth == 0 {
				return rest[start+1 : i], true
			}
		}
	}
	return "", false
}

// classBody returns a class/struct declaration's body reduced to its own
// member declarations: comments and strings masked, and everything nested
// inside a member (method bodies, initializer blocks, anonymous classes,
// property accessors) blanked. Field regexes run over this, never over the
// raw class text, where a method-local `Foo helper = ...` or a commented-out
// declaration read as a field. Byte offsets and newlines are preserved.
//
// Brace languages keep only brace depth 1 (the braces opening and closing a
// member body stay, so `Bar P { get; }` and `void a() { }` keep their shape).
// Python keeps only the statements at the class body's own indentation.
// Memoized per class symbol: every method of the class asks for it.
func classBody(idx *edgeIndex, cls *core.SymbolRecord) string {
	if cls == nil || cls.RawText == "" {
		return ""
	}
	if idx != nil && cls.ID != "" {
		if v, ok := idx.classBodies.Load(cls.ID); ok {
			return v.(string)
		}
	}
	var body string
	if cls.Language == "python" {
		body = pyClassBodyTopLevel(maskCode(cls.Language, cls.RawText))
	} else {
		body = braceClassBodyTopLevel(maskCode(cls.Language, cls.RawText))
	}
	if idx != nil && cls.ID != "" {
		idx.classBodies.Store(cls.ID, body)
	}
	return body
}

type memoKey struct {
	what any // the function or pattern the value belongs to
	of   string
}

// memoized returns the value compute gives for (what, of), computed once per
// index. The value is shared: callers only read it.
func memoized[T any](idx *edgeIndex, what any, of string, compute func() T) T {
	if idx == nil || of == "" {
		return compute()
	}
	k := memoKey{what, of}
	if v, ok := idx.memo.Load(k); ok {
		return v.(T)
	}
	v := compute()
	idx.memo.Store(k, v)
	return v
}

// classMatches is re's submatches in the class's own body (classBody).
func classMatches(idx *edgeIndex, re *regexp.Regexp, cls *core.SymbolRecord) [][]string {
	if cls == nil {
		return nil
	}
	return memoized(idx, re, cls.ID, func() [][]string {
		return re.FindAllStringSubmatch(classBody(idx, cls), -1)
	})
}

// maskedSymbolLines returns s.RawText masked (maskCode) and split into lines,
// memoized per symbol ID: the per-call-site line recoveries (receiver
// chains, argument lists, `new` namespaces) read one line of a body that
// may hold hundreds of call sites, and a comment or string on that line, or
// a block comment spanning it, must not read as the call.
func maskedSymbolLines(idx *edgeIndex, s *core.SymbolRecord) []string {
	if s == nil || s.RawText == "" {
		return nil
	}
	if idx != nil && s.ID != "" {
		if v, ok := idx.maskedLines.Load(s.ID); ok {
			return v.([]string)
		}
	}
	lines := strings.Split(maskCode(s.Language, s.RawText), "\n")
	if idx != nil && s.ID != "" {
		idx.maskedLines.Store(s.ID, lines)
	}
	return lines
}

// braceClassBodyTopLevel blanks masked text outside brace depth 1 of the
// first '{' that is not inside parens or brackets (a class annotation like
// `@JsonSubTypes({...})` comes before the body).
func braceClassBodyTopLevel(masked string) string {
	b := []byte(masked)
	open, paren := -1, 0
	for i, c := range b {
		if c == '(' || c == '[' {
			paren++
		} else if (c == ')' || c == ']') && paren > 0 {
			paren--
		} else if c == '{' && paren == 0 {
			open = i
			break
		}
	}
	if open < 0 {
		return ""
	}
	depth := 0
	for i := range b {
		c := b[i]
		if i <= open {
			if c != '\n' {
				b[i] = ' '
			}
			if i == open {
				depth = 1
			}
			continue
		}
		switch {
		case c == '{':
			depth++
			if depth == 2 {
				continue
			}
		case c == '}':
			depth--
			if depth == 1 {
				continue
			}
		}
		if depth != 1 && c != '\n' {
			b[i] = ' '
		}
	}
	return string(b)
}

// pyClassBodyTopLevel keeps the masked class text's body statements at the
// body's own indentation (the first indented line after the header), plus
// their continuation lines while a bracket is open; method bodies, nested
// class bodies, and the header are blanked. Docstrings are already spaces.
func pyClassBodyTopLevel(masked string) string {
	lines := strings.Split(masked, "\n")
	indent := -1
	open := 0 // bracket depth carried by a kept statement
	for i, line := range lines {
		blank := func() { lines[i] = strings.Repeat(" ", len(line)) }
		if i == 0 {
			blank()
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" {
			continue
		}
		lead := len(line) - len(trimmed)
		if open == 0 {
			if indent < 0 {
				indent = lead
			}
			if lead != indent {
				blank()
				continue
			}
		}
		for j := 0; j < len(trimmed); j++ {
			switch trimmed[j] {
			case '(', '[', '{':
				open++
			case ')', ']', '}':
				if open > 0 {
					open--
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

// splitParams splits a parameter or argument list (tsDeclParams) on
// top-level commas, judged on the list masked as lang: a `<`, `,` or paren
// inside a default-value string (`open: string = "<"`) or a comment neither
// opens a generic nor splits a group. The groups are slices of params.
func splitParams(lang, params string) []string {
	if !strings.ContainsAny(params, "\"'`/#") {
		return splitTopLevel(params, ',')
	}
	return splitTopLevelOf(params, maskCode(lang, params), ',')
}

// splitTopLevel splits on sep outside any (), [], {} nesting.
func splitTopLevel(s string, sep byte) []string {
	return splitTopLevelOf(s, s, sep)
}

// splitTopLevelOf splits s at the top-level seps of scan, a same-length
// view of s (s itself, or s masked).
func splitTopLevelOf(s, scan string, sep byte) []string {
	var out []string
	depth, angle, last := 0, 0, 0
	for i := 0; i < len(scan); i++ {
		switch scan[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case '<':
			// Generic argument list depth, tracked separately from
			// depth so an unbalanced '<'/'>' (a stray comparison —
			// this is never a real risk in a parameter or argument
			// list, but the floor guard below costs nothing) can't
			// desync the paren/bracket tracking it shares the loop
			// with. Every caller here parses a parameter, argument, or
			// type list, where '<'/'>' are always generic brackets —
			// "Function<Integer, T>" has an internal top-level-looking
			// comma that must NOT split the group.
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case sep:
			if depth == 0 && angle == 0 {
				out = append(out, s[last:i])
				last = i + 1
			}
		}
	}
	out = append(out, s[last:])
	return out
}

// bareTypeName reduces a type expression to its final identifier: "*pkg.Type"
// → "Type", "[]Foo" → "Foo", "...string" → "string". Composite types (func,
// map, chan, interface literals) return "".
func bareTypeName(t string) string {
	t = strings.TrimSpace(t)
	t = strings.TrimPrefix(t, "...")
	for strings.HasPrefix(t, "*") || strings.HasPrefix(t, "[]") {
		t = strings.TrimPrefix(t, "*")
		t = strings.TrimPrefix(t, "[]")
	}
	if i := strings.LastIndexByte(t, '.'); i >= 0 {
		t = t[i+1:]
	}
	if t == "" || strings.ContainsAny(t, "([{ )") || goTypeBlocklist[t] {
		return ""
	}
	return t
}

// findTypeSymbol locates the type declaration for a method's receiver type
// in the same package directory.
func findTypeSymbol(idx *edgeIndex, symbol *core.SymbolRecord) *core.SymbolRecord {
	dir := dirOf(symbol.FilePath)
	for _, cand := range namedSymbols(idx, symbol.ParentSymbol) {
		switch cand.Kind {
		case core.KindStruct, core.KindClass, core.KindType:
			if dirOf(cand.FilePath) == dir {
				return cand
			}
		}
	}
	return nil
}

// narrowByLocalType resolves a qualified call through the inferred type of
// its receiver variable. Three outcomes:
//
//   - methods on the inferred type exist among candidates → keep only those
//   - the inferred type is an interface → return its implementors as
//     dispatch targets (reduced confidence, decided by the caller)
//   - the type is known but no candidate belongs to it → drop everything;
//     the call targets a type we don't index
//
// An unknown qualifier leaves candidates untouched.
func narrowByLocalType(idx *edgeIndex, sat *interfaceSatisfaction, caller *core.SymbolRecord, localTypes map[string]string, qualifier, calleeName string, cands []*core.SymbolRecord, scope map[string]struct{}) (kept, dispatch []*core.SymbolRecord, decided bool) {
	if qualifier == "" || strings.HasSuffix(qualifier, "()") {
		return cands, nil, false
	}
	typ, ok := localTypes[qualifier]
	if !ok {
		return cands, nil, false
	}
	// A variable holding a class still narrows method calls to that class
	// (classmethods, attribute access through the class object).
	typ = strings.TrimPrefix(typ, "class:")
	if caller != nil && caller.Language == "python" {
		if base := strings.TrimPrefix(typ, "extern:"); (base == "BaseException" || base == "Exception") && !typeSymbolExists(idx, base) {
			// The runtime's exception base: a method it lacks is one of
			// our subclasses' (pyExceptionSubclassMembers).
			return pyExceptionSubclassMembers(idx, caller, base, calleeName, cands), nil, true
		}
	}
	if strings.HasPrefix(typ, "extern:") {
		// `private _xhr: any` — nothing of ours runs through it.
		return nil, nil, true
	}
	pool := cands
	if len(pool) == 0 {
		pool = globalCallableCandidates(idx, caller, calleeName)
	}
	byType := filterByParent(pool, typ)
	resolvedTypeFile := ""
	if caller != nil && tsFamilyLang(caller.Language) {
		resolvedTypeFile = tsResolveClassFile(idx, typ, caller.FilePath)
		byType = filterCandidatesByFile(byType, resolvedTypeFile)
		if len(byType) == 0 {
			// A function-valued field is the method (hono RegExpRouter:
			// `match: typeof match<...> = match`); calls through a receiver
			// of that class reach it, and nothing else.
			byType = tsFunctionFieldMembers(idx, typ, calleeName, resolvedTypeFile)
		}
	}
	if caller != nil && caller.Language == "java" {
		// A single-type import shadows a same-package type with the same
		// simple name. Scope intentionally contains both packages, so pin the
		// already type-matched methods to the explicit import here.
		byType = narrowByExplicitImport(idx, caller, typ, byType)
	}
	if caller != nil && caller.Language == "php" {
		byType = phpNarrowMethodsByImport(idx, caller, typ, byType)
	}
	if len(byType) == 0 && caller != nil && caller.Language == "csharp" {
		byType = csharpExtensionTargets(cands, typ)
	}
	if len(byType) == 0 && caller != nil && caller.Language == "swift" {
		// A protocol extension's member reaches every conforming type
		// (Files: folder.delete() runs `extension Location { func delete() }`
		// for Folder: Location).
		bases := swiftConformances(idx, typ, dirOf(caller.FilePath))
		for level := 0; level < 4 && len(bases) > 0 && len(byType) == 0; level++ {
			var next []string
			for _, b := range bases {
				byType = append(byType, filterByParent(pool, b)...)
				next = append(next, swiftConformances(idx, b, dirOf(caller.FilePath))...)
			}
			bases = next
		}
	}
	// Class-hierarchy dispatch: a receiver typed by a class or interface
	// runs whichever subtype's override the instance carries. The declared
	// method (byType) stays; the overrides and implementors join as
	// dispatch edges. Static declaration-binding oracles (javac, tsc,
	// Roslyn) cannot see these; the scorer skips reason=dispatch for
	// them, dynamic oracles (pytest, xdebug) count them.
	var lang string
	for _, c := range cands {
		lang = c.Language
		break
	}
	if lang == "" && caller != nil {
		lang = caller.Language
	}
	var targets []*core.SymbolRecord
	seenD := map[string]bool{}
	for _, m := range subclassOverrides(idx, lang, typ, calleeName, "") {
		if !seenD[m.ID] {
			seenD[m.ID] = true
			targets = append(targets, m)
		}
	}
	if sat != nil && !nominalImplementsLang(lang) {
		// Structural satisfaction is Go's and TypeScript's rule. A C# or
		// Java class with a same-shaped method that does not declare the
		// interface is no implementor: its method is not a dispatch target
		// (Other.Resolve beside DefaultResolver : IResolver). Declared
		// implementers arrive through subclassOverrides above.
		for _, iface := range idx.byName[strings.ToLower(typ)] {
			if iface.Kind != core.KindInterface || iface.Name != typ ||
				(caller != nil && !callLanguagesCompatible(caller.Language, iface.Language)) {
				continue
			}
			for _, m := range sat.implementorsFor(iface, calleeName) {
				if !seenD[m.ID] {
					seenD[m.ID] = true
					targets = append(targets, m)
				}
			}
		}
	}
	if len(targets) > maxDispatchFanout {
		targets = nil
	}
	if len(byType) == 0 && caller != nil && tsFamilyLang(caller.Language) {
		// TS: resolve the hierarchy from the declaration in the resolved
		// file, through export aliases (hono: Hono in hono.ts extends
		// HonoBase, which is hono-base.ts's own Hono re-exported under an
		// alias; walking by name alone picked hono-base.ts's Hono, found no
		// base, and dropped app.basePath(...) as decided-to-nothing).
		byType = typeOrInheritedMethodTargets(idx, caller, typ, calleeName, pool)
	}
	if len(byType) == 0 && lang == "python" {
		// Python bases resolve through the module each was imported from:
		// flask's public Blueprint subclasses the sansio Blueprint under an
		// alias, and the name-only walk below loops on "Blueprint" and
		// decides bp.route (Scaffold.route) to nothing.
		byType = pyInheritedTargets(idx, typ, pool)
		if len(byType) == 0 && len(targets) == 0 && pyTypeHasDynamicAttrs(idx, typ) {
			// A proxy type forwards members through __getattr__: leave the
			// call to name-based resolution instead of deciding it to nothing.
			return nil, nil, false
		}
	}
	if len(byType) == 0 {
		// The method may be inherited: a receiver typed FlaskProxy (a stub
		// subclass of Flask) calling make_response runs Flask's. Walk the
		// base classes; the nearest declaring ancestor wins.
		bases := baseClassesFor(idx, lang, typ, "")
		for level := 0; level < 4 && len(bases) > 0 && len(byType) == 0; level++ {
			var next []string
			for _, b := range bases {
				matches := filterByParent(pool, b)
				if caller != nil && tsFamilyLang(caller.Language) {
					baseFile := tsResolveClassFile(idx, b, resolvedTypeFile)
					matches = filterCandidatesByFile(matches, baseFile)
					if baseFile != "" {
						resolvedTypeFile = baseFile
					}
				}
				byType = append(byType, matches...)
				next = append(next, baseClassesFor(idx, lang, b, dirOf(resolvedTypeFile))...)
			}
			bases = next
		}
	}
	if len(byType) > 0 || len(targets) > 0 {
		return byType, targets, true
	}
	return nil, nil, true
}

func globalCallableCandidates(idx *edgeIndex, caller *core.SymbolRecord, name string) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, candidate := range idx.byName[strings.ToLower(name)] {
		if candidate.Name != name || candidate.ID == caller.ID ||
			!callLanguagesCompatible(caller.Language, candidate.Language) || !graphCallableSymbol(candidate) {
			continue
		}
		if hasModifier(candidate, "private") && candidate.ParentSymbol != caller.ParentSymbol {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

func filterCandidatesByFile(cands []*core.SymbolRecord, file string) []*core.SymbolRecord {
	if file == "" {
		return cands
	}
	out := cands[:0]
	for _, candidate := range cands {
		if candidate.FilePath == file {
			out = append(out, candidate)
		}
	}
	return out
}

func typeOrInheritedMethodTargets(idx *edgeIndex, caller *core.SymbolRecord, typ, name string, cands []*core.SymbolRecord) []*core.SymbolRecord {
	pool := cands
	if len(pool) == 0 {
		pool = globalCallableCandidates(idx, caller, name)
	}
	typeFile := ""
	if tsFamilyLang(caller.Language) {
		typeFile = tsResolveClassFile(idx, typ, caller.FilePath)
	}
	if own := filterCandidatesByFile(filterByParent(pool, typ), typeFile); len(own) > 0 {
		return own
	}
	bases := baseClassesFor(idx, caller.Language, typ, dirOf(typeFile))
	if tsFamilyLang(caller.Language) && typeFile != "" {
		// Two classes may share the name in one directory (hono: the public
		// Hono in hono.ts extends HonoBase; the base class in hono-base.ts
		// is also named Hono). The declaration in the resolved file decides.
		if inFile, ok := tsBaseClassesInFile(idx, typ, typeFile); ok {
			bases = inFile
		}
	}
	seen := map[string]bool{}
	for len(bases) > 0 {
		var next []string
		for _, base := range bases {
			if base == "" || seen[base] {
				continue
			}
			seen[base] = true
			baseFile := ""
			if tsFamilyLang(caller.Language) {
				baseFile = tsResolveClassFile(idx, base, typeFile)
				if baseFile == "" {
					// No class carries this name: it may be an import of an
					// export alias (hono.ts: `import { HonoBase } from
					// './hono-base'`, where hono-base.ts ends with
					// `export { Hono as HonoBase }`). The import still names
					// the file.
					if module, _, ok := idx.jsImportAlias(typeFile, base); ok {
						if files := idx.resolveRelativeImport(typeFile, module); len(files) > 0 {
							baseFile = files[0]
						}
					}
				}
			}
			if inherited := filterCandidatesByFile(filterByParent(pool, base), baseFile); len(inherited) > 0 {
				return inherited
			}
			if tsFamilyLang(caller.Language) {
				// Aliased base: the class is re-exported under the base's name
				// (`export { Hono as HonoBase }`), so no class carries it.
				// Take the method from the base's file, or -- when the import
				// does not name it -- from the files the subclass's file
				// imports, when exactly one class there declares it.
				files := map[string]bool{}
				if baseFile != "" {
					files[baseFile] = true
				} else {
					for module := range idx.fileImports[typeFile] {
						for _, f := range idx.resolveRelativeImport(typeFile, module) {
							files[f] = true
						}
					}
				}
				var inFile []*core.SymbolRecord
				owners := map[string]bool{}
				for _, cand := range pool {
					if files[cand.FilePath] && cand.ParentSymbol != "" {
						inFile = append(inFile, cand)
						owners[cand.FilePath+"\x00"+cand.ParentSymbol] = true
					}
				}
				if len(owners) == 1 {
					return inFile
				}
			}
			next = append(next, baseClassesFor(idx, caller.Language, base, dirOf(baseFile))...)
			if baseFile != "" {
				typeFile = baseFile
			}
		}
		bases = next
	}
	return nil
}

// nominalImplementsLang: languages where implementing an interface takes a
// declaration (implements / : I / conformance), not a matching method set.
func nominalImplementsLang(lang string) bool {
	switch lang {
	case "java", "csharp", "kotlin", "php", "swift", "scala", "cpp", "objc":
		return true
	}
	return false
}

func csharpExtensionTargets(cands []*core.SymbolRecord, receiverType string) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cand := range cands {
		params := tsDeclParams(cand.Language, cand.Signature)
		if params == "" {
			params = tsDeclParams(cand.Language, cand.RawText)
		}
		first := strings.TrimSpace(strings.SplitN(params, ",", 2)[0])
		fields := strings.Fields(first)
		if len(fields) >= 3 && fields[0] == "this" {
			ext := csNormalizeType(fields[1])
			if ext == receiverType {
				out = append(out, cand)
			}
		}
	}
	return out
}

// maxDispatchFanout bounds class-hierarchy dispatch through one typed
// receiver; beyond it the hierarchy is a framework root (every visitor,
// every node) and the edges say nothing about this call.
const maxDispatchFanout = 64

// goProducerSymbolExists reports whether the index holds any Go symbol of
// this name that a call could produce a value from: a function, a method, or
// a function-valued variable or field (gin's ginS: `var engine =
// sync.OnceValue(func() *gin.Engine {...})`, called as engine().Use). Only a
// name the project does not declare at all is another package's.
func goProducerSymbolExists(idx *edgeIndex, name string) bool {
	for _, cand := range namedSymbols(idx, name) {
		if cand.Language == "go" {
			return true
		}
	}
	return false
}

// tsFunctionFieldMembers returns typ's field members named name, declared in
// typ's file when known: TS classes implement methods as function-valued
// fields, and change-impact counts them in the family.
func tsFunctionFieldMembers(idx *edgeIndex, typ, name, typeFile string) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cand := range idx.byName[strings.ToLower(name)] {
		if cand.Name != name || cand.Kind != core.KindField || cand.ParentSymbol != typ || !tsFamilyLang(cand.Language) {
			continue
		}
		if typeFile != "" && cand.FilePath != typeFile {
			continue
		}
		out = append(out, cand)
	}
	return out
}
