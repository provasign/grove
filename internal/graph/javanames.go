package graph

import (
	"strings"

	"github.com/provasign/grove/internal/core"
)

// How a name in a Java file leads to a type, the nearest way first. A name
// that leads nowhere is a library's: `extends Parser` with an import of
// org.antlr.v4.runtime.Parser has nothing to do with the classes of that name
// in the repository. Linking it to all of them gave Elasticsearch 1,337 wrong
// parents and most of its wrong constructor calls.
const (
	javaNotNamed = iota
	// A class around the name declares it or inherits it: 1 and 2 for the
	// class next to the name, 3 and 4 for the one around that, and so on.
	javaInClass
)

// The ways that come after every class around the name.
const (
	javaInFile = 1000 + iota
	javaImported
	javaSamePackage
	javaOnDemand   // import a.b.*
	javaLayoutFlat // the directory does not say which package it is
)

// javaNamed keeps the types that a name can stand for in a scope of a file:
// of those that are reached, the ones reached in the nearest way. scope is
// the qualified name of the class around the name, "" at the top.
func javaNamed(idx *edgeIndex, file, scope, name string, types []*core.SymbolRecord) []*core.SymbolRecord {
	name = strings.Join(strings.Fields(name), "")
	var out []*core.SymbolRecord
	best := javaNotNamed
	for _, t := range types {
		switch way := javaWay(idx, file, scope, name, t); {
		case way == javaNotNamed:
		case best == javaNotNamed || way < best:
			best, out = way, append(out[:0:0], t)
		case way == best:
			out = append(out, t)
		}
	}
	if best == javaNotNamed && kotlinFile(file) && !javaSaysWhich(idx, file, name) {
		return types // a Kotlin file need not lie where its package says
	}
	return out
}

// javaSaysWhich reports whether the file names the package of a type: in the
// name itself or in an import of it.
func javaSaysWhich(idx *edgeIndex, file, name string) bool {
	first, _, dotted := strings.Cut(name, ".")
	if dotted && !isUpperIdent(first) {
		return true
	}
	for imp := range idx.fileImports[file] {
		if strings.HasSuffix(imp, "."+first) && !kotlinRenamed(idx, file, imp) {
			return true
		}
	}
	return false
}

// kotlinUnaliased is a name with what the file imports under its first part:
// after `import a.b.Flow as JFlow`, JFlow.Publisher is a.b.Flow.Publisher.
func kotlinUnaliased(idx *edgeIndex, file, name string) string {
	first, rest, dotted := strings.Cut(name, ".")
	target, ok := idx.ktImportAliases[file][first]
	switch {
	case !ok:
		return name
	case dotted:
		return target + "." + rest
	}
	return target
}

// kotlinRenamed reports whether the file knows an import by another name only.
func kotlinRenamed(idx *edgeIndex, file, imp string) bool {
	for _, target := range idx.ktImportAliases[file] {
		if target == imp {
			return true
		}
	}
	return false
}

func kotlinFile(path string) bool {
	return strings.HasSuffix(path, ".kt") || strings.HasSuffix(path, ".kts")
}

func javaWay(idx *edgeIndex, file, scope, name string, t *core.SymbolRecord) int {
	own := javaTypeName(t)
	first, rest, dotted := strings.Cut(name, ".")
	if dotted && !isUpperIdent(first) {
		// Written out from its package.
		return javaIsNamed(idx, name, own, t)
	}
	// head is the type that the first part of the name has to lead to.
	head := own
	if dotted {
		outer, ok := strings.CutSuffix(own, "."+rest)
		if !ok {
			return javaNotNamed
		}
		head = outer
	}
	in := javaScopeOf(head)
	if head != first && !strings.HasSuffix(head, "."+first) {
		return javaNotNamed
	}
	way := javaInClass
	for at := scope; at != "" && in != ""; at = javaScopeOf(at) {
		if t.FilePath == file && at == in {
			return way
		}
		if javaInherits(idx, file, at, javaSimpleName(in)) {
			return way + 1
		}
		way += 2
	}
	if t.FilePath == file && in == "" && !(kotlinFile(file) && javaSaysWhich(idx, file, first)) {
		// In Java an import of the same name does not compile beside it. In
		// Kotlin it does, and the import is the one meant.
		return javaInFile
	}
	imported, onDemand := javaNotNamed, false
	elsewhere := false
	for imp := range idx.fileImports[file] {
		imp = strings.TrimPrefix(imp, "static ")
		if from, ok := strings.CutSuffix(imp, ".*"); ok {
			onDemand = onDemand || javaIsNamed(idx, from+"."+first, head, t) != javaNotNamed
			continue
		}
		if strings.HasSuffix(imp, "."+first) && !kotlinRenamed(idx, file, imp) {
			elsewhere = true
			if way := javaIsNamed(idx, imp, head, t); imported == javaNotNamed || way != javaNotNamed && way < imported {
				imported = way
			}
		}
	}
	if elsewhere {
		return imported // the import says which one
	}
	dir := idx.javaDir(t.FilePath)
	switch {
	case in == "" && javaOnePackage(idx.javaDir(file), dir):
		return javaSamePackage
	case onDemand:
		return javaOnDemand
	case in == "" && (javaFlat(dir) || javaFlat(idx.javaDir(file))):
		return javaLayoutFlat
	}
	return javaNotNamed
}

