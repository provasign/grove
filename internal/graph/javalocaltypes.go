package graph

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// javaFunctionalInterfaceArity maps a common JDK functional interface's
// bare (generic-stripped) name to its single abstract method's parameter
// count. Covers java.util.function.* plus the older Runnable/Callable/
// Comparator idioms; unlisted (including any custom @FunctionalInterface)
// returns unknown, which the caller treats as neutral rather than a guess.
var javaFunctionalInterfaceArityTable = map[string]int{
	"Runnable": 0, "Callable": 0, "Supplier": 0,
	"BooleanSupplier": 0, "IntSupplier": 0, "LongSupplier": 0, "DoubleSupplier": 0,
	"Function": 1, "Consumer": 1, "Predicate": 1, "UnaryOperator": 1,
	"IntFunction": 1, "LongFunction": 1, "DoubleFunction": 1,
	"ToIntFunction": 1, "ToLongFunction": 1, "ToDoubleFunction": 1,
	"IntConsumer": 1, "LongConsumer": 1, "DoubleConsumer": 1,
	"IntPredicate": 1, "LongPredicate": 1, "DoublePredicate": 1,
	"IntUnaryOperator": 1, "LongUnaryOperator": 1, "DoubleUnaryOperator": 1,
	"BiFunction": 2, "BiConsumer": 2, "BiPredicate": 2, "BinaryOperator": 2,
	"Comparator": 2, "IntBinaryOperator": 2, "LongBinaryOperator": 2, "DoubleBinaryOperator": 2,
	"ToIntBiFunction": 2, "ToLongBiFunction": 2, "ToDoubleBiFunction": 2,
	"ObjIntConsumer": 2, "ObjLongConsumer": 2, "ObjDoubleConsumer": 2,
}

func javaFunctionalInterfaceArity(paramType string) (int, bool) {
	n, ok := javaFunctionalInterfaceArityTable[paramType]
	return n, ok
}

// Java local type inference: parameter declarations ("final CharSequence
// seq" — type precedes name), typed locals, and field declarations from the
// class body. Same shallow, harness-bounded approach as the other languages.

var (
	// Type x = ... (typed local; also matches enhanced-for "for (Type x :"
	// and a declaration assigned later, `Map<K, V> map;` before a try).
	// The generic group tolerates one nesting level (JsonDeserializer<Enum<?>>,
	// Map<String, List<T>>) — regexes can't balance arbitrarily, one level
	// covers real declarations.
	javaLocalDeclRe = regexp.MustCompile(`\b([A-Z]\w*)(?:<[^<>]*(?:<[^<>]*>[^<>]*)*>)?(?:\[\])?\s+(\w+)\s*[=:);]`)
	// typed local including primitives and arrays, for overload matching:
	// anchored to statement starts so "return x =" / cast fragments can't
	// masquerade as declarations
	javaTypedLocalRe = regexp.MustCompile(`(?m)(?:^|[;{()]\s*)\s*(?:final\s+)?((?:boolean|byte|char|short|int|long|float|double|[A-Z][\w.]*)(?:<[^<>]*>)?(?:\[\])?)\s+(\w+)\s*[=;]`)
	// field declaration line in a class body; run only over classBody
	// (masked, member bodies blanked)
	javaFieldRe = regexp.MustCompile(`(?m)^\s+(?:@[\w.]+(?:\([^)]*\))?\s+)*(?:(?:public|private|protected|static|final|transient|volatile)\s+)*([A-Z]\w*)(?:<[^<>]*(?:<[^<>]*>[^<>]*)*>)?(?:\[\])?\s+(\w+)\s*[;=]`)
	// Type prefix for an indexed field symbol. The symbol already supplies the
	// declarator name, so this deliberately accepts a comma after the first
	// declarator: `JsonSerializer<Object> key, value;` gives both indexed field
	// symbols the same raw declaration and therefore the same receiver type.
	javaIndexedFieldTypeRe = regexp.MustCompile(`(?m)^\s+(?:@[\w.]+(?:\([^)]*\))?\s+)*(?:(?:public|private|protected|static|final|transient|volatile)\s+)*((?:boolean|byte|char|short|int|long|float|double|[A-Z]\w*)(?:<[^<>]*(?:<[^<>]*>[^<>]*)*>)?(?:\[\])?)\s+\w+\s*[,;=]`)
	javaQualifiedCallRe    = regexp.MustCompile(`\b([A-Za-z_]\w*)(?:\s*\[[^\]\n]+\])?\s*\.\s*([A-Za-z_]\w*)\s*\(`)
)

