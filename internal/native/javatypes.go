package native

import (
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/provasign/grove/internal/core"
)

// javaTypes finds the project type a name in a Java source stands for, by the
// language's own order: the enclosing classes with their type parameters and
// the types they declare or inherit, the single-type imports, the package,
// the on-demand imports.
//
// A name that none of these leads to is not a project type, however few of
// its name there are. Taking the only one there is linked java.util.Map to a
// test's nested class Map (888 methods of jackson-databind), and made a file's
// edges depend on every type name in the repository: adding a type anywhere
// changed the answer in files no incremental run looks at.
type javaTypes struct {
	pkgs    map[string]string          // file -> package
	imports map[string][]string        // file -> imports as written, without "static"
	named   map[string][]*javaType     // "package.Outer.Inner" -> declarations, one per source root
	inFile  map[string][]*javaType     // file + "\x00" + qualified name
	params  map[string]map[string]bool // file + "\x00" + qualified name -> type parameters
	modules *javaModules               // nil: every full name is declared once
	seen    map[string]*javaType       // answers of simple
}

type javaType struct {
	core.SymbolRecord
	supers   []*javaType
	resolved int8 // 0: supers not looked up, 1: being looked up, 2: done
}

func newJavaTypes(root string, symbols []core.SymbolRecord, pkgs map[string]string) *javaTypes {
	t := &javaTypes{pkgs: map[string]string{}, imports: map[string][]string{}, named: map[string][]*javaType{},
		inFile: map[string][]*javaType{}, params: map[string]map[string]bool{}, seen: map[string]*javaType{}}
	var all []*javaType
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "java" {
			continue
		}
		if _, ok := t.pkgs[s.FilePath]; !ok {
			pkg, known := pkgs[s.FilePath]
			if !known {
				// No source to read it from: the directory stands for it.
				pkg = strings.ReplaceAll(packageDir(s.FilePath), "/", ".")
			}
			t.pkgs[s.FilePath] = pkg
		}
		if len(s.Imports) > 0 && t.imports[s.FilePath] == nil {
			t.imports[s.FilePath] = s.Imports
		}
		qn := javaQualified(*s)
		if len(s.TypeParameters) > 0 {
			names := map[string]bool{}
			for _, p := range s.TypeParameters {
				names[identTokenRe.FindString(p)] = true
			}
			t.params[s.FilePath+"\x00"+qn] = names
		}
		if javaTypeKind(s.Kind) {
			x := &javaType{SymbolRecord: *s}
			t.inFile[s.FilePath+"\x00"+qn] = append(t.inFile[s.FilePath+"\x00"+qn], x)
			full := qn
			if pkg := t.pkgs[s.FilePath]; pkg != "" {
				full = pkg + "." + qn
			}
			t.named[full] = append(t.named[full], x)
			all = append(all, x)
		}
	}
	if root != "" {
		for _, list := range t.named {
			if len(list) > 1 {
				roots := map[string]string{}
				for f := range t.pkgs {
					r := t.rootOf(f)
					roots[r] = r
				}
				t.modules = newJavaModules(root, sortedKeys(roots))
				break
			}
		}
	}
	// All at once and in one order: what a cycle of clauses gives must not
	// depend on which files a run looks at.
	sort.SliceStable(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	for _, x := range all {
		t.supersOf(x)
	}
	clear(t.seen)
	return t
}

func javaTypeKind(kind core.SymbolKind) bool { return typeKind(kind) || kind == core.KindAnnotation }

func javaQualified(s core.SymbolRecord) string {
	if s.QualifiedName != "" {
		return s.QualifiedName
	}
	if s.ParentSymbol != "" {
		return s.ParentSymbol + "." + s.Name
	}
	return s.Name
}

// scopeOf is the qualified name of what a symbol is declared in, "" at the
// top of its file.
func scopeOf(qualified string) string {
	i := strings.LastIndexByte(qualified, '.')
	return qualified[:max(i, 0)]
}

// simple is the project type a simple name stands for in a scope of a file;
// line picks between local classes of one name. nil: none, or not a project
// type.
func (t *javaTypes) simple(name, file, scope string, line int) *javaType {
	key := file + "\x00" + scope + "\x00" + name
	if x, ok := t.seen[key]; ok {
		return x
	}
	x, alone := t.lookup(name, file, scope, line)
	if alone {
		t.seen[key] = x
	}
	return x
}

