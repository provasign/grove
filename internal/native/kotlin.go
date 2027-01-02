package native

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/csrefs"
	"github.com/provasign/grove/internal/ktrefs"
	"github.com/provasign/grove/internal/regular"
)

// kotlinAnalyzer records Kotlin's references to libraries from the source
// and the build's classpath: every place a file names a library type, and
// the members it reaches through those types, through values declared with
// them, and through what those members return (read from the classpath's
// class files). Keys are javac's ("jvm:<package>#<Type.member>", the
// declaring class), so a Java library's change finds Kotlin consumers as
// it finds Java ones.
//
// It is not a compiler: it follows generic return types, the common
// collection operations, smart casts on a name, extension functions in
// library file facades and the repository's own declared member types,
// but not a lambda over another standard-library generic call
// (listOf(c).sumOf { it.parse() }) or a library DSL's receiver lambda.
// Against kotlinc's bytecode on a 69k-line held-out repository: precision
// 0.95, recall 0.90 (grove-eval extref-kotlin). With no compiler behind
// them, RefEvidence calls these sites import-scoped.
type kotlinAnalyzer struct{}

func (kotlinAnalyzer) Name() string { return "kotlin" }

func (kotlinAnalyzer) Languages() []string { return []string{"kotlin"} }

// Budget: gathering the build's classpath (Maven, Gradle) runs once per
// build-file change, as the Java pass's does.
func (kotlinAnalyzer) Budget(files int) time.Duration { return compilerBudget(files) }

// Available: the source pass needs nothing; without a JDK and a build
// file it reads no class files and follows only what the imports name.
func (kotlinAnalyzer) Available(context.Context, string) Availability {
	return Availability{Available: true}
}