func javaIndexedFieldType(raw string) string {
	if strings.ContainsAny(raw, "/\"'") {
		// `@Named("a)b")` would end the annotation's arguments early.
		raw = maskCode("java", raw)
	}
	m := javaIndexedFieldTypeRe.FindStringSubmatch(" " + strings.TrimSpace(raw))
	if m == nil {
		return ""
	}
	return m[1]
}

// javaClassFields records one Java class's own field name → bare type into
// out (names already present win). Indexed field symbols come first: they
// keep every declarator of `Foo a, b;`. The masked top-level class body
// (classBody) then fills names with no field symbol; a method-local or a
// commented-out declaration is never at that level.
func javaClassFields(idx *edgeIndex, cls *core.SymbolRecord, className string, out map[string]string) {
	fields := memoized(idx, "java-fields\x00"+className, cls.ID, func() map[string]string {
		own := map[string]string{}
		if idx != nil {
			for _, f := range idx.byFile[cls.FilePath] {
				if f.Kind != core.KindField || (f.ParentSymbol != className && f.ParentSymbol != cls.Name && f.ParentSymbol != cls.QualifiedName) {
					continue
				}
				if _, exists := own[f.Name]; exists {
					continue
				}
				if t := javaBareType(javaIndexedFieldType(f.RawText)); t != "" {
					own[f.Name] = t
				}
			}
		}
		for _, m := range javaFieldRe.FindAllStringSubmatch(classBody(idx, cls), -1) {
			if t := javaBareType(m[1]); t != "" {
				if _, exists := own[m[2]]; !exists {
					own[m[2]] = t
				}
			}
		}
		return own
	})
	for name, t := range fields {
		if _, exists := out[name]; !exists {
			out[name] = t
		}
	}
}

// javaArgTypes infers identifier → raw type token (primitives and arrays
// preserved: "long[]", "int") for overload matching, from parameters and
// typed locals. Distinct from javaLocalTypes, which normalizes to indexable
// class names for receiver narrowing.
func javaArgTypes(idx *edgeIndex, symbol *core.SymbolRecord) map[string]string {
	out := map[string]string{}
	record := func(typ, name string) {
		typ = strings.TrimSpace(typ)
		if i := strings.IndexByte(typ, '<'); i > 0 {
			typ = typ[:i] + typ[strings.IndexByte(typ, '>')+1:]
		}
		typ = strings.ReplaceAll(typ, "...", "[]")
		if j := strings.LastIndexByte(typ, '.'); j >= 0 {
			arr := strings.HasSuffix(typ, "[]")
			typ = strings.TrimSuffix(typ[j+1:], "[]")
			if arr {
				typ += "[]"
			}
		}
		if typ != "" && name != "" {
			out[name] = typ
		}
	}
	if params := tsDeclParams("java", javaDeclSource(symbol)); params != "" {
		for _, g := range splitParams("java", params) {
			fields := strings.Fields(javaCollapseGenericSpaces(strings.TrimSpace(g)))
			for len(fields) > 2 || (len(fields) == 2 && (fields[0] == "final" || strings.HasPrefix(fields[0], "@"))) {
				fields = fields[1:]
			}
			if len(fields) == 2 {
				record(fields[0], fields[1])
			}
		}
	}
	if symbol.RawText != "" {
		body := maskCode(symbol.Language, symbol.RawText)
		if i := strings.IndexByte(body, '{'); i >= 0 {
			body = body[i+1:]
		}
		for _, m := range javaTypedLocalRe.FindAllStringSubmatch(body, -1) {
			record(m[1], m[2])
		}
	}
	// Fields of the enclosing class (then its ancestors), lowest
	// precedence: `.append(AT_SIGN)` where `private static final char
	// AT_SIGN` picks append(char) over the other dozen overloads.
	if idx != nil && symbol.ParentSymbol != "" {
		seen := map[string]bool{}
		classes := []string{symbol.ParentSymbol}
		for level := 0; level < 4 && len(classes) > 0; level++ {
			var next []string
			for _, className := range classes {
				if className == "" || seen[className] {
					continue
				}
				seen[className] = true
				if cls := javaOwnerType(idx, className, symbol.FilePath); cls != nil {
					// Indexed field symbols, not a regex over the class
					// text: that also matched method locals and typed a
					// caller's `ctor` from an unrelated method's local.
					for _, f := range idx.byFile[cls.FilePath] {
						if f.Kind != core.KindField || (f.ParentSymbol != className && f.ParentSymbol != cls.Name && f.ParentSymbol != cls.QualifiedName) {
							continue
						}
						if _, exists := out[f.Name]; exists {
							continue
						}
						if typ := javaIndexedFieldType(f.RawText); typ != "" {
							record(typ, f.Name)
						}
					}
				}
				next = append(next, baseClassesInFileFor(idx, "java", className, symbol.FilePath)...)
			}
			classes = next
		}
	}
	return out
}