// javaTypeName is the name of a type from the top of its file: Outer.Inner.
func javaTypeName(t *core.SymbolRecord) string {
	switch {
	case t.QualifiedName != "":
		return t.QualifiedName
	case t.ParentSymbol != "":
		return t.ParentSymbol + "." + t.Name
	}
	return t.Name
}

func javaSimpleName(qualified string) string {
	return qualified[strings.LastIndexByte(qualified, '.')+1:]
}

func javaScopeOf(qualified string) string {
	return qualified[:max(strings.LastIndexByte(qualified, '.'), 0)]
}

// javaIsNamed says whether full ("a.b.Outer.Inner") is the type own
// ("Outer.Inner"): javaImported where its directory ends with that package,
// javaLayoutFlat where the directory does not say.
func javaIsNamed(idx *edgeIndex, full, own string, t *core.SymbolRecord) int {
	pkg, ok := strings.CutSuffix(full, "."+own)
	if !ok {
		return javaNotNamed
	}
	pkg = strings.ReplaceAll(pkg, ".", "/")
	if declared, ok := idx.kotlinPackage[t.FilePath]; ok {
		// The file says its package, and its directory says another.
		if declared == pkg {
			return javaImported
		}
		return javaNotNamed
	}
	dir := idx.javaDir(t.FilePath)
	switch {
	case javaDirIs(dir, pkg):
		return javaImported
	case javaFlat(dir), kotlinFile(t.FilePath) && javaDirIs(pkg, kotlinSubfolder(dir)):
		return javaLayoutFlat
	}
	return javaNotNamed
}

// kotlinSubfolder is a directory below its source folder. Kotlin projects may
// leave out what all their packages have in common: src/flow/Flow.kt is of
// the package kotlinx.coroutines.flow.
func kotlinSubfolder(dir string) string {
	parts := strings.Split(dir, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		switch parts[i] {
		case "src", "main", "java", "kotlin", "test", "tests":
			return strings.Join(parts[i+1:], "/")
		}
	}
	return dir
}

// javaUsualRoot is where the directory of a declared package starts.
const javaUsualRoot = "src/main/java/"

// javaDir is the directory that says which package a file is of: its own, or
// where the file says another package, the one it would usually be in.
// Elasticsearch generates classes of org.elasticsearch.compute into
// org/elasticsearch/xpack/compute, and they lost their parents in it.
func (idx *edgeIndex) javaDir(file string) string {
	if dir, ok := idx.javaPackageDir[file]; ok {
		return dir
	}
	return dirOf(file)
}

func javaDirIs(dir, pkg string) bool { return dir == pkg || strings.HasSuffix(dir, "/"+pkg) }

// javaOnePackage reports whether the files of two directories are of one
// package: src/main/java/a/b and src/test/java/a/b. Where neither has the
// usual path before its package, two directories at the end have to agree.
func javaOnePackage(a, b string) bool {
	if a == b {
		return true
	}
	if javaFlat(a) || javaFlat(b) {
		return false
	}
	pa, okA := javaPackageSuffix(a)
	pb, okB := javaPackageSuffix(b)
	switch {
	case okA && okB:
		return pa == pb
	case okA:
		return pa != "" && javaDirIs(b, pa)
	case okB:
		return pb != "" && javaDirIs(a, pb)
	}
	sa, sb := strings.Split(a, "/"), strings.Split(b, "/")
	n := 0
	for n < len(sa) && n < len(sb) && sa[len(sa)-1-n] == sb[len(sb)-1-n] {
		n++
	}
	return n >= 2
}

// javaFlat reports whether a directory says nothing of a package: sources put
// together in one place. A directory below a source root is that of a
// package whatever its last part is: com/acme/test is the package
// com.acme.test, and a library's Base was linked to the Base in it.
func javaFlat(dir string) bool {
	if pkg, ok := javaPackageSuffix(dir); ok && pkg != "" {
		return false
	}
	switch baseOf(dir) {
	case "", ".", "src", "main", "java", "kotlin", "test", "tests", "source", "sources":
		return true
	}
	return false
}