func (kotlinAnalyzer) Analyze(ctx context.Context, req Request) Result {
	contexts, merged, note := kotlinClasspath(ctx, req.Root, req.ChangedFiles == nil)
	byFile := map[string][]*core.SymbolRecord{}
	for i := range req.Symbols {
		s := &req.Symbols[i]
		if s.Language == "kotlin" {
			byFile[s.FilePath] = append(byFile[s.FilePath], s)
		}
	}
	files := make([]string, 0, len(byFile))
	for f := range byFile {
		files = append(files, f)
	}
	sort.Strings(files)
	classpaths := map[string]*jvmClasspath{}
	defer func() {
		for _, cp := range classpaths {
			cp.close()
		}
	}()
	cpFor := func(file string) *jvmClasspath {
		entries := merged
		if c, ok := javaContextOf(contexts, file); ok && c.Failed == "" && len(c.Classpath) > 0 {
			entries = c.Classpath
		}
		k := strings.Join(entries, string(os.PathListSeparator))
		if classpaths[k] == nil {
			classpaths[k] = newJVMClasspath(entries)
		}
		return classpaths[k]
	}
	// The repository's own packages: an import of one names the project's
	// code, never a library's, even where no classpath says so.
	sources := map[string]string{}
	own := map[string]bool{}
	for _, f := range req.Files {
		if !strings.HasSuffix(f, ".kt") && !strings.HasSuffix(f, ".kts") && !strings.HasSuffix(f, ".java") {
			continue
		}
		b, err := regular.Read(filepath.Join(req.Root, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		if byFile[f] != nil {
			sources[f] = string(b)
		}
		if m := ktPackageDecl.FindSubmatch(b); m != nil {
			own[string(m[1])] = true
		}
	}
	proj := kotlinProject(req.Symbols, cpFor)
	marks := resolvedMarks{}
	sites := 0
	for _, f := range files {
		if ctx.Err() != nil {
			return failed("out of time")
		}
		src, ok := sources[f]
		if !ok {
			continue
		}
		syms := byFile[f]
		for _, r := range kotlinFileRefs(src, cpFor(f), own, proj) {
			if s := innermostSymbol(syms, r.line); s != nil {
				marks.add(s.ID, r.key, r.line, r.col)
				sites++
			}
		}
	}
	var edges []core.Edge
	for _, f := range files {
		for _, s := range byFile[f] {
			var got []string
			for m := range marks[s.ID] {
				got = append(got, m)
			}
			sort.Strings(got)
			guess := csrefs.Marks(s, ktrefs.Keyer(s.Imports))
			if strings.Join(got, ",") == strings.Join(guess, ",") {
				continue
			}
			edges = append(edges, core.Edge{From: s.ID, To: s.ID, Type: core.EdgeExternalRef, Confidence: 0.8,
				Source: core.EvidenceSourceNative, Lines: strings.Join(got, ",")})
		}
	}
	diags := []string{"recorded " + itoa(sites) + " Kotlin library reference(s) from source; " + itoa(len(edges)) + " symbol(s) re-recorded"}
	if note != "" {
		diags = append(diags, missingTypes(ctx, note))
	}
	return Result{Edges: edges, Diagnostics: diags}
}

var ktPackageDecl = regexp.MustCompile(`(?m)^[ \t]*package[ \t]+([\w.]+)`)

// kotlinClasspath: the build's classpath per context, as the Java pass
// gathers it (cached on the build files), or none without a JDK or a build.
func kotlinClasspath(ctx context.Context, root string, again bool) ([]JavaClasspathContext, []string, string) {
	if !anyFile(root, "pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts") {
		return nil, nil, "no Maven or Gradle build: library members were not read"
	}
	j := findJDK()
	if j == nil {
		return nil, nil, "no JDK 11+ found: the build's classpath was not gathered and library members were not read"
	}
	tmp, err := os.MkdirTemp("", "grove-ktcp-")
	if err != nil {
		return nil, nil, ""
	}
	defer os.RemoveAll(tmp)
	cp, note, contexts := javacClasspathCachedContexts(ctx, j, root, tmp, again)
	var merged []string
	for _, e := range strings.Split(cp, string(os.PathListSeparator)) {
		if e != "" {
			merged = append(merged, e)
		}
	}
	return contexts, merged, note
}

// innermostSymbol is the narrowest symbol whose span holds line.
func innermostSymbol(syms []*core.SymbolRecord, line int) *core.SymbolRecord {
	var best *core.SymbolRecord
	for _, s := range syms {
		if s.Span.Start <= line && line <= s.Span.End && (best == nil || s.Span.End-s.Span.Start < best.Span.End-best.Span.Start) {
			best = s
		}
	}
	return best
}

// --- source ---------------------------------------------------------------

type ktTok struct {
	text      string
	ident     bool
	line, col int
}

// kotlinTokens splits Kotlin source into identifiers and punctuation, with
// comments dropped, and string and character literals as one token each;
// the code inside a string template's ${...} is tokenized as code.
func kotlinTokens(src string) []ktTok {
	var out []ktTok
	rs := []rune(src)
	line, col := 1, 1
	i := 0
	adv := func(n int) {
		for k := 0; k < n && i < len(rs); k++ {
			if rs[i] == '\n' {
				line, col = line+1, 1
			} else {
				col++
			}
			i++
		}
	}
	var lexString func(raw bool)
	var lexCode func(stopAtBrace bool)
	lexString = func(raw bool) {
		out = append(out, ktTok{text: `""`, line: line, col: col})
		if raw {
			adv(3)
		} else {
			adv(1)
		}
		for i < len(rs) {
			switch {
			case raw && i+2 < len(rs) && rs[i] == '"' && rs[i+1] == '"' && rs[i+2] == '"':
				adv(3)
				for i < len(rs) && rs[i] == '"' {
					adv(1)
				}
				return
			case !raw && rs[i] == '"':
				adv(1)
				return
			case !raw && rs[i] == '\\':
				adv(2)
			case !raw && rs[i] == '\n':
				return // unterminated
			case rs[i] == '$' && i+1 < len(rs) && rs[i+1] == '{':
				adv(2)
				lexCode(true)
			default:
				adv(1)
			}
		}
	}
	lexCode = func(stopAtBrace bool) {
		depth := 0
		for i < len(rs) {
			r := rs[i]
			switch {
			case r == '\n' || unicode.IsSpace(r):
				adv(1)
			case r == '/' && i+1 < len(rs) && rs[i+1] == '/':
				for i < len(rs) && rs[i] != '\n' {
					adv(1)
				}
			case r == '/' && i+1 < len(rs) && rs[i+1] == '*':
				nest := 0
				for i < len(rs) {
					if rs[i] == '/' && i+1 < len(rs) && rs[i+1] == '*' {
						nest++
						adv(2)
					} else if rs[i] == '*' && i+1 < len(rs) && rs[i+1] == '/' {
						nest--
						adv(2)
						if nest == 0 {
							break
						}
					} else {
						adv(1)
					}
				}
			case r == '"':
				lexString(i+2 < len(rs) && rs[i+1] == '"' && rs[i+2] == '"')
			case r == '\'':
				out = append(out, ktTok{text: "''", line: line, col: col})
				adv(1)
				for i < len(rs) && rs[i] != '\'' && rs[i] != '\n' {
					if rs[i] == '\\' {
						adv(1)
					}
					adv(1)
				}
				adv(1)
			case r == '`':
				l, c := line, col
				adv(1)
				start := i
				for i < len(rs) && rs[i] != '`' && rs[i] != '\n' {
					adv(1)
				}
				out = append(out, ktTok{text: string(rs[start:i]), ident: true, line: l, col: c})
				adv(1)
			case r == '_' || unicode.IsLetter(r):
				l, c := line, col
				start := i
				for i < len(rs) && (rs[i] == '_' || unicode.IsLetter(rs[i]) || unicode.IsDigit(rs[i])) {
					adv(1)
				}
				out = append(out, ktTok{text: string(rs[start:i]), ident: true, line: l, col: c})
			case unicode.IsDigit(r):
				l, c := line, col
				for i < len(rs) && (unicode.IsDigit(rs[i]) || unicode.IsLetter(rs[i]) || rs[i] == '_' ||
					rs[i] == '.' && i+1 < len(rs) && unicode.IsDigit(rs[i+1])) {
					adv(1)
				}
				out = append(out, ktTok{text: "0", line: l, col: c})
			default:
				l, c := line, col
				text := string(r)
				for _, op := range []string{"?.", "!!", "::", "->", "==", "!=", "<=", ">=", "&&", "||", "?:", "+=", "-="} {
					if strings.HasPrefix(string(rs[i:min(i+2, len(rs))]), op) {
						text = op
						break
					}
				}
				if text == "{" {
					depth++
				}
				if text == "}" {
					if stopAtBrace && depth == 0 {
						adv(1)
						return
					}
					depth--
				}
				out = append(out, ktTok{text: text, line: l, col: c})
				adv(len([]rune(text)))
			}
		}
	}
	lexCode(false)
	return out
}

type ktRef struct {
	key       string
	line, col int
}

// ktScope: names declared in one block, with the library class they hold
// ("" for a name whose type is not a library class or is not known, which
// still hides an outer name).
type ktScope struct {
	names map[string]string
	// this: the block is a lambda whose receiver is a library class
	// (x.apply { }, with(x) { }): a name it does not declare may be a
	// member of that class.
	this string
	// virtual: an expression body's parameters, ended by the next
	// declaration at brace depth depth.
	virtual bool
	depth   int
	class   string // the class whose body this is
	// companion: a companion object's body, whose names the enclosing
	// class's body sees.
	companion bool
	// subject: a when block's subject (when (x) { is T -> }), which an
	// `is` branch smart-casts.
	subject string
}

// ktProject: what the repository's own declarations say about types, from
// their signatures: each own class's members (a library class, or an own
// class as "\x01Name"), and top-level functions'. A value of an own class
// is followed through its members to the library objects they return.
type ktProject struct {
	classes map[string]bool
	members map[string]map[string]string
	funcs   map[string]string
}

// ktLambda: what a scope function's lambda knows of its receiver.
type ktLambda struct{ this, it string }

// ktStatic: a class member imported by name (import a.B.member).
type ktStatic struct{ class, member string }

type ktFile struct {
	toks     []ktTok
	match    []int // index of the matching bracket, -1 when none
	cp       *jvmClasspath
	own      map[string]bool     // the repository's own packages
	bindings map[string]string   // simple name -> internal class name
	statics  map[string]ktStatic // imported class member
	funcs    map[string]string   // imported top-level function -> "package\x00name"
	lambdas  map[int]ktLambda    // a scope function's "{" -> its receiver
	scopes   []*ktScope
	// classProps: the file's classes' property types, for an extension
	// function on the class (fun Base.start() { cmd... }).
	classProps map[string]map[string]string
	// seedProps: the first pass's classProps; a class's members are
	// visible in its body before their declaration.
	seedProps   map[string]map[string]string
	silent      bool // the first pass records nothing
	proj        *ktProject
	wildcards   []string            // packages imported with *
	whenSubj    map[int]string      // a when block's "{" -> its subject
	facadeCache map[string][]string // package -> its file facade classes
	refs        []ktRef
	seen        map[ktRef]bool
}

// kotlinFileRefs lists a file's references to library classes and members.
func kotlinFileRefs(src string, cp *jvmClasspath, own map[string]bool, proj *ktProject) []ktRef {
	if cp == nil {
		cp = newJVMClasspath(nil)
	}
	if proj == nil {
		proj = &ktProject{}
	}
	f := &ktFile{toks: kotlinTokens(src), cp: cp, own: own, proj: proj, bindings: map[string]string{}, statics: map[string]ktStatic{},
		funcs: map[string]string{}, lambdas: map[int]ktLambda{}, classProps: map[string]map[string]string{},
		whenSubj: map[int]string{}, facadeCache: map[string][]string{}, seen: map[ktRef]bool{}}
	f.match = make([]int, len(f.toks))
	var stack []int
	for i, t := range f.toks {
		f.match[i] = -1
		switch t.text {
		case "(", "{", "[":
			stack = append(stack, i)
		case ")", "}", "]":
			if n := len(stack); n > 0 {
				f.match[stack[n-1]], f.match[i] = i, stack[n-1]
				stack = stack[:n-1]
			}
		}
	}
	body := f.readHeader()
	// Two passes: the first learns each class's member types, which the
	// second sees from the start of the class's body.
	f.silent = true
	f.walk(body)
	f.seedProps, f.classProps, f.silent = f.classProps, map[string]map[string]string{}, false
	f.walk(body)
	return f.refs
}

// readHeader binds the file's imports and returns where the code starts.
func (f *ktFile) readHeader() int {
	i := 0
	var wildcard [][]string
	for i < len(f.toks) {
		t := f.toks[i].text
		if t == "@" && f.text(i+1) == "file" { // @file:JvmName("X")
			i++
			for i < len(f.toks) && f.toks[i].ident || i < len(f.toks) && (f.toks[i].text == "." || f.toks[i].text == ":") {
				i++
			}
			if i < len(f.toks) && f.toks[i].text == "(" && f.match[i] > 0 {
				i = f.match[i] + 1
			}
			continue
		}
		if t != "package" && t != "import" {
			break
		}
		line := f.toks[i].line
		i++
		var parts []string
		alias, star := "", false
		for i < len(f.toks) && f.toks[i].line == line && f.toks[i].text != ";" {
			switch x := f.toks[i]; {
			case x.text == "as" && i+1 < len(f.toks):
				alias = f.toks[i+1].text
				i++
			case x.text == "*":
				star = true
			case x.ident:
				parts = append(parts, x.text)
			}
			i++
		}
		if i < len(f.toks) && f.toks[i].text == ";" {
			i++
		}
		if t != "import" || len(parts) == 0 || ktrefs.Platform(strings.Join(parts[:max(len(parts)-1, 1)], ".")) || f.ownName(parts) {
			continue
		}
		if star {
			wildcard = append(wildcard, parts)
			continue
		}
		local := parts[len(parts)-1]
		if alias != "" {
			local = alias
		}
		if internal, ok := f.classOnClasspath(parts); ok {
			f.bindings[local] = internal
		} else if owner, ok := f.classOnClasspath(parts[:len(parts)-1]); ok && len(parts) > 2 {
			f.statics[local] = ktStatic{class: owner, member: parts[len(parts)-1]}
		} else if internal, ok := ktGuessClass(parts); ok {
			f.bindings[local] = internal
		} else if owner, ok := ktGuessClass(parts[:len(parts)-1]); ok {
			f.statics[local] = ktStatic{class: owner, member: parts[len(parts)-1]}
		} else if len(parts) > 1 {
			f.funcs[local] = strings.Join(parts[:len(parts)-1], ".") + "\x00" + parts[len(parts)-1]
		}
	}
	for _, parts := range wildcard {
		if owner, ok := f.classOnClasspath(parts); ok {
			for _, name := range f.cp.nestedClasses(owner) {
				if _, bound := f.bindings[name]; !bound {
					f.bindings[name] = owner + "$" + name
				}
			}
			continue
		}
		pkg := strings.Join(parts, ".")
		f.wildcards = append(f.wildcards, pkg)
		for _, name := range f.cp.packageClasses(pkg) {
			if _, bound := f.bindings[name]; !bound {
				f.bindings[name] = strings.ReplaceAll(pkg, ".", "/") + "/" + name
			}
		}
	}
	return i
}

// ownName: the dotted name is one of the repository's own packages or
// names a class in one (com.app.User; com.app.lib.Codec is a library's
// when com.app.lib is not the repository's).
func (f *ktFile) ownName(parts []string) bool {
	for k := len(parts); k >= 1; k-- {
		if f.own[strings.Join(parts[:k], ".")] && (k >= len(parts)-1 || ktCapitalized(parts[k])) {
			return true
		}
	}
	return false
}

// classOnClasspath: the internal name of a dotted name the classpath has
// as a class (a.b.Outer.Inner is a/b/Outer$Inner).
func (f *ktFile) classOnClasspath(parts []string) (string, bool) {
	for k := len(parts) - 1; k >= 1; k-- {
		name := strings.Join(parts[:k], "/") + "/" + strings.Join(parts[k:], "$")
		if f.cp.class(name) != nil {
			return name, true
		}
	}
	return "", false
}

// ktGuessClass: for a library not on the classpath, a dotted name whose
// last segment is capitalized is a class, from its first capitalized
// segment on.
func ktGuessClass(parts []string) (string, bool) {
	if len(parts) < 2 || !ktCapitalized(parts[len(parts)-1]) {
		return "", false
	}
	for k := 1; k < len(parts); k++ {
		if ktCapitalized(parts[k]) {
			return strings.Join(parts[:k], "/") + "/" + strings.Join(parts[k:], "$"), true
		}
	}
	return "", false
}

func ktCapitalized(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r)
	}
	return false
}