// javaDeclSource returns the text to parse a Java declaration's head from,
// with leading annotations and comments removed. `@SuppressWarnings("unchecked")`
// on the line before the method made the annotation's parens the "parameter
// list" (and the Signature — the first line — was the annotation alone),
// so every such method parsed as ("unchecked") and slipped through
// overload narrowing as neutral. Prefers the raw text; falls back to the
// signature when the raw text is absent. The annotations are skipped on
// masked text, so a comment inside an annotation's arguments (a quote or
// paren in it) cannot end them early.
func javaDeclSource(s *core.SymbolRecord) string {
	src := s.RawText
	if src == "" {
		src = s.Signature
	}
	// Masking is a forward pass, so a prefix masks exactly as the whole
	// text would; annotations rarely run past the first couple of KB.
	const prefix = 2048
	if len(src) > prefix {
		if off, ok := javaDeclStart(maskCode("java", src[:prefix])); ok {
			return src[off:]
		}
	}
	off, _ := javaDeclStart(maskCode("java", src))
	return src[off:]
}

// javaDeclStart returns the offset in masked of the first byte after the
// leading whitespace and annotations; ok is false when an annotation's
// argument list does not close within masked (the offset is then that
// annotation's start).
func javaDeclStart(masked string) (int, bool) {
	pos := 0
	for {
		for pos < len(masked) && (masked[pos] == ' ' || masked[pos] == '\t' || masked[pos] == '\r' || masked[pos] == '\n') {
			pos++
		}
		if pos >= len(masked) || masked[pos] != '@' {
			return pos, true
		}
		i := pos + 1
		for i < len(masked) && (masked[i] == '.' || masked[i] == '_' || masked[i] == '$' ||
			(masked[i] >= 'a' && masked[i] <= 'z') || (masked[i] >= 'A' && masked[i] <= 'Z') || (masked[i] >= '0' && masked[i] <= '9')) {
			i++
		}
		j := i
		for j < len(masked) && (masked[j] == ' ' || masked[j] == '\t') {
			j++
		}
		if j < len(masked) && masked[j] == '(' {
			depth := 0
			k := j
			for ; k < len(masked); k++ {
				switch masked[k] {
				case '(':
					depth++
				case ')':
					depth--
				}
				if depth == 0 {
					break
				}
			}
			if k >= len(masked) {
				return pos, false
			}
			i = k + 1
		}
		pos = i
	}
}