// lookup is simple without its memory; alone is false when the answer holds
// for this line only, or was given while a supertype was still being looked
// up.
func (t *javaTypes) lookup(name, file, scope string, line int) (x *javaType, alone bool) {
	alone = true
	for at := scope; at != ""; at = scopeOf(at) {
		if t.params[file+"\x00"+at][name] {
			return nil, alone
		}
		if own := t.inFile[file+"\x00"+at+"."+name]; len(own) > 0 {
			return nearestLine(own, line), alone && len(own) == 1
		}
		for _, enclosing := range t.inFile[file+"\x00"+at] {
			found, whole := t.inherited(enclosing, name, map[*javaType]bool{})
			alone = alone && whole
			if found != nil {
				return found, alone
			}
		}
	}
	imports := t.imports[file]
	for _, imp := range imports {
		imp = strings.TrimPrefix(imp, "static ")
		if strings.HasSuffix(imp, "."+name) {
			return t.full(imp, file), alone // a library's, when the project has none
		}
	}
	if own := t.inFile[file+"\x00"+name]; len(own) > 0 {
		return own[0], alone
	}
	if pkg := t.pkgs[file]; pkg != "" {
		if x := t.pick(t.named[pkg+"."+name], file); x != nil {
			return x, alone
		}
	} else if x := t.pick(t.named[name], file); x != nil && t.pkgs[x.FilePath] == "" {
		return x, alone
	}
	for _, imp := range imports {
		from, ok := strings.CutSuffix(strings.TrimPrefix(imp, "static "), ".*")
		if !ok {
			continue
		}
		found := t.full(from+"."+name, file)
		if found == nil {
			continue
		}
		if x != nil && x != found {
			return nil, alone // two packages offer it: the source does not compile
		}
		x = found
	}
	return x, alone
}

// full is the type a whole name ("package.Outer.Inner") stands for, Inner
// declared in Outer or inherited by it.
func (t *javaTypes) full(name, file string) *javaType {
	if x := t.pick(t.named[name], file); x != nil {
		return x
	}
	outer := scopeOf(name)
	if outer == "" {
		return nil
	}
	if o := t.full(outer, file); o != nil {
		return t.member(o, name[len(outer)+1:])
	}
	return nil
}

// member is the type name declared in o or inherited by it.
func (t *javaTypes) member(o *javaType, name string) *javaType {
	if own := t.inFile[o.FilePath+"\x00"+javaQualified(o.SymbolRecord)+"."+name]; len(own) > 0 {
		return own[0]
	}
	x, _ := t.inherited(o, name, map[*javaType]bool{})
	return x
}

func (t *javaTypes) inherited(o *javaType, name string, met map[*javaType]bool) (x *javaType, whole bool) {
	if met[o] {
		return nil, true
	}
	met[o] = true
	supers, whole := t.supersOf(o)
	for _, s := range supers {
		if own := t.inFile[s.FilePath+"\x00"+javaQualified(s.SymbolRecord)+"."+name]; len(own) > 0 {
			return own[0], whole
		}
		found, all := t.inherited(s, name, met)
		whole = whole && all
		if found != nil {
			return found, whole
		}
	}
	return nil, whole
}

// supersOf are the project types a type extends and implements. A clause is
// read in the scope around the type; whole is false for a type whose clause
// is being read already (class A extends A.B).
func (t *javaTypes) supersOf(o *javaType) (supers []*javaType, whole bool) {
	switch o.resolved {
	case 1:
		return nil, false
	case 2:
		return o.supers, true
	}
	o.resolved = 1
	qn := javaQualified(o.SymbolRecord)
	for _, name := range javaSuperNames(o.SymbolRecord) {
		if s := t.dottedLast(name, o.FilePath, scopeOf(qn), o.Span.Start); s != nil && s != o {
			o.supers = append(o.supers, s)
		}
	}
	o.resolved = 2
	return o.supers, true
}

// javaSuperNames are the types a declaration extends and implements, as
// written. An anonymous class has them in the signature the parser gives it.
func javaSuperNames(s core.SymbolRecord) []string {
	if strings.HasPrefix(s.Name, "<anonymous@") {
		_, clause, ok := strings.Cut(s.Signature, "> ")
		if !ok {
			return nil
		}
		return inheritanceClause(clause, "extends")
	}
	var out []string
	for _, ref := range javaInheritanceRefs(maskedDeclHeader("java", s)) {
		out = append(out, ref.Name)
	}
	return out
}

// dotted are the project types a dotted name passes through, outermost
// first: Outer and Inner for Outer.Inner.CONSTANT, with or without the
// package before it. last is false when its last part cannot be a type.
func (t *javaTypes) dotted(parts []string, file, scope string, line int, last bool) (out []*javaType, whole bool) {
	n := len(parts)
	if !last {
		n--
	}
	if n <= 0 {
		return nil, false
	}
	next := 1
	x := t.simple(parts[0], file, scope, line)
	if x == nil && n > 1 {
		// A name written out from its package.
		for next = 2; next <= n; next++ {
			if x = t.pick(t.named[strings.Join(parts[:next], ".")], file); x != nil {
				break
			}
		}
	}
	for x != nil {
		out = append(out, x)
		if next >= n {
			return out, next == len(parts)
		}
		x = t.member(x, parts[next])
		next++
	}
	return out, false
}