func (f *ktFile) add(internal, member string, t ktTok) {
	if f.silent || strings.HasPrefix(internal, "\x01") {
		return
	}
	i := strings.LastIndexByte(internal, '/')
	if i < 0 {
		return
	}
	pkg := strings.ReplaceAll(internal[:i], "/", ".")
	if ktrefs.Platform(pkg) {
		return
	}
	key := "jvm:" + pkg + "#" + strings.ReplaceAll(internal[i+1:], "$", ".")
	if member != "" {
		key += "." + member
	}
	r := ktRef{key: key, line: t.line, col: t.col}
	if !f.seen[r] {
		f.seen[r] = true
		f.refs = append(f.refs, r)
	}
}

func (f *ktFile) text(i int) string {
	if i < 0 || i >= len(f.toks) {
		return ""
	}
	return f.toks[i].text
}

func (f *ktFile) lookup(name string) (string, bool) {
	for k := len(f.scopes) - 1; k >= 0; k-- {
		if t, ok := f.scopes[k].names[name]; ok {
			return t, true
		}
	}
	return "", false
}

var ktDeclKeywords = map[string]bool{"val": true, "var": true, "fun": true, "class": true, "object": true,
	"interface": true, "typealias": true, "package": true, "import": true}

// ktScopeFunctions: the standard library's scope functions, by what their
// lambda gets (this or it) and what they return (the receiver or not).
var ktScopeFunctions = map[string]struct{ this, returnsReceiver bool }{
	"apply": {true, true}, "run": {true, false}, "also": {false, true}, "let": {false, false},
	"use": {false, false}, "takeIf": {false, true}, "takeUnless": {false, true},
}