// javaParamTypes parses a candidate's declared parameter type tokens.
// javaCollapseGenericSpaces removes whitespace that occurs at angle-bracket
// depth > 0, so "Function<Integer, T>" tokenizes as one field the same as
// the no-space style "Function<Integer,T>" does.
func javaCollapseGenericSpaces(s string) string {
	if !strings.ContainsAny(s, "<") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		}
		if depth > 0 && (c == ' ' || c == '\t') {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func javaParamTypes(s *core.SymbolRecord) []string {
	src := javaDeclSource(s)
	params := tsDeclParams("java", src)
	if params == "" {
		return nil
	}
	var out []string
	for _, g := range splitParams("java", params) {
		// strings.Fields splits on ANY whitespace: "Function<Integer, T>
		// allocator" (the conventional space-after-comma generic style)
		// tore into four fields ("Function<Integer,", "T>", "allocator")
		// instead of two, and the strip-loop below then discarded the
		// wrong ones — misparsing the type as "T>" and silently
		// defeating overload disambiguation for every multi-arg-generic
		// parameter (Function/BiFunction/Map/... with a space after the
		// comma). Collapse whitespace INSIDE angle brackets first so the
		// generic argument list can never split a field.
		fields := strings.Fields(javaCollapseGenericSpaces(strings.TrimSpace(g)))
		for len(fields) > 2 || (len(fields) == 2 && (fields[0] == "final" || strings.HasPrefix(fields[0], "@"))) {
			fields = fields[1:]
		}
		if len(fields) != 2 {
			return nil
		}
		typ := fields[0]
		if i := strings.IndexByte(typ, '<'); i > 0 && strings.Contains(typ, ">") {
			typ = typ[:i] + typ[strings.LastIndexByte(typ, '>')+1:]
		}
		typ = strings.ReplaceAll(typ, "...", "[]")
		if j := strings.LastIndexByte(strings.TrimSuffix(typ, "[]"), '.'); j >= 0 {
			arr := strings.HasSuffix(typ, "[]")
			typ = strings.TrimSuffix(typ, "[]")[j+1:]
			if arr {
				typ += "[]"
			}
		}
		out = append(out, typ)
	}
	return out
}

// narrowOverloadsByArgTypes drops candidates whose declared parameter types
// CONFLICT with known argument types. Candidates stay when evidence is
// neutral: unparseable params, varargs, type variables, and widening-prone
// supertypes (a String argument legally binds a CharSequence parameter).
// If everything conflicts, nothing is dropped — conflict evidence narrows,
// its absence never decides.
func narrowOverloadsByArgTypes(cands []*core.SymbolRecord, args []string, argTypes map[string]string) []*core.SymbolRecord {
	if len(cands) < 2 || len(args) == 0 || len(argTypes) == 0 {
		return cands
	}
	var kept, exact, unparsed []*core.SymbolRecord
	for _, cand := range cands {
		paramTypes := javaParamTypes(cand)
		if paramTypes == nil {
			kept = append(kept, cand) // unparseable: neutral
			unparsed = append(unparsed, cand)
			continue
		}
		variadic := javaVariadic(cand)
		if len(paramTypes) != len(args) && !(variadic && len(args) >= len(paramTypes)-1) {
			kept = append(kept, cand) // arity mismatch only argc lets through: neutral
			continue
		}
		conflict := false
		allExact := !variadic // javac binds varargs last (phase 3): never "exact"
		for i, argName := range args {
			pi := i
			if pi >= len(paramTypes) {
				pi = len(paramTypes) - 1 // extra varargs elements bind the last param
			}
			if argName == "" {
				allExact = false
				continue
			}
			var argType string
			lambdaArity := -1
			if argName[0] == '#' {
				if strings.HasPrefix(argName, "#lambda:") {
					if n, err := strconv.Atoi(argName[len("#lambda:"):]); err == nil {
						lambdaArity = n
					}
					argType = "lambda"
				} else {
					argType = javaNormalizeTypeToken(argName[1:])
				}
			} else if strings.HasPrefix(argName, "call:") {
				t, known := argTypes[argName] // pre-resolved return type
				if !known {
					allExact = false
					continue
				}
				argType = t
			} else {
				t, known := argTypes[argName]
				if !known {
					allExact = false
					continue
				}
				argType = t
			}
			if paramTypes[pi] == argType {
				continue
			}
			if javaBoxingPair(argType, paramTypes[pi]) {
				allExact = false // Integer → int binds, but only after phase 1
				continue
			}
			if variadic && pi == len(paramTypes)-1 && paramTypes[pi] == argType+"[]" {
				// insert(0, array, element) binds insert(int, byte[], byte...):
				// a lone element is a legal varargs call, not a conflict.
				continue
			}
			allExact = false
			if argType == "lambda" && lambdaArity >= 0 {
				if want, known := javaFunctionalInterfaceArity(paramTypes[pi]); known && want != lambdaArity {
					// Same-arity overloads differing only by functional-
					// interface shape (arraycopy's Function<Integer,T> vs
					// Supplier<T> allocator): the lambda's own bound
					// parameter count picks the one overload javac would
					// bind, the same signal a real compiler uses.
					conflict = true
					break
				}
			}
			if javaShapeMismatch(argType, paramTypes[pi], cand) ||
				(argType != "lambda" && !javaWildcardParam(paramTypes[pi], cand) &&
					!javaLiteralCompatible(argType, paramTypes[pi], argName[0] == '#')) {
				conflict = true
				break
			}
		}
		if !conflict {
			kept = append(kept, cand)
			if allExact {
				exact = append(exact, cand)
			}
		}
	}
	if len(kept) == 0 {
		return cands
	}
	// javac's first applicability phase (no boxing, no varargs) wins when it
	// finds a match: an overload whose every parameter equals the known
	// argument types beats the wildcard/boxing-compatible siblings ON THE
	// SAME TYPE (clone(float[]) over clone(T[]); append(String, boolean)
	// over append(String, Object)). Overloads live per declaring type and
	// receiver narrowing runs after this, so an exact match on Strings must
	// not evict StringUtils.isEmpty(CharSequence). Unparseable candidates
	// ride along — they might be the exact one.
	if len(exact) == 0 {
		return kept
	}
	exactOn := map[string]bool{}
	for _, c := range exact {
		exactOn[c.ParentSymbol] = true
	}
	isExact := map[*core.SymbolRecord]bool{}
	for _, c := range exact {
		isExact[c] = true
	}
	isUnparsed := map[*core.SymbolRecord]bool{}
	for _, c := range unparsed {
		isUnparsed[c] = true
	}
	var out []*core.SymbolRecord
	for _, c := range kept {
		if isExact[c] || isUnparsed[c] || !exactOn[c.ParentSymbol] {
			out = append(out, c)
		}
	}
	return out
}

// javaPrimitiveArrayMismatch reports the one widening that never happens:
// a primitive array (int[]) is not an Object[] and cannot instantiate a
// type-variable array (T[]), so it conflicts with any reference-array
// parameter — the wildcard rule would otherwise let clone(T[]) and
// indexOf(Object[], Object) absorb every primitive-array call.
// javaVariadic reports whether the callable's last parameter is declared
// with "..."; javaParamTypes flattens it to "[]" for comparison.
func javaVariadic(s *core.SymbolRecord) bool {
	return strings.Contains(tsDeclParams("java", javaDeclSource(s)), "...")
}

// javaShapeMismatch reports bindings the wildcard rule must not rescue:
// an array argument binds only an array, Object, or a type variable (never
// Collection/Iterable/CharSequence — String[] is not a Collection); a
// known non-array reference (Object, String, Set) never binds an array
// parameter; a lambda binds only a functional interface — no primitive,
// array, or String slot.
func javaShapeMismatch(argType, paramType string, cand *core.SymbolRecord) bool {
	if javaPrimitiveArrayMismatch(argType, paramType) {
		return true
	}
	argArr := strings.HasSuffix(argType, "[]")
	parArr := strings.HasSuffix(paramType, "[]")
	if argType == "lambda" {
		return parArr || javaIsPrimitive(paramType) || paramType == "String"
	}
	if argArr && !parArr {
		return paramType != "Object" && !javaTypeVariable(paramType, cand)
	}
	if !argArr && parArr && !javaIsPrimitive(argType) {
		return !javaTypeVariable(argType, cand) // a T argument may itself be an array
	}
	return false
}

// javaBoxingPair reports a primitive/wrapper pair (int/Integer) in either
// direction — legal through boxing, so never a conflict; not exact either.
func javaBoxingPair(a, b string) bool {
	box := map[string]string{"int": "Integer", "long": "Long", "short": "Short", "byte": "Byte",
		"char": "Character", "float": "Float", "double": "Double", "boolean": "Boolean"}
	return box[a] == b || box[b] == a
}

// javaTypeVariable reports whether t is a type variable: declared on the
// candidate, or a bare single capital by convention.
func javaTypeVariable(t string, cand *core.SymbolRecord) bool {
	bare := strings.TrimSuffix(t, "[]")
	if len(bare) == 1 && bare[0] >= 'A' && bare[0] <= 'Z' {
		return true
	}
	for _, tp := range cand.TypeParameters {
		if tp == bare {
			return true
		}
	}
	return false
}

func javaPrimitiveArrayMismatch(argType, paramType string) bool {
	if !strings.HasSuffix(argType, "[]") || !strings.HasSuffix(paramType, "[]") {
		return false
	}
	if !javaIsPrimitive(strings.TrimSuffix(argType, "[]")) {
		return false
	}
	return !javaIsPrimitive(strings.TrimSuffix(paramType, "[]"))
}

func javaIsPrimitive(t string) bool {
	switch t {
	case "int", "long", "short", "byte", "char", "float", "double", "boolean":
		return true
	}
	return false
}

// javaNormalizeTypeToken reduces a cast/declared type token to the bare
// comparison form used by javaParamTypes (last dotted segment, arrays kept).
func javaNormalizeTypeToken(t string) string {
	t = strings.TrimSpace(t)
	arr := strings.HasSuffix(t, "[]")
	t = strings.TrimSuffix(t, "[]")
	if j := strings.LastIndexByte(t, '.'); j >= 0 {
		t = t[j+1:]
	}
	if arr {
		t += "[]"
	}
	return t
}

// javaResolveCallReturnTypes resolves "call:name" argument markers to the
// called function's declared return type, when the name resolves to
// declarations that all agree on it.
func javaResolveCallReturnTypes(idx *edgeIndex, args []string, scope map[string]struct{}, argTypes map[string]string) {
	for _, a := range args {
		if !strings.HasPrefix(a, "call:") {
			continue
		}
		if _, done := argTypes[a]; done {
			continue
		}
		name := a[len("call:"):]
		ret := ""
		agree := true
		for _, cand := range idx.byName[strings.ToLower(name)] {
			if cand.Name != name {
				continue
			}
			if cand.Kind != core.KindFunction && cand.Kind != core.KindMethod {
				continue
			}
			if _, ok := scope[cand.FilePath]; !ok {
				continue
			}
			r := javaReturnType(cand)
			if r == "" {
				agree = false
				break
			}
			if ret == "" {
				ret = r
			} else if ret != r {
				agree = false
				break
			}
		}
		if agree && ret != "" {
			argTypes[a] = ret
		} else if ret == "" && agree {
			// No in-repo declaration: a handful of JDK methods have one
			// return type everywhere (getName/toString → String, size →
			// int, invoke/get → Object). Only names whose type is the same
			// on every JDK class are listed.
			if t, ok := jdkReturnTypes[name]; ok {
				argTypes[a] = t
			}
		}
	}
}

var jdkReturnTypes = map[string]string{
	"getName": "String", "toString": "String", "getSimpleName": "String", "getMessage": "String",
	"toLowerCase": "String", "toUpperCase": "String", "trim": "String", "substring": "String",
	"name": "String", "getClass": "Class", "size": "int", "length": "int", "hashCode": "int",
	"indexOf": "int", "ordinal": "int", "invoke": "Object", "getKey": "Object", "getValue": "Object",
	"isEmpty": "boolean", "equals": "boolean", "contains": "boolean", "startsWith": "boolean",
	"endsWith": "boolean", "matches": "boolean", "hasNext": "boolean", "charAt": "char",
	"intValue": "int", "longValue": "long", "doubleValue": "double", "booleanValue": "boolean",
	"getBytes": "byte[]", "toCharArray": "char[]", "getType": "Class", "getReturnType": "Class",
	"getParameterTypes": "Class[]", "getDeclaringClass": "Class", "getModifiers": "int",
	"getMatchingProperty": "String", "getMatchingIndex": "int",
}

// javaCallResultTypes resolves a "name()" qualifier to the set of declared
// return types of the inner call. AST call sites retain only that inner name,
// not its receiver, so a repo-wide name match is unsafe: List.stream() was
// being bound to unrelated in-repo Streams.stream() methods and then to every
// FailableStream.filter/collect downstream. Bind only declarations owned by
// the caller's class (or ancestors), or by an explicit Type.name(...) on the
// source line. An unparseable return on any surviving declaration yields nil:
// a partial set binds the wrong overload with the same confidence as a full
// one.
func javaCallResultTypes(idx *edgeIndex, qualifier string, scope map[string]struct{}, symbol *core.SymbolRecord, cs core.CallSite) map[string]bool {
	name := strings.TrimSuffix(qualifier, "()")
	var candidates []*core.SymbolRecord
	for _, cand := range idx.byName[strings.ToLower(name)] {
		if cand.Name != name {
			continue
		}
		if cand.Kind != core.KindFunction && cand.Kind != core.KindMethod {
			continue
		}
		if _, ok := scope[cand.FilePath]; !ok {
			continue
		}
		candidates = append(candidates, cand)
	}
	candidates = javaCallResultOwners(idx, candidates, name, symbol, cs)
	var rets map[string]bool
	for _, cand := range candidates {
		r := javaReturnType(cand)
		if r == "" {
			return nil
		}
		if rets == nil {
			rets = map[string]bool{}
		}
		rets[r] = true
	}
	return rets
}

func javaCallResultOwners(idx *edgeIndex, candidates []*core.SymbolRecord, name string, symbol *core.SymbolRecord, cs core.CallSite) []*core.SymbolRecord {
	if len(candidates) == 0 || symbol == nil {
		return nil
	}
	if cs.Line <= 0 || symbol.Span.Start <= 0 {
		return nil
	}
	off := cs.Line - symbol.Span.Start
	lines := maskedSymbolLines(idx, symbol)
	if off < 0 || off >= len(lines) {
		return nil
	}
	explicit := map[string]bool{}
	localTypes := javaLocalTypes(idx, symbol)
	for _, match := range javaQualifiedCallRe.FindAllStringSubmatch(lines[off], -1) {
		if match[2] == name {
			receiver := match[1]
			if typ := localTypes[receiver]; typ != "" {
				explicit[typ] = true
			} else if receiver != "this" && receiver != "super" {
				explicit[receiver] = true
			}
		}
	}
	if qualified := javaMethodsOwnedBy(candidates, explicit); len(qualified) > 0 {
		return qualified
	}

	owners := map[string]bool{symbol.ParentSymbol: true}
	level := map[string]bool{symbol.ParentSymbol: true}
	for depth := 0; depth < 4 && len(level) > 0; depth++ {
		next := map[string]bool{}
		for owner := range level {
			for _, base := range baseClassesInFileFor(idx, "java", owner, symbol.FilePath) {
				if !owners[base] {
					owners[base] = true
					next[base] = true
				}
			}
		}
		level = next
	}
	return javaMethodsOwnedBy(candidates, owners)
}

func javaMethodsOwnedBy(candidates []*core.SymbolRecord, owners map[string]bool) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cand := range candidates {
		if owners[cand.ParentSymbol] {
			out = append(out, cand)
		}
	}
	return out
}