// dottedLast is the type a whole dotted name stands for.
func (t *javaTypes) dottedLast(name, file, scope string, line int) *javaType {
	found, whole := t.dotted(strings.Split(strings.Join(strings.Fields(name), ""), "."), file, scope, line, true)
	if !whole {
		return nil
	}
	return found[len(found)-1]
}

// nearestLine is the declaration starting closest to a line: two methods can
// each declare a local class of one name.
func nearestLine(list []*javaType, line int) *javaType {
	best := list[0]
	for _, x := range list[1:] {
		if abs(x.Span.Start-line) < abs(best.Span.Start-line) {
			best = x
		}
	}
	return best
}

// pick chooses between declarations of one full name (the same class in two
// modules): the one the file is compiled with by the build files, else the
// nearest.
func (t *javaTypes) pick(list []*javaType, file string) *javaType {
	if len(list) < 2 || t.modules == nil {
		return nearestFile(list, file)
	}
	var roots []string
	for _, x := range list {
		if r := t.rootOf(x.FilePath); !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	meant := t.modules.choose(t.rootOf(file), roots)
	var here []*javaType
	for _, x := range list {
		if meant != "" && t.rootOf(x.FilePath) == meant {
			here = append(here, x)
		}
	}
	return nearestFile(here, file)
}

func (t *javaTypes) rootOf(file string) string {
	return javaRootOf(packageDir(file), t.pkgs[file])
}

// nearestFile picks between declarations of one full name (the same class in
// two modules): the one in the file itself, else the one sharing the longest
// path. nil when two are equally near: nothing says which.
func nearestFile(list []*javaType, file string) *javaType {
	var best *javaType
	near, tie := -1, false
	for _, x := range list {
		n := sharedDirs(x.FilePath, file)
		if x.FilePath == file {
			return x
		}
		switch {
		case n > near:
			best, near, tie = x, n, false
		case n == near && x.FilePath != best.FilePath:
			tie = true
		}
	}
	if tie {
		return nil
	}
	return best
}

func sharedDirs(a, b string) int {
	n := 0
	for i := 0; i < len(a) && i < len(b) && a[i] == b[i]; i++ {
		if a[i] == '/' {
			n++
		}
	}
	return n
}

var javaNameRe = regexp.MustCompile(`[\pL_$][\pL\pN_$]*(?:\s*\.\s*[\pL_$][\pL\pN_$]*)*`)

// javaNameUse is a dotted name in a piece of source.
type javaNameUse struct {
	parts []string
	made  bool // new Name(...)
	// called: the last part is followed by "(" and names a method.
	called bool
}

// javaNames lists the names in masked source (see maskCode) that can stand
// for a type or begin with one.
func javaNames(masked string) []javaNameUse {
	var out []javaNameUse
	made := false
	for _, at := range javaNameRe.FindAllStringIndex(masked, -1) {
		text := masked[at[0]:at[1]]
		if text == "new" {
			made = true
			continue
		}
		use := javaNameUse{made: made}
		made = false
		before := strings.TrimRight(masked[:at[0]], " \t\r\n")
		if strings.HasSuffix(before, ".") {
			continue // a member of what an expression gives: a().B
		}
		if strings.HasPrefix(strings.TrimLeft(masked[at[1]:], " \t\r\n"), "(") {
			use.called = !use.made && !strings.HasSuffix(before, "@")
		}
		if strings.ContainsAny(text, " \t\r\n") {
			text = strings.Join(strings.Fields(text), "")
		}
		use.parts = strings.Split(text, ".")
		out = append(out, use)
	}
	return out
}

// javaPackages reads the package of each file.
func javaPackages(root string, files []string) map[string]string {
	pkgs := make([]string, len(files))
	read := make([]bool, len(files))
	var wg sync.WaitGroup
	next := make(chan int)
	for range min(runtime.GOMAXPROCS(0), 8) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if data, err := osReadFile(filepath.Join(root, filepath.FromSlash(files[i]))); err == nil {
					pkgs[i], read[i] = javaPackageOf(data), true
				}
			}
		}()
	}
	for i := range files {
		next <- i
	}
	close(next)
	wg.Wait()
	out := make(map[string]string, len(files))
	for i, f := range files {
		if read[i] {
			out[f] = pkgs[i]
		}
	}
	return out
}

// subtypes are the types that extend or implement one of from, directly or
// not, from included.
func (t *javaTypes) subtypes(from []*javaType) map[*javaType]bool {
	subs := map[*javaType][]*javaType{}
	for _, list := range t.inFile {
		for _, x := range list {
			for _, s := range x.supers {
				subs[s] = append(subs[s], x)
			}
		}
	}
	set := map[*javaType]bool{}
	for len(from) > 0 {
		x := from[len(from)-1]
		from = from[:len(from)-1]
		if !set[x] {
			set[x] = true
			from = append(from, subs[x]...)
		}
	}
	return set
}

func filesOfLanguage(files []string, extension string) []string {
	var out []string
	for _, f := range files {
		if strings.HasSuffix(f, extension) {
			out = append(out, f)
		}
	}
	return out
}