// walk visits the code: declarations give names their types, and every
// expression that starts with a library class, a typed name or a member of
// a lambda's receiver is followed.
func (f *ktFile) walk(start int) {
	f.scopes = []*ktScope{{names: map[string]string{}}}
	var pending map[string]string // a function's or class's parameters, for its body
	className := ""               // the class being declared, for its body's scope
	companion := false            // the object being declared is a companion
	pendingThis := ""             // an extension function's receiver, for its body
	collecting, parenDepth, braceDepth := false, 0, 0
	declare := func(name, typ string) {
		if collecting && parenDepth > 0 {
			pending[name] = typ
			return
		}
		f.scopes[len(f.scopes)-1].names[name] = typ
	}
	endVirtual := func() {
		for len(f.scopes) > 1 && f.scopes[len(f.scopes)-1].virtual && f.scopes[len(f.scopes)-1].depth == braceDepth {
			f.scopes = f.scopes[:len(f.scopes)-1]
		}
	}
	for i := start; i < len(f.toks); i++ {
		t := f.toks[i]
		if f.text(i-1) == "::" {
			continue // Foo::class, a member reference's name
		}
		switch t.text {
		case "fun", "class", "constructor", "object", "interface":
			if t.text == "fun" || t.text == "class" || t.text == "constructor" {
				endVirtual()
			}
			collecting, pending, className = true, map[string]string{}, ""
			companion = t.text == "object" && f.text(i-1) == "companion"
			if t.text == "class" || t.text == "object" || t.text == "interface" {
				className = f.text(i + 1)
			}
			pendingThis = ""
			if t.text == "fun" && f.toks[min(i+1, len(f.toks)-1)].ident && f.text(i+2) == "." {
				// An extension function: on one of the file's classes, its
				// properties are in scope; on a library class, it is this.
				for k, v := range f.classProps[f.text(i+1)] {
					pending[k] = v
				}
				pendingThis = f.typeAt(i + 1)
				if pendingThis != "" {
					f.add(jtClass(pendingThis), "", f.toks[i+1]) // the receiver type, as a parameter's
				}
			}
			continue
		case "val", "var", "@":
			if parenDepth == 0 {
				endVirtual()
			}
		case "(":
			parenDepth++
			continue
		case ")":
			if parenDepth > 0 {
				parenDepth--
			}
			continue
		case "{":
			braceDepth++
			s := &ktScope{names: map[string]string{}}
			if collecting && parenDepth == 0 {
				if className != "" {
					for k, v := range f.seedProps[className] {
						s.names[k] = v
					}
				}
				for k, v := range pending {
					s.names[k] = v
				}
				s.class, s.companion, s.this = className, companion, pendingThis
				pendingThis = ""
				collecting, pending, className, companion = false, nil, "", false
			}
			s.subject = f.whenSubj[i]
			params := f.lambdaParams(i, s)
			if r, ok := f.lambdas[i]; ok {
				s.this = r.this
				if r.it != "" {
					if len(params) == 1 && s.names[params[0]] == "" {
						s.names[params[0]] = r.it
					} else if len(params) == 0 {
						s.names["it"] = r.it
					}
				}
			}
			f.scopes = append(f.scopes, s)
			continue
		case "}":
			endVirtual()
			if len(f.scopes) > 1 {
				top := f.scopes[len(f.scopes)-1]
				if top.class != "" {
					f.classProps[top.class] = top.names
				}
				f.scopes = f.scopes[:len(f.scopes)-1]
				if top.companion {
					parent := f.scopes[len(f.scopes)-1].names
					for k, v := range top.names {
						if _, ok := parent[k]; !ok {
							parent[k] = v
						}
					}
				}
			}
			if braceDepth > 0 {
				braceDepth--
			}
			endVirtual()
			continue
		case "=":
			if collecting && parenDepth == 0 {
				// An expression body: its parameters last until the next
				// declaration at this depth.
				f.scopes = append(f.scopes, &ktScope{names: pending, virtual: true, depth: braceDepth, this: pendingThis})
				pendingThis = ""
				collecting, pending = false, nil
			}
			continue
		}
		if !t.ident {
			continue
		}
		prev := f.text(i - 1)
		if prev == "." || prev == "?." || prev == "::" {
			continue
		}
		if prev == "(" && f.text(i-2) == "for" {
			typ := "" // a loop variable: the element type of what it walks
			if f.text(i+1) == "in" {
				if coll, _ := f.chain(i+2, false, false); coll != "" {
					typ, _ = ktElementType(coll)
				}
			}
			declare(t.text, typ)
			continue
		}
		next := f.text(i + 1)
		if ktDeclKeywords[prev] {
			if prev == "val" || prev == "var" {
				f.declareValue(i, declare)
			}
			continue
		}
		if next == ":" && (prev == "(" || prev == "," || prev == "val" || prev == "var") {
			declare(t.text, f.typeAt(i+2)) // a parameter
			continue
		}
		if t.text == "when" && next == "(" && f.match[i+1] == i+3 && f.toks[i+2].ident && f.text(i+4) == "{" {
			f.whenSubj[i+4] = f.toks[i+2].text
		}
		if t.text == "is" {
			// A smart cast: x is T, or a when branch `is T ->` on its
			// subject; after `x !is T -> ...` (or `if (x !is T) return`)
			// the rest of the block sees x as T.
			subject := ""
			p := i - 1
			if prev == "!" {
				p--
			}
			if p >= 0 && f.toks[p].ident && f.text(p-1) != "." {
				subject = f.toks[p].text
			} else {
				for k := len(f.scopes) - 1; k >= 0 && subject == ""; k-- {
					subject = f.scopes[k].subject
				}
			}
			if typ := f.typeAt(i + 1); subject != "" && typ != "" {
				f.scopes[len(f.scopes)-1].names[subject] = typ
			}
			continue
		}
		if (prev == ")" || prev == "]" || f.toks[max(i-1, 0)].ident && !ktDeclKeywords[prev]) && next != "(" && next != "." && i > 0 {
			// An infix call of an imported function: a bind B::class.
			if pkg, _, ok := f.facadeMember(f.extensionPackages(t.text), t.text, true, 2); ok && f.funcs[t.text] != "" {
				f.add(strings.ReplaceAll(pkg, ".", "/")+"/"+t.text, "", t)
				continue
			}
		}
		annotation := prev == "@" || prev == ":" && f.text(i-3) == "@"
		f.chain(i, true, annotation)
	}
}