// javaMethodsOfTypes finds the methods named name declared on any of the
// given types (or, when none declares it, on their base classes), ignoring
// the import scope. A call-result receiver's type never has to be imported
// by the calling file — `ConfigManager.getProtocol(url).getTriple()` names
// ConfigManager and TripleConfig but not ProtocolConfig — so the scope walk
// that bounds every other resolution has no way to reach the target.
func javaMethodsOfTypes(idx *edgeIndex, types map[string]bool, name string, dir string) []*core.SymbolRecord {
	var cands []*core.SymbolRecord
	for _, cand := range idx.byName[strings.ToLower(name)] {
		if cand.Name == name && cand.Kind == core.KindMethod {
			cands = append(cands, cand)
		}
	}
	level := types
	for depth := 0; depth < 4 && len(level) > 0; depth++ {
		var out []*core.SymbolRecord
		next := map[string]bool{}
		for t := range level {
			out = append(out, filterByParent(cands, t)...)
			for _, b := range baseClassesFor(idx, "java", t, dir) {
				next[b] = true
			}
		}
		if len(out) > 0 {
			return out
		}
		level = next
	}
	return nil
}

// javaReturnType parses the declared return type token from a method
// signature ("public static boolean[] clone(final boolean[] array)").
func javaReturnType(s *core.SymbolRecord) string {
	src := javaDeclSource(s)
	head := src
	if i := strings.IndexByte(head, '('); i >= 0 {
		head = head[:i]
	}
	fields := strings.Fields(head)
	if len(fields) < 2 {
		return ""
	}
	// last field is the method name; the one before it is the return type
	typ := fields[len(fields)-2]
	switch typ {
	case "public", "private", "protected", "static", "final", "void", "abstract", "synchronized", "native", "default":
		return ""
	}
	if strings.HasPrefix(typ, "<") || strings.HasPrefix(typ, "@") {
		return ""
	}
	if i := strings.IndexByte(typ, '<'); i > 0 {
		end := strings.LastIndexByte(typ, '>')
		if end > i {
			typ = typ[:i] + typ[end+1:]
		} else {
			return ""
		}
	}
	return javaNormalizeTypeToken(typ)
}