// javaInherits reports whether the class at scope has outer among its parents,
// by their names: the types that outer declares need no import then.
func javaInherits(idx *edgeIndex, file, scope, outer string) bool {
	key := file + "\x00" + scope
	if known, ok := idx.javaParents.Load(key); ok {
		return known.(map[string]bool)[outer]
	}
	parents := map[string]bool{}
	for next := javaParentsAt(idx, file, scope); len(next) > 0 && len(parents) < 200; next = next[1:] {
		base := javaSimpleName(next[0])
		if parents[base] {
			continue
		}
		parents[base] = true
		next = append(next, javaParentsOfNamed(idx, file, next[0])...)
	}
	idx.javaParents.Store(key, parents)
	return parents[outer]
}

// javaParentsAt are the parents, as written, of the class at scope in a file.
func javaParentsAt(idx *edgeIndex, file, scope string) []string {
	for _, s := range idx.byFile[file] {
		if s.Language == "java" && javaHasParents(s) && javaTypeName(s) == scope {
			return javaAllParentNames(s)
		}
	}
	return baseClassesFor(idx, languageOfFile(idx, file), javaSimpleName(scope), dirOf(file))
}

// javaParentsOfNamed are the parents of a class by its name, as written in
// file. Of Outer.Base they are those of the Base in Outer, wherever that is:
// other classes called Base have other parents.
func javaParentsOfNamed(idx *edgeIndex, file, name string) []string {
	simple := javaSimpleName(name)
	for outer, rest, ok := strings.Cut(name, "."); ok && !isUpperIdent(outer); outer, rest, ok = strings.Cut(name, ".") {
		name = rest // the package
	}
	if name != simple && !kotlinFile(file) {
		var out []string
		found := false
		for _, s := range idx.byName[strings.ToLower(simple)] {
			if s.Language != "java" || s.Name != simple || !javaHasParents(s) {
				continue
			}
			if own := javaTypeName(s); own == name || strings.HasSuffix(own, "."+name) {
				found = true
				out = append(out, javaAllParentNames(s)...)
			}
		}
		if found {
			return out
		}
	}
	return baseClassesFor(idx, languageOfFile(idx, file), simple, dirOf(file))
}

// javaNearestCopies leaves out a class that is declared once more, nearer to
// the file: modules that hold the same sources (guava and android/guava). Two
// that are equally near stay.
func javaNearestCopies(idx *edgeIndex, file string, types []*core.SymbolRecord) []*core.SymbolRecord {
	if len(types) < 2 {
		return types
	}
	var out []*core.SymbolRecord
	for _, t := range types {
		nearest := true
		for _, o := range types {
			if javaTypeName(o) == javaTypeName(t) && javaOnePackage(idx.javaDir(o.FilePath), idx.javaDir(t.FilePath)) &&
				sharedDirs(file, o.FilePath) > sharedDirs(file, t.FilePath) {
				nearest = false
				break
			}
		}
		if nearest {
			out = append(out, t)
		}
	}
	return out
}

// sharedDirs is how many directories two files have in common, from the root.
func sharedDirs(a, b string) int {
	n := 0
	for {
		x, restA, okA := strings.Cut(a, "/")
		y, restB, okB := strings.Cut(b, "/")
		if !okA || !okB || x != y {
			return n
		}
		n, a, b = n+1, restA, restB
	}
}

// javaNamedFrom is javaNamed for a name in the code of a method or a
// constructor, or in the clause of a type.
func javaNamedFrom(idx *edgeIndex, symbol *core.SymbolRecord, name string, types []*core.SymbolRecord) []*core.SymbolRecord {
	return javaNamed(idx, symbol.FilePath, javaScopeOf(javaTypeName(symbol)), name, types)
}

// javaClassAround is the class a constructor or a method is declared in.
func javaClassAround(idx *edgeIndex, member *core.SymbolRecord) *core.SymbolRecord {
	in := javaScopeOf(javaTypeName(member))
	var found *core.SymbolRecord
	for _, c := range idx.byFile[member.FilePath] {
		if c.Kind != core.KindClass && c.Kind != core.KindEnum {
			continue
		}
		if javaTypeName(c) == in {
			return c
		}
		if found == nil && c.Name == member.ParentSymbol {
			found = c
		}
	}
	return found
}