// lambdaParams declares a lambda's parameters ({ a, b: Codec -> ... }) in
// s and returns their names; none when the block is not a lambda with
// parameters.
func (f *ktFile) lambdaParams(open int, s *ktScope) []string {
	for k := open + 1; k < len(f.toks); k++ {
		x := f.toks[k]
		if x.text == "->" {
			var names []string
			for m := open + 1; m < k; m++ {
				if p := f.text(m - 1); f.toks[m].ident && (p == "{" || p == ",") {
					typ := ""
					if f.text(m+1) == ":" {
						typ = f.typeAt(m + 2)
					}
					s.names[f.toks[m].text] = typ
					names = append(names, f.toks[m].text)
				}
			}
			return names
		}
		if !x.ident && x.text != "," && x.text != ":" && x.text != "<" && x.text != ">" && x.text != "?" && x.text != "." {
			return nil
		}
	}
	return nil
}

// declareValue handles `val name[: Type] [= expr | by lazy { expr }]` at
// the name.
func (f *ktFile) declareValue(i int, declare func(string, string)) {
	name := f.toks[i].text
	switch f.text(i + 1) {
	case ":":
		declare(name, f.typeAt(i+2))
	case "=":
		typ, end := f.chain(i+2, false, false)
		n := f.text(end)
		if end < len(f.toks) && n != ";" && n != "}" && f.toks[end].line == f.toks[end-1].line {
			typ = "" // more follows the first expression: its type is not this one
		}
		declare(name, typ)
	case "by":
		typ := ""
		if f.text(i+2) == "lazy" && f.text(i+3) == "{" {
			t, end := f.chain(i+4, false, false)
			if end == f.match[i+3] {
				typ = t
			}
		}
		declare(name, typ)
	default:
		declare(name, "")
	}
}

// typeAt: the library class a type at i names (Codec, Codec?, Codec<T>,
// Outer.Inner, a.b.Codec).
func (f *ktFile) typeAt(i int) string {
	if i >= len(f.toks) || !f.toks[i].ident {
		return ""
	}
	parts := []string{f.toks[i].text}
	for k := i + 1; f.text(k) == "." && k+1 < len(f.toks) && f.toks[k+1].ident; k += 2 {
		parts = append(parts, f.toks[k+1].text)
	}
	internal, ok := f.bindings[parts[0]]
	if !ok {
		if c, found := f.classOnClasspath(parts); found {
			return c
		}
		if len(parts) == 1 && f.proj.classes[parts[0]] {
			return "\x01" + parts[0]
		}
		return ""
	}
	for _, p := range parts[1:] {
		if f.cp.class(internal+"$"+p) == nil {
			break
		}
		internal += "$" + p
	}
	return internal
}