// javaLiteralCompatible reports whether a literal of type lit can bind a
// parameter of type param through Java's implicit conversions (widening,
// boxing). Identifier-typed args use exact matching; literals widen.
func javaLiteralCompatible(lit, param string, isLiteral bool) bool {
	if !isLiteral {
		return false
	}
	compat := map[string][]string{
		"int":     {"int", "long", "float", "double", "short", "byte", "Integer"},
		"long":    {"long", "float", "double", "Long"},
		"float":   {"float", "double", "Float"},
		"double":  {"double", "Double"},
		"char":    {"char", "int", "long", "float", "double", "Character"},
		"boolean": {"boolean", "Boolean"},
		"String":  {"String"},
	}
	for _, ok := range compat[lit] {
		if param == ok {
			return true
		}
	}
	return false
}

// javaWildcardParam reports whether a parameter type can legally bind many
// argument types: generic type variables and the supertypes overload sets
// commonly widen through.
func javaWildcardParam(paramType string, cand *core.SymbolRecord) bool {
	bare := strings.TrimSuffix(paramType, "[]")
	if len(bare) == 1 && bare[0] >= 'A' && bare[0] <= 'Z' {
		return true // type variable by convention (T, K, V, E...)
	}
	for _, tp := range cand.TypeParameters {
		if tp == bare {
			return true
		}
	}
	switch bare {
	case "Object", "CharSequence", "Number", "Comparable", "Iterable", "Collection", "Map":
		return true
	}
	return false
}