// javaParentNames is what a class extends, as written: Outer.Base.
func javaParentNames(class *core.SymbolRecord) []string {
	return matchNameList(extendsRe, stripAngleBrackets(declHeader(class)))
}

// javaClassesNamed are the classes that a name in the code or the clause of
// from stands for.
func javaClassesNamed(idx *edgeIndex, from *core.SymbolRecord, written string) []*core.SymbolRecord {
	simple := javaSimpleName(written)
	var classes []*core.SymbolRecord
	for _, c := range idx.byName[strings.ToLower(simple)] {
		if c.Language == "java" && c.Name == simple && c.Kind == core.KindClass {
			classes = append(classes, c)
		}
	}
	return javaNamedFrom(idx, from, written, classes)
}

// javaWritten is the name after a `new`, with what stands before it where that
// is a type or a package: `new Outer.Inner()`, but not `outer.new Inner()`.
func javaWritten(qualifier, chain, name string) string {
	if isUpperIdent(qualifier) || strings.Contains(chain, ".") {
		return chain + "." + name
	}
	return name
}

// javaConstructorsNamed keeps the constructors of the classes that a name in
// the code of from stands for.
func javaConstructorsNamed(idx *edgeIndex, from *core.SymbolRecord, written string, ctors []*core.SymbolRecord) []*core.SymbolRecord {
	classes := map[string]bool{}
	for _, c := range javaClassesNamed(idx, from, written) {
		classes[c.FilePath+"\x00"+javaTypeName(c)] = true
	}
	var out []*core.SymbolRecord
	for _, c := range ctors {
		if classes[c.FilePath+"\x00"+javaScopeOf(javaTypeName(c))] {
			out = append(out, c)
		}
	}
	return out
}

// javaHeirCallers are the callers for which a class with other parents than
// before changes what a name stands for: those in a class that descends from
// it, and those that create one. Neither their file nor the files they import
// need to name it. Descent goes by simple names, so it takes in too many
// rather than too few.
func javaHeirCallers(prev, symbols []core.SymbolRecord, changedFiles map[string]bool) map[string]bool {
	parentsIn := func(list []core.SymbolRecord) map[string]string {
		out := map[string]string{}
		for i := range list {
			if s := &list[i]; s.Language == "java" && changedFiles[s.FilePath] && javaHasParents(s) {
				out[s.FilePath+"\x00"+javaTypeName(s)] = strings.Join(javaAllParentNames(s), ",")
			}
		}
		return out
	}
	before, now := parentsIn(prev), parentsIn(symbols)
	names := map[string]bool{}
	var next []string
	add := func(name string) {
		if name = strings.ToLower(name); !names[name] {
			names[name] = true
			next = append(next, name)
		}
	}
	for key, parents := range before {
		if got, still := now[key]; !still || got != parents {
			add(javaSimpleName(key[strings.IndexByte(key, 0)+1:]))
		}
	}
	for key := range now {
		if _, was := before[key]; !was {
			add(javaSimpleName(key[strings.IndexByte(key, 0)+1:]))
		}
	}
	if len(next) == 0 {
		return nil
	}
	heirs := map[string][]string{}
	for i := range symbols {
		if s := &symbols[i]; s.Language == "java" && javaHasParents(s) {
			for _, p := range javaAllParentNames(s) {
				p = strings.ToLower(javaSimpleName(p))
				heirs[p] = append(heirs[p], s.Name)
			}
		}
	}
	for len(next) > 0 {
		name := next[0]
		next = next[1:]
		for _, heir := range heirs[name] {
			add(heir)
		}
	}
	out := map[string]bool{}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "java" || len(s.CallSites) == 0 {
			continue
		}
		in := callSitesTouchNames(s.CallSites, names)
		for at := javaScopeOf(javaTypeName(s)); at != "" && !in; at = javaScopeOf(at) {
			in = names[strings.ToLower(javaSimpleName(at))]
		}
		if in {
			out[s.ID] = true
		}
	}
	return out
}

func javaHasParents(s *core.SymbolRecord) bool {
	return s.Kind == core.KindClass || s.Kind == core.KindInterface || s.Kind == core.KindEnum
}

func javaAllParentNames(s *core.SymbolRecord) []string {
	text := stripAngleBrackets(declHeader(s))
	return append(matchNameList(extendsRe, text), matchNameList(implementsRe, text)...)
}

// javaWithoutPermits leaves out the subclasses that a sealed type permits:
// they follow its parents, and are not parents.
func javaWithoutPermits(sig string) string {
	if i := inheritanceKeyword(sig, "permits"); i >= 0 {
		return sig[:i]
	}
	return sig
}