// chain evaluates the expression starting at i: a library class, a typed
// name, an imported class member or a member of a lambda's receiver, then
// .member, ?.member, member calls with their arguments and trailing
// lambdas. It returns the library class the expression ends with ("" when
// not known) and the index after it. With record, it records each site;
// without, it only types (a declaration's initializer is followed again by
// the walk). In an annotation, a class's parentheses are its arguments,
// not a constructor call.
func (f *ktFile) chain(i int, record, annotation bool) (string, int) {
	if i >= len(f.toks) || !f.toks[i].ident {
		return "", i
	}
	t := f.toks[i]
	add := func(internal, member string, at ktTok) {
		if record {
			f.add(internal, member, at)
		}
	}
	var cur string
	static := false
	j := i + 1
	if t.text == "with" && f.text(j) == "(" && f.match[j] > j {
		typ, _ := f.chain(j+1, false, false)
		if c := f.match[j]; typ != "" && f.text(c+1) == "{" {
			f.lambdas[c+1] = ktLambda{this: typ}
		}
		return "", j
	}
	if typ, ok := f.lookup(t.text); ok {
		cur = typ
		if f.text(j) == "(" && cur != "" && !strings.HasPrefix(cur, "\x01") {
			// A value called: its invoke operator.
			k, argc := f.callArgs(j)
			if owner, ret, ok := f.member(cur, "invoke", true, false, false, argc); ok {
				add(owner, "invoke", t)
				cur, j = ret, k
			}
		}
	} else if t.text == "this" && f.text(j) == "." && j+1 < len(f.toks) && f.lookupDeclared(f.toks[j+1].text) {
		typ, _ := f.lookup(f.toks[j+1].text)
		if typ == "" {
			return "", j
		}
		cur, j = typ, j+2
	} else if t.text == "this" {
		for k := len(f.scopes) - 1; k >= 0 && cur == ""; k-- {
			cur = f.scopes[k].this // an extension function's or a lambda's receiver
		}
		if cur == "" {
			return "", j
		}
	} else if internal, ok := f.bindings[t.text]; ok {
		factory := false
		if k, argc := f.callArgs(j); k > j && !annotation && f.parens(j) {
			if c := f.cp.class(internal); c != nil && c.method["<init>"] == nil {
				// No constructor: a factory function named for the class
				// (JsonPrimitive("x")), in its package's file facades.
				pkg := strings.ReplaceAll(internal[:max(strings.LastIndexByte(internal, '/'), 0)], "/", ".")
				if p, ret, ok := f.facadeMember([]string{pkg}, t.text, true, argc); ok {
					add(strings.ReplaceAll(p, ".", "/")+"/"+t.text, "", t)
					cur, j, factory = ret, k, true
				}
			}
		}
		if factory {
			goto rest
		}
		add(internal, "", t)
		cur, static = internal, true
		if f.text(j) == "::" && j+1 < len(f.toks) && f.toks[j+1].ident && f.toks[j+1].text != "class" {
			// A member reference: Codec::parse.
			if owner, _, ok := f.member(internal, f.toks[j+1].text, true, false, false, -1); ok {
				add(owner, f.toks[j+1].text, f.toks[j+1])
			}
			return "", j + 2
		}
		if k, _ := f.callArgs(j); k > j && !annotation && f.parens(j) {
			add(internal, internalSimple(internal), t) // a constructor; Type { } is a SAM lambda
			cur, static, j = internal, false, k
		}
	} else if st, ok := f.statics[t.text]; ok {
		k, argc := f.callArgs(j)
		write := f.text(j) == "="
		owner, typ, ok := f.member(st.class, st.member, k > j, true, write, argc)
		if !ok {
			owner, typ = st.class, ""
		}
		add(owner, f.memberName(owner, st.member, k > j, write), t)
		cur, j = typ, max(j, k)
	} else if fn, ok := f.funcs[t.text]; ok && (f.text(j) == "(" || f.text(j) == "{") {
		pkg, name, _ := strings.Cut(fn, "\x00")
		if ktrefs.Platform(pkg) {
			return "", j
		}
		add(strings.ReplaceAll(pkg, ".", "/")+"/"+name, "", t)
		k, argc := f.callArgs(j)
		_, ret, _ := f.facadeMember([]string{pkg}, name, true, argc)
		cur, j = ret, max(j, k)
	} else if f.proj.classes[t.text] && f.parens(j) {
		k, _ := f.callArgs(j)
		cur, j = "\x01"+t.text, k // the repository's own class, constructed
	} else if typ, ok := f.ownMember(t.text); ok {
		k, _ := f.callArgs(j)
		cur, j = typ, max(j, k)
	} else {
		k, argc := f.callArgs(j)
		write := f.text(j) == "="
		found := false
		for s := len(f.scopes) - 1; s >= 0 && !found; s-- {
			this := f.scopes[s].this
			if this == "" {
				continue
			}
			if owner, typ, ok := f.member(this, t.text, k > j, false, write, argc); ok {
				add(owner, f.memberName(owner, t.text, k > j, write), t)
				cur, j, found = typ, max(j, k), true
			} else if owner, typ, ok := f.member(this, t.text, false, false, false, -1); ok && k > j && typ != "" {
				// A property holding a function object, called (red("x")).
				add(owner, f.memberName(owner, t.text, false, false), t)
				if o, ret, ok := f.member(typ, "invoke", true, false, false, argc); ok {
					add(o, "invoke", t)
					typ = ret
				}
				cur, j, found = typ, k, true
			}
		}
		if !found {
			return "", j
		}
	}
rest:
	for {
		if f.text(j) == "!!" {
			j++
		}
		if elem, ok := ktElementType(cur); ok && f.text(j) == "[" && f.match[j] > j {
			cur, j = elem, f.match[j]+1 // list[i]
			continue
		}
		if f.text(j) == "[" && f.match[j] > j && cur != "" && !strings.HasPrefix(cur, "\x01") {
			// An index operator: get, or set when assigned.
			end := f.match[j]
			argc := 1
			for k := j + 1; k < end; k++ {
				if f.match[k] > k {
					k = f.match[k]
				} else if f.text(k) == "," {
					argc++
				}
			}
			op := "get"
			if f.text(end+1) == "=" {
				op, argc = "set", argc+1
			}
			owner, ret, ok := f.member(cur, op, true, false, false, argc)
			if !ok {
				return "", end + 1
			}
			add(owner, op, f.toks[j])
			cur, j = ret, end+1
			continue
		}
		if d := f.text(j); (d != "." && d != "?.") || j+1 >= len(f.toks) || !f.toks[j+1].ident {
			return cur, j
		}
		m := f.toks[j+1]
		j += 2
		if cur == "" {
			return "", j
		}
		if own, ok := strings.CutPrefix(cur, "\x01"); ok {
			// The repository's own class: its member's declared type.
			typ, found := f.proj.members[own][m.text]
			if !found {
				return "", j
			}
			if k, _ := f.callArgs(j); k > j {
				j = k
			}
			cur = typ
			continue
		}
		if elem, ok := ktElementType(cur); ok {
			// A collection: what its standard operations give its lambdas
			// and return, by element type.
			if op, known := ktCollectionOps[m.text]; known {
				call, _ := f.callArgs(j)
				if lb := call - 1; call > j && f.text(lb) == "}" && f.match[lb] >= j {
					f.lambdas[f.match[lb]] = ktLambda{it: elem}
				}
				j = max(j, call)
				switch op {
				case "same":
				case "elem":
					cur = elem
				default:
					cur = ""
				}
				continue
			}
			return "", j
		}
		if sf, ok := ktScopeFunctions[m.text]; ok && f.text(j) == "{" && f.match[j] > j {
			if sf.this {
				f.lambdas[j] = ktLambda{this: cur}
			} else {
				f.lambdas[j] = ktLambda{it: cur}
			}
			j = f.match[j] + 1
			if !sf.returnsReceiver {
				cur = ""
			}
			continue
		}
		call, argc := f.callArgs(j)
		write := f.text(j) == "="
		owner, typ, ok := f.member(cur, m.text, call > j, static, write, argc)
		if !ok {
			if f.cp.class(jtClass(cur)) != nil {
				// Not a member of the class: an extension function or
				// property the file imports, or not this class's.
				pkg, ret, found := f.facadeMember(f.extensionPackages(m.text), m.text, call > j, argc+1)
				if !found {
					return "", j
				}
				add(strings.ReplaceAll(pkg, ".", "/")+"/"+m.text, "", m)
				cur, static = ret, false
				if call > j {
					j = call
				}
				continue
			}
			// The class is not on the classpath: name the member as written.
			if ktCapitalized(m.text) && static {
				typ = jtClass(cur) + "$" + m.text // a nested class
				add(typ, "", m)
				cur = typ
				if call > j && !annotation && f.parens(j) {
					add(typ, m.text, m) // its constructor
					static, j = false, call
				}
				continue
			}
			add(jtClass(cur), m.text, m)
			return "", max(j, call)
		}
		if owner == "\x00" { // a nested class
			add(typ, "", m)
			cur, static = typ, true
			if call > j && !annotation && f.parens(j) {
				add(typ, internalSimple(typ), m)
				static, j = false, call
			}
			continue
		}
		add(owner, f.memberName(owner, m.text, call > j, write), m)
		cur, static = typ, false
		if call > j {
			j = call
		}
	}
}