// javaBareType reduces a Java type token to an indexable class name.
func javaBareType(t string) string {
	t = strings.TrimSpace(t)
	if i := strings.IndexByte(t, '<'); i > 0 {
		t = t[:i]
	}
	t = strings.TrimSuffix(t, "[]")
	t = strings.TrimSuffix(t, "...")
	if i := strings.LastIndexByte(t, '.'); i >= 0 {
		t = t[i+1:]
	}
	if t == "" || strings.ContainsAny(t, "<>[]() ,") || t[0] < 'A' || t[0] > 'Z' {
		return ""
	}
	return t
}

// javaOwnerType resolves both simple and nested parent identities. Astkit uses
// qualified parents for nested methods (`Outer.Builder`) while the name index
// is keyed by the declaration's simple name (`Builder`).
// javaExtendsUnresolvedExternally reports whether className's own extends
// clause names a base type Grove cannot find indexed in the repo (a JDK or
// other external superclass) — positive evidence that an otherwise
// unresolvable bare call belongs to that unseen base, not to a same-package
// sibling's unrelated method of the same name.
func javaExtendsUnresolvedExternally(idx *edgeIndex, className, preferFile string) bool {
	owner := javaOwnerType(idx, className, preferFile)
	if owner == nil {
		return false
	}
	supers := classExtendsNames(owner)
	if len(supers) == 0 {
		return false
	}
	for _, base := range supers {
		if javaOwnerType(idx, base, preferFile) != nil {
			return false // at least one base resolves in-repo
		}
	}
	return true
}