// memberName is the member's key name: as written, or the accessor a
// Kotlin property read or write goes through.
func (f *ktFile) memberName(owner, name string, call, write bool) string {
	c := f.cp.class(owner)
	if call || c == nil || c.method[name] != nil && c.fields[name] == "" {
		return name
	}
	if _, ok := c.fields[name]; ok {
		return name
	}
	for _, acc := range ktAccessors(name, write) {
		if _, ok := c.method[acc]; ok {
			return acc
		}
	}
	return name
}

func ktAccessors(name string, write bool) []string {
	if name == "" {
		return nil // x.`` while somebody is typing
	}
	up := strings.ToUpper(name[:1]) + name[1:]
	if write {
		if strings.HasPrefix(name, "is") && len(name) > 2 {
			return []string{"set" + name[2:], "set" + up}
		}
		return []string{"set" + up}
	}
	if strings.HasPrefix(name, "is") && len(name) > 2 {
		return []string{name, "get" + up}
	}
	return []string{"get" + up}
}

// member resolves m on class cur: a method when call (the overloads taking
// argc arguments), else a field or a property accessor; on a class named
// statically, also its companion object's members and its nested classes
// (owner "\x00", typ the nested class).
//
// cur may carry type arguments ("a/B<a/C>", jType.String); the member's
// type comes back with them substituted, so a fluent builder's chain
// keeps its type.
func (f *ktFile) member(cur, m string, call, static, write bool, argc int) (owner, typ string, ok bool) {
	class := jtClass(cur)
	if f.cp.class(class) == nil {
		return "", "", false
	}
	if static {
		if nested := class + "$" + m; f.cp.class(nested) != nil {
			return "\x00", nested, true
		}
	}
	try := func(recv *jType) (string, string, bool) {
		if call {
			o, t, ok := f.cp.memberType(recv, m, true, argc)
			return o, t.String(), ok
		}
		if o, t, ok := f.cp.memberType(recv, m, false, -1); ok {
			return o, t.String(), true
		}
		for _, acc := range ktAccessors(m, write) {
			args := 0
			if write {
				args = 1
			}
			if o, t, ok := f.cp.memberType(recv, acc, true, args); ok {
				return o, t.String(), true
			}
		}
		if !write {
			// A getter renamed with @JvmName (okhttp's Response.code).
			if o, t, ok := f.cp.memberType(recv, m, true, 0); ok {
				return o, t.String(), true
			}
		}
		return "", "", false
	}
	recv := decodeJType(cur)
	if recv == nil {
		recv = &jType{class: class}
	}
	if o, t, ok := try(recv); ok {
		return o, t, true
	}
	if static {
		if comp := class + "$Companion"; f.cp.class(comp) != nil {
			return try(&jType{class: comp})
		}
	}
	return "", "", false
}

// callArgs: when a call's arguments (and type arguments, and a trailing
// lambda) start at j, the index after them and how many arguments it
// passes; else j and -1.
func (f *ktFile) callArgs(j int) (int, int) {
	k := j
	if f.text(k) == "<" {
		depth := 0
		for k < len(f.toks) {
			x := f.text(k)
			if x == "<" {
				depth++
			} else if x == ">" {
				depth--
				if depth == 0 {
					k++
					break
				}
			} else if !f.toks[k].ident && x != "," && x != "." && x != "?" && x != "*" && x != "(" && x != ")" && x != ":" {
				return j, -1
			}
			k++
		}
		if f.text(k) != "(" && f.text(k) != "{" {
			return j, -1
		}
	}
	called, argc := false, 0
	if f.text(k) == "(" && f.match[k] > k && f.toks[k].line == f.toks[k-1].line {
		end := f.match[k]
		if end > k+1 {
			argc = 1
			for m := k + 1; m < end; m++ {
				switch f.text(m) {
				case "(", "[", "{":
					if f.match[m] > m {
						m = f.match[m]
					}
				case ",":
					argc++
				}
			}
		}
		k, called = end+1, true
	}
	if f.text(k) == "{" && f.match[k] > k && f.toks[k].line == f.toks[k-1].line {
		k, called = f.match[k]+1, true
		argc++
	}
	if !called {
		return j, -1
	}
	return k, argc
}

// parens: a call at j passes parentheses (Codec(), Codec<T>()), not only
// a lambda (Runnable { }, a SAM conversion).
func (f *ktFile) parens(j int) bool {
	if f.text(j) == "<" {
		for k := j; k < len(f.toks); k++ {
			if f.text(k) == ">" {
				return f.text(k+1) == "("
			}
		}
	}
	return f.text(j) == "("
}

// internalSimple: a class's simple name ("a/b/Outer$Inner" is Inner), as
// a constructor's member name.
func internalSimple(internal string) string {
	s := internal[strings.LastIndexByte(internal, '/')+1:]
	return s[strings.LastIndexByte(s, '$')+1:]
}

// ownMember: a member of the repository's own class whose body encloses
// the name (an implicit this), with its declared type.
func (f *ktFile) ownMember(name string) (string, bool) {
	for k := len(f.scopes) - 1; k >= 0; k-- {
		if c := f.scopes[k].class; c != "" {
			if typ, ok := f.proj.members[c][name]; ok {
				return typ, true
			}
		}
		if this, ok := strings.CutPrefix(f.scopes[k].this, "\x01"); ok {
			if typ, ok := f.proj.members[this][name]; ok {
				return typ, true
			}
		}
	}
	if typ, ok := f.proj.funcs[name]; ok {
		return typ, true
	}
	return "", false
}

// extensionPackages: the packages an extension named name may come from:
// an explicit import of it, and every package imported with *.
func (f *ktFile) extensionPackages(name string) []string {
	var out []string
	if fn, ok := f.funcs[name]; ok {
		pkg, _, _ := strings.Cut(fn, "\x00")
		out = append(out, pkg)
	}
	return append(out, f.wildcards...)
}

// facadeMember finds a top-level function (or, not called, an extension
// property's getter) named name in the packages' file facades (FooKt):
// the package and what it returns.
func (f *ktFile) facadeMember(pkgs []string, name string, call bool, argc int) (string, string, bool) {
	for _, pkg := range pkgs {
		if ktrefs.Platform(pkg) {
			continue
		}
		facades, ok := f.facadeCache[pkg]
		if !ok {
			for _, c := range f.cp.packageClasses(pkg) {
				if strings.HasSuffix(c, "Kt") {
					facades = append(facades, strings.ReplaceAll(pkg, ".", "/")+"/"+c)
				}
			}
			f.facadeCache[pkg] = facades
		}
		for _, fc := range facades {
			jvmName, args := name, argc
			if !call {
				jvmName, args = "get"+strings.ToUpper(name[:1])+name[1:], 1
			}
			c := f.cp.class(fc)
			if c == nil || c.method[jvmName] == nil {
				continue
			}
			_, ret, _ := f.cp.memberType(&jType{class: fc}, jvmName, true, args)
			return pkg, ret.String(), true
		}
	}
	return "", "", false
}

// kotlinProject reads the repository's own Kotlin classes, their members'
// declared types and its top-level functions' from the symbols' signatures
// (fun createClient(host: Host): KubernetesClient; val client: Api), each
// type named through its own file's imports.
func kotlinProject(symbols []core.SymbolRecord, cpFor func(string) *jvmClasspath) *ktProject {
	p := &ktProject{classes: map[string]bool{}, members: map[string]map[string]string{}, funcs: map[string]string{}}
	for i := range symbols {
		s := &symbols[i]
		if s.Language == "kotlin" && (s.Kind == core.KindClass || s.Kind == core.KindInterface || s.Kind == "object" || s.Kind == "enum") {
			p.classes[s.Name] = true
		}
	}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "kotlin" {
			continue
		}
		text := ktDeclaredType(s.Signature, s.Kind == core.KindMethod || s.Kind == core.KindFunction)
		if text == "" {
			continue
		}
		typ := ktResolveTypeName(text, s.Imports, p.classes, cpFor(s.FilePath))
		if typ == "" {
			continue
		}
		qn := strings.Split(s.QualifiedName, ".")
		if len(qn) < 2 {
			p.funcs[s.Name] = typ
			continue
		}
		owner := qn[len(qn)-2]
		if p.members[owner] == nil {
			p.members[owner] = map[string]string{}
		}
		p.members[owner][s.Name] = typ
	}
	return p
}

// ktDeclaredType: the type a signature declares: a function's return type
// (after its parameter list), a property's (after its name).
func ktDeclaredType(sig string, function bool) string {
	rest := sig
	if function {
		open := strings.IndexByte(sig, '(')
		if open < 0 {
			return ""
		}
		depth, end := 0, -1
		for k := open; k < len(sig) && end < 0; k++ {
			switch sig[k] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = k
				}
			}
		}
		if end < 0 {
			return ""
		}
		rest = strings.TrimSpace(sig[end+1:])
		if !strings.HasPrefix(rest, ":") {
			return ""
		}
		rest = rest[1:]
	} else {
		i := strings.IndexAny(sig, ":=")
		if i < 0 || sig[i] != ':' {
			return ""
		}
		rest = sig[i+1:]
	}
	rest = strings.TrimSpace(rest)
	end := strings.IndexAny(rest, "<?={ (,")
	if end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

// ktResolveTypeName: a type name as a file writes it, as an internal class
// name (through the file's imports) or an own class ("\x01Name").
func ktResolveTypeName(name string, imports []string, own map[string]bool, cp *jvmClasspath) string {
	parts := strings.Split(name, ".")
	if len(parts) > 1 {
		f := &ktFile{cp: cp}
		if c, ok := f.classOnClasspath(parts); ok {
			return c
		}
	}
	simple := parts[0]
	for _, imp := range imports {
		imp = strings.TrimSpace(imp)
		if _, own := core.ParseJavaPackage(imp); own {
			continue // the file's own package, not an import
		}
		full, alias, hasAlias := strings.Cut(imp, " as ")
		full = strings.TrimSpace(full)
		local := full[strings.LastIndex(full, ".")+1:]
		if hasAlias {
			local = strings.TrimSpace(alias)
		}
		if local == simple && local != "*" {
			f := &ktFile{cp: cp}
			if c, ok := f.classOnClasspath(append(strings.Split(full, "."), parts[1:]...)); ok {
				return c
			}
		}
	}
	if own[simple] && len(parts) == 1 {
		return "\x01" + simple
	}
	for _, imp := range imports {
		if pkg, ok := strings.CutSuffix(strings.TrimSpace(imp), ".*"); ok {
			if c := strings.ReplaceAll(pkg, ".", "/") + "/" + strings.Join(parts, "$"); cp.class(c) != nil {
				return c
			}
		}
	}
	return ""
}

// ktElementType: the element type of a JDK or Kotlin collection type
// ("java/util/List<a/Pod>" is a/Pod).
func ktElementType(t string) (string, bool) {
	jt := decodeJType(t)
	if jt == nil || len(jt.args) != 1 {
		return "", false
	}
	switch jt.class {
	case "java/util/List", "java/util/Collection", "java/util/Set", "java/lang/Iterable", "java/util/ArrayList",
		"java/util/LinkedList", "java/util/HashSet", "java/util/LinkedHashSet", "java/util/SortedSet", "java/util/Queue",
		"java/util/Deque", "java/util/stream/Stream":
		return jt.args[0].String(), true
	}
	return "", false
}

// ktCollectionOps: Kotlin's collection operations, by what they return:
// the collection ("same"), an element ("elem"), or something else.
var ktCollectionOps = map[string]string{
	"forEach": "", "forEachIndexed": "", "map": "", "mapNotNull": "", "flatMap": "", "associate": "", "associateBy": "",
	"associateWith": "", "groupBy": "", "any": "", "all": "", "none": "", "count": "", "sumOf": "", "joinToString": "",
	"filter": "same", "filterNot": "same", "sortedBy": "same", "sortedByDescending": "same", "onEach": "same",
	"distinctBy": "same", "take": "same", "drop": "same", "toList": "same", "toMutableList": "same", "reversed": "same",
	"first": "elem", "firstOrNull": "elem", "last": "elem", "lastOrNull": "elem", "single": "elem", "singleOrNull": "elem",
	"find": "elem", "get": "elem", "getOrNull": "elem", "elementAt": "elem", "maxByOrNull": "elem", "minByOrNull": "elem",
	"random": "elem",
}

// lookupDeclared: a scope declares the name.
func (f *ktFile) lookupDeclared(name string) bool {
	_, ok := f.lookup(name)
	return ok
}