func javaOwnerType(idx *edgeIndex, className, preferFile string) *core.SymbolRecord {
	if idx == nil || className == "" {
		return nil
	}
	simple := className
	if dot := strings.LastIndexByte(simple, '.'); dot >= 0 {
		simple = simple[dot+1:]
	}
	var first *core.SymbolRecord
	for _, cls := range idx.byName[strings.ToLower(simple)] {
		switch cls.Kind {
		case core.KindClass, core.KindEnum, core.KindInterface:
		default:
			continue
		}
		if cls.Name != simple && cls.QualifiedName != className {
			continue
		}
		if cls.QualifiedName == className || cls.FilePath == preferFile {
			return cls
		}
		if first == nil {
			first = cls
		}
	}
	return first
}

// javaLocalTypes infers identifier → type for one Java callable.
func javaLocalTypes(idx *edgeIndex, symbol *core.SymbolRecord) map[string]string {
	out := map[string]string{}

	// Fields, own class then ancestors (lowest precedence).
	if symbol.ParentSymbol != "" {
		seen := map[string]bool{}
		classes := []string{symbol.ParentSymbol}
		for level := 0; level < 4 && len(classes) > 0; level++ {
			var next []string
			for _, className := range classes {
				if className == "" || seen[className] {
					continue
				}
				seen[className] = true
				if cls := javaOwnerType(idx, className, symbol.FilePath); cls != nil {
					javaClassFields(idx, cls, className, out)
				}
				next = append(next, baseClassesInFileFor(idx, "java", className, symbol.FilePath)...)
			}
			classes = next
		}
	}

	// A lambda or local class member sees the parameters and locals of the
	// method it is written in (effectively-final captures), above fields.
	// The lambda symbol is parented to the class, so the method is found by
	// span. These used to arrive by accident, through a field map that
	// regexed every method body of the class.
	if outer := enclosingCallable(idx, symbol); outer != nil {
		for name, typ := range javaLocalTypes(idx, outer) {
			out[name] = typ
		}
	}

	// Parameters: "Type name" pairs from the declaration's paren group.
	if params := tsDeclParams("java", javaDeclSource(symbol)); params != "" {
		for _, g := range splitParams("java", params) {
			// "Table<R, C, V> table" is one type token, as in javaParamTypes.
			fields := strings.Fields(javaCollapseGenericSpaces(strings.TrimSpace(g)))
			// Drop modifiers and annotations: "final @Nullable CharSequence seq"
			for len(fields) > 2 || (len(fields) == 2 && (fields[0] == "final" || strings.HasPrefix(fields[0], "@"))) {
				fields = fields[1:]
			}
			if len(fields) != 2 {
				continue
			}
			if t := javaBareType(fields[0]); t != "" {
				out[fields[1]] = t
			}
		}
	}

	// Typed locals in the body (highest precedence).
	if symbol.RawText != "" {
		body := maskCode(symbol.Language, symbol.RawText)
		// Skip the declaration header so parameters aren't re-parsed with
		// the wrong regex.
		if i := strings.IndexByte(body, '{'); i >= 0 {
			body = body[i+1:]
		}
		for _, m := range javaLocalDeclRe.FindAllStringSubmatch(body, -1) {
			if t := javaBareType(m[1]); t != "" {
				out[m[2]] = t
			}
		}
	}
	delete(out, "this")
	return out
}

// enclosingCallable returns the narrowest method, constructor or function in
// the symbol's file whose span strictly contains it, or nil.
func enclosingCallable(idx *edgeIndex, symbol *core.SymbolRecord) *core.SymbolRecord {
	var best *core.SymbolRecord
	for _, cand := range idx.byFile[symbol.FilePath] {
		if cand.ID == symbol.ID {
			continue
		}
		switch cand.Kind {
		case core.KindMethod, core.KindConstructor, core.KindFunction:
		default:
			continue
		}
		if cand.Span.Start > symbol.Span.Start || cand.Span.End < symbol.Span.End ||
			cand.Span.Start == symbol.Span.Start && cand.Span.End == symbol.Span.End {
			continue
		}
		if best == nil || cand.Span.End-cand.Span.Start < best.Span.End-best.Span.Start {
			best = cand
		}
	}
	return best
}
