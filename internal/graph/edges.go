package graph

import (
	"fmt"
	"github.com/provasign/astkit/textmask"
	"os"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/provasign/grove/internal/core"
	"sort"
	"strconv"
)

// edgeIndex holds per-build symbol indexes used by the edge constructors.
type edgeIndex struct {
	byName map[string][]*core.SymbolRecord // lowercase name → symbols
	byFile map[string][]*core.SymbolRecord
	byID   map[string]*core.SymbolRecord

	// fileImports maps filePath → set of import strings declared in that file.
	// We pick the union over all symbols in the file since the parser sets
	// Imports per-symbol from the same file-level import list.
	fileImports map[string]map[string]struct{}

	// dirToFiles maps directory → []filePath for O(1) Go same-package lookup.
	// Without this index, importedFiles would scan byFile (O(n)) for every
	// file in the same directory, yielding O(n²) total for a repo with many
	// same-directory files (e.g. a 50-file package).
	dirToFiles map[string][]string
	// javaPackageFiles maps a package path (javaPackageSuffix) to the files
	// of every directory that has it: src/main and src/test, in any module.
	javaPackageFiles map[string][]string
	// javaParents keeps javaInherits: file + "\x00" + class -> the names of
	// its parents. Written by the parallel call workers.
	javaParents sync.Map

	// dirFilesLower / dirFilesByBase support O(import-depth) resolution of
	// package/directory imports: a dir matches an import when the import
	// path equals it or ends with "/"+dir (looked up via the import's
	// slash-suffixes), or when the dir's last segment equals the import's
	// last segment. The previous implementation scanned every directory per
	// import — ~0.5 billion string ops on a 19k-file monorepo.
	dirFilesLower  map[string][]string
	dirFilesByBase map[string][]string
	// workspaceFiles memoizes jsWorkspaceFiles per package specifier.
	workspaceFiles sync.Map
	// jsPackageImports: file -> local name -> package it is imported from.
	jsPackageImports map[string]map[string]string

	// importPathToFiles maps a slash-separated import path without extension to
	// files whose path matches that import exactly or by package directory.
	importPathToFiles map[string][]string
	// pathSuffix / dirSuffix map every segment-boundary suffix ("c", "b/c",
	// "a/b/c") of an importPathToFiles / dirFilesLower key to the keys that
	// end with it, sorted. Import lookups by suffix used to scan every key
	// once per import (django: 62% of index construction).
	pathSuffix map[string][]string
	dirSuffix  map[string][]string

	// baseToFiles maps lowercase basename without extension to files.
	baseToFiles map[string][]string

	// wholeRepoScope is the single every-file set shared by all files of
	// whole-repo-scope languages (see importedFiles); built lazily.
	wholeRepoScope map[string]struct{}
	// rustCrateScope is the shared crate-closure set per Rust crate root.
	rustCrateScope map[string]map[string]struct{}
	// importedFilesCache memoizes the result of importedFiles() per file.
	importedFilesCache map[string]map[string]struct{}
	// pyReexportCache memoizes pyReexportFiles; like importedFilesCache it
	// is written only while importedFiles is warmed, serially.
	pyReexportCache map[pyReexportKey][]string

	// qualifierFiles memoizes importFilesForQualifier per (file, qualifier).
	// Unlike importedFilesCache it cannot be pre-warmed — the qualifier set
	// is only known while resolving call sites — so it is a sync.Map: the
	// parallel call workers hit it concurrently, and a caller resolving
	// "json.Marshal" in a 400-call file recomputes the identical import
	// walk once per call site otherwise. Values are READ-ONLY; nothing
	// mutates a returned map.
	qualifierFiles sync.Map // string("file\x00qualifier") → qualifierFileSet
	// classBodies / maskedLines memoize classBody and maskedSymbolLines
	// (localtypes.go) per symbol ID; classBodies also holds PHP trait rules
	// (phpClassTraitRules) under a "php-traits\x00" key prefix.
	classBodies sync.Map
	maskedLines sync.Map
	// memo holds what the type inference reads off a class or a file for
	// each of its methods alike (memoized): computed per method, a class of
	// n methods cost n times its own size.
	memo sync.Map // memoKey -> value
	// tsPropMembers memoizes tspropertytypes.go lookups, each a function of
	// the index alone: member targets ("m\x00prop\x00member"), property
	// declarations ("d\x00prop"), masked type bodies ("b\x00id").
	tsPropMembers sync.Map
	// tsTypeContainersList: the TS/JS interfaces and type aliases, built
	// once by tsTypeContainers.
	tsTypeContainersOnce sync.Once
	tsTypeContainersList []*core.SymbolRecord

	// Rust crate topology: visibility in Rust is crate-wide (any item is
	// reachable through crate:: paths without a per-file use), so scope is
	// the enclosing crate plus used workspace crates. A crate root is a
	// directory holding lib.rs or main.rs; files attach to the nearest
	// root above them.
	rustCrateOfFile map[string]string   // .rs file → crate root dir
	rustCrateFiles  map[string][]string // crate root dir → files under it
	rustCrateByName map[string]string   // normalized crate name → root dir
	// rustInlineRefs lists, per .rs file, the leading path segments of
	// inline paths in its bodies (`grep::regex::X::new()` → grep): a crate
	// used only through fully qualified paths has no `use` line, and its
	// files were out of scope (ripgrep's hiargs.rs never imports grep).
	rustInlineRefs map[string][]string

	// pyModuleGlobals maps a Python module-level global's name to its declared
	// class type ("g" → "_AppCtxGlobalsProxy"), built from KindVariable symbols
	// astkit emits for annotated module-level assignments. Only unambiguous
	// names are kept (a name declared with conflicting types across modules is
	// dropped). Empty when the indexer predates module-var extraction, so the
	// resolution paths that consult it are no-ops on older indexes.
	pyModuleGlobals map[string]string
	// pyFileGlobals maps a Python file to its module-level variables' class
	// types: annotated (`g: _AppCtxGlobalsProxy`) or constructed
	// (`app = Flask(__name__)`, `bp = Blueprint(...)`). Keyed per file, unlike
	// pyModuleGlobals, because a name like `app` exists in many modules;
	// importers resolve through their import binding to the defining file.
	pyFileGlobals    map[string]map[string]string
	pyImportBindings map[string]map[string][]pyImportBinding
	jsImportAliases  map[string]map[string]string
	jsReExports      map[string]map[string]struct{}
	goImportAliases  map[string]map[string]string
	// ktImportAliases: Kotlin file -> name after `as` -> what it imports.
	ktImportAliases map[string]map[string]string
	// javaPackageDir: Java file that lies elsewhere than its package says ->
	// the directory it would be in (see javaDir).
	javaPackageDir map[string]string
	// kotlinPackage: Kotlin file whose directory does not end with its
	// package -> that package, as a path. It says which class an import
	// names. The directory stays what says which files are near: a Kotlin
	// project that leaves the common start of its packages out of its
	// directories has most of its files here, in every module and platform.
	kotlinPackage map[string]string

	// pySubclasses is the inverse of pyBaseClasses over every indexed
	// Python class (base name → direct subclass names), built lazily for
	// template-method dispatch.
	subclasses     map[string]map[string][]string // language → base name → direct subclass names
	subclassesOnce sync.Once
}

func newEdgeIndex(symbols []core.SymbolRecord) *edgeIndex {
	idx := &edgeIndex{
		byName:             make(map[string][]*core.SymbolRecord),
		byFile:             make(map[string][]*core.SymbolRecord),
		byID:               make(map[string]*core.SymbolRecord),
		fileImports:        make(map[string]map[string]struct{}),
		dirToFiles:         make(map[string][]string),
		javaPackageFiles:   make(map[string][]string),
		dirFilesLower:      make(map[string][]string),
		dirFilesByBase:     make(map[string][]string),
		importPathToFiles:  make(map[string][]string),
		baseToFiles:        make(map[string][]string),
		importedFilesCache: make(map[string]map[string]struct{}),
		pyImportBindings:   make(map[string]map[string][]pyImportBinding),
		jsImportAliases:    make(map[string]map[string]string),
		jsPackageImports:   make(map[string]map[string]string),
		jsReExports:        make(map[string]map[string]struct{}),
		goImportAliases:    make(map[string]map[string]string),
		ktImportAliases:    make(map[string]map[string]string),
		javaPackageDir:     make(map[string]string),
		kotlinPackage:      make(map[string]string),
	}
	seenPyBinding := map[string]bool{}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "python" {
			continue
		}
		for _, imp := range s.Imports {
			line, local, target, ok := core.ParsePythonImportBinding(imp)
			if !ok {
				continue
			}
			key := s.FilePath + "\x00" + local + "\x00" + target + "\x00" + strconv.Itoa(line)
			if seenPyBinding[key] {
				continue
			}
			seenPyBinding[key] = true
			if idx.pyImportBindings[s.FilePath] == nil {
				idx.pyImportBindings[s.FilePath] = map[string][]pyImportBinding{}
			}
			idx.pyImportBindings[s.FilePath][local] = append(idx.pyImportBindings[s.FilePath][local], pyImportBinding{line: line, target: target})
		}
	}
	for i := range symbols {
		s := &symbols[i]
		idx.byID[s.ID] = s
		idx.byName[strings.ToLower(s.Name)] = append(idx.byName[strings.ToLower(s.Name)], s)
		idx.byFile[s.FilePath] = append(idx.byFile[s.FilePath], s)
		if _, ok := idx.fileImports[s.FilePath]; !ok {
			idx.fileImports[s.FilePath] = make(map[string]struct{})
		}
		for _, imp := range s.Imports {
			if _, _, _, binding := core.ParsePythonImportBinding(imp); binding {
				continue
			}
			if local, pkg, named := core.ParseJSImportPackage(imp); named {
				if idx.jsPackageImports[s.FilePath] == nil {
					idx.jsPackageImports[s.FilePath] = map[string]string{}
				}
				idx.jsPackageImports[s.FilePath][local] = pkg
				continue
			}
			if local, target, alias := core.ParseJSImportAlias(imp); alias {
				if idx.jsImportAliases[s.FilePath] == nil {
					idx.jsImportAliases[s.FilePath] = map[string]string{}
				}
				idx.jsImportAliases[s.FilePath][local] = target
				continue
			}
			if target, reexport := core.ParseJSImportReExport(imp); reexport {
				if idx.jsReExports[s.FilePath] == nil {
					idx.jsReExports[s.FilePath] = map[string]struct{}{}
				}
				idx.jsReExports[s.FilePath][target] = struct{}{}
				continue
			}
			if local, target, alias := core.ParseGoImportAlias(imp); alias {
				if idx.goImportAliases[s.FilePath] == nil {
					idx.goImportAliases[s.FilePath] = map[string]string{}
				}
				idx.goImportAliases[s.FilePath][local] = target
				// The target still belongs to ordinary import scope; the alias
				// map only supplies the stricter qualifier-to-target binding.
				idx.fileImports[s.FilePath][target] = struct{}{}
				continue
			}
			if local, target, alias := core.ParseKotlinImportAlias(imp); alias {
				if idx.ktImportAliases[s.FilePath] == nil {
					idx.ktImportAliases[s.FilePath] = map[string]string{}
				}
				idx.ktImportAliases[s.FilePath][local] = target
				continue
			}
			if pkg, declared := core.ParseJavaPackage(imp); declared {
				if kotlinFile(s.FilePath) {
					idx.kotlinPackage[s.FilePath] = strings.ReplaceAll(pkg, ".", "/")
				} else {
					idx.javaPackageDir[s.FilePath] = javaUsualRoot + strings.ReplaceAll(pkg, ".", "/")
				}
				continue
			}
			if strings.Contains(imp, "#") {
				continue // Python from-import member: validated below
			}
			idx.fileImports[s.FilePath][imp] = struct{}{}
		}
	}
	// Candidate order is resolution order: first-match rules, fan-out caps
	// and native (file, name) lookups all read byName/byFile slices in
	// sequence, and the indexer hands symbols over in no fixed order (a
	// parallel walk). Sort every slice by (file, span, ID) so the graph is a
	// function of the code, not of scheduling — socket.io's Socket.run vs
	// nested `function run` flipped 3 edges run-to-run before this.
	for _, syms := range idx.byName {
		sortSymbolRecords(syms)
	}
	for _, syms := range idx.byFile {
		sortSymbolRecords(syms)
	}
	idx.assignPyImportOwners()
	// Build dirToFiles after byFile is populated so each directory maps to
	// all its files in one pass (O(n) total, vs O(n) per-file scan later).
	// Iterate file paths SORTED: these derived slices feed first-match and
	// capped resolution downstream, so their order must not depend on map
	// iteration (which made ~12 of 859k edges flap run-to-run on grafana).
	for _, f := range sortedFileKeys(idx.byFile) {
		d := dirOf(f)
		idx.dirToFiles[d] = append(idx.dirToFiles[d], f)
		named := f // the path an import leads to
		if usual, ok := idx.javaPackageDir[f]; ok {
			d, named = usual, usual+"/"+baseOf(f)
		}
		if dLower := strings.ToLower(d); dLower != "" && dLower != "." {
			idx.dirFilesLower[dLower] = append(idx.dirFilesLower[dLower], f)
			idx.dirFilesByBase[baseOf(dLower)] = append(idx.dirFilesByBase[baseOf(dLower)], f)
		}
		idx.importPathToFiles[strings.ToLower(trimExt(named))] = append(idx.importPathToFiles[strings.ToLower(trimExt(named))], f)
		idx.baseToFiles[strings.ToLower(baseNameNoExt(f))] = append(idx.baseToFiles[strings.ToLower(baseNameNoExt(f))], f)
	}
	for d, files := range idx.dirToFiles { // read as a set, so in any order
		if pkg, ok := javaPackageSuffix(d); ok {
			idx.javaPackageFiles[pkg] = append(idx.javaPackageFiles[pkg], files...)
		}
	}
	for f, d := range idx.javaPackageDir {
		pkg := strings.TrimPrefix(d, javaUsualRoot)
		idx.javaPackageFiles[pkg] = append(idx.javaPackageFiles[pkg], f)
	}
	idx.pathSuffix = segmentSuffixIndex(idx.importPathToFiles)
	idx.dirSuffix = segmentSuffixIndex(idx.dirFilesLower)
	idx.buildRustCrates()
	if traceCalls && len(idx.rustCrateByName) > 0 {
		fmt.Fprintf(os.Stderr, "grove-trace rust-crates %v\n", idx.rustCrateByName)
	}
	idx.buildRustInlineRefs(symbols)
	idx.buildPyModuleGlobals(symbols)
	idx.bindPySubmoduleImports(symbols)
	return idx
}

// namedSymbols returns exact-name candidates while allowing languages such as
// C++ to preserve a namespace-qualified identity in QualifiedName. byName is
// intentionally keyed by the leaf Name, so qualified lookups must first peel
// that leaf and then verify the full identity.
func namedSymbols(idx *edgeIndex, name string) []*core.SymbolRecord {
	leaf := name
	if split := strings.LastIndex(name, "::"); split >= 0 {
		leaf = name[split+2:]
	}
	var out []*core.SymbolRecord
	for _, candidate := range idx.byName[strings.ToLower(leaf)] {
		if leaf != name {
			if candidate.QualifiedName == name {
				out = append(out, candidate)
			}
		} else if candidate.Name == name {
			out = append(out, candidate)
		}
	}
	return out
}

// bindPySubmoduleImports turns "module#name" from-import members into plain
// module imports when the member is an in-repo submodule (`from . import
// cli` → ".cli"). A member that resolves to no file is a class/function
// binding and is dropped: recording it would make its bare name look like
// an import whose files are empty, and narrowByImport would then drop every
// call qualified by it.
func (idx *edgeIndex) bindPySubmoduleImports(symbols []core.SymbolRecord) {
	done := map[string]bool{}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "python" {
			continue
		}
		for _, imp := range s.Imports {
			if _, _, _, binding := core.ParsePythonImportBinding(imp); binding {
				continue
			}
			if _, _, alias := core.ParseJSImportAlias(imp); alias {
				continue
			}
			if _, _, named := core.ParseJSImportPackage(imp); named {
				continue
			}
			if _, _, alias := core.ParseGoImportAlias(imp); alias {
				continue
			}
			mod, name, ok := strings.Cut(imp, "#")
			if !ok {
				continue
			}
			key := s.FilePath + "\x00" + imp
			if done[key] {
				continue
			}
			done[key] = true
			path := mod + "." + name
			if strings.HasSuffix(mod, ".") {
				path = mod + name
			}
			if len(idx.pyModuleFiles(s.FilePath, path)) > 0 {
				idx.fileImports[s.FilePath][path] = struct{}{}
			}
		}
	}
}

// pyModuleFiles resolves a Python module path ("flask.cli", ".cli",
// "..sansio.app") from fromFile to its indexed files: the module file or
// the package directory's files. Relative paths anchor on fromFile's
// directory; absolute ones match any file whose path ends with the module
// segments.
func (idx *edgeIndex) pyModuleFiles(fromFile, modPath string) []string {
	dots := 0
	for dots < len(modPath) && modPath[dots] == '.' {
		dots++
	}
	segs := strings.Split(modPath[dots:], ".")
	if len(segs) == 1 && segs[0] == "" {
		return nil
	}
	if dots > 0 {
		// One dot is the current package; each further dot climbs one.
		return idx.resolveRelativeImport(fromFile, strings.Repeat("../", dots-1)+strings.Join(segs, "/"))
	}
	joined := strings.ToLower(strings.Join(segs, "/"))
	var out []string
	for _, pathKey := range idx.pathSuffix[joined] {
		if idx.pyNestedInPackage(pathKey, joined) {
			continue
		}
		out = append(out, idx.importPathToFiles[pathKey]...)
	}
	for _, dir := range idx.dirSuffix[joined] {
		if idx.pyNestedInPackage(dir, joined) {
			continue
		}
		out = append(out, idx.dirFilesLower[dir]...)
	}
	return out
}

// pyHierarchyKnown reports whether every base in cls's ancestry (four
// levels) is an indexed class; an aliased or external base hides what the
// class inherits (flask: `class Blueprint(SansioBlueprint)`).
func pyHierarchyKnown(idx *edgeIndex, cls, dir string) bool {
	level := []string{cls}
	seen := map[string]bool{}
	for depth := 0; depth < 4 && len(level) > 0; depth++ {
		var next []string
		for _, c := range level {
			if seen[c] {
				continue
			}
			seen[c] = true
			classes := 0
			for _, cand := range idx.byName[strings.ToLower(c)] {
				if cand.Name == c && cand.Kind == core.KindClass && cand.Language == "python" {
					classes++
				}
			}
			if classes > 1 {
				return false // two classes share the name: the walk cannot tell them apart
			}
			for _, b := range pyBaseClasses(idx, c, dir) {
				if b == "object" || b == "ABC" || b == "abc.ABC" || b == "t.Generic" || strings.HasPrefix(b, "Generic[") {
					continue
				}
				if !typeSymbolExists(idx, b) {
					return false
				}
				next = append(next, b)
			}
		}
		level = next
	}
	return true
}

// tsElementProducers are library methods returning an element of their
// receiver (Map.get, Array.find), whose type may be one of ours.
var tsElementProducers = map[string]bool{
	"get": true, "find": true, "findLast": true, "at": true, "pop": true, "shift": true,
	"deref": true, "next": true, "item": true, "peek": true, "first": true, "last": true,
}

// tsProducerReturnTypes returns the declared return types (bare names) of
// the TS/JS functions and methods named producer, and whether any exists. An
// unannotated producer yields no types: nothing to narrow by.
func tsProducerReturnTypes(idx *edgeIndex, producer string) ([]string, bool) {
	exists := false
	seen := map[string]bool{}
	var out []string
	for _, f := range idx.byName[strings.ToLower(producer)] {
		if f.Name != producer || !tsFamilyLang(f.Language) {
			continue
		}
		switch f.Kind {
		case core.KindMethod, core.KindFunction, core.KindField, core.KindVariable:
		default:
			continue
		}
		exists = true
		ret := tsDeclaredReturnType(f.Signature)
		if ret == "" || ret == tsAnonymousType || ret == "this" || ret == "void" || ret == "any" || ret == "unknown" {
			return nil, true
		}
		if j := strings.LastIndexByte(ret, '.'); j >= 0 {
			ret = ret[j+1:]
		}
		if !seen[ret] {
			seen[ret] = true
			out = append(out, ret)
		}
	}
	return out, exists
}

func allTypesIndexed(idx *edgeIndex, types []string) bool {
	for _, t := range types {
		if !typeSymbolExists(idx, t) {
			return false
		}
	}
	return true
}

// csFieldTypeByName returns the declared type shared by every C# field or
// property named name, or "" when there are none or they disagree.
func csFieldTypeByName(idx *edgeIndex, name string) string {
	typ := ""
	for _, f := range idx.byName[strings.ToLower(name)] {
		if f.Name != name || f.Language != "csharp" || f.Kind != core.KindField || f.ParentSymbol == "" {
			continue
		}
		fields := map[string]string{}
		csClassFieldTypes(idx, f.ParentSymbol, f.FilePath, fields)
		t := fields[name]
		if t == "" || typ != "" && t != typ {
			return ""
		}
		typ = t
	}
	if typ == "" || !typeSymbolExists(idx, typ) {
		return ""
	}
	return typ
}

// cParamNames returns the parameter names of a C function's signature.
func cParamNames(fn *core.SymbolRecord) map[string]bool {
	sig := fn.Signature
	open := strings.IndexByte(sig, '(')
	close := strings.LastIndexByte(sig, ')')
	out := map[string]bool{}
	if open < 0 || close <= open {
		return out
	}
	for _, p := range splitTopLevel(sig[open+1:close], ',') {
		p = strings.TrimSpace(p)
		if i := strings.IndexByte(p, '['); i >= 0 {
			p = p[:i]
		}
		fields := strings.FieldsFunc(p, func(r rune) bool { return r == ' ' || r == '*' || r == '\t' || r == '&' })
		if len(fields) >= 2 {
			out[fields[len(fields)-1]] = true
		}
	}
	return out
}

// cHeaderStaticFanout reports whether caller sits in a header and every
// candidate is a static function in a file that includes that header.
func cHeaderStaticFanout(idx *edgeIndex, caller *core.SymbolRecord, cands []*core.SymbolRecord) bool {
	if !strings.HasSuffix(caller.FilePath, ".h") && !strings.HasSuffix(caller.FilePath, ".hpp") || len(cands) == 0 {
		return false
	}
	header := baseOf(caller.FilePath)
	for _, c := range cands {
		if c.Kind != core.KindFunction || !hasModifier(c, "static") {
			return false
		}
		included := false
		for imp := range idx.fileImports[c.FilePath] {
			if baseOf(strings.Trim(imp, "\"<> ")) == header {
				included = true
				break
			}
		}
		if !included {
			return false
		}
	}
	return true
}

// pyIsSubclass reports whether cls inherits from base (within four levels).
func pyIsSubclass(idx *edgeIndex, cls, base, dir string) bool {
	level := []string{cls}
	seen := map[string]bool{}
	for depth := 0; depth < 5 && len(level) > 0; depth++ {
		var next []string
		for _, c := range level {
			if c == base && depth > 0 {
				return true
			}
			if seen[c] {
				continue
			}
			seen[c] = true
			next = append(next, pyBaseClasses(idx, c, dir)...)
		}
		level = next
	}
	return false
}

// pyNestedInPackage reports whether key matched the absolute module path
// suffix only below a package: in pkg/json, pkg/ has an __init__.py, so the
// module is pkg.json and `import json` is the standard library's (flask's
// json/provider.py: json.loads bound to its own loads methods, oracle
// review 2026-10-15). Suffix matching stays for source roots (src/flask).
func (idx *edgeIndex) pyNestedInPackage(key, suffix string) bool {
	if key == suffix || !strings.HasSuffix(key, "/"+suffix) {
		return false
	}
	parent := strings.TrimSuffix(key, "/"+suffix)
	for _, f := range idx.dirFilesLower[parent] {
		if strings.HasSuffix(f, "/__init__.py") && strings.EqualFold(f[:len(f)-len("/__init__.py")], parent) {
			return true
		}
	}
	return false
}

// segmentSuffixIndex maps each segment-boundary suffix of every key to the
// keys ending with it (a key is its own longest suffix), each list sorted.
func segmentSuffixIndex(m map[string][]string) map[string][]string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string][]string, len(keys)*2)
	for _, k := range keys {
		out[k] = append(out[k], k)
		for i := 0; i < len(k); i++ {
			if k[i] == '/' && i+1 < len(k) {
				out[k[i+1:]] = append(out[k[i+1:]], k)
			}
		}
	}
	return out
}

// rustPinByPath disambiguates same-named Rust types across crates for a
// type-path call: `grep::pcre2::RegexMatcherBuilder::new()` keeps the
// candidates whose file lies under the last module segment before the
// type (pcre2). Without a path nothing is preferred — an own-crate
// preference was tried and lost 143 real cross-crate edges on ripgrep.
// body is the caller's masked RawText (maskCode), so a path in a trailing
// comment on the call line pins nothing.
func rustPinByPath(idx *edgeIndex, symbol *core.SymbolRecord, body string, cs core.CallSite, qualifier string, cands []*core.SymbolRecord) []*core.SymbolRecord {
	if qualifier == "" || qualifier[0] < 'A' || qualifier[0] > 'Z' || cs.Line <= 0 || symbol.Span.Start <= 0 {
		return cands
	}
	name := cs.Callee
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	mod := ""
	off := cs.Line - symbol.Span.Start
	lines := strings.Split(body, "\n")
	if off >= 0 && off < len(lines) {
		re := localFnRes.get(`((?:[a-z_][a-z0-9_]*::)+)` + regexp.QuoteMeta(qualifier) + `::` + regexp.QuoteMeta(name) + `\b`)
		if m := re.FindStringSubmatch(lines[off]); m != nil {
			segs := strings.Split(strings.TrimSuffix(m[1], "::"), "::")
			mod = segs[len(segs)-1]
		}
	}
	if mod == "" {
		// A bare `RegexMatcherBuilder::new()` is disambiguated by the
		// `use grep::regex::RegexMatcherBuilder;` that brought it in.
		// Plain `grep_regex::RegexMatcher` or grouped
		// `grep_regex::{RegexMatcher, RegexMatcherBuilder}`.
		re := localFnRes.get(`([a-z_][a-z0-9_]*)::(?:\{[^}]*\b)?` + regexp.QuoteMeta(qualifier) + `\b`)
		imps := make([]string, 0, len(idx.fileImports[symbol.FilePath]))
		for imp := range idx.fileImports[symbol.FilePath] {
			imps = append(imps, imp)
		}
		sort.Strings(imps)
		for _, imp := range imps {
			if m := re.FindStringSubmatch(imp); m != nil {
				mod = m[1]
				break
			}
		}
	}
	switch mod {
	case "", "crate", "self", "super":
		return cands
	}
	// Package names commonly prefix the directory (grep_regex →
	// crates/regex): try the module name, then its last underscore token.
	names := []string{mod}
	if i := strings.LastIndexByte(mod, '_'); i >= 0 && i+1 < len(mod) {
		names = append(names, mod[i+1:])
	}
	for _, n := range names {
		var out []*core.SymbolRecord
		for _, c := range cands {
			if strings.Contains(c.FilePath, "/"+n+"/") || strings.HasSuffix(c.FilePath, "/"+n+".rs") || strings.Contains(c.FilePath, "/"+n+"-") {
				out = append(out, c)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return cands
}

// anyInFile reports whether a candidate is declared in file — a local
// definition shadows any import of the same name.
func anyInFile(cands []*core.SymbolRecord, file string) bool {
	for _, c := range cands {
		if c.FilePath == file {
			return true
		}
	}
	return false
}

// sortedFileImports returns a file's imports in a stable order. fileImports
// is a map; any loop that stops at the first match must not depend on Go's
// randomized map iteration, or the graph changes between index runs.
func (idx *edgeIndex) sortedFileImports(file string) []string {
	imps := make([]string, 0, len(idx.fileImports[file]))
	for imp := range idx.fileImports[file] {
		imps = append(imps, imp)
	}
	sort.Strings(imps)
	return imps
}

// rustImportedExternal reports whether the file imports a bare name from
// a crate outside the workspace (`use regex_syntax::escape;`,
// `use std::mem::replace;`, grouped forms included).
func rustImportedExternal(idx *edgeIndex, symbol *core.SymbolRecord, name string) bool {
	// The name must be a bound member: preceded by "::", "{" or ", " and
	// followed by a delimiter — never a module segment of a longer path.
	re := localFnRes.get(`(?:::|\{|,\s*)` + regexp.QuoteMeta(name) + `(?:\s*[,}]|\s+as\s|\s*$)`)
	for _, imp := range idx.sortedFileImports(symbol.FilePath) {
		imp = stripRustUsePrefix(imp)
		if !re.MatchString(imp) {
			continue
		}
		// The statement's ROOT head decides (`crate::{pathutil::{is_hidden}}`
		// is ours however deep the group nests).
		head := imp
		if strings.HasPrefix(head, "{") {
			// `use {a::x, b::y}`: find the member's own group.
			continue
		}
		if i := strings.Index(head, "::"); i >= 0 {
			head = head[:i]
		}
		head = strings.ToLower(strings.TrimSpace(head))
		switch head {
		case "crate", "self", "super":
			return false
		case "std", "core", "alloc":
			return true
		}
		if _, ok := idx.rustCrateByName[head]; ok {
			return false
		}
		if i := strings.LastIndexByte(head, '_'); i >= 0 && idx.rustCrateByName[head[i+1:]] != "" {
			return false
		}
		return true
	}
	return false
}

func rustPinBareImport(idx *edgeIndex, symbol *core.SymbolRecord, name string, cands []*core.SymbolRecord) []*core.SymbolRecord {
	if name == "" || len(cands) == 0 || anyInFile(cands, symbol.FilePath) {
		return cands
	}
	for _, raw := range sortedKeys(idx.fileImports[symbol.FilePath]) {
		imp := stripRustUsePrefix(raw)
		bound := ""
		if before, alias, ok := strings.Cut(imp, " as "); ok {
			imp, bound = strings.TrimSpace(before), strings.TrimSpace(alias)
		}
		module := ""
		if open := strings.IndexByte(imp, '{'); open >= 0 {
			if !localFnRes.get(`\b` + regexp.QuoteMeta(name) + `\b`).MatchString(imp[open:]) {
				continue
			}
			prefix := strings.TrimSuffix(strings.TrimSpace(imp[:open]), "::")
			if i := strings.LastIndex(prefix, "::"); i >= 0 {
				module = prefix[i+2:]
			}
		} else {
			parts := strings.Split(imp, "::")
			if len(parts) < 2 {
				continue
			}
			member := strings.TrimSpace(parts[len(parts)-1])
			if bound == "" {
				bound = member
			}
			if bound != name {
				continue
			}
			module = strings.TrimSpace(parts[len(parts)-2])
		}
		if module == "" {
			continue
		}
		var pinned []*core.SymbolRecord
		for _, candidate := range cands {
			if baseNameNoExt(candidate.FilePath) == module || baseOf(dirOf(candidate.FilePath)) == module {
				pinned = append(pinned, candidate)
			}
		}
		if len(pinned) > 0 {
			return pinned
		}
	}
	return cands
}

// rustImportHeads returns the crate-name heads of one `use` statement:
// "grep::regex::X" → [grep]; "pub use grep_printer as printer" →
// [grep_printer]; the 2018 grouped form "{grep::matcher::Matcher,
// termcolor::WriteColor}" → [grep termcolor] (it used to read as the
// crate "{grep" and ripgrep's grouped imports never joined scope).
// crate/self/super/std/core/alloc are dropped.
func rustImportHeads(imp string) []string {
	seg := stripRustUsePrefix(imp)
	var parts []string
	if strings.HasPrefix(seg, "{") {
		inner := strings.TrimSuffix(strings.TrimPrefix(seg, "{"), "}")
		parts = splitTopLevel(inner, ',')
	} else {
		parts = []string{seg}
	}
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if i := strings.Index(p, "::"); i >= 0 {
			p = p[:i]
		}
		// "grep_printer as printer" — the crate name ends at the first space.
		if i := strings.IndexByte(p, ' '); i >= 0 {
			p = p[:i]
		}
		p = strings.ToLower(strings.TrimSpace(p))
		switch p {
		case "", "crate", "super", "self", "std", "core", "alloc":
			continue
		}
		out = append(out, p)
	}
	return out
}

func stripRustUsePrefix(imp string) string {
	imp = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(imp), ";"))
	if strings.HasPrefix(imp, "pub(") {
		if end := strings.IndexByte(imp, ')'); end >= 0 {
			imp = strings.TrimSpace(imp[end+1:])
		}
	} else {
		imp = strings.TrimSpace(strings.TrimPrefix(imp, "pub "))
	}
	return strings.TrimSpace(strings.TrimPrefix(imp, "use "))
}

// rustInlinePathRe matches the leading segment of an inline path
// (`grep::regex::`), excluding `::` continuations of a longer path.
var rustInlinePathRe = regexp.MustCompile(`(?:^|[^\w:])([a-z][a-z0-9_]*)::`)

// buildRustInlineRefs records, per Rust file, the distinct leading path
// segments used inline in its symbols' bodies, restricted to names that
// are workspace crates (the only ones scope can act on).
func (idx *edgeIndex) buildRustInlineRefs(symbols []core.SymbolRecord) {
	if len(idx.rustCrateByName) == 0 {
		return
	}
	idx.rustInlineRefs = map[string][]string{}
	seen := map[string]map[string]bool{}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "rust" || s.RawText == "" {
			continue
		}
		// Comments and strings name paths too (`// Same contract as
		// beta::normalize`); only code paths widen the scope. The body is
		// masked only when the raw text mentions a workspace crate at all.
		var segs []string
		for _, m := range rustInlinePathRe.FindAllStringSubmatch(s.RawText, -1) {
			if idx.rustWorkspaceCrateSeg(m[1]) {
				segs = append(segs, m[1])
			}
		}
		if len(segs) == 0 {
			continue
		}
		segs = segs[:0]
		for _, m := range rustInlinePathRe.FindAllStringSubmatch(maskCode(s.Language, s.RawText), -1) {
			if idx.rustWorkspaceCrateSeg(m[1]) {
				segs = append(segs, m[1])
			}
		}
		for _, seg := range segs {
			if seen[s.FilePath] == nil {
				seen[s.FilePath] = map[string]bool{}
			}
			if !seen[s.FilePath][seg] {
				seen[s.FilePath][seg] = true
				idx.rustInlineRefs[s.FilePath] = append(idx.rustInlineRefs[s.FilePath], seg)
			}
		}
	}
}

// rustWorkspaceCrateSeg reports whether an inline path's leading segment
// names a workspace crate (or its last underscore token does: grep_regex ->
// regex).
func (idx *edgeIndex) rustWorkspaceCrateSeg(seg string) bool {
	switch seg {
	case "crate", "super", "self", "std", "core", "alloc":
		return false
	}
	if _, ok := idx.rustCrateByName[seg]; ok {
		return true
	}
	i := strings.LastIndexByte(seg, '_')
	return i >= 0 && idx.rustCrateByName[seg[i+1:]] != ""
}

// buildPyModuleGlobals collects the name→class-type map from Python
// module-level annotated variables (KindVariable symbols). A name declared
// with two different types in different modules is ambiguous and dropped, so
// resolution through it never guesses.
func (idx *edgeIndex) buildPyModuleGlobals(symbols []core.SymbolRecord) {
	var globals map[string]string
	var ambiguous map[string]bool
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "python" || s.Kind != core.KindVariable || slices.Contains(s.Modifiers, "module-value") {
			// Plain module assignments (module-value) have no annotation;
			// their "x = ..." signature is not a declared type.
			continue
		}
		ct := pyModuleGlobalType(s.Signature)
		if ct == "" {
			continue
		}
		if globals == nil {
			globals = map[string]string{}
			ambiguous = map[string]bool{}
		}
		if prev, ok := globals[s.Name]; ok && prev != ct {
			ambiguous[s.Name] = true
		}
		globals[s.Name] = ct
	}
	for name := range ambiguous {
		delete(globals, name)
	}
	idx.pyModuleGlobals = globals

	// Per-file module variables, including plain constructed ones. A name
	// assigned two different types in one file is dropped.
	files := map[string]map[string]string{}
	fileAmbiguous := map[string]bool{}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "python" || s.Kind != core.KindVariable || s.ParentSymbol != "" {
			continue
		}
		ct := ""
		if slices.Contains(s.Modifiers, "module-value") {
			if m := pyModuleVarCtorRe.FindStringSubmatch(s.Signature); m != nil && m[1] == s.Name && typeSymbolExists(idx, m[2]) {
				ct = m[2]
			}
		} else {
			ct = pyModuleGlobalType(s.Signature)
		}
		if ct == "" {
			continue
		}
		if files[s.FilePath] == nil {
			files[s.FilePath] = map[string]string{}
		}
		if prev, ok := files[s.FilePath][s.Name]; ok && prev != ct {
			fileAmbiguous[s.FilePath+"\x00"+s.Name] = true
		}
		files[s.FilePath][s.Name] = ct
	}
	for key := range fileAmbiguous {
		file, name, _ := strings.Cut(key, "\x00")
		delete(files[file], name)
	}
	idx.pyFileGlobals = files
}

// pyModuleVarCtorRe matches a plain module assignment from a constructor call:
// "app = Flask(__name__)", "bp = flask.Blueprint(...)".
var pyModuleVarCtorRe = regexp.MustCompile(`^\s*([A-Za-z_]\w*)\s*=\s*(?:\w+\.)*(_*[A-Z]\w*)\(`)

// creationSite reports whether the call site's source line instantiates
// the callee (`new Name(` / `new Name<`), for the languages whose
// extractors emit the type name as the callee of an object creation. body is
// the caller's masked RawText (maskCode): `new X(` in a comment or string on
// the call line is not a creation.
func creationSite(symbol *core.SymbolRecord, body string, cs core.CallSite) bool {
	switch symbol.Language {
	case "java", "csharp", "typescript", "tsx", "javascript", "php":
	default:
		return false
	}
	if cs.Callee == "" || strings.ContainsAny(cs.Callee, ".") || cs.Line <= 0 || symbol.Span.Start <= 0 {
		return false
	}
	off := cs.Line - symbol.Span.Start
	if off < 0 {
		return false
	}
	line, ok := lineAt(body, off)
	if !ok || !strings.Contains(line, "new") {
		return false
	}
	return localFnRes.get(`\bnew\s+(?:[\w.]+\.)?` + regexp.QuoteMeta(cs.Callee) + `\s*[(<{]`).MatchString(line)
}

// lineAt returns line n (from 0) of text.
func lineAt(text string, n int) (string, bool) {
	for ; n > 0; n-- {
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			return "", false
		}
		text = text[i+1:]
	}
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	return text, true
}

// localFunctionNames returns the names of the functions declared inside the
// caller's body: JS/TS `function name(` and `const name =`, Python
// `def name(`, Go `name := func`, Rust `fn name(`. The caller's own
// declaration (which also matches `def name(`) is excluded by starting after
// the first line. body is the caller's masked RawText (maskCode): a
// `def name(` in a docstring example, a comment or a template literal
// declares nothing. The body is read once per caller: a pattern per callee,
// each run over the whole body, took 41 seconds on a generated function of
// 16,000 calls.
func localFunctionNames(symbol *core.SymbolRecord, body string) map[string]bool {
	re := localFunctionRes[symbol.Language]
	nl := strings.IndexByte(body, '\n')
	if re == nil || nl < 0 {
		return nil
	}
	var out map[string]bool
	for _, m := range re.FindAllStringSubmatch(body[nl+1:], -1) {
		for _, name := range m[1:] {
			if name == "" {
				continue
			}
			if out == nil {
				out = map[string]bool{}
			}
			out[name] = true
		}
	}
	return out
}

var localFunctionRes = func() map[string]*regexp.Regexp {
	const name = `([^\s()<>{}\[\]=:;,.]+)`
	js := regexp.MustCompile(`(?m)^\s*(?:(?:async\s+)?function\*?\s+` + name + `\s*\(|(?:const|let|var)\s+` + name + `\s*=)`)
	return map[string]*regexp.Regexp{
		"javascript": js, "typescript": js, "tsx": js,
		"python": regexp.MustCompile(`(?m)^\s*(?:async\s+)?def\s+` + name + `\s*\(`),
		"go":     regexp.MustCompile(`(?m)^\s*` + name + `\s*:=\s*func\b`),
		"rust":   regexp.MustCompile(`(?m)^\s*fn\s+` + name + `\s*[(<]`),
	}
}()

// localFnRes caches the regexps built from a name in the source.
var localFnRes = &regexpCache{m: map[string]*regexp.Regexp{}}

type regexpCache struct {
	mu sync.Mutex
	m  map[string]*regexp.Regexp
}

// regexpCacheMax bounds the cache: a server that lives for days sees the
// names of every repository state it indexed.
const regexpCacheMax = 20000

// get compiles pat, or returns the cached result. A name from a file that is
// not UTF-8 is not a valid pattern; its bad bytes are written as the
// replacement character, which is what the regexp package reads them as in
// the text.
func (c *regexpCache) get(pat string) *regexp.Regexp {
	c.mu.Lock()
	defer c.mu.Unlock()
	if re, ok := c.m[pat]; ok {
		return re
	}
	re, err := regexp.Compile(strings.ToValidUTF8(pat, "\uFFFD"))
	if err != nil {
		re = matchesNothing
	}
	if len(c.m) >= regexpCacheMax {
		clear(c.m)
	}
	c.m[pat] = re
	return re
}

var matchesNothing = regexp.MustCompile(`[^\s\S]`)

// traceCalls (GROVE_TRACE_CALLS=1) prints each call site's candidate set
// to stderr — the first question in every resolution bug is "did the
// callee even reach the candidate stage".
var traceCalls = os.Getenv("GROVE_TRACE_CALLS") != ""

// sortSymbolRecords orders a candidate slice by (file, span start, ID).
func sortSymbolRecords(syms []*core.SymbolRecord) {
	sort.SliceStable(syms, func(i, j int) bool {
		if syms[i].FilePath != syms[j].FilePath {
			return syms[i].FilePath < syms[j].FilePath
		}
		if syms[i].Span.Start != syms[j].Span.Start {
			return syms[i].Span.Start < syms[j].Span.Start
		}
		return syms[i].ID < syms[j].ID
	})
}

// sortedKeys returns a set-map's keys in lexicographic order — any loop
// whose RESULT can depend on processing order (first-match, len()==0
// fallbacks) must iterate deterministically.
func sortedKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortedFileKeys returns the map's keys in lexicographic order, so every
// slice derived from file iteration is deterministic.
func sortedFileKeys(m map[string][]*core.SymbolRecord) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// buildRustCrates derives the crate topology from file layout alone: every
// directory containing lib.rs or main.rs roots a crate; each .rs file
// belongs to the nearest root above it (its own directory when no root
// exists, e.g. integration-test targets). The crate's referenceable name is
// the root's directory name — or its parent's for src/ layouts — registered
// with hyphens normalized to underscores plus its last underscore token,
// because package names commonly prefix the directory name (grep-searcher
// lives in crates/searcher).
func (idx *edgeIndex) buildRustCrates() {
	roots := map[string]struct{}{}
	for _, f := range sortedFileKeys(idx.byFile) {
		if !strings.HasSuffix(f, ".rs") {
			continue
		}
		if base := baseNameNoExt(f); base == "lib" || base == "main" {
			roots[dirOf(f)] = struct{}{}
		}
		// Cargo's integration tests, benches and examples are crates of
		// their own: every file directly under tests/ is a crate root,
		// sharing the directory's `mod` helpers (tests/testenv/mod.rs).
		// Without a root they scoped to their own file only (fd's
		// TestEnv::new from tests/tests.rs resolved nothing).
		if d := baseOf(dirOf(f)); d == "tests" || d == "benches" || d == "examples" {
			roots[dirOf(f)] = struct{}{}
		}
	}
	if len(roots) == 0 {
		return
	}
	idx.rustCrateOfFile = map[string]string{}
	idx.rustCrateFiles = map[string][]string{}
	idx.rustCrateByName = map[string]string{}
	for _, f := range sortedFileKeys(idx.byFile) {
		if !strings.HasSuffix(f, ".rs") {
			continue
		}
		root := dirOf(f)
		for d := root; ; {
			if _, ok := roots[d]; ok {
				root = d
				break
			}
			parent := dirOf(d)
			if parent == d || parent == "." || parent == "" {
				break
			}
			d = parent
		}
		idx.rustCrateOfFile[f] = root
		idx.rustCrateFiles[root] = append(idx.rustCrateFiles[root], f)
	}
	crateName := func(root string) string {
		name := baseOf(root)
		if name == "src" {
			name = baseOf(dirOf(root))
		}
		return strings.ToLower(strings.ReplaceAll(name, "-", "_"))
	}
	// Integration-test, bench and example targets are crates nothing can
	// name: registering them put every `tests`/`benches` root under the
	// one name, and a library's own `mod tests` paths (`tests::helper`)
	// pulled whichever one won the map iteration into the library's scope.
	// Names are registered in sorted root order so a clash between two
	// real crates resolves the same way on every run.
	var named []string
	for _, root := range sortedKeys(roots) {
		switch baseOf(root) {
		case "tests", "benches", "examples":
			continue
		}
		named = append(named, root)
	}
	for _, root := range named {
		if name := crateName(root); name != "" && name != "." {
			if _, dup := idx.rustCrateByName[name]; !dup {
				idx.rustCrateByName[name] = root
			}
		}
	}
	// Token aliases never displace an exact crate name.
	for _, root := range named {
		name := crateName(root)
		if i := strings.LastIndexByte(name, '_'); i >= 0 && i+1 < len(name) {
			if tok := name[i+1:]; idx.rustCrateByName[tok] == "" {
				idx.rustCrateByName[tok] = root
			}
		}
	}
}

// importedFiles returns the set of file paths that are reachable through
// the import declarations of fromFile. Resolution is heuristic: an import
// string matches a candidate file when the candidate's path or basename
// shares the import's last path segment. Always includes fromFile itself.
func (idx *edgeIndex) importedFiles(fromFile string) map[string]struct{} {
	if cached, ok := idx.importedFilesCache[fromFile]; ok {
		return cached
	}
	out := map[string]struct{}{fromFile: {}}

	// C#: `using` imports a namespace, not a file, and namespaces don't map
	// to directories — so file-level import resolution can't see the target.
	// Within one assembly every type is mutually visible, so scope is the
	// whole repo; precision is held by type narrowing (qualified calls must
	// resolve to a known type or an inferable local — see the csharp static
	// block in buildCalls), not by scope.
	if lang := fileLanguage(idx, fromFile); lang == "csharp" || lang == "php" || lang == "c" || lang == "cpp" || lang == "swift" || lang == "objc" {
		// C#/PHP resolve types through namespace imports (`using`/`use`),
		// which don't map to directories; within one library every type is
		// mutually visible, so scope is the whole repo and precision is held
		// by type narrowing (the static block in buildCalls), not by scope.
		// Swift is the same shape for a different reason: `import Module`
		// names a whole module (framework/SwiftPM target), not a file or
		// directory, and every file within one module/target is mutually
		// visible with no import needed at all — closer to Rust's crate-wide
		// visibility than to Java's per-directory package scope. Objective-C
		// gets the same whole-repo scope for its own reason: a class's
		// declaration (@interface, .h) and its implementation (@implementation,
		// .m) live in two DIFFERENT files with no shared directory convention,
		// and #import resolves headers rather than mapping to a directory.
		//
		// One shared set for every such file, never a copy per file: a
		// per-file copy is O(files²) memory — 25,849² ≈ 668M map entries,
		// ~19 GB, on a C# monorepo (measured in production; 37% of the
		// resolve-phase heap even on a 971-file repo). Callers only read
		// the set.
		if idx.wholeRepoScope == nil {
			idx.wholeRepoScope = make(map[string]struct{}, len(idx.byFile))
			for f := range idx.byFile {
				idx.wholeRepoScope[f] = struct{}{}
			}
		}
		idx.importedFilesCache[fromFile] = idx.wholeRepoScope
		return idx.wholeRepoScope
	}

	// Same-package scope (Go only): a Go file does not import its own package,
	// yet calls between files in the same directory are extremely common
	// (compressor.go ↔ compressor_test.go, split implementation files). In Go a
	// directory IS a package, so every file sharing fromFile's directory is in
	// scope. This is NOT true for TS/JS/Java/Python, where imports are always
	// explicit per file regardless of directory — so we gate on language to
	// avoid linking unrelated same-folder modules there.
	lang := fileLanguage(idx, fromFile)
	if lang == "go" || lang == "java" || lang == "kotlin" {
		// Go: a directory IS a package. Java: a directory is a package too —
		// same-package classes need no import. Kotlin's package/import model
		// matches Java's closely (same-package files need no import), so it
		// shares this branch.
		fromDir := dirOf(fromFile)
		for _, f := range idx.dirToFiles[fromDir] {
			if f != fromFile {
				out[f] = struct{}{}
			}
		}
		// Java's package identity SPANS source roots: src/test/java/com/x
		// and src/main/java/com/x are the same package, and test classes
		// conventionally sit in the package of the code under test exactly
		// so no import is needed. Same-directory-only scope made every
		// such caller invisible — measured 2026-09-02 (dubbo
		// MetadataInfo.ServiceInfo.getMethodParameter): change-impact
		// answered "callers (2), completeness: closed" while
		// MetadataInfoTest.java called the method twice; a minimal
		// two-file fixture reproduced it (same-package caller missed,
		// explicitly-imported caller found). Include every directory
		// whose package path (the suffix after the src/<set>/java/
		// source-root marker) matches. Kotlin's Gradle convention
		// (src/main/kotlin, src/test/kotlin) is the same shape, so
		// javaPackageSuffix also matches a "kotlin" source-root segment.
		if lang == "java" || lang == "kotlin" {
			if pkg, ok := javaPackageSuffix(idx.javaDir(fromFile)); ok {
				// Looked up, not searched for: going through every directory
				// for every file took 48 of the 79 seconds of a one-file
				// update of Elasticsearch.
				for _, f := range idx.javaPackageFiles[pkg] {
					if f != fromFile {
						out[f] = struct{}{}
					}
				}
			}
		}
	}
	if lang == "rust" && idx.rustCrateOfFile != nil {
		// Rust visibility is crate-wide: crate::/super:: paths reach any
		// sibling module with no per-file use declaration. Scope is the
		// whole enclosing crate plus used workspace crates — transitively,
		// because facade crates re-export their dependencies (ripgrep's
		// core uses grep::printer::..., where crates/grep is a shim over
		// grep-printer) and paths through a re-export reach the underlying
		// crate's items directly.
		ownRoot := idx.rustCrateOfFile[fromFile]
		// The closure depends only on the crate root (every file of the
		// crate, plus the crates its imports reach): one shared set per
		// crate, not a copy per file — a per-file copy is O(files × crate
		// size), the C# lesson above in Rust form.
		if cached, ok := idx.rustCrateScope[ownRoot]; ok {
			idx.importedFilesCache[fromFile] = cached
			return cached
		}
		visited := map[string]bool{}
		queue := []string{ownRoot}
		// Cargo links a package's library into its integration tests,
		// benches and examples with no dependency line, and a library at
		// the repository root (src/lib.rs) has no directory name to
		// resolve `use <package>::*` by: tests/report.rs reached nothing in
		// it (GAP-11, 2026-11-28).
		switch baseOf(ownRoot) {
		case "tests", "benches", "examples":
			lib := "src"
			if p := dirOf(ownRoot); p != "" {
				lib = p + "/src"
			}
			if _, ok := idx.rustCrateFiles[lib]; ok {
				queue = append(queue, lib)
			}
		}
		for len(queue) > 0 {
			root := queue[0]
			queue = queue[1:]
			if visited[root] {
				continue
			}
			visited[root] = true
			for _, f := range idx.rustCrateFiles[root] {
				out[f] = struct{}{}
				imps := make([]string, 0, len(idx.fileImports[f])+len(idx.rustInlineRefs[f]))
				for imp := range idx.fileImports[f] {
					imps = append(imps, imp)
				}
				if root == ownRoot {
					imps = append(imps, idx.rustInlineRefs[f]...)
				}
				sort.Strings(imps)
				if traceCalls && f == fromFile {
					fmt.Fprintf(os.Stderr, "grove-trace rust-scope %s ownRoot=%q root=%q heads=%v\n", fromFile, ownRoot, root, imps)
				}
				for _, imp := range imps {
					if root != ownRoot && !strings.HasPrefix(imp, "pub ") {
						// Any own-crate import is dependency evidence (the
						// extern prelude names deps crate-wide), but other
						// crates extend reachability only through pub use
						// re-export chains.
						continue
					}
					for _, seg := range rustImportHeads(imp) {
						crateRoot, ok := idx.rustCrateByName[seg]
						if !ok {
							// Package names commonly prefix the directory name
							// (use grep_searcher → crates/searcher): retry on
							// the path's last underscore token.
							if i := strings.LastIndexByte(seg, '_'); i >= 0 && i+1 < len(seg) {
								crateRoot, ok = idx.rustCrateByName[seg[i+1:]]
							}
						}
						if ok && !visited[crateRoot] {
							queue = append(queue, crateRoot)
						}
					}
				}
			}
		}
		if traceCalls {
			roots := make([]string, 0, len(visited))
			for r := range visited {
				roots = append(roots, r)
			}
			sort.Strings(roots)
			fmt.Fprintf(os.Stderr, "grove-trace rust-scope-done %s files=%d roots=%v\n", fromFile, len(out), roots)
		}
		if idx.rustCrateScope == nil {
			idx.rustCrateScope = map[string]map[string]struct{}{}
		}
		idx.rustCrateScope[ownRoot] = out
		idx.importedFilesCache[fromFile] = out
		return out
	}

	// `from .conn import Plain` where conn.py itself imports Plain from
	// ._base (a re-export): the class lives one hop further, and stopping at
	// conn.py left every user of the re-export out of Plain's change set
	// (urllib3 poolmanager.py and ProxyConfig). fileImports keeps module
	// paths only; the imported member names are in the bindings.
	for _, bindings := range idx.pyImportBindings[fromFile] {
		for _, b := range bindings {
			module, member, _ := strings.Cut(b.target, "#")
			for _, f := range idx.pyModuleFiles(fromFile, module) {
				for _, g := range idx.pyReexportFiles(f, member, 3) {
					if g != fromFile {
						out[g] = struct{}{}
					}
				}
			}
		}
	}

	imports, ok := idx.fileImports[fromFile]
	if !ok {
		idx.importedFilesCache[fromFile] = out
		return out
	}
	for _, imp := range sortedKeys(imports) {
		if _, reexport := core.ParseJSImportReExport(imp); reexport {
			continue
		}
		// Strip an `as <alias>` binding: the alias is a local name, not part
		// of the module path, and left in place it broke resolution of the
		// whole import (Python `import driver.dbapi as Database`, JS
		// `import X as Y`). Do it first so every branch below sees the bare
		// module path.
		if i := strings.Index(imp, " as "); i >= 0 {
			imp = imp[:i]
		}
		raw := strings.Trim(imp, "\"' ;")
		if lang == "python" {
			// Python relative imports are package-relative identities, not
			// basename searches. Resolving `.models` generically admitted every
			// models.py in a monorepo and produced confident cross-package calls.
			if hash := strings.IndexByte(raw, '#'); hash >= 0 {
				raw = raw[:hash]
			}
			for _, f := range idx.pyModuleFiles(fromFile, raw) {
				if f != fromFile {
					out[f] = struct{}{}
				}
			}
			continue
		}
		// Relative imports name one specific file or directory: resolve them
		// against the importing file's location and skip fuzzy matching —
		// basename fallback would pull every same-named file in a monorepo
		// ("./socket" matching all socket.ts files) into scope.
		if strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
			if resolved := idx.resolveRelativeImport(fromFile, raw); len(resolved) > 0 {
				for _, f := range resolved {
					if f != fromFile {
						out[f] = struct{}{}
					}
				}
				continue
			}
		}
		impNorm := strings.ToLower(strings.Trim(imp, "\"' ;"))
		impNorm = strings.TrimPrefix(impNorm, "./")
		impNorm = strings.TrimSuffix(impNorm, ".go")
		impNorm = strings.TrimSuffix(impNorm, ".py")
		impNorm = strings.TrimSuffix(impNorm, ".ts")
		impNorm = strings.TrimSuffix(impNorm, ".tsx")
		impNorm = strings.TrimSuffix(impNorm, ".js")
		impNorm = strings.TrimSuffix(impNorm, ".jsx")
		impNorm = strings.TrimSuffix(impNorm, ".java")
		impNorm = strings.TrimSuffix(impNorm, ".rs")
		impNorm = strings.TrimSuffix(impNorm, ".swift")
		impNorm = strings.TrimSuffix(impNorm, ".kt")
		impNorm = strings.TrimSuffix(impNorm, ".m")

		// Java wildcard import: `import com.example.util.*;` names a package,
		// not a class. The package path is a *suffix* of the repo-relative
		// source dir (src/main/java/com/example/util), so the equality-keyed
		// suffix loop below can never match it — resolve by reverse suffix
		// lookup instead: candidate dirs sharing the package's last segment,
		// kept when the dir ends with the full package path. Without this the
		// import resolves to nothing (its last segment is "*") and every
		// cross-package callee behind it is silently out of scope.
		if lang == "java" && strings.HasSuffix(impNorm, ".*") {
			pkgPath := strings.ReplaceAll(strings.TrimSuffix(impNorm, ".*"), ".", "/")
			for _, f := range idx.dirFilesByBase[baseOf(pkgPath)] {
				d := strings.ToLower(idx.javaDir(f))
				if (d == pkgPath || strings.HasSuffix(d, "/"+pkgPath)) && f != fromFile {
					out[f] = struct{}{}
				}
			}
			continue
		}

		// Last path segment of the import (e.g., "lodash/fp" → "fp",
		// "./auth" → "auth", "fmt" → "fmt", "com.example.Auth" → "Auth").
		seg := lastImportSegment(imp)
		if seg == "" {
			continue
		}
		segLower := strings.ToLower(seg)

		// Fast path: direct file-path match (e.g. relative imports, or same-depth imports
		// where the import string matches the file path exactly after extension strip).
		for _, f := range idx.importPathToFiles[impNorm] {
			if f != fromFile {
				out[f] = struct{}{}
			}
		}

		// (1) Package / directory imports — the common case for Go, Rust,
		// and Python, where one import names a DIRECTORY and pulls in every
		// file under it. A directory matches when the (module-prefixed)
		// import path equals it or ends with "/"+dir — i.e. when one of the
		// import's slash-suffixes equals the dir — or when the dir's last
		// segment equals the import's last segment. Suffix lookups make this
		// O(import-depth) instead of a scan over every directory, which on a
		// 19k-file monorepo was ~0.5 billion string comparisons per index.
		// Slash-suffixes of impNorm, taken as substrings. The previous
		// Split+Join per suffix allocated a slice and a fresh string for
		// every segment of every import of every call site — the single
		// hottest allocation in call resolution.
		for i := 0; i <= len(impNorm); i++ {
			if i != 0 && impNorm[i-1] != '/' {
				continue
			}
			suffix := impNorm[i:]
			if suffix == "" || suffix == "." {
				continue
			}
			for _, f := range idx.dirFilesLower[suffix] {
				if f != fromFile {
					out[f] = struct{}{}
				}
			}
		}
		for _, f := range idx.dirFilesByBase[segLower] {
			if f != fromFile {
				out[f] = struct{}{}
			}
		}

		// (2) File-name imports — e.g. a JS/TS relative import "./auth"
		// resolving to "auth.ts".
		for _, c := range idx.baseToFiles[segLower] {
			if c == fromFile {
				continue
			}
			lower := strings.ToLower(c)
			base := strings.ToLower(baseNameNoExt(c))
			if base == segLower || strings.HasSuffix(lower, "/"+segLower) ||
				strings.HasSuffix(lower, "/"+segLower+".go") ||
				strings.HasSuffix(lower, "/"+segLower+".py") ||
				strings.HasSuffix(lower, "/"+segLower+".ts") ||
				strings.HasSuffix(lower, "/"+segLower+".tsx") ||
				strings.HasSuffix(lower, "/"+segLower+".js") ||
				strings.HasSuffix(lower, "/"+segLower+".jsx") ||
				strings.HasSuffix(lower, "/"+segLower+".java") ||
				strings.HasSuffix(lower, "/"+segLower+".rs") ||
				strings.HasSuffix(lower, "/"+segLower+".swift") ||
				strings.HasSuffix(lower, "/"+segLower+".kt") ||
				strings.HasSuffix(lower, "/"+segLower+".m") {
				out[c] = struct{}{}
			}
		}
	}
	if tsFamilyLang(lang) {
		// A consumer of a barrel sees symbols re-exported by that barrel, but
		// not arbitrary implementation imports. Follow only explicitly marked
		// export-from dependencies, with a cycle guard for barrel chains.
		visited := map[string]bool{fromFile: true}
		queue := make([]string, 0, len(out))
		for file := range out {
			if file != fromFile {
				queue = append(queue, file)
			}
		}
		for len(queue) > 0 {
			file := queue[0]
			queue = queue[1:]
			if visited[file] {
				continue
			}
			visited[file] = true
			for module := range idx.jsReExports[file] {
				for _, target := range idx.resolveRelativeImport(file, module) {
					if target != fromFile {
						out[target] = struct{}{}
					}
					if !visited[target] {
						queue = append(queue, target)
					}
				}
			}
		}
	}
	idx.importedFilesCache[fromFile] = out
	return out
}

// resolveRelativeImport maps "./socket" / "../parser/index.js" to concrete
// indexed files: exact file (with source-extension probing), or a directory
// (returning its files).
func (idx *edgeIndex) resolveRelativeImport(fromFile, raw string) []string {
	base := dirOf(fromFile)
	joined := strings.ToLower(pathJoin(base, raw))
	var out []string
	if files, ok := idx.dirFilesLower[joined]; ok {
		out = append(out, files...)
	}
	out = append(out, idx.importPathToFiles[joined]...)
	for _, ext := range []string{".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs", ".py", ".rs"} {
		out = append(out, idx.importPathToFiles[strings.TrimSuffix(joined, ext)]...)
	}
	// index-file convention: "./parser" → parser/index.ts
	out = append(out, idx.importPathToFiles[joined+"/index"]...)
	return out
}

// pathJoin resolves "." and ".." segments without touching the filesystem.
func pathJoin(base, rel string) string {
	segs := []string{}
	if base != "" && base != "." {
		segs = strings.Split(base, "/")
	}
	for _, s := range strings.Split(rel, "/") {
		switch s {
		case "", ".":
		case "..":
			if len(segs) > 0 {
				segs = segs[:len(segs)-1]
			}
		default:
			segs = append(segs, s)
		}
	}
	return strings.Join(segs, "/")
}

func lastImportSegment(imp string) string {
	imp = strings.Trim(imp, "\"' ;")
	// Java: dot-separated; everything else: slash-separated.
	if strings.Contains(imp, "/") {
		parts := strings.Split(imp, "/")
		return parts[len(parts)-1]
	}
	if strings.Contains(imp, ".") {
		parts := strings.Split(imp, ".")
		return parts[len(parts)-1]
	}
	return imp
}

// fileLanguage returns the language recorded for any symbol in fromFile.
func fileLanguage(idx *edgeIndex, fromFile string) string {
	for _, s := range idx.byFile[fromFile] {
		if s.Language != "" {
			return strings.ToLower(s.Language)
		}
	}
	return ""
}

// dirOf returns the directory portion of a slash-separated file path
// ("internal/ranking/budget.go" → "internal/ranking"; "main.go" → "").
func dirOf(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}

// baseOf returns the last segment of a slash-separated path
// ("internal/ranking" → "ranking").
func baseOf(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[i+1:]
	}
	return path
}

func baseNameNoExt(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:]
	}
	if i := strings.LastIndexByte(path, '.'); i > 0 {
		path = path[:i]
	}
	return path
}

func trimExt(path string) string {
	if i := strings.LastIndexByte(path, '.'); i > 0 {
		return path[:i]
	}
	return path
}

// maskCode blanks comments and string literals in src (a symbol body in
// language lang) so regex scans only see code. Offsets and line breaks are
// kept, so a line index into the result is a line index into src.
// Interpolation holes stay as code.
func maskCode(lang, src string) string {
	if !textmask.Supported(lang) {
		lang = "c" // unknown languages get the generic C-style lexer
	}
	if lang == "cobol" {
		// The parser normalizes COBOL symbol text: the sequence and
		// indicator areas (columns 1-7) and the identification area are
		// cut off, so a statement starts in column 1. textmask defaults
		// to fixed format and would skip the first 7 bytes of every line
		// (and open a literal on a quote it never saw start); lex the
		// normalized text as free format instead.
		const free = ">>SOURCE FORMAT FREE\n"
		return textmask.Mask(lang, free+src)[len(free):]
	}
	return textmask.Mask(lang, src)
}

// maskedLine returns line idx of maskCode(lang, src). Masking the whole body
// keeps multi-line comments and strings masked on their middle lines.
func maskedLine(lang, src string, idx int) string {
	lines := strings.Split(maskCode(lang, src), "\n")
	if idx < 0 || idx >= len(lines) {
		return ""
	}
	return lines[idx]
}

// codeSignature returns s.Signature with comments and string literals
// blanked, for scans that parse a signature as code (base lists, type
// names). Extractors collapse some multi-line headers onto one line (Python
// and Kotlin class headers), which turns a `# ...` or `// ...` comment into
// one running to the end of the signature: masking that text on its own
// would hide the code after it. So the signature is aligned with the
// symbol's RawText, where the header keeps its line breaks, and masked by
// RawText's lexing. Only a signature that does not align is masked alone.
func codeSignature(s *core.SymbolRecord) string {
	sig := s.Signature
	if sig == "" {
		return ""
	}
	if s.RawText != "" && !strings.HasPrefix(s.RawText, sig) {
		if masked, ok := maskAlignedSignature(s.Language, sig, s.RawText); ok {
			return masked
		}
	}
	return maskCode(s.Language, sig)
}

// maskAlignedSignature masks sig by the lexing of raw, the source text it
// was derived from. The two are aligned byte for byte ignoring whitespace,
// starting at the first occurrence in raw of sig's first token that aligns
// through the end of sig. ok is false when no alignment exists (the
// signature was synthesized or reordered).
func maskAlignedSignature(lang, sig, raw string) (string, bool) {
	sig0 := strings.TrimLeft(sig, " \t\r\n")
	if sig0 == "" {
		return sig, true
	}
	lead := len(sig) - len(sig0)
	first := sig0
	if i := strings.IndexAny(first, " \t\r\n"); i >= 0 {
		first = first[:i]
	}
	pos := make([]int, len(sig))
	for from, tries := 0, 0; tries < 4; tries++ {
		start := strings.Index(raw[from:], first)
		if start < 0 {
			return "", false
		}
		start += from
		from = start + 1
		j := start
		ok := true
		for i := lead; i < len(sig); i++ {
			c := sig[i]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				pos[i] = -1
				continue
			}
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\n' || raw[j] == '\r') {
				j++
			}
			if j >= len(raw) || raw[j] != c {
				ok = false
				break
			}
			pos[i] = j
			j++
		}
		if !ok {
			continue
		}
		masked := maskCode(lang, raw[:j])
		out := []byte(sig)
		for i := lead; i < len(sig); i++ {
			if p := pos[i]; p >= 0 && masked[p] == ' ' {
				out[i] = ' '
			}
		}
		return string(out), true
	}
	return "", false
}

// declHeader is the masked declaration header of a type: its signature, or
// the first line of its source when the extractor left no signature.
func declHeader(s *core.SymbolRecord) string {
	if text := codeSignature(s); text != "" {
		return text
	}
	return maskCode(s.Language, firstLine(s.RawText))
}

func isASCIIAlpha(ch byte) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

// buildDefinesAndImports emits "file → symbol" defines edges and
// deduplicated "file → import:path" imports edges.
func buildDefinesAndImports(symbols []core.SymbolRecord) []core.Edge {
	var edges []core.Edge
	seenImports := make(map[string]bool)
	seenFiles := make(map[string]bool)
	for _, symbol := range symbols {
		fileNode := "file:" + symbol.FilePath
		edges = append(edges, core.Edge{
			From:       fileNode,
			To:         symbol.ID,
			Type:       core.EdgeDefines,
			Confidence: 1.0,
			Source:     core.EvidenceSourceASTKit,
			Reason:     core.ReasonStructural,
		})
		if seenFiles[symbol.FilePath] {
			continue
		}
		seenFiles[symbol.FilePath] = true
		for _, imp := range symbol.Imports {
			if _, _, _, binding := core.ParsePythonImportBinding(imp); binding {
				continue
			}
			if _, _, alias := core.ParseJSImportAlias(imp); alias {
				continue
			}
			if _, _, named := core.ParseJSImportPackage(imp); named {
				continue
			}
			if _, reexport := core.ParseJSImportReExport(imp); reexport {
				continue
			}
			if _, _, alias := core.ParseKotlinImportAlias(imp); alias {
				continue
			}
			if _, declared := core.ParseJavaPackage(imp); declared {
				continue
			}
			if strings.Contains(imp, "#") {
				continue // Python from-import member candidate, not a module
			}
			key := fileNode + "::import:" + imp
			if seenImports[key] {
				continue
			}
			seenImports[key] = true
			edges = append(edges, core.Edge{
				From:       fileNode,
				To:         "import:" + imp,
				Type:       core.EdgeImports,
				Confidence: 0.9,
				Source:     core.EvidenceSourceASTKit,
				Reason:     core.ReasonStructural,
			})
		}
	}
	return edges
}

// enclosingWhenAmbiguous narrows same-file type candidates for a child's
// ParentSymbol (a simple name) to the one whose span encloses the child, when
// more than one same-file type carries that name. A test file with three
// nested `static class Factory` (gson JsonAdapterAnnotationOnClassesTest)
// otherwise linked every Factory to every Factory.create, and change_impact
// listed each implementation three times. A unique candidate is kept as is:
// Go and Rust methods sit outside their type's span.
func enclosingWhenAmbiguous(symbol core.SymbolRecord, candidates []*core.SymbolRecord) []*core.SymbolRecord {
	// Only same-file TYPE declarations compete: a Java constructor shares
	// its class's name, and must never be taken for its own parent.
	sameFileType := func(c *core.SymbolRecord) bool {
		return c.FilePath == symbol.FilePath && c.Name == symbol.ParentSymbol && c.ID != symbol.ID &&
			(c.Kind == core.KindStruct || c.Kind == core.KindClass || c.Kind == core.KindInterface ||
				c.Kind == core.KindTrait || c.Kind == core.KindType)
	}
	sameFile := 0
	for _, c := range candidates {
		if sameFileType(c) {
			sameFile++
		}
	}
	if sameFile < 2 {
		return candidates
	}
	var enclosing []*core.SymbolRecord
	for _, c := range candidates {
		if sameFileType(c) && c.Span.Start <= symbol.Span.Start && c.Span.End >= symbol.Span.End {
			enclosing = append(enclosing, c)
		}
	}
	if len(enclosing) == 0 {
		return candidates
	}
	// Innermost first wins: an outer class with the same name as a nested
	// one (rare) also encloses the child, so keep the narrowest span.
	best := enclosing[0]
	for _, c := range enclosing[1:] {
		if c.Span.End-c.Span.Start < best.Span.End-best.Span.Start {
			best = c
		}
	}
	out := []*core.SymbolRecord{best}
	for _, c := range candidates {
		if !sameFileType(c) {
			out = append(out, c) // non-type and cross-file candidates: the rules below still apply
		}
	}
	return out
}

// buildContains emits parent-symbol → child-symbol edges.
func buildContains(idx *edgeIndex, symbols []core.SymbolRecord) []core.Edge {
	var edges []core.Edge
	for _, symbol := range symbols {
		if symbol.ParentSymbol == "" {
			continue
		}
		for _, parent := range enclosingWhenAmbiguous(symbol, namedSymbols(idx, symbol.ParentSymbol)) {
			// The byName key is lowercase but identifiers are case-sensitive
			// (PHP class names excepted): without this check a method whose
			// receiver is `responseWriter` also attached to the interface
			// `ResponseWriter` — Go idiomatically pairs exported/unexported
			// names, so the conflation poisoned real interfaces.
			if parent.Name != symbol.ParentSymbol && parent.QualifiedName != symbol.ParentSymbol && symbol.Language != "php" {
				continue
			}
			if parent.FilePath != symbol.FilePath {
				// Go receiver methods attach to their type across files:
				// `func (s *T) M()` may live in any file of T's package.
				// Same directory ≈ same package (Go enforces one package
				// per directory). Only receiver methods: a field or an
				// interface method ("declaration") sits inside its type, and
				// function-local types reuse names across a package (grafana
				// pkg/api: one local testCase per test, each collecting every
				// other one's fields, 2026-10-12).
				sameGoPackage := symbol.Language == "go" && parent.Language == "go" &&
					symbol.Kind == core.KindMethod && !slices.Contains(symbol.Annotations, "declaration") &&
					path.Dir(parent.FilePath) == path.Dir(symbol.FilePath)
				sameRustCrate := symbol.Language == "rust" && parent.Language == "rust" &&
					idx.rustCrateOfFile[symbol.FilePath] != "" &&
					idx.rustCrateOfFile[symbol.FilePath] == idx.rustCrateOfFile[parent.FilePath]
				if !sameGoPackage && !sameRustCrate {
					continue
				}
			}
			// KindType included: a method can attach to a named non-struct
			// type (`type Status int; func (s Status) String()`) — Go's most
			// idiomatic non-struct receiver. Nested callables are also valid
			// parents: Astkit materialises Python nested defs and assigns the
			// lexical parent's qualified name. Require the exact qualified
			// prefix and enclosing span so an unrelated same-named function in
			// the file cannot claim the child.
			// KindEnum: Java/Kotlin/PHP/Swift/Rust enums carry methods, and
			// an enum implementing an interface was in the subtype closure
			// with no member to contribute (databind SerializableEnum left
			// out of a "closed" JsonSerializable family).
			typeParent := parent.Kind == core.KindStruct || parent.Kind == core.KindClass ||
				parent.Kind == core.KindInterface || parent.Kind == core.KindTrait ||
				parent.Kind == core.KindType || parent.Kind == core.KindEnum
			mainframeParent := (symbol.Language == "cobol" || symbol.Language == "jcl") &&
				(parent.Kind == core.SymbolKind("program") || parent.Kind == core.SymbolKind("data-item") ||
					parent.Kind == core.SymbolKind("job") || parent.Kind == core.SymbolKind("step") ||
					parent.Kind == core.SymbolKind("jcl-procedure"))
			callableParent := graphCallableSymbol(parent) && parent.FilePath == symbol.FilePath &&
				strings.HasPrefix(symbol.QualifiedName, parent.QualifiedName+".") &&
				parent.Span.Start <= symbol.Span.Start && parent.Span.End >= symbol.Span.End
			if !typeParent && !callableParent && !mainframeParent {
				continue
			}
			edges = append(edges, core.Edge{
				From:       parent.ID,
				To:         symbol.ID,
				Type:       core.EdgeContains,
				Confidence: 1.0,
				Source:     core.EvidenceSourceASTKit,
				Reason:     core.ReasonStructural,
			})
		}
	}
	return edges
}

// extendsRe / implementsRe match the inheritance clauses of class/interface
// declarations across JS/TS/Java. Python uses parenthesized base classes.
var (
	extendsRe        = regexp.MustCompile(`\bextends\s+([A-Za-z_][A-Za-z0-9_.]*(?:\s*,\s*[A-Za-z_][A-Za-z0-9_.]*)*)`)
	implementsRe     = regexp.MustCompile(`\bimplements\s+([A-Za-z_][A-Za-z0-9_.]*(?:\s*,\s*[A-Za-z_][A-Za-z0-9_.]*)*)`)
	pythonClassHead  = regexp.MustCompile(`^\s*class\s+[A-Za-z_][A-Za-z0-9_]*\s*(?:\[[^\]]*\]\s*)?`)
	rustImplForRe    = regexp.MustCompile(`\bimpl(?:\s*<[^>]+>)?\s+([A-Za-z_][A-Za-z0-9_:]*)(?:<[^{}]+>)?\s+for\s+&?\s*([A-Za-z_][A-Za-z0-9_:]*)(?:<[^{}]+>)?`)
	usesTypeIdent    = regexp.MustCompile(`\b([A-Z][A-Za-z0-9_]+)\b`)
	goEmbeddedTypeRe = regexp.MustCompile(`^\s*\*?((?:[A-Za-z_][A-Za-z0-9_]*\.)?[A-Za-z_][A-Za-z0-9_]*)(?:\[[^]\n]+\])?\s*(?://.*)?$`)
)

// stripAngleBrackets removes balanced `<...>` sections (including nested
// generics like `Map<String, List<T>>`) so type arguments and bounds do not
// leak into name-list parsing.
func stripAngleBrackets(s string) string {
	var b strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			} else {
				b.WriteByte(s[i])
			}
		default:
			if depth == 0 {
				b.WriteByte(s[i])
			}
		}
	}
	return b.String()
}

// buildExtendsImplements emits inheritance edges. It reads the symbol's
// Signature (and RawText for Python/Rust where the signature is sparse) to
// detect parent classes, implemented interfaces, and trait impls.
func buildExtendsImplements(idx *edgeIndex, symbols []core.SymbolRecord) []core.Edge {
	var edges []core.Edge
	for _, symbol := range symbols {
		switch symbol.Language {
		case "typescript", "tsx", "javascript", "java":
			// A Java enum implements interfaces like a class does; skipping
			// it left `enum Kind implements Shape` out of Shape's family
			// while the answer still said closed (databind SerializableEnum).
			if symbol.Kind != core.KindClass && symbol.Kind != core.KindInterface &&
				!(symbol.Language == "java" && symbol.Kind == core.KindEnum) {
				continue
			}
			text := declHeader(&symbol)
			// Drop balanced <...> sections so generic arguments and bounds
			// (`class Foo<T extends Bar> extends Baz<Qux>`) neither confuse
			// the extends regex nor emit bogus edges to type parameters.
			text = stripAngleBrackets(text)
			for _, name := range matchNameList(extendsRe, text) {
				edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeExtends, 0.85)...)
			}
			for _, name := range matchNameList(implementsRe, text) {
				edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeImplements, 0.85)...)
			}
		case "csharp":
			// C# uses `class X : Base, IFoo` (colon, not keywords), so it
			// needs its own parse. Without this graph-layer fallback, C#
			// inheritance edges existed ONLY when the native (roslyn/project)
			// analyzer ran — a bare source tree with no .csproj got zero
			// extends/implements edges, so change-impact/missing-impl silently
			// saw an empty closure. Both edge kinds are walked identically by
			// the closure, so the base-vs-interface split is cosmetic; the
			// I-prefix convention labels them for readers.
			if symbol.Kind != core.KindClass && symbol.Kind != core.KindInterface {
				continue
			}
			text := declHeader(&symbol)
			for i, name := range csharpBaseNames(text) {
				edgeType := core.EdgeImplements
				if symbol.Kind == core.KindClass && i == 0 && !strings.HasPrefix(name, "I") {
					edgeType = core.EdgeExtends
				}
				edges = append(edges, resolveTypeEdges(idx, symbol, name, edgeType, 0.85)...)
			}
		case "php":
			if symbol.Kind != core.KindClass && symbol.Kind != core.KindInterface && symbol.Kind != core.KindTrait && symbol.Kind != core.KindEnum {
				continue
			}
			text := declHeader(&symbol)
			for _, name := range inheritanceClauseTypes(text, "extends", "implements") {
				edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeExtends, 0.85)...)
			}
			for _, name := range inheritanceClauseTypes(text, "implements") {
				edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeImplements, 0.85)...)
			}
			if symbol.Kind == core.KindClass {
				for _, name := range phpTraitRulesFor(symbol.RawText).traits {
					edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeImplements, 0.85)...)
				}
			}
		case "cpp":
			if symbol.Kind != core.KindClass && symbol.Kind != core.KindStruct {
				continue
			}
			className := symbol.Name
			if strings.Contains(symbol.QualifiedName, "::") {
				className = symbol.QualifiedName
			}
			for _, base := range baseClassesFor(idx, "cpp", className, dirOf(symbol.FilePath)) {
				for _, target := range namedSymbols(idx, base) {
					if !callLanguagesCompatible(symbol.Language, target.Language) {
						continue
					}
					if target.ID == symbol.ID || (target.Kind != core.KindClass && target.Kind != core.KindStruct && target.Kind != core.KindInterface) {
						continue
					}
					edges = append(edges, core.Edge{
						From: symbol.ID, To: target.ID, Type: core.EdgeExtends,
						Confidence: 0.85, Source: core.EvidenceSourceHeuristic, Reason: core.ReasonTypeRef,
					})
				}
			}
		case "python":
			if symbol.Kind != core.KindClass {
				continue
			}
			for _, base := range pythonClassBases(&symbol) {
				if aliased := pyAliasedBaseEdges(idx, symbol, base); len(aliased) > 0 {
					edges = append(edges, aliased...)
					continue
				}
				edges = append(edges, resolveTypeEdges(idx, symbol, base, core.EdgeExtends, 0.85)...)
			}
		case "rust":
			// Rust uses `impl Trait for Type` to implement traits; we attach
			// the implements edge to the *type* symbol.
			if symbol.Kind == core.KindTrait {
				for _, base := range baseClassesFor(idx, "rust", symbol.Name, dirOf(symbol.FilePath)) {
					edges = append(edges, resolveTypeEdges(idx, symbol, base, core.EdgeExtends, 0.85)...)
				}
				continue
			}
			if symbol.Kind != core.KindStruct && symbol.Kind != core.KindEnum {
				continue
			}
			for _, ann := range symbol.Annotations {
				if traitName := strings.TrimPrefix(ann, "implements:"); traitName != ann && traitName != "" {
					edges = append(edges, resolveTypeEdges(idx, symbol, traitName, core.EdgeImplements, 0.95)...)
				}
			}
			body := symbol.RawText
			matches := rustImplForRe.FindAllStringSubmatch(body, -1)
			for _, m := range matches {
				traitName, typeName := m[1], m[2]
				if typeName != symbol.Name {
					continue
				}
				edges = append(edges, resolveTypeEdges(idx, symbol, traitName, core.EdgeImplements, 0.85)...)
			}
		case "swift":
			// Swift has no extends/implements keywords: `class Foo: Base,
			// ProtocolA` and `struct Point: Codable` both use one comma
			// list after a colon, with no syntactic marker distinguishing a
			// superclass from a protocol conformance. Only a class can have
			// a superclass, and only its FIRST listed name may be one (Swift
			// requires the superclass, if any, to come first) — resolved as
			// EdgeExtends only when that name actually names an indexed
			// class; every other name, and everything for a
			// struct/enum/protocol (which can only conform to protocols),
			// is a protocol conformance.
			if symbol.Kind != core.KindClass && symbol.Kind != core.KindStruct &&
				symbol.Kind != core.KindEnum && symbol.Kind != core.KindInterface {
				continue
			}
			text := declHeader(&symbol)
			for i, name := range swiftBaseNames(text) {
				if name == "" {
					continue
				}
				if symbol.Kind == core.KindClass && i == 0 && namedSymbolIsClass(idx, name) {
					edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeExtends, 0.85)...)
					continue
				}
				edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeImplements, 0.85)...)
			}
		case "kotlin":
			// Kotlin uses `class Foo : Base(), IThing` (colon, like C#), but
			// unlike C# the superclass is unambiguous syntactically: it is
			// the one entry (if any) written with a constructor-call `()`.
			// Every other entry is an interface. `enum class E : Iface`
			// implements too.
			if symbol.Kind != core.KindClass && symbol.Kind != core.KindInterface && symbol.Kind != core.KindEnum {
				continue
			}
			text := declHeader(&symbol)
			for _, raw := range kotlinBaseNames(text) {
				name, isCtorCall := kotlinBaseWritten(raw)
				if name == "" {
					continue
				}
				edgeType := core.EdgeImplements
				if symbol.Kind == core.KindClass && isCtorCall {
					edgeType = core.EdgeExtends
				}
				edges = append(edges, resolveTypeEdges(idx, symbol, name, edgeType, 0.85)...)
			}
		case "objc":
			// Objective-C cleanly separates the two: `@interface Foo :
			// Superclass <ProtocolA, ProtocolB>` — a single optional
			// superclass right after the colon, then an independent
			// `<...>` protocol-conformance list. `@protocol Foo <Bar>`
			// uses the same `<...>` list for protocol-to-protocol
			// conformance, treated as EdgeExtends (matching how this
			// function treats one interface extending another elsewhere).
			switch symbol.Kind {
			case core.KindClass:
				text := declHeader(&symbol)
				if m := objcSuperclassRe.FindStringSubmatch(text); len(m) == 2 {
					edges = append(edges, resolveTypeEdges(idx, symbol, m[1], core.EdgeExtends, 0.85)...)
				}
				for _, name := range objcProtocolNames(text) {
					edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeImplements, 0.85)...)
				}
			case core.KindInterface:
				text := declHeader(&symbol)
				for _, name := range objcProtocolNames(text) {
					edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeExtends, 0.85)...)
				}
			}
		case "go":
			// Go has structural interface satisfaction; broad implements edges
			// are emitted by buildInterfaceSatisfaction. Here we detect
			// EMBEDDING (extends): a struct embedding a type, or an interface
			// embedding another interface — both promote the embedded type's
			// method set onto the embedder, so an extends edge is correct.
			if symbol.Kind != core.KindStruct && symbol.Kind != core.KindInterface {
				continue
			}
			for _, name := range goEmbeddedTypes(symbol.RawText) {
				edges = append(edges, resolveTypeEdges(idx, symbol, name, core.EdgeExtends, 0.7)...)
			}
		}
	}
	return edges
}

// declarationOnlySymbol reports symbols indexed for lookup and search that
// must not add uses-type edges; see buildUsesType.
func declarationOnlySymbol(s *core.SymbolRecord) bool {
	switch s.Language {
	case "go":
		return s.Kind == core.KindField
	case "c", "cpp":
		// Enum constants and type aliases (`using X = T;`, class-scope and
		// function-pointer typedefs) were added 2026-09-26; aliases carry
		// the "type-alias" modifier so pre-existing typedefs keep their edges.
		return s.Kind == core.KindField || s.Kind == core.KindVariable || s.Kind == core.KindConst ||
			(s.Kind == core.KindType && slices.Contains(s.Modifiers, "type-alias"))
	case "php":
		return s.Kind == core.KindField || s.Kind == core.KindConst
	case "javascript", "typescript", "tsx":
		// module-value: module/namespace consts; member-value: enum members,
		// interface properties, constructor parameter properties and
		// `this.x` fields (added 2026-09-26); KindConst is only enum members.
		return s.Kind == core.KindConst ||
			(s.Kind == core.KindVariable && slices.Contains(s.Modifiers, "module-value")) ||
			slices.Contains(s.Modifiers, "member-value")
	case "csharp", "objc":
		// Enum members (C# `Mode.Fast`, ObjC NS_ENUM/NS_OPTIONS constants),
		// new 2026-09-26; neither language emitted KindConst before.
		return s.Kind == core.KindConst
	case "python":
		return slices.Contains(s.Modifiers, "module-value") || slices.Contains(s.Modifiers, "instance-attr")
	case "rust":
		return slices.Contains(s.Modifiers, "enum-variant")
	}
	return false
}

// buildUsesType emits uses-type edges from a symbol's signature, scoped to
// same-file and imported-file symbols (per Implementation Plan). The "to"
// side of each edge is a concrete symbol ID when resolvable.
func buildUsesType(idx *edgeIndex, symbols []core.SymbolRecord) []core.Edge {
	var edges []core.Edge
	seen := make(map[string]bool)
	jvm := newJavaMentions(idx)
	for _, symbol := range symbols {
		if symbol.Signature == "" {
			continue
		}
		if symbol.Language == "cobol" || symbol.Language == "jcl" {
			// Mainframe signatures are lists of field names — matching them
			// against in-scope names manufactured millions of vague edges
			// (measured on a real estate: 2.08M, 63% of the whole index).
			// The mainframe builder emits the precise vocabulary instead
			// (reads/writes/redefines/binds-dataset).
			continue
		}
		if symbol.Language == "python" && symbol.Kind == core.KindField {
			// Python class attributes (new 2026-08-30): their signatures
			// are attribute declarations ("name: str = ..."), and token-
			// matching them re-created the mainframe failure at django
			// scale — +23.7k uses-type edges including gems like
			// ListFilter.title -> CSP.NONE (the token "None" matching a
			// field named NONE). Scoped to python fields only so every
			// pre-existing language's counts stay byte-identical.
			continue
		}
		if declarationOnlySymbol(&symbol) {
			// Fields, members and module values added 2026-09-25/26 so lookup
			// and search can find them (Go struct fields; C/C++ members and
			// file-scope variables; PHP properties and constants; JS/TS module
			// values; Python plain module assignments and __init__ instance
			// attributes; Rust enum variants). Same rule as python fields: they add no uses-type edges,
			// so pre-existing graphs keep their edges.
			continue
		}
		scope := idx.importedFiles(symbol.FilePath)
		sig := codeSignature(&symbol)
		matches := usesTypeIdent.FindAllStringSubmatch(sig, -1)
		if symbol.Language == "csharp" && len(symbol.Annotations) > 0 {
			for _, name := range csharpAttributeTypeNames(idx, &symbol) {
				matches = append(matches, []string{name, name})
			}
		}
		link := func(targets []*core.SymbolRecord) {
			for _, target := range targets {
				key := symbol.ID + "::uses-type::" + target.ID
				if seen[key] {
					continue
				}
				seen[key] = true
				edges = append(edges, core.Edge{
					From:       symbol.ID,
					To:         target.ID,
					Type:       core.EdgeUsesType,
					Confidence: 0.5,
					Source:     core.EvidenceSourceHeuristic,
					Reason:     core.ReasonTypeRef,
				})
			}
		}
		if symbol.Language == "java" || symbol.Language == "kotlin" {
			for _, written := range javaNamesIn(sig) {
				if javaSimpleName(written) != symbol.Name {
					link(jvm.typesNamed(&symbol, written, scope))
				}
			}
			continue
		}
		for _, m := range matches {
			candidateName := m[1]
			if candidateName == symbol.Name {
				continue
			}
			var targets []*core.SymbolRecord
			for _, target := range idx.byName[strings.ToLower(candidateName)] {
				if target.ID == symbol.ID || target.Name != candidateName ||
					!typeRefLanguagesCompatible(symbol.Language, target.Language) {
					continue
				}
				switch target.Kind {
				case core.KindClass, core.KindInterface, core.KindStruct, core.KindTrait, core.KindEnum, core.KindType:
				default:
					continue
				}
				if _, inScope := scope[target.FilePath]; !inScope {
					continue
				}
				targets = append(targets, target)
			}
			if symbol.Language == "cpp" && len(targets) > 1 {
				qualified := localFnRes.get(`\b(?:[A-Za-z_]\w*::)+`+regexp.QuoteMeta(candidateName)+`\b`).FindAllString(sig, -1)
				var pinned []*core.SymbolRecord
				if len(qualified) > 0 {
					for _, target := range targets {
						for _, ref := range qualified {
							if target.QualifiedName == ref || strings.HasSuffix(target.QualifiedName, "::"+ref) {
								pinned = append(pinned, target)
								break
							}
						}
					}
					targets = pinned
				} else if split := strings.LastIndex(symbol.QualifiedName, "::"); split >= 0 {
					namespace := symbol.QualifiedName[:split]
					for _, target := range targets {
						if target.QualifiedName == namespace+"::"+candidateName {
							pinned = append(pinned, target)
						}
					}
					if len(pinned) > 0 {
						targets = pinned
					}
				}
			}
			link(targets)
		}
	}
	return edges
}

// callIdentRe extracts call-shaped identifiers ("name(") from a stripped
// body in a single pass.
var callIdentRe = regexp.MustCompile(`([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)

// maxCalleeFanout bounds how many cross-file targets a single callee name
// may resolve to. When a bare name matches more candidates than this, the
// reference is ambiguous (typically generated or templated code repeating
// one name across many files); emitting an edge to every candidate carries
// no signal and inflates Impact blast radii quadratically.
const maxCalleeFanout = 16

// resolveCallees resolves a bare callee name within symbol's import scope.
// A same-file match wins outright (unless sameFileWins is false): in every
// supported language a local definition shadows imported ones for BARE calls.
// For a call through an explicit typed receiver that shadowing is wrong —
// `serializer.serialize(...)` inside IndexedListSerializer.java must reach
// JsonSerializer.serialize even though the file declares its own serialize
// override — so callers pass sameFileWins=false when a non-self qualifier is
// present and type narrowing will pin the target. Cross-file matches are
// returned only when unambiguous enough to be meaningful.
func resolveCallees(idx *edgeIndex, symbol *core.SymbolRecord, calleeName string, scope map[string]struct{}, exactCase bool, sameFileWins bool) ([]*core.SymbolRecord, bool) {
	var sameFile, crossFile []*core.SymbolRecord
	for _, cand := range idx.byName[strings.ToLower(calleeName)] {
		if cand.ID == symbol.ID {
			continue
		}
		if !callLanguagesCompatible(symbol.Language, cand.Language) {
			continue
		}
		if symbol.Language == "csharp" && hasModifier(cand, "private") && !sameCSharpPrivateScope(symbol.ParentSymbol, cand.ParentSymbol) {
			continue
		}
		if exactCase && cand.Name != calleeName {
			continue
		}
		if !graphCallableSymbol(cand) {
			continue
		}
		if _, ok := scope[cand.FilePath]; !ok {
			continue
		}
		if hasModifier(cand, "local") && tsFamilyLang(cand.Language) && !idx.jsLocalVisible(symbol, cand) {
			continue
		}
		if cand.FilePath == symbol.FilePath {
			sameFile = append(sameFile, cand)
		} else {
			crossFile = append(crossFile, cand)
		}
	}
	if len(sameFile) > 0 && sameFileWins {
		return sameFile, false
	}
	crossFile = append(crossFile, sameFile...)
	if len(crossFile) > maxCalleeFanout {
		// Over the fan-out cap — but narrowing may still pin these down, so
		// return them with the flag; the caller caps AFTER narrowing.
		return crossFile, true
	}
	return crossFile, false
}

func callLanguagesCompatible(caller, candidate string) bool {
	if caller == candidate {
		return true
	}
	if (caller == "c" || caller == "cpp") && (candidate == "c" || candidate == "cpp") {
		return true
	}
	return tsFamilyLang(caller) && tsFamilyLang(candidate)
}

// typeRefLanguagesCompatible reports whether a signature in language from
// can name a type declared in language to: the call-compatible pairs plus
// the interop families whose signatures share types (Java/Kotlin on the JVM;
// C, C++, Objective-C and Swift through Clang modules). Without it a Kotlin
// signature naming Gadget took a uses-type edge to a Python class Gadget in
// the same directory.
func typeRefLanguagesCompatible(from, to string) bool {
	if callLanguagesCompatible(from, to) {
		return true
	}
	jvm := func(l string) bool { return l == "java" || l == "kotlin" }
	native := func(l string) bool { return l == "c" || l == "cpp" || l == "objc" || l == "swift" }
	return jvm(from) && jvm(to) || native(from) && native(to)
}

func sameCSharpPrivateScope(callerOwner, candidateOwner string) bool {
	if callerOwner == "" || candidateOwner == "" {
		return false
	}
	return callerOwner == candidateOwner ||
		strings.HasPrefix(callerOwner, candidateOwner+".") ||
		strings.HasPrefix(candidateOwner, callerOwner+".")
}

func graphCallableSymbol(symbol *core.SymbolRecord) bool {
	for _, annotation := range symbol.Annotations {
		if annotation == "declaration" {
			return false
		}
	}
	if symbol.Kind == core.KindFunction || symbol.Kind == core.KindMethod || symbol.Kind == core.KindConstructor {
		return true
	}
	if symbol.Kind != core.KindField || (symbol.Language != "javascript" && symbol.Language != "typescript" && symbol.Language != "tsx") {
		return false
	}
	text := symbol.Signature + "\n" + symbol.RawText
	if !strings.Contains(text, "=>") && !strings.Contains(text, "function") {
		return false
	}
	// `label = "a => b"` is a string field, not a callable one.
	text = maskCode(symbol.Language, text)
	return strings.Contains(text, "=>") || strings.Contains(text, "function")
}

func hasAnnotation(symbol *core.SymbolRecord, wanted string) bool {
	for _, annotation := range symbol.Annotations {
		if annotation == wanted {
			return true
		}
	}
	return false
}

// buildCalls emits same-file + imported-file call edges with strings/comments
// stripped from the body before matching.
//
// The fallback path extracts every call-shaped identifier from the body in
// one pass and resolves it through the name index. The previous
// implementation matched a per-callable compiled regex against every other
// callable's body — O(callables²) regex scans, which on a 10K-symbol
// single-package corpus took ~40s.
// buildCalls resolves every function/method's call and property-read sites.
// Per-symbol resolution is independent (dedup keys embed the caller ID, and
// idx/sat are read-only here), so symbols resolve in parallel; results
// concatenate in symbol order, keeping output byte-identical to the previous
// sequential build.
func buildCalls(idx *edgeIndex, symbols []core.SymbolRecord, sat *interfaceSatisfaction, report ProgressFunc) []core.Edge {
	// Pre-warm the importedFiles memo for every file serially: it is the
	// only lazily-written edgeIndex state, and warming it here makes the
	// index strictly read-only for the parallel workers below.
	report("calls: import scope", 0, len(symbols))
	for f := range idx.byFile {
		idx.importedFiles(f)
	}
	results := make([][]core.Edge, len(symbols))
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	taskCh := make(chan int)
	var wg sync.WaitGroup
	var resolved atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range taskCh {
				results[i] = resolveCallEdges(idx, symbols[i], sat)
				resolved.Add(1)
			}
		}()
	}
	// Progress from the feeder: the count of resolved symbols is the
	// monotonic counter a supervisor can watch through the minutes this
	// phase takes on a monorepo. Reported every 512 dispatches and when
	// the workers drain.
	report("calls", 0, len(symbols))
	for i := range symbols {
		taskCh <- i
		if i&511 == 511 {
			report("calls", int(resolved.Load()), len(symbols))
		}
	}
	close(taskCh)
	wg.Wait()
	report("calls", len(symbols), len(symbols))
	var edges []core.Edge
	for _, r := range results {
		edges = append(edges, r...)
	}
	return edges
}

// resolveCallEdges resolves one caller's outgoing call/property edges.
func resolveCallEdges(idx *edgeIndex, symbol core.SymbolRecord, sat *interfaceSatisfaction) []core.Edge {
	edges := resolveSymbolCallEdges(idx, symbol, sat)
	if tsFamilyLang(symbol.Language) {
		// Non-call references to a method member (`inst._zod.parse = ...`).
		edges = append(edges, tsMemberRefEdges(idx, &symbol)...)
	}
	if symbol.Language == "python" {
		// Function values flowing through this symbol (pyvalueflow.go),
		// whether or not it has call sites of its own.
		edges = append(edges, pyValueFlowMarkers(idx, &symbol)...)
		// Calls through names imported from another distribution.
		edges = append(edges, pyExternalRefMarker(&symbol)...)
	}
	switch symbol.Language {
	case "rust", "kotlin", "php", "csharp":
		// Calls through imported names (importrefs.go).
		edges = append(edges, importExternalRefMarker(&symbol)...)
	}
	return edges
}

func resolveSymbolCallEdges(idx *edgeIndex, symbol core.SymbolRecord, sat *interfaceSatisfaction) []core.Edge {
	if symbol.Language == "cobol" || symbol.Language == "jcl" {
		// Mainframe semantics live in their own resolver; the machinery
		// below never sees these symbols.
		return resolveMainframeCallEdges(idx, symbol)
	}
	var edges []core.Edge
	seen := make(map[string]int) // edge key -> index in edges
	// callPos is the position of the call site being resolved; each edge
	// keeps the positions of the calls that produced it, so a caller's
	// same-named calls on other receivers are not taken for calls to the
	// target (werkzeug test_mixed: resp.get_data() and req.get_data()).
	callPos := ""
	edgeLines := map[int]map[string]bool{}
	addEdge := func(fromID, toID string, confidence float64, source core.EvidenceSource, reason core.EdgeReason) {
		key := fromID + "::calls::" + toID
		i, ok := seen[key]
		if !ok {
			i = len(edges)
			seen[key] = i
			edges = append(edges, core.Edge{
				From: fromID, To: toID,
				Type: core.EdgeCalls, Confidence: confidence, Source: source, Reason: reason,
			})
		}
		if callPos != "" {
			if edgeLines[i] == nil {
				edgeLines[i] = map[string]bool{}
			}
			edgeLines[i][callPos] = true
		}
	}
	withLines := func() []core.Edge {
		for i, set := range edgeLines {
			pos := make([]string, 0, len(set))
			for p := range set {
				pos = append(pos, p)
			}
			sort.Slice(pos, func(a, b int) bool { return positionLess(pos[a], pos[b]) })
			edges[i].Lines = strings.Join(pos, ",")
		}
		return edges
	}

	executableProperty := symbol.Language == "csharp" && symbol.Kind == core.KindField && len(symbol.CallSites) > 0
	if symbol.Language == "python" && symbol.Kind == core.KindClass {
		return pyClassBodyMethodRefs(idx, symbol)
	}
	if symbol.Kind != core.KindFunction && symbol.Kind != core.KindMethod && symbol.Kind != core.KindConstructor && !executableProperty {
		return nil
	}
	scope := idx.importedFiles(symbol.FilePath)

	// ── Property reads (AST-extracted AttrSites) ────────────────────────
	// An attribute access ("request.blueprints") executes @property code
	// with no call syntax. Resolve strictly against property-annotated
	// methods so plain field reads never produce edges. Independent of
	// CallSites: a function may only read properties.
	if len(symbol.AttrSites) > 0 {
		attrSelfVars := callerSelfQualifiers(&symbol)
		var attrLocalTypes map[string]string
		if symbol.Language == "python" {
			attrLocalTypes = pyLocalTypes(idx, &symbol)
		}
		for _, as := range symbol.AttrSites {
			name := as.Callee
			qualifier := ""
			if idx := strings.LastIndexByte(name, '.'); idx >= 0 {
				qualifier = name[:idx]
				name = name[idx+1:]
			}
			if j := strings.LastIndexByte(qualifier, '.'); j >= 0 {
				qualifier = qualifier[j+1:]
			}
			if name == "" {
				continue
			}
			cands := resolvePropertyTargets(idx, &symbol, name, scope, as.Write)
			cands = narrowByReceiver(cands, &symbol, qualifier, attrSelfVars)
			if symbol.Language == "python" && qualifier != "" {
				if t := pyIsinstanceAt(idx, &symbol, as.Line, qualifier); t != "" {
					narrowedTypes := make(map[string]string, len(attrLocalTypes)+1)
					for k, v := range attrLocalTypes {
						narrowedTypes[k] = v
					}
					narrowedTypes[qualifier] = t
					attrLocalTypes = narrowedTypes
				}
			}
			if _, isSelf := attrSelfVars[qualifier]; !isSelf && qualifier != "" {
				// ctx.request with ctx typed AppContext reads that class's
				// property (or an ancestor's), not every `request` property
				// in scope. A typed Python receiver may inherit the property
				// from a base module the caller never imports directly, so let
				// type evidence narrow the language-matched global candidates.
				pool := cands
				if symbol.Language == "python" && attrLocalTypes[qualifier] != "" {
					pool = resolvePropertyTargets(idx, &symbol, name, nil, as.Write)
				}
				if kept, dispatch, decided := narrowByLocalType(idx, nil, &symbol, attrLocalTypes, qualifier, name, pool, scope); decided {
					// The type pass may widen to every callable of the name;
					// an attribute read runs only a property (self.json.dumps
					// is a bound-method reference, no call).
					cands = cands[:0:0]
					for _, c := range append(kept, dispatch...) {
						if propertyAnnotationMatches(c, as.Write) {
							cands = append(cands, c)
						}
					}
				}
			}
			if _, isSelf := attrSelfVars[qualifier]; isSelf && classLanguage(symbol.Language) && len(filterByParent(cands, symbol.ParentSymbol)) == 0 {
				if inherited := inheritedTargets(idx, &symbol, name, true); len(inherited) > 0 {
					cands = inherited
				} else if symbol.Language == "python" && symbol.ParentSymbol != "" &&
					(pyHierarchyKnown(idx, symbol.ParentSymbol, dirOf(symbol.FilePath)) || pyTypeHasMember(idx, symbol.ParentSymbol, name, dirOf(symbol.FilePath))) {
					// (The class declaring the attribute as data — Blueprint's
					// self.name — settles it even when a same-named class
					// elsewhere leaves the hierarchy ambiguous.)
					// Neither the class nor an ancestor declares it: a plain
					// instance attribute, or a subclass's property (self may
					// be a subclass instance) — never an unrelated class's
					// (flask Blueprint self.name -> App.name, oracle review
					// 2026-10-15).
					var sub []*core.SymbolRecord
					for _, cand := range cands {
						if pyIsSubclass(idx, cand.ParentSymbol, symbol.ParentSymbol, dirOf(cand.FilePath)) {
							sub = append(sub, cand)
						}
					}
					cands = sub
				}
			}
			if symbol.Language == "python" && len(cands) == 0 && qualifier != "" {
				typ := strings.TrimPrefix(attrLocalTypes[qualifier], "class:")
				if _, isSelf := attrSelfVars[qualifier]; isSelf {
					typ = symbol.ParentSymbol
				}
				if typ != "" && !pyTypeHasMember(idx, typ, name, dirOf(symbol.FilePath)) {
					for _, target := range pyDunderTargets(idx, typ, "__getattr__", dirOf(symbol.FilePath)) {
						addEdge(symbol.ID, target.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonImplicitDunder)
					}
				}
				if typ != "" {
					// `testing = ConfigAttribute[bool]("TESTING")` on the
					// class: reading app.testing runs the descriptor's
					// __get__, assigning it its __set__.
					for _, target := range pyDescriptorTargets(idx, typ, name, as.Write, dirOf(symbol.FilePath)) {
						addEdge(symbol.ID, target.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonImplicitDunder)
					}
				}
			}
			for _, cand := range cands {
				addEdge(symbol.ID, cand.ID, 0.7, core.EvidenceSourceASTKit, core.ReasonProperty)
			}
		}
	}

	// ── Implicit dunder invocation: attribute assignment → __setattr__ ──
	// "g.foo = value" has no call syntax, so a class overriding attribute
	// assignment is otherwise invisible to the calls graph regardless of
	// CallSites (see pySetattrTargets).
	if symbol.Language == "python" {
		dunderSelfVars := callerSelfQualifiers(&symbol)
		dunderLocalTypes := pyLocalTypes(idx, &symbol)
		for _, cand := range pySetattrTargets(idx, &symbol, dunderLocalTypes, dunderSelfVars) {
			addEdge(symbol.ID, cand.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonImplicitDunder)
		}
		for _, cand := range pyWithTargets(idx, &symbol, dunderLocalTypes, dunderSelfVars) {
			addEdge(symbol.ID, cand.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonImplicitDunder)
		}
		for _, cand := range pySubscriptTargets(idx, &symbol, dunderLocalTypes) {
			addEdge(symbol.ID, cand.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonImplicitDunder)
		}
	}

	// ── High-confidence path: AST-extracted CallSites ───────────────────
	if len(symbol.CallSites) > 0 {
		selfVars := callerSelfQualifiers(&symbol)
		var localTypes map[string]string
		var pyParams map[string]bool
		switch symbol.Language {
		case "go":
			localTypes = goLocalTypes(idx, &symbol)
		case "python":
			localTypes = pyLocalTypes(idx, &symbol)
			pyParams = pyParamNames(symbol.RawText)
		case "typescript", "tsx", "javascript":
			localTypes = tsLocalTypes(idx, &symbol)
		case "java":
			localTypes = javaLocalTypes(idx, &symbol)
		case "rust":
			localTypes = rustLocalTypes(idx, &symbol)
		case "csharp":
			localTypes = csharpLocalTypes(idx, &symbol)
		case "php":
			localTypes = phpLocalTypes(idx, &symbol)
		case "c", "cpp":
			localTypes = cFamilyLocalTypes(idx, &symbol)
		case "swift":
			localTypes = swiftLocalTypes(idx, &symbol)
		case "kotlin":
			localTypes = kotlinLocalTypes(idx, &symbol)
		case "objc":
			localTypes = objcLocalTypes(idx, &symbol)
		}
		var javaArgTypeCache map[string]string
		var csArgTypeCache map[string]string
		// codeBody is the caller's RawText with comments and strings
		// masked, for the source-line checks below; masked once, on first
		// use.
		var maskedBody *string
		codeBody := func() string {
			if maskedBody == nil {
				m := maskCode(symbol.Language, symbol.RawText)
				maskedBody = &m
			}
			return *maskedBody
		}
		var localFns map[string]bool
		localFnsRead := false
		declaresLocalFunction := func(name string) bool {
			if !localFnsRead {
				localFns, localFnsRead = localFunctionNames(&symbol, codeBody()), true
			}
			return localFns[name]
		}
		var ktShapeCache map[string]string
		var ktReceiverScopes []ktReceiverScope
		ktScopesDone := false
		javaTypesFor := func(cands []*core.SymbolRecord, cs core.CallSite) map[string]string {
			if javaArgTypeCache == nil {
				javaArgTypeCache = javaArgTypes(idx, &symbol)
			}
			if symbol.ParentSymbol == "" {
				return javaArgTypeCache
			}
			constructor := false
			for _, cand := range cands {
				if cand.Kind == core.KindConstructor {
					constructor = true
					break
				}
			}
			if !constructor {
				return javaArgTypeCache
			}
			for _, arg := range cs.Args {
				if arg == "this" {
					withThis := make(map[string]string, len(javaArgTypeCache)+1)
					for name, typ := range javaArgTypeCache {
						withThis[name] = typ
					}
					withThis["this"] = symbol.ParentSymbol
					return withThis
				}
			}
			return javaArgTypeCache
		}
		narrowJavaCall := func(cands []*core.SymbolRecord, cs core.CallSite, scope map[string]struct{}) []*core.SymbolRecord {
			cands = javaKnownArityCandidates(cands, cs)
			if len(cands) > 1 && len(cs.Args) > 0 {
				argTypes := javaTypesFor(cands, cs)
				javaResolveCallReturnTypes(idx, cs.Args, scope, argTypes)
				cands = narrowOverloadsByArgTypes(cands, cs.Args, argTypes)
			}
			return cands
		}
		csArgTypesFor := func() map[string]string {
			if csArgTypeCache == nil {
				csArgTypeCache = csharpArgTypes(idx, &symbol)
			}
			return csArgTypeCache
		}
		narrowDispatch := func(cands []*core.SymbolRecord, cs core.CallSite) []*core.SymbolRecord {
			if symbol.Language != "csharp" && symbol.Language != "java" {
				return cands
			}
			cands = filterByArgc(cands, cs.Argc)
			if symbol.Language == "java" && len(cands) > 1 && len(cs.Args) > 0 {
				if javaArgTypeCache == nil {
					javaArgTypeCache = javaArgTypes(idx, &symbol)
				}
				javaResolveCallReturnTypes(idx, cs.Args, nil, javaArgTypeCache)
				return narrowOverloadsByArgTypes(cands, cs.Args, javaArgTypeCache)
			}
			if symbol.Language == "csharp" && len(cands) > 1 {
				if csArgTypeCache == nil {
					csArgTypeCache = csharpArgTypes(idx, &symbol)
				}
				cands = csNarrowOverloads(idx, cands, cs.Args, csArgTypeCache)
			}
			return cands
		}
		baseLocalTypes := localTypes
		for _, cs := range expandMacroCallSites(idx, &symbol) {
			if cs.ReferenceOnly {
				continue
			}
			localTypes = tsLocalTypesAt(baseLocalTypes, cs.Callee, cs.Line-symbol.Span.Start)
			if symbol.Language == "php" {
				if q, _, ok := strings.Cut(cs.Callee, "."); ok {
					if t := phpInstanceofAt(idx, &symbol, cs.Line, q); t != "" {
						narrowedTypes := make(map[string]string, len(localTypes)+1)
						for k, v := range localTypes {
							narrowedTypes[k] = v
						}
						narrowedTypes[q] = t
						localTypes = narrowedTypes
					}
				}
			}
			if symbol.Language == "python" {
				if q, _, ok := strings.Cut(cs.Callee, "."); ok {
					if t := pyIsinstanceAt(idx, &symbol, cs.Line, q); t != "" {
						narrowedTypes := make(map[string]string, len(localTypes)+1)
						for k, v := range localTypes {
							narrowedTypes[k] = v
						}
						narrowedTypes[q] = t
						localTypes = narrowedTypes
					}
				}
			}
			callPos = ""
			if cs.Line > 0 {
				callPos = strconv.Itoa(cs.Line)
				if cs.Col > 0 {
					callPos += ":" + strconv.Itoa(cs.Col)
				}
			}
			if symbol.Language == "csharp" {
				// A call argument our methods cannot type is unknown, so the
				// text recovery below still runs (value.GetValueOrDefault()
				// is typed from value's declaration there).
				for i, a := range cs.Args {
					if name, ok := strings.CutPrefix(a, "call:"); ok {
						if rets, _ := csProducerReturnTypes(idx, name); len(rets) != 1 {
							if i == 0 || cs.Args[i] == a {
								cs.Args = append([]string(nil), cs.Args...)
							}
							cs.Args[i] = ""
						}
					}
				}
			}
			if symbol.Language == "csharp" && cs.Argc > 0 && hasUnknownArg(cs.Args, cs.Argc) {
				if csArgTypeCache == nil {
					csArgTypeCache = csharpArgTypes(idx, &symbol)
				}
				if recovered := csRecoverArgs(idx, &symbol, cs, csArgTypeCache); recovered != nil {
					if len(cs.Args) != len(recovered) {
						cs.Args = recovered
					} else {
						merged := append([]string(nil), cs.Args...)
						for i, a := range merged {
							if a == "" {
								merged[i] = recovered[i]
							}
						}
						cs.Args = merged
					}
				}
			}
			if symbol.Language == "csharp" && len(cs.Args) == 0 && cs.Argc > 0 {
				// Arguments astkit could not type are still arguments: an
				// empty list would read as a zero-argument call (new
				// JArray(\n ...) bound JArray()).
				cs.Args = make([]string, cs.Argc)
			}
			calleeName := cs.Callee
			// Split receiver prefix (e.g. "user.save" → qualifier "user",
			// name "save"); chains keep only the last segment ("a.b.Get" → "b").
			qualifier := ""
			fullChain := "" // full receiver chain, e.g. "this.connection.driver"
			if idx := strings.LastIndexByte(calleeName, '.'); idx >= 0 {
				qualifier = calleeName[:idx]
				calleeName = calleeName[idx+1:]
			}
			fullChain = qualifier
			if j := strings.LastIndexByte(qualifier, '.'); j >= 0 {
				qualifier = qualifier[j+1:]
			}
			// Swift delegating initializers (`self.init(...)`, a same-type
			// overload; `super.init(...)`, the superclass's) literally write
			// the word "init" at the call site — unlike a direct
			// construction call (`Type(...)`), which writes the type name
			// and so already resolves through the ordinary name-indexed
			// lookup now that astkit names every constructor after its
			// type. "init" itself is never a real declaration name, so
			// this must run before the generic qualifier-based resolution
			// below, which would otherwise look up a symbol literally
			// named "init" and find nothing (or match every completely
			// unrelated `init` elsewhere in scope, once such calls are
			// allowed through unqualified). Mirrors the Java/C#
			// `this()`/`super()` special forms just below.
			if symbol.Language == "swift" && calleeName == "init" && symbol.ParentSymbol != "" {
				switch qualifier {
				case "self":
					ctors, _ := swiftNarrowCall(idx, constructorTargets(idx, symbol.ParentSymbol, scope), cs, &symbol, localTypes)
					for _, ctor := range ctors {
						addEdge(symbol.ID, ctor.ID, 0.9, core.EvidenceSourceASTKit, core.ReasonASTNarrowed)
					}
					continue
				case "super":
					for _, base := range constructorBaseClasses(idx, "swift", symbol.ParentSymbol, dirOf(symbol.FilePath)) {
						ctors, _ := swiftNarrowCall(idx, constructorTargets(idx, base, scope), cs, &symbol, localTypes)
						for _, ctor := range ctors {
							addEdge(symbol.ID, ctor.ID, 0.85, core.EvidenceSourceHeuristic, core.ReasonInheritance)
						}
					}
					continue
				}
			}
			pyCallName := calleeName
			if symbol.Language == "python" && qualifier == "" {
				if _, member, ok, _ := idx.pyImportBinding(&symbol, calleeName); ok && member != "" {
					calleeName = member
				}
			}
			if tsFamilyLang(symbol.Language) && qualifier == "" {
				if target, ok := idx.jsImportTargetName(&symbol, calleeName); ok && target != "" {
					calleeName = target
				}
			}
			// astkit collapses a member-chain receiver to its last segment
			// (`this.connection.driver.escape` → callee "driver.escape"), so
			// fullChain lost the intermediate hops. For TS/JS/Java recover the
			// full chain from the caller's own source line to enable
			// multi-hop field-type resolution below (Java shares the dotted
			// receiver syntax, so the same source recovery applies:
			// `w.serializer.serialize(...)` → chain "w.serializer").
			if (tsFamilyLang(symbol.Language) || symbol.Language == "java") && qualifier != "" && cs.Line > 0 {
				if chain := tsReceiverChainAt(idx, &symbol, cs.Line-symbol.Span.Start, calleeName); chain != "" {
					fullChain = chain
				}
			}
			if calleeName == "" || calleeName == "constructor" || calleeName == "super" {
				// "new X" and "super(...)" are invocation forms, not names:
				// a bare "constructor" callee would match every class's
				// constructor in scope.
				continue
			}
			localDefinition := qualifier == "" && symbol.Name != "<top-level>" && declaresLocalFunction(calleeName)
			if localDefinition && tsFamilyLang(symbol.Language) {
				// A nested `function run(i)` is indexed as a local symbol:
				// the bare call binds the innermost one in scope.
				if local := idx.jsLexicalLocal(&symbol, calleeName); local != nil {
					if local.ID != symbol.ID {
						addEdge(symbol.ID, local.ID, 0.95, core.EvidenceSourceASTKit, core.ReasonASTNarrowed)
					}
					continue
				}
			}
			if localDefinition && (symbol.Language != "python" || len(pythonLexicalChild(idx, &symbol, calleeName)) == 0) {
				// A function declared inside the caller's own body
				// (`function run(i)` nested in Socket.run, a nested `def`)
				// is not indexed as a symbol; the bare call binds that
				// closure, so any same-named function elsewhere is a
				// fabricated target. Emit nothing.
				continue
			}
			if symbol.Language == "python" && qualifier != "" && symbol.ParentSymbol != "" {
				if _, isSelf := selfVars[qualifier]; isSelf && !pyTypeHasMethod(idx, symbol.ParentSymbol, calleeName, dirOf(symbol.FilePath)) {
					// `self.json_provider_class(self)` with the class
					// attribute `json_provider_class: type[JSONProvider] =
					// DefaultJSONProvider`: the call constructs the held
					// class (its __init__ in MRO order).
					if cls := pyClassAttrClass(idx, symbol.ParentSymbol, calleeName, dirOf(symbol.FilePath)); cls != "" {
						targets := pyDunderTargets(idx, cls, "__init__", dirOf(symbol.FilePath))
						for _, target := range targets {
							addEdge(symbol.ID, target.ID, 0.85, core.EvidenceSourceHeuristic, core.ReasonConstructor)
						}
						if len(targets) > 0 {
							continue
						}
					}
				}
			}
			if symbol.Language == "python" && qualifier == "" && pyParams[calleeName] {
				if _, typed := localTypes[calleeName]; !typed {
					// Bare call through a parameter name (`loads(value)`
					// where `loads` is a `Callable` parameter) invokes
					// whatever the caller actually passed in — not any
					// particular symbol in scope. Resolving it by matching
					// the parameter's name against an unrelated function
					// elsewhere fabricates an edge (see pyParamNames). A
					// parameter localTypes DID resolve (e.g. `x: type[X]`,
					// used as a factory) keeps its existing, deliberate
					// constructor-narrowing path below — only the
					// unresolvable case is suppressed here.
					continue
				}
			}
			if symbol.Language == "python" && qualifier == "" {
				if typ := strings.TrimPrefix(localTypes[calleeName], "class:"); typ != "" {
					if targets := pyDunderTargets(idx, typ, "__call__", dirOf(symbol.FilePath)); len(targets) > 0 {
						for _, target := range targets {
							addEdge(symbol.ID, target.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonImplicitDunder)
						}
						continue
					}
				}
			}
			// AST-extracted names are exact by construction: case-insensitive
			// matching here let "writeContentType" (free function) claim every
			// type's "WriteContentType" method.
			//
			// Same-file shadowing applies to bare calls only. A Java call
			// through an explicit non-self receiver binds by the receiver's
			// type, not the enclosing file — a file that overrides serialize
			// still calls OTHER types' serialize through typed receivers,
			// and the typed-receiver narrowing below pins (or precisely
			// drops) the widened candidate set.
			sameFileWins := true
			if symbol.Language == "python" {
				// Member receivers bind by type, not the caller's file.
				sameFileWins = false
			}
			if qualifier == "super" || qualifier == "super()" || (symbol.Language == "csharp" && qualifier == "base") ||
				(symbol.Language == "php" && qualifier == "parent") {
				// The target lives in the base class's file; a same-file
				// override must not shadow it.
				sameFileWins = false
			}
			if (symbol.Language == "java" || symbol.Language == "rust" || symbol.Language == "csharp" || tsFamilyLang(symbol.Language)) &&
				qualifier != "" && qualifier != "this" && qualifier != "super" && qualifier != "self" && qualifier != "Self" && qualifier != "base" {
				// Statically typed receiver or type path: the target is the
				// named type's, wherever it lives. Same-file-wins bound a
				// printer test's `SearcherBuilder::new()` to the printer
				// file's own `new`s and the typed narrowing never saw the
				// searcher crate's.
				if _, isSelf := selfVars[qualifier]; !isSelf {
					sameFileWins = false
				}
			}
			if symbol.Language == "php" && qualifier == "" {
				// A bare call is a function (filtered below): a same-file
				// method of that name must not shadow it.
				sameFileWins = false
			}
			if symbol.Language == "php" && qualifier != "" && qualifier != "this" && qualifier != "self" &&
				qualifier != "static" && qualifier != "parent" {
				// PHP narrows receivers by type too (ResultSet::from($this)
				// inside Reader is ResultSet's, not Reader's own from).
				if _, isSelf := selfVars[qualifier]; !isSelf {
					sameFileWins = false
				}
			}
			cands, capped := resolveCallees(idx, &symbol, calleeName, scope, true, sameFileWins)
			if symbol.Language == "csharp" && len(cands) > 0 {
				// Namespace lookup order (see csnamespace.go): whole-repo
				// scope reaches every namespace, so a bare name resolves
				// first in the caller's own, enclosing and `using`
				// namespaces. `new Person()` in a file that imports
				// TestObjects means that Person — and when it declares no
				// constructor, the call has no symbol to bind at all.
				kept := cands[:0:0]
				for _, cand := range cands {
					if !csExplicitInterfaceImpl(cand) {
						kept = append(kept, cand)
					}
				}
				cands = kept
				if qualifier == "" {
					// `new X(..)` resolves by the type name. Any constructor
					// among the candidates marks a construction: same-named
					// methods (test methods called JValue, conversion
					// operators) are not what `new JValue(1)` binds.
					var ctors []*core.SymbolRecord
					for _, cand := range cands {
						if cand.Kind == core.KindConstructor {
							ctors = append(ctors, cand)
						}
					}
					allCtors := len(ctors) > 0
					if allCtors {
						cands = ctors
					}
					qualifiedType := allCtors && csQualifiedTypeAt(&symbol, cs, calleeName)
					switch {
					case qualifiedType:
						// `new Outer.Inner(..)`: the source names the type
						// fully; simple-name lookup does not apply.
					case allCtors && csImplicitConstructorShadows(idx, &symbol, calleeName, cands):
						if traceCalls {
							fmt.Fprintf(os.Stderr, "grove-trace %s: callee=%q dropped: implicit constructor of a namespace-visible class shadows %d\n", symbol.QualifiedName, cs.Callee, len(cands))
						}
						continue
					case allCtors:
						// The fan-out cap is re-evaluated only when
						// namespace evidence removed candidates; a broad
						// unresolved overload set stays capped as it came.
						before := len(cands)
						if cands = csNarrowByNamespace(idx, &symbol, cands); len(cands) < before {
							capped = len(cands) > maxCalleeFanout
						}
					default:
						before := len(cands)
						if cands = csNarrowBareCall(idx, &symbol, cands, cs); len(cands) == 0 {
							if traceCalls {
								fmt.Fprintf(os.Stderr, "grove-trace %s: callee=%q dropped: bare call, none of %d candidates on the own type chain\n", symbol.QualifiedName, cs.Callee, before)
							}
							continue
						}
						if len(cands) < before {
							capped = len(cands) > maxCalleeFanout
						}
					}
				}
				if len(cands) == 0 {
					continue
				}
			}
			if calleeName == symbol.Name {
				_, ownReceiver := selfVars[qualifier]
				if qualifier == "" || ownReceiver {
					// Direct recursion is the one legitimate self target. Emit it
					// independently rather than adding it to generic candidates:
					// changing candidate cardinality can alter receiver narrowing,
					// while a same-named wrapper such as `Use() { engine().Use() }`
					// must still resolve only the qualified cross-file method.
					addEdge(symbol.ID, symbol.ID, 0.95, core.EvidenceSourceASTKit, core.ReasonASTNarrowed)
				}
			}
			if localDefinition && symbol.Language == "python" {
				cands = pythonLexicalChild(idx, &symbol, calleeName)
				capped = false
			}
			phpTraitCall := false
			if symbol.Language == "php" {
				if _, isSelf := selfVars[qualifier]; isSelf && len(filterByParent(cands, symbol.ParentSymbol)) == 0 {
					if targets, decided := phpTraitCallTargets(idx, &symbol, calleeName, cands); decided {
						cands = targets
						capped = false
						phpTraitCall = true
					}
				}
			}
			if symbol.Language == "python" && !localDefinition {
				cands = pyCallCandidates(idx, &symbol, qualifier, fullChain, pyCallName, calleeName, cands)
				capped = len(cands) > maxCalleeFanout
				if len(cands) == 0 && !capped {
					if qualifier == "" {
						if dynamicName := pyCallableAliasTarget(&symbol, pyCallName, cs.Line); dynamicName != "" {
							cands, capped = pyDynamicMemberCandidates(idx, &symbol, dynamicName, "")
						}
					} else if strings.Contains(fullChain, ".") {
						root := strings.SplitN(fullChain, ".", 2)[0]
						if pyReceiverAssignedFromSubscription(&symbol, root, cs.Line) {
							cands, capped = pyDynamicMemberCandidates(idx, &symbol, calleeName, qualifier)
						} else {
							cands, capped = pyOneHopMemberCandidates(idx, &symbol, scope, calleeName, qualifier)
						}
					}
				}
			}
			if symbol.Language == "go" && qualifier == "" {
				// Go never performs implicit method lookup for a bare call:
				// Close() can only name a package/local function, while a method
				// requires x.Close() (including inside another method).
				functions := cands[:0]
				for _, cand := range cands {
					if cand.Kind == core.KindFunction {
						functions = append(functions, cand)
					}
				}
				cands = functions
				capped = len(cands) > maxCalleeFanout
			}
			if traceCalls {
				ids := make([]string, 0, 4)
				for i, c := range cands {
					if i == 4 {
						break
					}
					ids = append(ids, c.ID)
				}
				fmt.Fprintf(os.Stderr, "grove-trace %s: callee=%q qual=%q args=%v cands=%d capped=%v scope=%d first=%v\n", symbol.QualifiedName, cs.Callee, qualifier, cs.Args, len(cands), capped, len(scope), ids)
			}
			headerStatic := false
			if capped && (symbol.Language == "c" || symbol.Language == "cpp") && qualifier == "" && cHeaderStaticFanout(idx, &symbol, cands) {
				// A function defined in a header calls a static function each
				// includer defines (jansson's test util.h main() ->
				// run_tests in 18 test files): every includer's own copy is
				// the target in its translation unit, not a fan-out guess.
				capped = false
				headerStatic = true
			}
			if symbol.Language == "python" && qualifier != "" && cs.Argc > 0 && len(cands) > 0 &&
				!pyCallHasSplat(idx, &symbol, cs) {
				// Python has no overloading: a method whose parameters cannot
				// take this call's argument count is not its target (click:
				// ctx.invoke(other_cmd, arg=42) is not Command.invoke(self, ctx)).
				compatible := pyArityCompatible(cands, cs.Argc)
				if q := qualifier; q != "" && q[0] >= 'A' && q[0] <= 'Z' && typeSymbolExists(idx, q) {
					// Through the class (`click.Group.get_command(self, ctx,
					// name)`) an instance method takes the instance as an
					// explicit argument: one more than the call through an
					// instance. Classmethods/staticmethods keep the count.
					seen := map[string]bool{}
					for _, c := range compatible {
						seen[c.ID] = true
					}
					for _, c := range pyArityCompatible(cands, cs.Argc-1) {
						if !seen[c.ID] {
							compatible = append(compatible, c)
						}
					}
				}
				cands = compatible
			}
			if symbol.Language == "csharp" && qualifier == "this" && csOwnChainDelegate(idx, &symbol, calleeName, cands) {
				// this.PropertyChanging(this, e): invoking the class's own
				// event or delegate field, no method of ours.
				continue
			}
			exprReceiver := qualifier == "<expr>"
			if exprReceiver && symbol.Language == "php" {
				// PHP drops untyped receivers (below); an expression astkit
				// could not name ($xs[0]->m()) is one.
				continue
			}
			if symbol.Language == "php" && qualifier == "" && !exprReceiver && len(cands) > 0 {
				// A bare call is a function: a method needs $this->, self::
				// or static:: (canonicalize($s) is test/bootstrap.php's, not
				// NodeDumperTest::canonicalize). `new Foo()` arrives bare
				// too, so constructors stay.
				var kept []*core.SymbolRecord
				for _, c := range cands {
					if c.Kind != core.KindMethod {
						kept = append(kept, c)
					}
				}
				if len(kept) == 0 {
					continue
				}
				cands = kept
			}
			if exprReceiver {
				// A method on an expression astkit could not name (`(a +
				// b).m()`, `xs[i].m()`, `this.clients[id].close()`): an
				// untyped receiver, resolved by name like one, but never a
				// bare call.
				qualifier = ""
				if symbol.Language == "csharp" {
					// C#: nothing types the receiver, so of our methods only
					// an extension method in scope can be the target
					// (o["results"].Children<JObject>()).
					var ext []*core.SymbolRecord
					for _, c := range cands {
						if csIsExtensionMethod(c) && idx.csExtensionVisible(&symbol, c) {
							ext = append(ext, c)
						}
					}
					if len(ext) == 0 {
						continue
					}
					cands = ext
				}
			}
			if symbol.Language == "rust" && qualifier == "" && !exprReceiver && !strings.HasSuffix(cs.Callee, "!") {
				// A bare Rust call never reaches a method (that takes self.
				// or Type::): `matched(m)` calling a closure parameter bound
				// to every method named matched (ripgrep printer, 11 edges).
				var free []*core.SymbolRecord
				for _, c := range cands {
					if c.Kind == core.KindFunction || c.Kind == core.KindConstructor && c.ParentSymbol == "" {
						free = append(free, c)
					}
				}
				cands = free
			}
			if symbol.Language == "rust" && (qualifier == "<str>" || qualifier == "<slice>") {
				// A string literal or range-index receiver (astkit marks
				// them): a std str/slice method, unless the repository
				// implements the method on those types.
				var onStd []*core.SymbolRecord
				for _, c := range cands {
					p := c.ParentSymbol
					if qualifier == "<str>" && (p == "str" || p == "String") ||
						qualifier == "<slice>" && (strings.HasPrefix(p, "[") || p == "Vec") {
						onStd = append(onStd, c)
					}
				}
				cands = onStd
				if len(cands) == 0 {
					continue
				}
			}
			if symbol.Language == "swift" && qualifier == "" && len(cands) == 0 {
				// `throw LocationError(path:..)` where `typealias
				// LocationError = FilesError<LocationErrorReason>`: the
				// call constructs the aliased type.
				target := swiftTypealiasTarget(idx, calleeName)
				if target == "" && calleeName == "Iterator" {
					target = swiftSequenceIterator(idx, &symbol)
				}
				if target != "" {
					cands, capped = resolveCallees(idx, &symbol, target, scope, true, sameFileWins)
				}
			}
			if symbol.Language == "swift" {
				// Swift overloads are told apart by argument LABELS —
				// they are part of a function's identity, and a type's
				// `init`s (which astkit names after the type itself, so
				// they collide on name like C#'s constructor overloads)
				// routinely share an arity and a value shape while
				// differing only in label. Arity is the fallback.
				var decided bool
				if cands, decided = swiftNarrowCall(idx, cands, cs, &symbol, localTypes); decided && len(cands) == 0 {
					continue
				}
			} else if symbol.Language == "kotlin" {
				// Kotlin overloads: arity first, then declared argument
				// types — `key in args` desugars to args.contains(key)
				// and turtle's Command has four `operator fun contains`
				// overloads told apart only by parameter type.
				cands = filterByArgc(cands, cs.Argc)
				if len(cands) > 1 && len(cs.Args) > 0 {
					if ktShapeCache == nil {
						ktShapeCache = kotlinArgShapes(&symbol)
					}
					cands = kotlinNarrowByArgShapes(idx, cands, cs.Args, ktShapeCache)
				}
			} else if symbol.Language == "csharp" || symbol.Language == "php" ||
				symbol.Language == "c" || symbol.Language == "cpp" {
				// Overload disambiguation by arity. C#: JsonConvert has
				// five DeserializeObject overloads, Roslyn picks one by
				// args. PHP has no overloads but default/variadic params
				// mean a same-named method on an unrelated class with a
				// different arity is still a wrong candidate. filterByArgc
				// keeps variadic/default-friendly candidates and never
				// zeroes the set. Kotlin's overloaded functions need the
				// same narrowing.
				cands = filterByArgc(cands, cs.Argc)
			}
			if symbol.Language == "swift" && qualifier != "" && qualifier != "self" && qualifier != "super" &&
				!strings.HasSuffix(qualifier, "()") && !strings.HasPrefix(qualifier, "$") &&
				qualifier[0] >= 'a' && qualifier[0] <= 'z' {
				// Static typing makes an unknown receiver meaningful (the
				// Java rule below, applied to Swift): a lowercase receiver
				// that is no local, parameter, self alias, or indexed type
				// is a stored property or library value whose type we do
				// not carry — `rawArray[idx]` on a `[Any]` field resolved
				// "subscript" against every JSON subscript overload in the
				// repo. Closure shorthand ($0) stays neutral: it is a real
				// in-repo value, just an untyped one.
				_, isSelf := selfVars[qualifier]
				typ, typed := localTypes[qualifier]
				if !typed && !isSelf {
					// Folder.home.createSubfolderIfNeeded(...): astkit keeps
					// only `home`; the chain is typed through the static
					// property's declaration.
					chain := fullChain
					if !strings.Contains(chain, ".") {
						chain = csReceiverChainAt(&symbol, cs, calleeName)
					}
					if t := swiftChainType(idx, &symbol, localTypes, chain); t != "" {
						typ, typed = t, true
						localTypes[qualifier] = t
					}
				}
				external := !typed && !swiftTypeIndexed(idx, qualifier) || typed && !swiftTypeIndexed(idx, typ)
				if !isSelf && external {
					// Except an in-repo extension of that external type:
					// `path.appendingSuffixIfNeeded("/")` on a String
					// parameter runs `extension String`'s method.
					if ext := filterByParent(cands, typ); typed && len(ext) > 0 {
						cands = ext
					} else {
						// Stop here: the inheritance fallbacks below
						// re-source same-name members for an empty set,
						// and they cannot know the receiver any better.
						continue
					}
				}
			}
			if symbol.Language == "kotlin" && qualifier != "" && qualifier != "this" && qualifier != "super" &&
				!strings.HasSuffix(qualifier, "()") && qualifier[0] >= 'a' && qualifier[0] <= 'z' {
				// The Swift rule for Kotlin: a lowercase receiver that is
				// no local, parameter, property of the enclosing class, or
				// indexed type is a library value (`command.contains(x)` on
				// a String parameter resolved against every in-repo
				// `contains` overload). A typed receiver whose type is not
				// indexed is external too.
				_, isSelf := selfVars[qualifier]
				typ, typed := localTypes[qualifier]
				if !typed {
					typ = kotlinFieldType(idx, symbol.ParentSymbol, qualifier)
					typed = typ != ""
				}
				external := !typed && !kotlinTypeIndexed(idx, qualifier) || typed && !kotlinTypeIndexed(idx, typ)
				if !isSelf && external {
					// Except an in-repo extension function on that
					// (external or unknown) receiver type.
					if ext := kotlinExtensionCandidates(cands, typ); len(ext) > 0 {
						cands = ext
					} else {
						continue
					}
				}
			}
			if symbol.Language == "kotlin" && strings.HasSuffix(qualifier, "()") && len(cands) > 0 {
				// Call-result receiver: `Executable("ls") + args` narrows
				// plus to Executable's; `processBuilder.command(x).start()`
				// is nobody's result we can type — external, unless an
				// extension function is what the chain reaches.
				rets := kotlinCallResultTypes(idx, qualifier)
				var byType []*core.SymbolRecord
				for t := range rets {
					byType = append(byType, filterByParent(cands, t)...)
					byType = append(byType, kotlinExtensionCandidates(cands, t)...)
				}
				if len(rets) == 0 {
					byType = kotlinExtensionCandidates(cands, "")
				}
				if len(byType) == 0 {
					continue
				}
				cands = byType
			}
			ktLambdaReceiver := false
			if symbol.Language == "kotlin" && qualifier == "" && len(cands) > 0 {
				// Inside a lambda with receiver (`shellRun { command(...) }`
				// where shellRun takes `script: ShellScript.() -> String`,
				// or x.apply { }, x.run { }, with(x) { }), the lambda's
				// receiver is the innermost implicit receiver.
				if !ktScopesDone {
					ktReceiverScopes = kotlinReceiverScopes(idx, &symbol, localTypes)
					ktScopesDone = true
				}
				if t := kotlinReceiverAt(ktReceiverScopes, cs.Line, cs.Col); t != "" {
					if members := kotlinTypeMembers(idx, cands, t, dirOf(symbol.FilePath)); len(members) > 0 {
						cands = members
						ktLambdaReceiver = true
					}
				}
			}
			if symbol.Language == "kotlin" && qualifier == "" && len(cands) > 0 && !ktLambdaReceiver {
				// A bare call resolves against the implicit receivers in
				// scope: the enclosing class and, in an extension
				// function, its receiver type. Outside both — a top-level
				// function, or an extension on an external type (`Any.
				// asArgumentOrNull` calling toString()) — only free
				// functions and constructors are reachable by name.
				recv := kotlinExtensionReceiver(symbol.Signature)
				if symbol.ParentSymbol == "" || recv != "" {
					var reachable []*core.SymbolRecord
					for _, cand := range cands {
						switch {
						case cand.Kind == core.KindFunction || cand.Kind == core.KindConstructor:
							reachable = append(reachable, cand)
						case symbol.ParentSymbol != "" && cand.ParentSymbol == symbol.ParentSymbol:
							reachable = append(reachable, cand)
						case recv != "" && cand.ParentSymbol == recv && kotlinTypeIndexed(idx, recv):
							reachable = append(reachable, cand)
						}
					}
					if len(reachable) == 0 {
						continue
					}
					cands = reachable
				}
			}
			if qualifier == "" && !exprReceiver && len(cands) > 0 && (symbol.Language == "javascript" || symbol.Language == "typescript" || symbol.Language == "tsx") {
				// A bare call in JS/TS never reaches a class member: methods
				// need a receiver. socket.io's `run()` (a local arrow) and
				// express's `send(req, path, opts)` (the send module) were
				// bound to same-named methods (oracle review 2026-10-15).
				var free []*core.SymbolRecord
				for _, cand := range cands {
					if cand.Kind != core.KindMethod && cand.Kind != core.KindField {
						free = append(free, cand)
					}
				}
				if len(free) == 0 {
					continue
				}
				cands = free
			}
			if symbol.Language == "objc" && len(cands) > 0 {
				// Objective-C receivers, at the altitude clang's typed AST
				// reports (the oracle): a message to `super` binds the
				// superclass chain; a message to an ivar, property or
				// local binds its declared class (and that class's
				// ancestors) — an `id`/protocol-typed or undeclared
				// receiver is dynamic dispatch nothing static can name;
				// a bare identifier call is a C function.
				switch {
				case qualifier == "":
					var functions []*core.SymbolRecord
					for _, cand := range cands {
						if cand.Kind == core.KindFunction {
							functions = append(functions, cand)
						}
					}
					if len(functions) == 0 {
						continue
					}
					cands = functions
				case qualifier == "super":
					if byType := objcCandidatesOfClassChain(idx, cands, baseClassesFor(idx, "objc", symbol.ParentSymbol, "")); len(byType) > 0 {
						cands = byType
					} else {
						continue
					}
				case strings.HasSuffix(qualifier, "()"):
					// `[[Type alloc] init]` is written Type(); `[[self alloc]
					// init]` self(); `[[self foo] bar]` foo(), typed by
					// foo's declared return type when it is ours.
					classes := objcCallResultClasses(idx, strings.TrimSuffix(qualifier, "()"), &symbol)
					if byType := objcCandidatesOfClassChain(idx, cands, classes); len(byType) > 0 {
						cands = byType
					} else {
						continue
					}
				case qualifier != "self" && !strings.HasSuffix(qualifier, "()") &&
					(qualifier[0] >= 'a' && qualifier[0] <= 'z' || qualifier[0] == '_'):
					typ, typed := localTypes[qualifier]
					if !typed || !namedSymbolIsClass(idx, typ) {
						continue
					}
					if byType := objcCandidatesOfClassChain(idx, cands, []string{typ}); len(byType) > 0 {
						cands = byType
					} else {
						continue
					}
				}
				if qualifier != "" {
					// `+flushLog` and `-flushLog` share a selector. A message
					// to a class name, or to self/super inside a class
					// method, sends the class method; any other receiver an
					// instance method (CocoaLumberjack, oracle review
					// 2026-10-15).
					wantClass := qualifier[0] >= 'A' && qualifier[0] <= 'Z' && !strings.HasSuffix(qualifier, "()")
					if qualifier == "self" || qualifier == "super" {
						wantClass = hasModifier(&symbol, "class")
					}
					var side []*core.SymbolRecord
					for _, cand := range cands {
						if hasModifier(cand, "class") == wantClass {
							side = append(side, cand)
						}
					}
					if len(side) > 0 {
						cands = side
					}
				}
			}
			if phpTraitCall {
				for _, cand := range cands {
					addEdge(symbol.ID, cand.ID, 0.95, core.EvidenceSourceASTKit, core.ReasonASTNarrowed)
				}
				continue
			}
			if symbol.Language == "csharp" && len(cands) > 1 {
				// Generic split: DeserializeObject<T>(string) and
				// DeserializeObject(string) collide on name + arity + value
				// arg type (both take a string). The call's explicit type
				// args (cs.Generic) are the only signal — a generic call
				// binds a generic overload, a non-generic call a
				// non-generic one. Roslyn's 5-overload JsonConvert fanout
				// was the dominant C# false-positive source.
				cands = filterByGeneric(cands, cs.Generic)
				if len(cands) > 1 {
					// Then argument types, as for Java: 71% of the
					// remaining C# false edges were same-arity overloads
					// (new BsonWriter(stream) → BsonWriter(BinaryWriter)).
					if csArgTypeCache == nil {
						csArgTypeCache = csharpArgTypes(idx, &symbol)
					}
					cands = csNarrowOverloads(idx, cands, cs.Args, csArgTypeCache)
				}
			}
			if creationSite(&symbol, codeBody(), cs) {
				// `new X(...)`: only a constructor can be the target. A
				// same-named method elsewhere (a test named List() for
				// `new List<Animal>()`) is never it.
				var ctorsOnly []*core.SymbolRecord
				for _, cand := range cands {
					if cand.Kind == core.KindConstructor {
						ctorsOnly = append(ctorsOnly, cand)
					}
				}
				cands = ctorsOnly
				if symbol.Language == "java" {
					cands = javaConstructorsNamed(idx, &symbol, javaWritten(qualifier, fullChain, calleeName), cands)
				}
			}
			if symbol.Language == "java" {
				// Overload disambiguation: arity first, then exact
				// argument-type evidence (positive matches only — see
				// narrowOverloadsByArgTypes).
				cands = filterByArgc(cands, cs.Argc)
				if len(cands) > 1 && len(cs.Args) > 0 {
					argTypes := javaTypesFor(cands, cs)
					javaResolveCallReturnTypes(idx, cs.Args, scope, argTypes)
					cands = narrowOverloadsByArgTypes(cands, cs.Args, argTypes)
				}
				// Static typing makes unknowns meaningful: a lowercase
				// receiver with no inferable type is almost always a JDK
				// or library object (map.isEmpty, list.forEach) — its
				// methods aren't in our index, so name collisions are
				// noise. Call-result receivers resolve through the inner
				// call's return type (append().append keeps builder
				// chains); unresolvable ones drop too.
				if qualifier != "" && qualifier != "super" {
					if localTypes == nil {
						localTypes = javaLocalTypes(idx, &symbol)
					}
					_, isSelf := selfVars[qualifier]
					_, typed := localTypes[qualifier]
					if !isSelf && !typed && !typeSymbolExists(idx, qualifier) {
						if strings.HasSuffix(qualifier, "()") {
							if rets := javaCallResultTypes(idx, qualifier, scope, &symbol, cs); len(rets) > 0 {
								var byType []*core.SymbolRecord
								for t := range rets {
									byType = append(byType, filterByParent(cands, t)...)
								}
								if len(byType) == 0 {
									// The result type's file is not in
									// the caller's import scope (it never
									// has to be — see javaMethodsOfTypes).
									byType = javaMethodsOfTypes(idx, rets, calleeName, dirOf(symbol.FilePath))
								}
								cands = byType
							} else {
								cands = nil
							}
						} else if qualifier[0] >= 'a' && qualifier[0] <= 'z' {
							cands = nil
						}
					}
				}
			}
			if symbol.Language == "rust" && qualifier == "" && calleeName == "drop" {
				// Prelude mem::drop: a bare drop(x) never targets an
				// in-repo Drop impl by name.
				continue
			}
			if symbol.Language == "python" && strings.HasSuffix(qualifier, "[]") && len(cands) > 0 {
				// Element receiver (self._converters[name].to_url()): a
				// container annotated dict[str, BaseConverter] dispatches to
				// BaseConverter's method and its overrides. Unannotated keeps
				// the unnarrowed member set.
				if elem := pyContainerElementType(idx, &symbol, strings.TrimSuffix(fullChain, "[]"), localTypes, selfVars); elem != "" {
					owners := pyDispatchOwners(idx, elem, calleeName, dirOf(symbol.FilePath))
					var byType []*core.SymbolRecord
					for _, c := range cands {
						if owners[c.ParentSymbol] {
							byType = append(byType, c)
						}
					}
					cands = byType
					capped = false
				}
			}
			if symbol.Language == "python" && strings.HasSuffix(qualifier, "()") && len(cands) > 0 {
				// Call-result receiver (self.app_context().push()): the
				// called def's return annotation names the class. An
				// unannotated result keeps the unnarrowed set — Python's
				// typing is optional, so silence is not evidence.
				if ret := pyCallResultType(idx, strings.TrimSuffix(qualifier, "()"), &symbol); ret != "" {
					if byType := filterByParent(cands, ret); len(byType) > 0 {
						cands = byType
					} else {
						cands = nil
					}
				}
			}
			if symbol.Language == "go" && strings.HasSuffix(qualifier, "()") && len(cands) > 0 {
				// Call-result receiver. astkit drops the package of a chained
				// receiver (runtime.FuncForPC(pc).Name() arrives as
				// FuncForPC().Name), so a function the index does not hold
				// is another package's: its result is an external type and
				// none of our same-named methods is the target (gin wide bed
				// 2026-09-27: nameOfFunction -> xmlBinding.Name). A local type
				// name is a conversion, T(v).M(), whose type is exact.
				producer := strings.TrimSuffix(qualifier, "()")
				if typeSymbolExists(idx, producer) {
					cands = filterByParent(cands, producer)
				} else if !goProducerSymbolExists(idx, producer) {
					cands = nil
				} else if ret := goProducerReturnType(idx, producer); ret != "" {
					// NewB().Send(): the producer's declared result type
					// picks the method; without it the call bound to A.Send
					// and B.Send alike.
					if byRet := filterByParent(cands, ret); len(byRet) > 0 || typeSymbolExists(idx, ret) {
						cands = byRet
					}
				}
			}
			if symbol.Language == "php" && strings.HasSuffix(qualifier, "()") && len(cands) > 0 {
				// Fluent-chain receiver ($builder->make()->addStmt()): resolve
				// the call result's class and keep only its methods. An
				// unresolvable/ambiguous result (self-returning builder method
				// that exists on many classes) drops — mirrors Java/Rust — so
				// the chain does not fan out to every same-named method.
				if cls := phpChainClassAt(idx, &symbol, localTypes, cs.Line, cs.Col, calleeName); cls != nil {
					// The chain typed hop by hop from its start, each class
					// resolved in the file that names it: the member on cls
					// or its nearest declaring ancestor, else a library one.
					cands = nil
					if m := phpMemberOn(idx, cls, calleeName); m != nil {
						cands = []*core.SymbolRecord{m}
					}
				} else if ret := phpCallResultType(idx, qualifier, scope); ret != "" {
					if byType := filterByParent(cands, ret); len(byType) > 0 {
						cands = byType
					} else {
						cands = nil
					}
				} else {
					cands = nil
				}
			}
			csMemberResolved := false // C# member lookup over the receiver's type decided cands
			if symbol.Language == "csharp" && strings.HasSuffix(qualifier, "()") && len(cands) > 0 {
				// `new Dog().Move()` is extracted as receiver `Dog()`. When that
				// name is an indexed type, construction gives us an exact receiver
				// type; retaining other same-named methods fabricates edges.
				typ := strings.TrimSuffix(qualifier, "()")
				if typeSymbolExists(idx, typ) {
					cands = csMemberTargets(idx, &symbol, cands, typ, cs, true, csArgTypesFor())
					csMemberResolved = true
				} else if rets, exists := csProducerReturnTypes(idx, typ); !exists {
					// Not a type and no method of ours by that name: a
					// library call's result (LINQ Select, a BCL getter).
					// Our extension methods may apply to it; same-named
					// members of our types do not, unless the library method
					// returns its element type (GetValueOrDefault, First),
					// which may be ours (newtonsoft: 67 such guesses, oracle
					// review 2026-10-15).
					if !csElementProducers[typ] {
						var visible []*core.SymbolRecord
						for _, c := range csharpExtensionMethods(cands) {
							if idx.csExtensionVisible(&symbol, c) {
								visible = append(visible, c)
							}
						}
						cands = visible
					}
				} else if len(rets) > 0 {
					// Our producer's declared result type picks the method
					// (channel.Property("x").Remove() -> JProperty's chain).
					var byType []*core.SymbolRecord
					for _, ret := range rets {
						byType = append(byType, csMemberTargets(idx, &symbol, cands, ret, cs, true, csArgTypesFor())...)
					}
					cands = byType
					csMemberResolved = true
				}
			}
			if tsFamilyLang(symbol.Language) && strings.HasSuffix(qualifier, "()") {
				// A constructed receiver (`new L1().rootMethod()`, represented
				// by astkit as `L1().rootMethod`) has an exact nominal type.
				// Its inherited method may live outside the caller's direct
				// import scope, so resolve against the type hierarchy.
				typ := strings.TrimSuffix(qualifier, "()")
				if typeSymbolExists(idx, typ) {
					cands = typeOrInheritedMethodTargets(idx, &symbol, typ, calleeName, cands)
				} else if rets, exists := tsProducerReturnTypes(idx, typ); !exists {
					// No function or method of ours by that name: a library
					// call's result (arr.map(...).filter, JSON.parse(...).x)
					// (oracle review 2026-10-15: socket.io fan-out) — unless
					// the library method returns an element it holds
					// (map.get(k)!.createChild()), which may be ours.
					if !tsElementProducers[typ] {
						cands = nil
					}
				} else if len(rets) > 0 {
					// this.newBroadcastOperator().to(room): the producer's
					// declared return type picks the method.
					var byType []*core.SymbolRecord
					for _, ret := range rets {
						if typeSymbolExists(idx, ret) {
							byType = append(byType, typeOrInheritedMethodTargets(idx, &symbol, ret, calleeName, cands)...)
						}
					}
					if len(byType) > 0 || allTypesIndexed(idx, rets) {
						cands = byType
					}
				}
			}
			if (symbol.Language == "csharp" || symbol.Language == "php" ||
				symbol.Language == "c" || symbol.Language == "cpp") &&
				qualifier != "" && qualifier != "this" && qualifier != "base" &&
				qualifier != "self" && qualifier != "parent" && qualifier != "static" &&
				!strings.HasSuffix(qualifier, "()") && len(cands) > 0 {
				// Static typing, C#/PHP edition of the Java/Rust rule. A
				// qualifier names a type directly (JsonConvert.ToString,
				// Foo::bar) or a typed variable (reader.Read, $repo->save).
				// If it's neither a known indexed type nor an inferable
				// local, the receiver is a library object (sb.Append,
				// $logger->info) whose method isn't ours — a same-name
				// match is noise: drop. A resolvable type narrows by parent.
				held, ok := localTypes[qualifier]
				if symbol.Language == "csharp" && !ok && !strings.HasSuffix(qualifier, "[]") {
					// A property chain (`ExpressionReflectionDelegateFactory
					// .Instance.CreateSet`, `writer.Token.ToString()`) is
					// typed hop by hop through declared member types; a lone
					// field of another class (`_contractResolver` from
					// `Serializer._contractResolver`) by the one type every
					// same-named field declares.
					chain := fullChain
					if !strings.Contains(chain, ".") {
						chain = csReceiverChainAt(&symbol, cs, calleeName)
					}
					if t := csChainType(idx, &symbol, localTypes, chain); t != "" {
						held, ok = t, true
					} else if fullChain == qualifier && !typeSymbolExists(idx, qualifier) {
						if t := csFieldTypeByName(idx, qualifier); t != "" {
							held, ok = t, true
						}
					}
				}
				if symbol.Language == "csharp" && strings.HasSuffix(qualifier, "[]") {
					// `o["x"].Children()`: the receiver is an element of
					// o — typed by o's array element type or indexer
					// declaration, else unknown (drop, like any untyped
					// C# receiver).
					held = csElementChainType(idx, &symbol, localTypes, qualifier)
					ok = held != ""
					if !ok {
						cands = nil
					}
				}
				if ok && symbol.Language == "csharp" {
					// Member lookup over held's hierarchy, overloads chosen
					// across it, extensions when no member applies.
					cands = csMemberTargets(idx, &symbol, cands, held, cs, true, csArgTypesFor())
					csMemberResolved = true
				} else if ok {
					byType := filterByParent(cands, held)
					// Inherited: `BsonReader reader; reader.ReadAsBytes()`
					// runs JsonReader's. Walk the declared type's bases
					// before concluding the method is not ours.
					bases := baseClassesFor(idx, symbol.Language, held, dirOf(symbol.FilePath))
					for level := 0; level < 4 && len(bases) > 0 && len(byType) == 0; level++ {
						var next []string
						for _, b := range bases {
							byType = append(byType, filterByParent(cands, b)...)
							next = append(next, baseClassesFor(idx, symbol.Language, b, dirOf(symbol.FilePath))...)
						}
						bases = next
					}
					if len(byType) > 0 {
						cands = byType
					} else {
						cands = nil
					}
				} else if symbol.Language == "csharp" && typeSymbolExists(idx, qualifier) {
					// A type name: its static members and its bases'
					// (`NamingStrategy.GetType()` with no member of ours on
					// the chain is object.GetType: nil).
					cands = csMemberTargets(idx, &symbol, cands, qualifier, cs, false, csArgTypesFor())
					csMemberResolved = true
				} else if byQual := filterByParent(cands, qualifier); len(byQual) > 0 {
					cands = byQual
				} else if symbol.Language == "csharp" && (csIsPrimitive(qualifier) || qualifier == "string" || qualifier == "object") {
					// A runtime type as receiver (`"{0}".FormatWith(..)`,
					// `string.Join(..)`): only an in-repo extension method
					// on that type can be the target.
					cands = csharpExtensionTargets(cands, csNormalizeType(qualifier))
				} else if !typeSymbolExists(idx, qualifier) {
					cands = nil
				} else {
					// The qualifier IS an indexed type, but declares no
					// member of this name: an inherited one may — walk
					// the bases — else the member is the runtime's
					// (`NamingStrategy.GetType()` is object.GetType, not
					// the repo's ReflectionObject.GetType).
					var byBase []*core.SymbolRecord
					bases := baseClassesFor(idx, symbol.Language, qualifier, dirOf(symbol.FilePath))
					for level := 0; level < 4 && len(bases) > 0 && len(byBase) == 0; level++ {
						var next []string
						for _, b := range bases {
							byBase = append(byBase, filterByParent(cands, b)...)
							next = append(next, baseClassesFor(idx, symbol.Language, b, dirOf(symbol.FilePath))...)
						}
						bases = next
					}
					cands = byBase
				}
			}
			if symbol.Language == "csharp" && qualifier != "" && len(cands) > 0 {
				// `x.Single()` reaches an extension method only when its
				// namespace is in scope, whatever x's type; a static call
				// names the class (`Enumerable.Single(x)`) and is exempt.
				var kept []*core.SymbolRecord
				for _, c := range cands {
					if c.ParentSymbol != qualifier && csIsExtensionMethod(c) && !idx.csExtensionVisible(&symbol, c) {
						continue
					}
					kept = append(kept, c)
				}
				cands = kept
			}
			if symbol.Language == "rust" && qualifier != "" && len(cands) > 1 {
				cands = rustPinByPath(idx, &symbol, codeBody(), cs, qualifier, cands)
			}
			if symbol.Language == "rust" && qualifier == "" && len(cands) > 0 && !anyInFile(cands, symbol.FilePath) && rustImportedExternal(idx, &symbol, calleeName) {
				// `use regex_syntax::escape;` then `escape(pattern)`: the
				// function is the external crate's, not any same-named
				// function of ours.
				cands = nil
			}
			if symbol.Language == "rust" && qualifier != "" && len(cands) > 0 {
				// Static typing, Rust edition of the Java rule. An
				// uppercase qualifier is a type path (PathBuf::from,
				// Regex::new): if no candidate belongs to that type and
				// no local resolves it, the callee lives outside the
				// repo — drop. A lowercase qualifier with no local type
				// is a module path or an uninferable variable: keep
				// only candidates declared in a matching module file
				// (parse::parse_low_raw → flags/parse.rs), else drop.
				_, isSelf := selfVars[qualifier]
				_, typed := localTypes[qualifier]
				if strings.HasSuffix(qualifier, "()") || strings.HasSuffix(qualifier, "()?") {
					// Call-result receiver: builder chains live here
					// (.line_number(true).build() narrows build by
					// line_number's return type). Unknown results are
					// external (.unwrap().x, .iter().y) — drop. After `?`
					// the Result/Option is unwrapped
					// (walk_builder()?.build_parallel()).
					if rets := rustCallResultTypes(idx, qualifier, &symbol, scope); len(rets) > 0 {
						var byType []*core.SymbolRecord
						for _, cand := range cands {
							if (cand.Kind == core.KindMethod || cand.Kind == core.KindConstructor) && rets[cand.ParentSymbol] {
								byType = append(byType, cand)
							}
						}
						cands = byType
					} else {
						cands = nil
					}
				} else if isSelf && symbol.ParentSymbol != "" && len(filterByParent(cands, symbol.ParentSymbol)) == 0 {
					// Default trait methods: self.is_match() inside
					// impl Matcher for X, where X declares no
					// is_match, executes the trait's declaration.
					if trait := rustImplTrait(&symbol); trait != "" {
						traits := []string{trait}
						for level := 0; level < 4 && len(traits) > 0; level++ {
							var next []string
							for _, candidateTrait := range traits {
								if byTrait := filterByParent(cands, candidateTrait); len(byTrait) > 0 {
									cands = byTrait
									traits = nil
									next = nil
									break
								}
								next = append(next, baseClassesFor(idx, "rust", candidateTrait, dirOf(symbol.FilePath))...)
							}
							traits = next
						}
					}
				} else if !isSelf && !typed && len(filterByParent(cands, qualifier)) == 0 {
					if qualifier[0] >= 'A' && qualifier[0] <= 'Z' {
						cands = nil
					} else {
						// Module-named files win; a single same-file
						// candidate stays for inline modules (mod
						// convert { fn str... } inside defs.rs), but a
						// same-named set in one file is receiver
						// ambiguity, not module scoping — drop it.
						var inModule, sameFile []*core.SymbolRecord
						for _, cand := range cands {
							base := baseNameNoExt(cand.FilePath)
							if base == qualifier || (base == "mod" && baseOf(dirOf(cand.FilePath)) == qualifier) {
								inModule = append(inModule, cand)
							} else if cand.FilePath == symbol.FilePath {
								sameFile = append(sameFile, cand)
							}
						}
						cands = inModule
						if len(cands) == 0 && len(sameFile) == 1 {
							cands = sameFile
						}
					}
				}
			}
			// super().method() / super.method() resolves on the caller's
			// base classes; bare super() invokes the base constructor.
			if qualifier == "super()" || qualifier == "super" || (symbol.Language == "csharp" && qualifier == "base") ||
				(symbol.Language == "php" && qualifier == "parent") {
				if traceCalls {
					fmt.Fprintf(os.Stderr, "grove-trace %s: super bases=%v matched=%d\n", symbol.QualifiedName, baseClassesInFileFor(idx, symbol.Language, symbol.ParentSymbol, symbol.FilePath), len(narrowBySuper(idx, &symbol, cands)))
				}
				viaSuper := narrowBySuper(idx, &symbol, cands)
				// `base.WriteValue(x)` binds ONE overload on the base type,
				// exactly as a typed-receiver call does: apply the same
				// arity + argument-type narrowing here. Without it every
				// base-call fanned out to all ~35 JsonWriter.WriteValue
				// overloads (635 false edges on Newtonsoft.Json).
				switch symbol.Language {
				case "java":
					viaSuper = narrowJavaCall(viaSuper, cs, scope)
				case "csharp":
					viaSuper = narrowDispatch(viaSuper, cs)
				}
				for _, cand := range viaSuper {
					addEdge(symbol.ID, cand.ID, 0.85, core.EvidenceSourceHeuristic, core.ReasonInheritance)
				}
				continue
			}
			if symbol.Language == "rust" && qualifier == "" && len(cands) > 0 {
				// A bare `stats(&low)` names a free function: Rust has no
				// implicit self, so a method needs `self.stats()` and an
				// associated function `Self::stats()`. Inside `impl HiArgs`
				// the same-module preference used to pick the method
				// `HiArgs::stats` over the free `fn stats` it shadows.
				var functions []*core.SymbolRecord
				for _, cand := range cands {
					if cand.Kind == core.KindFunction || cand.Kind == core.KindMethod && cand.ParentSymbol == "" {
						functions = append(functions, cand)
					}
				}
				if len(functions) > 0 {
					cands = functions
				}
				cands = rustPinBareImport(idx, &symbol, calleeName, cands)
				if symbol.ParentSymbol != "" {
					if sameModule := filterByParent(cands, symbol.ParentSymbol); len(sameModule) > 0 {
						cands = sameModule
					}
				}
			}
			if calleeName == "super()" && symbol.ParentSymbol != "" {
				bases := constructorBaseClasses(idx, symbol.Language, symbol.ParentSymbol, dirOf(symbol.FilePath))
				var class *core.SymbolRecord
				if symbol.Language == "java" {
					if class = javaClassAround(idx, &symbol); class != nil {
						bases = javaParentNames(class)
					}
				}
				for _, base := range bases {
					var targets []*core.SymbolRecord
					if class != nil {
						targets = javaConstructorTargets(idx, class, base, scope)
					} else {
						targets = constructorTargets(idx, base, scope)
					}
					switch symbol.Language {
					case "java":
						targets = narrowJavaCall(targets, cs, scope)
					case "csharp":
						targets = narrowDispatch(targets, cs)
					case "kotlin":
						targets = filterByArgc(targets, cs.Argc)
					}
					if len(targets) == 0 {
						// Inheritance crosses imports — but prefer the twin
						// in the caller's own package over same-named
						// classes elsewhere in a monorepo.
						for _, cand := range idx.byName["constructor"] {
							if cand.ParentSymbol == base && cand.Kind == core.KindConstructor && class == nil &&
								samePackageRoot(cand.FilePath, symbol.FilePath) {
								targets = append(targets, cand)
							}
						}
					}
					for _, ctor := range targets {
						addEdge(symbol.ID, ctor.ID, 0.85, core.EvidenceSourceHeuristic, core.ReasonConstructor)
					}
				}
				continue
			}
			if calleeName == "this()" && symbol.ParentSymbol != "" &&
				(symbol.Language == "java" || symbol.Language == "csharp" || symbol.Language == "kotlin") {
				targets := constructorTargets(idx, symbol.ParentSymbol, scope)
				// this(...) picks one sibling constructor by arity AND
				// argument types, like any other overloaded call.
				switch symbol.Language {
				case "java":
					targets = narrowJavaCall(targets, cs, scope)
				case "csharp":
					targets = narrowDispatch(targets, cs)
				case "kotlin":
					targets = filterByArgc(targets, cs.Argc)
				}
				for _, ctor := range targets {
					if ctor.ID != symbol.ID {
						addEdge(symbol.ID, ctor.ID, 0.95, core.EvidenceSourceASTKit, core.ReasonConstructor)
					}
				}
				continue
			}
			narrowed := narrowByReceiver(cands, &symbol, qualifier, selfVars)
			// resolvedByType records that the receiver's type was known and
			// used to pin (or precisely drop) the targets — in which case the
			// blanket dispatch rescue below must NOT also fire, or it floods a
			// precisely-resolved interface call (x.Get on a SecretsKVStore)
			// with every same-named method across the repo.
			resolvedByType := false
			_, isSelf := selfVars[qualifier]
			// Bare unqualified call in Java/C#/C++ is implicit this.method():
			// member lookup binds it to the caller's own class first, so it
			// must not fan out to every same-named method across unrelated
			// classes. Narrow to own-class candidates when the own class
			// declares the method; otherwise fall through to the inherited
			// lookup below (ancestor) or, if neither, leave it (free function).
			implicitSelf := qualifier == "" && symbol.ParentSymbol != "" &&
				(symbol.Kind == core.KindMethod || symbol.Kind == core.KindConstructor) &&
				implicitSelfLanguage(symbol.Language)
			javaBareUnresolved := false
			if implicitSelf {
				if own := filterByParent(cands, symbol.ParentSymbol); len(own) > 0 {
					narrowed = own
				}
			}
			if (isSelf || implicitSelf) && classLanguage(symbol.Language) {
				if len(filterByParent(narrowed, symbol.ParentSymbol)) == 0 {
					// Not a method on the caller's own class: inheritance
					// reaches files import scope never sees.
					inherited := inheritedTargets(idx, &symbol, calleeName, false)
					switch symbol.Language {
					case "java":
						inherited = narrowJavaCall(inherited, cs, scope)
					case "csharp":
						// SetToken(JsonToken.None) inherited from JsonReader
						// binds the one-parameter overload, not all three.
						inherited = narrowDispatch(inherited, cs)
					}
					if len(inherited) > 0 {
						// A monorepo declares `Transport` in both the client
						// and the server package; the caller's base class is
						// the one its import scope reaches. Prefer in-scope
						// ancestors, fall back to all when none is.
						var inScope []*core.SymbolRecord
						for _, cand := range inherited {
							if _, ok := scope[cand.FilePath]; ok {
								inScope = append(inScope, cand)
							}
						}
						if len(inScope) > 0 {
							inherited = inScope
						}
						for _, cand := range inherited {
							addEdge(symbol.ID, cand.ID, 0.85, core.EvidenceSourceHeuristic, core.ReasonInheritance)
						}
						continue
					}
					if symbol.Language == "java" && implicitSelf {
						// A non-static inner class can call methods on its enclosing
						// class (and its bases) without a receiver. Resolve that
						// lexical owner before name-matched imports or interfaces.
						outer := javaEnclosingBareTargets(idx, &symbol, calleeName, cs)
						for _, cand := range narrowJavaCall(outer, cs, scope) {
							addEdge(symbol.ID, cand.ID, 0.95, core.EvidenceSourceASTKit, core.ReasonASTNarrowed)
						}
						if len(outer) > 0 {
							continue
						}
					}
					if symbol.Language == "java" && implicitSelf && calleeName != "" && calleeName[0] >= 'a' && calleeName[0] <= 'z' &&
						javaExtendsUnresolvedExternally(idx, symbol.ParentSymbol, symbol.FilePath) {
						// Lowercase-initial only: Java convention reserves
						// capitalized bare names for a constructor call
						// (`new IORandomAccessFile(...)`), which the
						// class-instantiation fallback further down already
						// resolves correctly by matching the class name —
						// this gate is for a same-named METHOD nobody here
						// declares or inherits. implicitSelf only (qualifier
						// ""): a qualified `Outer.this.append(...)` collapses
						// to qualifier "this" at the call site, isSelf true
						// but implicitSelf false, and resolves through a
						// different, already-correct path below. Fires only
						// when the caller's own class extends a base Grove
						// cannot resolve in-repo (IORandomAccessFile extends
						// java.io.RandomAccessFile): that is when a bare
						// name is actually inherited from outside, not a
						// same-package sibling's unrelated same-named method
						// (StrSubstitutor's chained `new StrBuilder(x)
						// .append(y)`, which the import-scoped fallback
						// below already resolves correctly and must keep
						// doing for classes with no unresolved superclass).
						javaBareUnresolved = true
					}
				} else {
					// Template method: self.to_json() inside the base class
					// runs whichever subclass override the instance carries
					// (flask's JSONTag.tag → TagDict.to_json and friends).
					// The own-class edge stays; the overrides join as
					// dispatch so change-impact on the base call sees them.
					for _, m := range subclassOverrides(idx, symbol.Language, symbol.ParentSymbol, calleeName, dirOf(symbol.FilePath)) {
						if symbol.Language == "python" && pyOverridesWithoutSuper(idx, m.ParentSymbol, symbol.Name) {
							// PassDict overrides tag itself (tag = to_json):
							// JSONTag.tag never runs on a PassDict, so its
							// self.to_json() does not reach PassDict.to_json.
							continue
						}
						if m.ID != symbol.ID {
							addEdge(symbol.ID, m.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonDispatch)
						}
					}
				}
			}
			if javaBareUnresolved {
				// A bare call resolved to neither the caller's own class nor
				// a resolvable ancestor (inherited/outer already tried and
				// found nothing): javac binds it to a base class Grove
				// cannot see (a JDK type, e.g. IORandomAccessFile extends
				// java.io.RandomAccessFile) or nothing at all — never to a
				// same-named method on an unrelated class. Neither the
				// name-only overload fallback below nor the capped-dispatch
				// and constructor-guess rescues further down may run on a
				// bare name alone: "write" fanned into every IOUtils/
				// FileUtils/FilesUncheck overload, and "Builder" (a nested
				// class name shared by dozens of unrelated
				// types) into every same-named constructor.
				continue
			}
			if len(narrowed) == len(cands) {
				// Receiver narrowing didn't fire; try the inferred type of
				// the receiver variable, then import qualification.
				if symbol.Language == "csharp" && qualifier != "" && !strings.HasSuffix(qualifier, "()") {
					if _, typed := localTypes[qualifier]; !typed {
						// Serializer._contractResolver.ResolveContract arrives as
						// _contractResolver.ResolveContract: a field of another
						// class. When every field of that name in the repository
						// declares one type, the receiver has it.
						if t := csFieldTypeByName(idx, qualifier); t != "" {
							localTypes[qualifier] = t
						}
					}
				}
				kept, dispatch, decided := narrowByLocalType(idx, sat, &symbol, localTypes, qualifier, calleeName, cands, scope)
				if !decided && symbol.Language == "python" && strings.Contains(fullChain, ".") {
					// `sub_ctx.command.invoke(...)`: type each hop through the
					// class attributes (sub_ctx: Context, Context.command:
					// Command), then narrow as for a typed receiver.
					if t := pyChainType(idx, &symbol, localTypes, selfVars, fullChain); t != "" {
						kept, dispatch, decided = narrowByLocalType(idx, sat, &symbol, map[string]string{qualifier: t}, qualifier, calleeName, cands, scope)
					}
				}
				if !decided && (tsFamilyLang(symbol.Language) || symbol.Language == "java" || symbol.Language == "csharp") && strings.Contains(fullChain, ".") {
					// Multi-hop receiver (`this.connection.driver.escape`):
					// walk the field-type chain and dispatch to the resolved
					// type's implementors. The single-segment lookup above
					// cannot see `driver` because it is a field of the chain's
					// intermediate type, not of the enclosing class.
					kept, dispatch, decided = narrowByChainType(idx, sat, localTypes, &symbol, fullChain, calleeName, cands)
				}
				if csMemberResolved {
					// csMemberTargets already chose the members (across the
					// hierarchy, extensions included); the type pass adds
					// only the overriding implementations as dispatch.
					decided = true
					kept = cands
				}
				if decided {
					// The receiver type was known: this call site is resolved
					// (to kept, to dispatch implementors, or to nothing). Mark
					// it so the blanket dispatch rescue below stays out.
					resolvedByType = true
					narrowed = kept
					for _, m := range narrowDispatch(dispatch, cs) {
						if m.ID != symbol.ID {
							addEdge(symbol.ID, m.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonDispatch)
						}
					}
				} else {
					narrowed = narrowByImport(idx, &symbol, qualifier, cands)
				}
			}
			if symbol.Language == "csharp" && capped && len(narrowed) > 4 {
				// A broad same-name set is not resolved merely because arity
				// brought it just below the global cap. Keep precision-first
				// behavior until type evidence pins the overload set down.
				narrowed = nil
			}
			if symbol.Language == "csharp" && len(narrowed) > 0 {
				// Whatever chose them, a member the argument count cannot
				// bind is not the target: new JsonPosition() is the
				// struct's implicit constructor, not JsonPosition(type).
				argc := cs.Argc
				if argc < len(cs.Args) {
					argc = len(cs.Args)
				}
				var fit []*core.SymbolRecord
				for _, c := range narrowed {
					if csArityFits(c, argc, false) || csIsExtensionMethod(c) && csArityFits(c, argc, true) {
						fit = append(fit, c)
					}
				}
				narrowed = fit
			}
			if symbol.Language == "java" && len(narrowed) > 4 && sameOverloadSet(narrowed) {
				// javac binds exactly one of these; when neither arity nor
				// argument types could tell StrBuilder's fourteen one-arg
				// `append` overloads apart (`append(System.lineSeparator())`
				// — a JDK return type), emitting all of them is 13 false
				// edges per call site. Precision-first, as for C#.
				narrowed = nil
			}
			if len(narrowed) > maxCalleeFanout && !headerStatic {
				// Still unresolvably broad after every narrowing pass:
				// drop (the dispatch rescue below may still apply).
				narrowed = nil
				capped = true
			} else if len(narrowed) > 0 {
				capped = false
			}
			if traceCalls && len(narrowed) > 0 {
				ids := make([]string, 0, len(narrowed))
				for _, c := range narrowed {
					ids = append(ids, c.ID)
				}
				fmt.Fprintf(os.Stderr, "grove-trace %s: callee=%q narrowed=%v\n", symbol.QualifiedName, cs.Callee, ids)
			}
			for _, cand := range narrowed {
				if symbol.Language == "python" && qualifier != "" && !isSelf && !resolvedByType {
					// AST syntax does not prove an untyped receiver's target.
					addEdge(symbol.ID, cand.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonDispatch)
				} else {
					addEdge(symbol.ID, cand.ID, 0.95, core.EvidenceSourceASTKit, core.ReasonASTNarrowed)
				}
			}
			if symbol.Language == "c" || symbol.Language == "cpp" {
				// A function passed as an argument (`qsort(keys, n, sz,
				// compare_keys)`, `json_dump_callback(json, dump_to_file,
				// ...)`) is reached through that pointer: the same
				// "may affect" altitude as a call, and what the C oracle
				// records. Only an identifier that names exactly one
				// in-scope function and no local/parameter qualifies.
				for _, arg := range cs.Args {
					if arg == "" || arg[0] == '#' || arg[0] == '%' || strings.HasPrefix(arg, "call:") || arg == calleeName {
						continue
					}
					if _, local := localTypes[arg]; local {
						continue
					}
					if cParamNames(&symbol)[arg] {
						continue // a parameter shadows any function of that name
					}
					refs, over := resolveCallees(idx, &symbol, arg, scope, true, true)
					if over || len(refs) == 0 || len(refs) > 2 {
						continue
					}
					for _, ref := range refs {
						if hasModifier(ref, "static") && ref.FilePath != symbol.FilePath {
							continue // another translation unit's static function
						}
						if ref.Kind == core.KindFunction && ref.ID != symbol.ID {
							addEdge(symbol.ID, ref.ID, 0.7, core.EvidenceSourceASTKit, core.ReasonFunctionRef)
						}
					}
				}
			}
			// Class instantiation: "Flask(...)" executes Flask.__init__.
			// Route class-named calls to the class's constructor method;
			// "cls(...)" constructs the caller's own class, and a variable
			// holding a class (null_session_class = NullSession) constructs
			// the held class.
			// Rust has no constructors: `JSON(x)` / `Printer::JSON(x)` builds
			// a tuple struct or enum variant and runs no `new` (ripgrep: 12
			// such literals bound to unrelated `new` functions).
			if len(narrowed) == 0 && !capped && symbol.Language != "rust" {
				ctorName := calleeName
				if held, ok := localTypes[calleeName]; ok && strings.HasPrefix(held, "class:") {
					ctorName = strings.TrimPrefix(held, "class:")
				} else if calleeName == "cls" && symbol.ParentSymbol != "" {
					ctorName = symbol.ParentSymbol
				}
				var ctors []*core.SymbolRecord
				if symbol.Language == "java" {
					ctors = javaConstructorTargets(idx, &symbol, javaWritten(qualifier, fullChain, ctorName), scope)
				} else {
					ctors = constructorTargets(idx, ctorName, scope)
				}
				if symbol.Language == "java" {
					ctors = filterByArgc(ctors, cs.Argc)
					if len(ctors) > 1 && len(cs.Args) > 0 {
						ctors = narrowOverloadsByArgTypes(ctors, cs.Args, javaTypesFor(ctors, cs))
					}
				}
				if symbol.Language == "php" {
					ctors = phpNarrowNewByNamespace(idx, &symbol, cs, ctorName, ctors)
				}
				if symbol.Language == "csharp" {
					// astkit's C# argument count is exact, zero included:
					// new JsonPosition() binds no JsonPosition(type).
					var fit []*core.SymbolRecord
					for _, c := range ctors {
						if csArityApplicable(c, cs.Argc) {
							fit = append(fit, c)
						}
					}
					ctors = fit
					if len(ctors) > 1 {
						if csArgTypeCache == nil {
							csArgTypeCache = csharpArgTypes(idx, &symbol)
						}
						ctors = csNarrowOverloads(idx, ctors, cs.Args, csArgTypeCache)
					}
				}
				if len(ctors) == 0 && symbol.Language == "python" {
					// A class with no __init__ anywhere in its hierarchy
					// (NamedTuple, dataclass, plain class) is still
					// constructed here: the call reaches the class itself.
					// It had no edge at all, so urllib3's ProxyConfig(...)
					// calls were missing from its change set (2026-10-14).
					ctors = instantiatedClasses(idx, &symbol, ctorName, scope)
				}
				for _, ctor := range ctors {
					if ctor.ID != symbol.ID {
						addEdge(symbol.ID, ctor.ID, 0.85, core.EvidenceSourceHeuristic, core.ReasonConstructor)
					}
				}
			}
			// Fan-out the cap dropped is legitimate dynamic dispatch when an
			// in-scope interface declares the method: emit edges to its
			// implementations at reduced confidence.
			if capped && !resolvedByType && sat != nil {
				for _, m := range narrowDispatch(sat.dispatchTargets(calleeName, scope), cs) {
					if m.ID != symbol.ID {
						addEdge(symbol.ID, m.ID, 0.7, core.EvidenceSourceHeuristic, core.ReasonDispatch)
					}
				}
			}
		}
		return withLines() // CallSites authoritative; skip regex fallback for this symbol
	}

	// ── Fallback: one identifier-extraction pass over the stripped body ──
	// Only for languages without AST call-site extraction: where the
	// extractor ran, an empty CallSites list is authoritative — a method
	// with zero calls would otherwise regex-match its own signature
	// ("append(final int value)" edging every sibling overload).
	if astCallSiteLanguages[symbol.Language] && !hasAnnotation(&symbol, "syntax-recovery") {
		return edges
	}
	if symbol.RawText == "" {
		return edges
	}
	stripped := maskCode(symbol.Language, symbol.RawText)
	if hasAnnotation(&symbol, "syntax-recovery") {
		stripped = stripRecoveredNestedDeclarations(symbol.Language, stripped)
	}
	seenCallee := make(map[string]bool)
	for _, m := range callIdentRe.FindAllStringSubmatch(stripped, -1) {
		calleeName := m[1]
		if seenCallee[calleeName] {
			continue
		}
		if calleeName == "constructor" || calleeName == "super" {
			continue
		}
		seenCallee[calleeName] = true
		cands, fbCapped := resolveCallees(idx, &symbol, calleeName, scope, true, true)
		if fbCapped {
			// The fallback has no narrowing evidence; over-cap stays dropped.
			continue
		}
		for _, cand := range cands {
			confidence := 0.6
			if cand.FilePath == symbol.FilePath {
				confidence = 0.85
			}
			addEdge(symbol.ID, cand.ID, confidence, core.EvidenceSourceRegex, core.ReasonRegexFallbck)
		}
	}
	return edges
}

var csharpRecoveredNestedMethodRe = regexp.MustCompile(`^\s*(?:(?:public|private|protected|internal|static|abstract|virtual|override|sealed|async)\s+)*(?:[A-Za-z_][\w<>,.?\[\]]*\s+)+[A-Za-z_]\w*\s*\([^)]*\)\s*(?:\{|=>)`)

func stripRecoveredNestedDeclarations(language, body string) string {
	lines := strings.Split(body, "\n")
	for idx := 1; idx < len(lines); idx++ {
		trimmed := strings.TrimSpace(lines[idx])
		declaration := language == "go" && strings.HasPrefix(trimmed, "func ")
		if language == "csharp" && csharpRecoveredNestedMethodRe.MatchString(lines[idx]) {
			declaration = true
		}
		if declaration {
			lines[idx] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func pythonLexicalChild(idx *edgeIndex, caller *core.SymbolRecord, name string) []*core.SymbolRecord {
	want := caller.QualifiedName + "." + name
	var out []*core.SymbolRecord
	for _, candidate := range idx.byName[strings.ToLower(name)] {
		if candidate.FilePath == caller.FilePath && candidate.Language == "python" &&
			candidate.Kind == core.KindFunction && candidate.QualifiedName == want {
			out = append(out, candidate)
		}
	}
	return out
}

// astCallSiteLanguages lists the languages whose astkit extractors emit
// CallSites; for them the AST path is authoritative and the regex fallback
// never runs.
var astCallSiteLanguages = map[string]bool{
	"go": true, "python": true, "javascript": true, "typescript": true,
	"tsx": true, "java": true, "rust": true, "csharp": true, "php": true,
	"c": true, "cpp": true, "swift": true, "kotlin": true, "objc": true,
}

// classLanguage reports whether the language has class inheritance our
// base-class parsers understand.
func classLanguage(lang string) bool {
	return lang == "python" || lang == "typescript" || lang == "javascript" || lang == "java" || lang == "csharp" || lang == "php" || lang == "cpp" || lang == "rust" || lang == "swift" || lang == "kotlin" || lang == "objc"
}

// implicitSelfLanguage reports whether a bare, unqualified call inside a method
// is an implicit this.method() — member lookup binds it to the caller's own
// class (or an ancestor) before any other scope. True for Java, C#, and C++.
// Excludes PHP/Python/JS/TS, where a bare call() is a free function or local,
// not self.method(), so narrowing it to the caller's class would be wrong.
func implicitSelfLanguage(lang string) bool {
	return lang == "java" || lang == "csharp" || lang == "cpp" || lang == "swift" || lang == "kotlin"
}

// callerSelfQualifiers returns the receiver spellings that mean "a method on
// my own type" inside this symbol's body: self/this plus, for Go, the
// receiver variable parsed from the method signature ("func (r JSON) ...").
func callerSelfQualifiers(symbol *core.SymbolRecord) map[string]struct{} {
	out := map[string]struct{}{"self": {}, "this": {}, "cls": {}}
	if symbol.Language == "php" {
		out["static"] = struct{}{}
	}
	if symbol.Language == "go" && symbol.Kind == core.KindMethod {
		if v := goReceiverVar(symbol.Signature); v != "" {
			out[v] = struct{}{}
		}
	}
	if symbol.Language == "python" && symbol.Kind == core.KindFunction {
		// A function (not a method) whose own parameter is annotated
		// `self: Scaffold` (flask's setupmethod wrapper) has a typed
		// variable named self, not a receiver of some class of its own.
		for name, ann := range pyFlowParamAnnotations(symbol) {
			if (name == "self" || name == "cls") && ann != "" {
				delete(out, name)
			}
		}
	}
	return out
}

// goReceiverVar extracts the receiver variable name from a Go method
// signature like "func (r JSON) Render(w http.ResponseWriter) error".
func goReceiverVar(signature string) string {
	rest, ok := strings.CutPrefix(signature, "func (")
	if !ok {
		return ""
	}
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return ""
	}
	recv := strings.TrimSpace(rest[:end])
	// "r JSON" / "r *JSON" → "r"; bare "*JSON" / "JSON" has no variable.
	if i := strings.IndexByte(recv, ' '); i > 0 {
		return recv[:i]
	}
	return ""
}

// narrowByReceiver tightens name-resolved callee candidates using the call
// site's receiver qualifier. Two cases resolve without a type checker:
//
//   - the qualifier is the caller's own receiver (r./self./this.) → keep only
//     methods on the caller's parent type
//   - the qualifier names a type directly (JSON.WriteContentType) → keep only
//     methods on that type
//
// When the qualifier matches neither pattern (an arbitrary local variable, an
// external type, a package alias), candidates pass through unchanged: this
// narrows known-wrong fanout, it never invents matches.
func narrowByReceiver(cands []*core.SymbolRecord, caller *core.SymbolRecord, qualifier string, selfVars map[string]struct{}) []*core.SymbolRecord {
	if qualifier == "" || len(cands) < 2 {
		return cands
	}
	if _, isSelf := selfVars[qualifier]; isSelf && caller.ParentSymbol != "" {
		if same := filterByParent(cands, caller.ParentSymbol); len(same) > 0 {
			return same
		}
		return cands
	}
	if byType := filterByParent(cands, qualifier); len(byType) > 0 {
		return preferSameFileParent(byType, caller.FilePath)
	}
	return cands
}

func filterByParent(cands []*core.SymbolRecord, parent string) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cand := range cands {
		// Constructors count: Rust's Type::new is a constructor-kind
		// method and must narrow by its parent like any other.
		if graphCallableSymbol(cand) && cand.ParentSymbol == parent {
			out = append(out, cand)
		}
	}
	return out
}

// resolvePropertyTargets finds in-scope property-annotated methods matching
// an attribute access name. Same-file candidates win; cross-file fan-out is
// capped like calls resolution.
func resolvePropertyTargets(idx *edgeIndex, symbol *core.SymbolRecord, name string, scope map[string]struct{}, write bool) []*core.SymbolRecord {
	var sameFile, crossFile []*core.SymbolRecord
	for _, cand := range idx.byName[strings.ToLower(name)] {
		if cand.ID == symbol.ID || cand.Language != symbol.Language || cand.Name != name || cand.Kind != core.KindMethod {
			continue
		}
		if !propertyAnnotationMatches(cand, write) {
			continue
		}
		if scope != nil {
			if _, ok := scope[cand.FilePath]; !ok {
				continue
			}
		}
		if cand.FilePath == symbol.FilePath {
			sameFile = append(sameFile, cand)
		} else {
			crossFile = append(crossFile, cand)
		}
	}
	if len(sameFile) > 0 {
		return sameFile
	}
	if len(crossFile) > maxCalleeFanout {
		return nil
	}
	return crossFile
}

func propertyAnnotationMatches(s *core.SymbolRecord, write bool) bool {
	for _, ann := range s.Annotations {
		if write {
			if strings.HasSuffix(ann, ".setter") {
				return true
			}
			continue
		}
		if ann == "property" || ann == "cached_property" || strings.HasSuffix(ann, ".getter") {
			return true
		}
	}
	return false
}

func hasPropertyAnnotation(s *core.SymbolRecord) bool {
	for _, ann := range s.Annotations {
		if ann == "property" || ann == "cached_property" ||
			strings.HasSuffix(ann, ".setter") || strings.HasSuffix(ann, ".getter") || strings.HasSuffix(ann, ".deleter") {
			return true
		}
	}
	return false
}

// filterByArgc keeps candidates whose declared parameter count is
// compatible with the call site's argument count: exact match, or varargs
// ("...") accepting argc >= fixed params. Candidates whose parameter list
// can't be parsed pass through.
func filterByArgc(cands []*core.SymbolRecord, argc int) []*core.SymbolRecord {
	if len(cands) < 2 {
		return cands
	}
	var out []*core.SymbolRecord
	for _, cand := range cands {
		n, required, variadic, ok := declParamRange(cand)
		if !ok || n == argc || (variadic && argc >= n-1) || (required <= argc && argc <= n) {
			out = append(out, cand)
		}
	}
	if len(out) == 0 {
		return cands
	}
	return out
}

// javaKnownArityCandidates rejects a definitely wrong Java overload even
// when it is the only candidate. The general filterByArgc keeps a singleton
// (or an all-mismatch set) to avoid losing calls whose argument count was not
// extracted; that fallback fabricated an edge from a three-argument call to
// JsonDeserializer.deserialize(JsonParser, DeserializationContext).
func javaKnownArityCandidates(cands []*core.SymbolRecord, cs core.CallSite) []*core.SymbolRecord {
	argc := cs.Argc
	if argc == 0 {
		argc = len(cs.Args)
	}
	if argc == 0 {
		return filterByArgc(cands, 0) // zero arguments or unknown: preserve existing behavior
	}
	var out []*core.SymbolRecord
	for _, cand := range cands {
		n, variadic, ok := declParamCount(cand)
		if !ok || n == argc || (variadic && argc >= n-1) {
			out = append(out, cand)
		}
	}
	return out
}

// javaEnclosingBareTargets resolves a bare call in a non-static nested class
// against the nearest enclosing class, then that class's ancestors. Java's
// lexical outer binding precedes unrelated same-named imported methods.
func javaEnclosingBareTargets(idx *edgeIndex, caller *core.SymbolRecord, name string, cs core.CallSite) []*core.SymbolRecord {
	owner := strings.TrimSuffix(caller.QualifiedName, "."+caller.Name)
	if owner == caller.QualifiedName {
		return nil
	}
	for {
		dot := strings.LastIndexByte(owner, '.')
		if dot < 0 {
			return nil
		}
		inner := javaTypeInFile(idx, caller.FilePath, owner)
		if inner == nil || hasModifier(inner, "static") {
			return nil
		}
		outerName := owner[:dot]
		outer := javaTypeInFile(idx, caller.FilePath, outerName)
		if outer == nil {
			return nil
		}
		var direct []*core.SymbolRecord
		for _, cand := range idx.byName[strings.ToLower(name)] {
			if cand.Language == "java" && cand.Kind == core.KindMethod &&
				cand.FilePath == outer.FilePath && cand.QualifiedName == outer.QualifiedName+"."+name {
				direct = append(direct, cand)
			}
		}
		if direct = javaKnownArityCandidates(direct, cs); len(direct) > 0 {
			return direct
		}
		outerReceiver := *caller
		outerReceiver.ParentSymbol = outer.Name
		outerReceiver.FilePath = outer.FilePath
		if inherited := javaKnownArityCandidates(inheritedTargets(idx, &outerReceiver, name, false), cs); len(inherited) > 0 {
			return inherited
		}
		owner = outerName
	}
}

func javaTypeInFile(idx *edgeIndex, file, qualifiedName string) *core.SymbolRecord {
	for _, cand := range idx.byFile[file] {
		if cand.Language == "java" && cand.QualifiedName == qualifiedName &&
			(cand.Kind == core.KindClass || cand.Kind == core.KindInterface || cand.Kind == core.KindEnum) {
			return cand
		}
	}
	return nil
}

// filterByGeneric keeps the overloads whose generic-ness matches the call's:
// a call with explicit type arguments (Foo<T>()) binds a generic overload, a
// plain call binds a non-generic one. Never zeroes the set — if no candidate
// matches (e.g. signatures didn't parse), all pass through so a real edge is
// not lost to a parse gap.
func filterByGeneric(cands []*core.SymbolRecord, wantGeneric bool) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cand := range cands {
		if csIsGenericMethod(cand) == wantGeneric {
			out = append(out, cand)
		}
	}
	if len(out) == 0 {
		return cands
	}
	return out
}

// csIsGenericMethod reports whether a C# overload declares type parameters,
// detected as the method name immediately followed by "<" in the signature
// head ("DeserializeObject<T>(...)"). A generic return type ("List<int> Foo()")
// does not count: the "<" there does not follow the method name.
func csIsGenericMethod(s *core.SymbolRecord) bool {
	head := s.Signature
	if i := strings.IndexByte(head, '('); i >= 0 {
		head = head[:i]
	}
	return strings.Contains(head, s.Name+"<")
}

// declParamCount counts declared parameters from a callable's first
// balanced paren group (signature if complete, else raw text).
func declParamCount(s *core.SymbolRecord) (int, bool, bool) {
	n, _, variadic, ok := declParamRange(s)
	return n, variadic, ok
}

// declParamRange is declParamCount with the number of parameters a call
// must supply: those with no default value (`$mode = 'r'`, `int x = 0`,
// `x?: T`, `x: Int = 0`) are optional.
func declParamRange(s *core.SymbolRecord) (int, int, bool, bool) {
	src := s.Signature
	if !strings.Contains(src, ")") {
		src = s.RawText
	}
	if s.Language == "java" {
		src = javaDeclSource(s)
	}
	params := ""
	parsed := false
	if s.Language == "go" {
		params, parsed = goDeclParamsOK(src)
	} else {
		params = tsDeclParams(s.Language, src)
		parsed = params != "" || strings.Contains(src, "()")
	}
	if params == "" {
		if parsed {
			return 0, 0, false, true
		}
		return 0, 0, false, false
	}
	groups := splitParams(s.Language, params)
	if s.Language == "java" {
		groups = splitJavaParamGroups(params)
	}
	n, required := 0, 0
	variadic := false
	for _, g := range groups {
		if strings.TrimSpace(g) == "" {
			continue
		}
		if s.Language == "csharp" && strings.HasPrefix(strings.TrimSpace(g), "this ") {
			continue // extension-method receiver is not an argument
		}
		n++
		if strings.Contains(g, "...") || strings.HasPrefix(strings.TrimSpace(g), "params ") {
			variadic = true // Java `T...` / C# `params T[]`
			continue
		}
		if s.Language != "java" && s.Language != "go" && paramHasDefault(g) {
			continue
		}
		required++
	}
	return n, required, variadic, true
}

// paramHasDefault reports a parameter declared with a default value or as
// optional: a top-level `=` (not `=>`, `==`, `<=`, `>=`, `!=`), or a
// TypeScript `name?:`.
func paramHasDefault(g string) bool {
	depth := 0
	for i := 0; i < len(g); i++ {
		switch c := g[i]; c {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}':
			depth--
		case '>':
			if i > 0 && g[i-1] == '=' {
				continue // `=>` arrow
			}
			depth--
		case '?':
			if depth == 0 && i+1 < len(g) && g[i+1] == ':' {
				return true
			}
		case '=':
			if depth != 0 {
				continue
			}
			if i+1 < len(g) && (g[i+1] == '>' || g[i+1] == '=') {
				continue
			}
			if i > 0 && strings.ContainsRune("=!<>", rune(g[i-1])) {
				continue
			}
			return true
		}
	}
	return false
}

// splitJavaParamGroups keeps commas inside generic type arguments such as
// Map<?,?> out of the method's parameter count. The shared splitTopLevel
// intentionally does not treat angle brackets as nesting for other languages.
func splitJavaParamGroups(params string) []string {
	var groups []string
	angle, nesting, last := 0, 0, 0
	for i := 0; i < len(params); i++ {
		switch params[i] {
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '(', '[', '{':
			nesting++
		case ')', ']', '}':
			if nesting > 0 {
				nesting--
			}
		case ',':
			if angle == 0 && nesting == 0 {
				groups = append(groups, params[last:i])
				last = i + 1
			}
		}
	}
	return append(groups, params[last:])
}

// constructorTargets resolves a class-named call ("Flask(...)") to the
// class's constructor method (__init__, constructor, or any
// KindConstructor child) so instantiation produces a call edge to the code
// that actually runs. A class without its own constructor inherits one:
// the base-class chain is walked until a constructor is found.
func constructorTargets(idx *edgeIndex, calleeName string, scope map[string]struct{}) []*core.SymbolRecord {
	return constructorsOf(idx, calleeName, idx.byName[strings.ToLower(calleeName)], scope)
}

// javaConstructorTargets is constructorTargets for a class that from names as
// written ("Outer.Inner").
func javaConstructorTargets(idx *edgeIndex, from *core.SymbolRecord, written string, scope map[string]struct{}) []*core.SymbolRecord {
	return constructorsOf(idx, javaSimpleName(written), javaClassesNamed(idx, from, written), scope)
}

func constructorsOf(idx *edgeIndex, calleeName string, classes []*core.SymbolRecord, scope map[string]struct{}) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cls := range classes {
		if cls.Name != calleeName {
			continue
		}
		if cls.Kind != core.KindClass && cls.Kind != core.KindStruct {
			continue
		}
		if _, ok := scope[cls.FilePath]; !ok {
			continue
		}
		out = append(out, classConstructors(idx, cls.Name, cls.FilePath)...)
		if len(out) == 0 && cls.Language == "java" {
			for level, class := 0, cls; level < 3 && class != nil && len(out) == 0; level++ {
				from := class
				class = nil
				for _, name := range javaParentNames(from) {
					for _, base := range javaClassesNamed(idx, from, name) {
						class = base
						out = append(out, classConstructors(idx, base.Name, base.FilePath)...)
						break
					}
				}
			}
			continue
		}
		if len(out) == 0 {
			bases := baseClassesFor(idx, languageOfFile(idx, cls.FilePath), cls.Name, dirOf(cls.FilePath))
			for level := 0; level < 3 && len(bases) > 0 && len(out) == 0; level++ {
				var next []string
				for _, base := range bases {
					for _, baseCls := range idx.byName[strings.ToLower(base)] {
						if baseCls.Name == base && baseCls.Kind == core.KindClass {
							out = append(out, classConstructors(idx, base, baseCls.FilePath)...)
							next = append(next, baseClassesFor(idx, languageOfFile(idx, baseCls.FilePath), base, dirOf(baseCls.FilePath))...)
							break
						}
					}
				}
				bases = next
			}
		}
	}
	return out
}

func classConstructors(idx *edgeIndex, className, filePath string) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cand := range idx.byFile[filePath] {
		if cand.ParentSymbol != className {
			continue
		}
		if cand.Kind == core.KindConstructor ||
			(cand.Kind == core.KindMethod && (cand.Name == "__init__" || cand.Name == "constructor")) {
			out = append(out, cand)
		}
	}
	return out
}

func languageOfFile(idx *edgeIndex, filePath string) string {
	for _, s := range idx.byFile[filePath] {
		if s.Language != "" {
			return s.Language
		}
	}
	return ""
}

// samePackageRoot reports whether two repo-relative paths share their first
// two path segments ("packages/engine.io/...") — the monorepo package
// boundary heuristic.
func samePackageRoot(a, b string) bool {
	segA, segB := strings.SplitN(a, "/", 3), strings.SplitN(b, "/", 3)
	if len(segA) < 2 || len(segB) < 2 {
		return dirOf(a) == dirOf(b)
	}
	return segA[0] == segB[0] && segA[1] == segB[1]
}

// narrowByImport handles package-qualified call sites ("json.Marshal",
// "render.New"): when the qualifier exactly matches the last segment of one
// of the caller file's imports, the call most likely targets that package —
// so candidates restrict to that import's in-repo files. An import that
// resolves to no in-repo file is an external dependency: the call can't
// target anything we index, so all candidates drop. Qualifiers that match no
// import pass through unchanged.
//
// Matching is case-exact: a field named "Session" must not be confused with
// an "internal/session" import. Methods stay in the restriction — the Go
// pattern of naming a field after its package ("h.grove.Index()") means a
// package-looking qualifier can still be a value receiver.
func narrowByImport(idx *edgeIndex, symbol *core.SymbolRecord, qualifier string, cands []*core.SymbolRecord) []*core.SymbolRecord {
	if qualifier == "" || len(cands) == 0 || strings.HasSuffix(qualifier, "()") {
		return cands
	}
	files, isImport := idx.importFilesForQualifierForSymbol(symbol, qualifier)
	if !isImport {
		// Java: an uppercase qualifier is a class reference. With no import
		// and no indexed type of that name, it's an implicit-JDK class
		// (System, Math, Objects...) — the call can't target our index.
		if symbol.Language == "java" && qualifier[0] >= 'A' && qualifier[0] <= 'Z' &&
			!typeSymbolExists(idx, qualifier) {
			return nil
		}
		return cands
	}
	var out []*core.SymbolRecord
	for _, cand := range cands {
		if _, ok := files[cand.FilePath]; ok {
			out = append(out, cand)
		}
	}
	return out
}

// narrowByExplicitImport restricts candidates only when qualifier names an
// actual import. Unlike narrowByImport, absence of an indexed type is not a
// reason to drop: callers use this after syntax has already established a
// local variable or constructor type.
func narrowByExplicitImport(idx *edgeIndex, symbol *core.SymbolRecord, qualifier string, cands []*core.SymbolRecord) []*core.SymbolRecord {
	if qualifier == "" || len(cands) == 0 {
		return cands
	}
	files, found := idx.importFilesForQualifierForSymbol(symbol, qualifier)
	if !found {
		return cands
	}
	var out []*core.SymbolRecord
	for _, candidate := range cands {
		if _, ok := files[candidate.FilePath]; ok {
			out = append(out, candidate)
		}
	}
	return out
}

// importFilesForQualifier resolves the import whose last segment equals the
// qualifier (case-exact) to its in-repo files, using only the precise
// resolvers: exact path match and slash-suffix directory match. The fuzzy
// basename resolvers importedFiles uses for scope would mis-resolve external
// imports to same-named in-repo dirs here ("encoding/json" → internal/json).
// The second return reports whether such an import exists at all.
func (idx *edgeIndex) importFilesForQualifier(fromFile, qualifier string) (map[string]struct{}, bool) {
	return idx.importFilesForQualifierForSymbol(&core.SymbolRecord{
		FilePath: fromFile,
		Language: fileLanguage(idx, fromFile),
	}, qualifier)
}

func (idx *edgeIndex) importFilesForQualifierForSymbol(symbol *core.SymbolRecord, qualifier string) (map[string]struct{}, bool) {
	key := symbol.FilePath + "\x00" + qualifier
	if symbol.Language == "python" {
		key = symbol.ID + "\x00" + qualifier
	}
	if v, ok := idx.qualifierFiles.Load(key); ok {
		hit := v.(qualifierFileSet)
		return hit.files, hit.found
	}
	files, found := idx.computeImportFilesForQualifierForSymbol(symbol, qualifier)
	idx.qualifierFiles.Store(key, qualifierFileSet{files: files, found: found})
	return files, found
}

// qualifierFileSet is the memoized result of one qualifier resolution.
type qualifierFileSet struct {
	files map[string]struct{}
	found bool
}

func (idx *edgeIndex) computeImportFilesForQualifier(fromFile, qualifier string) (map[string]struct{}, bool) {
	return idx.computeImportFilesForQualifierForSymbol(&core.SymbolRecord{
		FilePath: fromFile,
		Language: fileLanguage(idx, fromFile),
	}, qualifier)
}

func (idx *edgeIndex) computeImportFilesForQualifierForSymbol(symbol *core.SymbolRecord, qualifier string) (map[string]struct{}, bool) {
	fromFile := symbol.FilePath
	forcedAlias := false
	imports := idx.fileImports[fromFile]
	if symbol.Language == "go" {
		if target, ok := idx.goImportAliases[fromFile][qualifier]; ok {
			imports = map[string]struct{}{target: {}}
			forcedAlias = true
		}
	}
	if tsFamilyLang(symbol.Language) {
		if mod, member, ok := idx.jsImportAlias(fromFile, qualifier); ok {
			if member != "" {
				return map[string]struct{}{}, true // named imports are not module qualifiers
			}
			out := map[string]struct{}{}
			for _, file := range idx.resolveRelativeImport(fromFile, mod) {
				out[file] = struct{}{}
			}
			return out, true
		}
	}
	if symbol.Language == "python" {
		if mod, member, ok, known := idx.pyImportBinding(symbol, qualifier); ok {
			if member != "" {
				path := mod + "." + member
				if strings.HasSuffix(mod, ".") {
					path = mod + member
				}
				if files := idx.pyModuleFiles(fromFile, path); len(files) > 0 {
					mod = path
				}
			}
			out := map[string]struct{}{}
			for _, file := range idx.pyModuleFiles(fromFile, mod) {
				out[file] = struct{}{}
			}
			return out, true
		} else if known {
			return map[string]struct{}{}, true
		}
		if len(idx.pyImportBindings[fromFile]) > 0 {
			// A current index has an explicit record for every real Python
			// binding. Falling through to lastImportSegment would make
			// `import lib.engine` fabricate a local name `engine`.
			return nil, false
		}
	}
	_, ok := imports, imports != nil
	if !ok {
		return nil, false
	}
	found := false
	out := map[string]struct{}{}
	for _, imp := range sortedKeys(imports) {
		if !forcedAlias && lastImportSegment(imp) != qualifier {
			continue
		}
		found = true
		if strings.HasSuffix(fromFile, ".py") {
			// Python module paths: a relative ".cli" anchors on the
			// importing file's package (the generic resolver below reads
			// the leading dot as a JS "./" and never finds it); an
			// absolute "flask.cli" matches by trailing segments.
			hit := false
			for _, f := range idx.pyModuleFiles(fromFile, strings.Trim(imp, "\"' ;")) {
				if f != fromFile {
					out[f] = struct{}{}
					hit = true
				}
			}
			if hit {
				continue
			}
		}
		impNorm := strings.ToLower(strings.Trim(imp, "\"' ;"))
		impNorm = strings.TrimPrefix(impNorm, "./")
		// Java/Kotlin imports are dot-separated paths; the precise
		// resolvers below are slash-keyed.
		if !strings.Contains(impNorm, "/") && strings.Contains(impNorm, ".") {
			impNorm = strings.ReplaceAll(impNorm, ".", "/")
		}
		// Trim only known source extensions — a naive last-dot trim would
		// truncate module paths at their domain ("example.com/…" → "example").
		for _, ext := range []string{".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".java", ".rs", ".swift", ".kt", ".m"} {
			impNorm = strings.TrimSuffix(impNorm, ext)
		}
		for _, f := range idx.importPathToFiles[impNorm] {
			if f != fromFile {
				out[f] = struct{}{}
			}
		}
		// Slash-suffixes of impNorm, taken as substrings. The previous
		// Split+Join per suffix allocated a slice and a fresh string for
		// every segment of every import of every call site — the single
		// hottest allocation in call resolution.
		for i := 0; i <= len(impNorm); i++ {
			if i != 0 && impNorm[i-1] != '/' {
				continue
			}
			suffix := impNorm[i:]
			if suffix == "" || suffix == "." {
				continue
			}
			for _, f := range idx.dirFilesLower[suffix] {
				if f != fromFile {
					out[f] = struct{}{}
				}
			}
		}
		// Maven/Gradle layouts prefix source dirs ("src/main/java/org/..."),
		// so the import path is a SUFFIX of the dir or file, not equal to it.
		if len(out) == 0 {
			for _, dir := range idx.dirSuffix[impNorm] {
				for _, f := range idx.dirFilesLower[dir] {
					if f != fromFile {
						out[f] = struct{}{}
					}
				}
			}
			for _, pathKey := range idx.pathSuffix[impNorm] {
				if pathKey == impNorm {
					continue // a proper suffix only, as before
				}
				for _, f := range idx.importPathToFiles[pathKey] {
					if f != fromFile {
						out[f] = struct{}{}
					}
				}
			}
		}
	}
	return out, found
}

// ─── helpers ─────────────────────────────────────────────────────────────────

func matchNameList(re *regexp.Regexp, text string) []string {
	m := re.FindStringSubmatch(text)
	if len(m) < 2 {
		return nil
	}
	var out []string
	for _, name := range splitTrim(m[1], ',') {
		name = strings.TrimSpace(name)
		if i := strings.Index(name, "<"); i >= 0 {
			name = name[:i]
		}
		// Dotted qualifiers are KEPT ("ValueInstantiator.Base", "java.util.List"):
		// a Capitalized qualifier names a nested type and scopes resolution —
		// stripping it here made `extends ValueInstantiator.Base` resolve to
		// every type named Base in the repo. Consumers that only need the
		// simple name strip the prefix themselves.
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func splitTrim(s string, sep byte) []string {
	parts := strings.Split(s, string(sep))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// pythonClassBases returns the simple names of a Python class's bases. The
// base list is read from the whole masked header, so a list spanning lines
// or carrying comments (`class C(Base,  # the (old) Mixin`) keeps every
// base. The signature normally holds the full header; when it stops early,
// the header is read from the masked source.
func pythonClassBases(s *core.SymbolRecord) []string {
	list, ok := pythonClassBaseList(s)
	if !ok {
		return nil
	}
	var out []string
	for _, base := range splitTopLevel(list, ',') {
		if base = stripPythonBase(base); base != "" {
			out = append(out, base)
		}
	}
	return out
}

// pythonClassBaseList returns the masked text between the parentheses of a
// Python class header, read from the signature or, when the signature is cut
// off, from the class text. Comments in the header are masked.
func pythonClassBaseList(s *core.SymbolRecord) (string, bool) {
	list, ok := pythonBaseList(codeSignature(s))
	if !ok && s.RawText != "" {
		list, ok = pythonBaseList(maskCode(s.Language, s.RawText))
	}
	return list, ok
}

// pythonBaseList returns the text between the parentheses of a masked
// `class Name(...)` header. ok is false when the header is cut off before
// its closing parenthesis; a header with no parentheses has no bases.
func pythonBaseList(header string) (string, bool) {
	loc := pythonClassHead.FindStringIndex(header)
	if loc == nil {
		return "", false
	}
	rest := header[loc[1]:]
	if !strings.HasPrefix(rest, "(") {
		return "", true
	}
	depth := 0
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return rest[1:i], true
			}
		}
	}
	return "", false
}

func stripPythonBase(b string) string {
	b = strings.TrimSpace(b)
	// Strip default ABC bases that add noise (object, Generic[T], etc.)
	if strings.Contains(b, "=") || strings.HasPrefix(b, "*") || b == "object" {
		// Keyword arguments (metaclass=M, total=False) and unpacked
		// base lists are not bases.
		return ""
	}
	if i := strings.Index(b, "["); i >= 0 {
		b = b[:i]
	}
	if i := strings.LastIndexByte(b, '.'); i >= 0 {
		b = b[i+1:]
	}
	return b
}

// csharpBaseListRe captures the base-list of a C# type declaration — the
// comma-separated names after the top-level `:`, stopping at a `where`
// constraint clause or the body brace. [ \t] (not \s) keeps it on the
// declaration line even if the signature carries a trailing newline.
//
// A record's base may carry primary-constructor arguments
// (`record Student(string Name) : Person(Name)`), so a base entry may
// contain a balanced paren group; the capture admits it and csharpBaseNames
// splits paren-aware. Without this a record with base arguments matched
// nothing and got no extends edge at all.
var csharpBaseListRe = regexp.MustCompile(`\b(?:class|struct|record|interface)\s+[A-Za-z_]\w*(?:<[^>{}]+>)?(?:\([^)]*\))?[ \t]*:[ \t]*([A-Za-z_](?:[\w.,<> \t]|\([^)]*\))*?)(?:[ \t]+where\b|[ \t]*[;{]|$)`)

// csharpBaseNames extracts the simple base-type names from a C# declaration
// signature (generic arguments, base-constructor arguments, and namespace
// qualifiers stripped).
func csharpBaseNames(text string) []string {
	m := csharpBaseListRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return nil
	}
	var out []string
	for _, part := range splitTopLevel(stripAngleBrackets(m[1]), ',') {
		part = strings.TrimSpace(part)
		if i := strings.IndexByte(part, '('); i >= 0 {
			part = strings.TrimSpace(part[:i])
		}
		if i := strings.LastIndexByte(part, '.'); i >= 0 {
			part = part[i+1:]
		}
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// swiftBaseListRe captures a Swift declaration's base list — the
// comma-separated superclass/protocol names after the top-level `:`,
// running to end of string (a Signature already stops before the body).
var swiftBaseListRe = regexp.MustCompile(`\b(?:class|struct|enum|protocol|actor)\s+[A-Za-z_]\w*(?:<[^>{}]*>)?[ \t]*:[ \t]*(.+)$`)

// swiftBaseNames extracts the simple names from a Swift declaration's base
// list (generic arguments and module qualifiers stripped). It does not
// distinguish a superclass from a protocol conformance — callers do that
// (see buildExtendsImplements's "swift" case).
func swiftBaseNames(text string) []string {
	m := swiftBaseListRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return nil
	}
	var out []string
	for _, part := range strings.Split(stripAngleBrackets(m[1]), ",") {
		part = strings.TrimSpace(part)
		if i := strings.LastIndexByte(part, '.'); i >= 0 {
			part = part[i+1:]
		}
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// namedSymbolIsClass reports whether any indexed symbol named `name` is a
// class — used to decide whether the first entry in a Swift base list is a
// superclass (only classes have one) or just another protocol conformance.
func namedSymbolIsClass(idx *edgeIndex, name string) bool {
	for _, target := range namedSymbols(idx, name) {
		if target.Kind == core.KindClass {
			return true
		}
	}
	return false
}

// kotlinBaseListRe captures a Kotlin declaration's base list — everything
// after the top-level `:` to end of string (a Signature already stops
// before the body). Unlike csharpBaseListRe, the captured text may itself
// contain parentheses (`Base(x, y)`), so splitting is depth-aware
// (kotlinBaseNames) rather than a plain comma split.
var kotlinBaseListRe = regexp.MustCompile(`\b(?:class|interface|object)\s+[A-Za-z_]\w*(?:<[^>{}]*>)?(?:\([^)]*\))?[ \t]*:[ \t]*(.+)$`)

// kotlinBaseNames splits a Kotlin declaration's base list into its raw
// entries (e.g. "Base()", "IThing"), respecting paren/angle-bracket nesting
// so a constructor call's own arguments don't fracture the split. Entries
// keep any constructor-call parens — kotlinBaseNameAndCtor reads that
// marker to tell the superclass apart from a plain interface reference.
func kotlinBaseNames(text string) []string {
	m := kotlinBaseListRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return nil
	}
	list := m[1]
	var out []string
	depth := 0
	last := 0
	flush := func(end int) {
		if part := strings.TrimSpace(list[last:end]); part != "" {
			out = append(out, part)
		}
	}
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '(', '<':
			depth++
		case ')', '>':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				flush(i)
				last = i + 1
			}
		}
	}
	flush(len(list))
	return out
}

// kotlinBaseNameAndCtor reduces one kotlinBaseNames entry to its simple
// type name and reports whether it carried a constructor call (`Base()`,
// the syntactic marker for Kotlin's superclass — every other entry in the
// list is an interface).
func kotlinBaseNameAndCtor(raw string) (name string, isCtorCall bool) {
	written, isCtorCall := kotlinBaseWritten(raw)
	return javaSimpleName(written), isCtorCall
}

// kotlinBaseWritten is kotlinBaseNameAndCtor with what stands before the name:
// Dns.Callback is not the Callback of the package.
func kotlinBaseWritten(raw string) (name string, isCtorCall bool) {
	raw = strings.TrimSpace(raw)
	isCtorCall = strings.ContainsRune(raw, '(')
	if i := strings.IndexByte(raw, '('); i >= 0 {
		raw = raw[:i]
	}
	if i := strings.IndexByte(raw, '<'); i >= 0 {
		raw = raw[:i]
	}
	return strings.TrimSpace(raw), isCtorCall
}

// objcSuperclassRe captures the single superclass name of an
// `@interface Foo : Superclass ...` header (a class with no superclass —
// a root class — has no match).
var objcSuperclassRe = regexp.MustCompile(`@interface\s+[A-Za-z_]\w*\s*:\s*([A-Za-z_]\w*)`)

// objcProtocolListRe captures the `<...>` protocol-conformance list of an
// Objective-C @interface or @protocol header.
var objcProtocolListRe = regexp.MustCompile(`<([^>]+)>`)

// objcProtocolNames splits an Objective-C header's `<...>` protocol list
// into simple names.
func objcProtocolNames(text string) []string {
	m := objcProtocolListRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return nil
	}
	var out []string
	for _, name := range splitTrim(m[1], ',') {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func goEmbeddedTypes(body string) []string {
	// Look at lines between the first `{` and the matching `}` of the struct
	// declaration. We consider each non-empty line consisting of a single
	// identifier (or *Identifier) to be an embedded type. Comments and
	// struct tags are masked first: a lone name inside a /* */ block is
	// prose, and a tagged embed (`Base `+"`json:\"b\"`"+`) is still an embed.
	body = maskCode("go", body)
	open := strings.IndexByte(body, '{')
	if open < 0 {
		return nil
	}
	body = body[open+1:]
	close := strings.LastIndexByte(body, '}')
	if close >= 0 {
		body = body[:close]
	}
	var out []string
	// A lone type reference on its own line is an embed: `Foo`, `*Foo`,
	// `pkg.Foo`, or an instantiated type such as `Base[T]`. Capture only the
	// named type so graph lookup is independent of type arguments. Unexported
	// same-package types are legal embeds too. A method spec (`Read() string`)
	// and a normal field (`name string`) both contain extra syntax and do not
	// match.
	for _, line := range strings.Split(body, "\n") {
		if m := goEmbeddedTypeRe.FindStringSubmatch(line); len(m) == 2 {
			out = append(out, m[1])
		}
	}
	return out
}

// resolveTypeEdges returns 0 or more edges from `symbol` to a target type
// resolved by name. If no concrete symbol is found, no edge is emitted.
// resolveTypeEdges resolves a supertype reference from an extends/implements
// clause to indexed type symbols and emits edges. targetName may be dotted:
// a Capitalized qualifier names a nested type ("ValueInstantiator.Base") and
// SCOPES resolution to candidates declared inside that parent — without the
// scope, every same-named type in the repo matched (jackson: `extends
// ValueInstantiator.Base` fanned out to 30+ unrelated Base types, polluting
// every closure walk downstream). A lowercase qualifier is a package/module
// path ("java.util.List") and resolution falls back to the simple name.
// Candidates must be type declarations — the byName index also holds
// constructors, which share their class's name.
func resolveTypeEdges(idx *edgeIndex, symbol core.SymbolRecord, targetName string, edgeType core.EdgeType, confidence float64) []core.Edge {
	if symbol.Language == "kotlin" {
		targetName = kotlinUnaliased(idx, symbol.FilePath, targetName)
	}
	simple := targetName
	qualifier := ""
	if i := strings.LastIndexByte(simple, '.'); i >= 0 {
		qualifier = simple[:i]
		simple = simple[i+1:]
		if j := strings.LastIndexByte(qualifier, '.'); j >= 0 {
			qualifier = qualifier[j+1:] // innermost qualifier segment
		}
	}
	if simple == "" {
		return nil
	}
	nestedQualifier := qualifier != "" && isUpperIdent(qualifier)
	var cands []*core.SymbolRecord
	for _, target := range idx.byName[strings.ToLower(simple)] {
		if target.ID == symbol.ID {
			continue
		}
		if !callLanguagesCompatible(symbol.Language, target.Language) {
			continue
		}
		// Identifiers are case-sensitive in every indexed language except
		// PHP class names; the lowercase index key must not conflate
		// case-distinct names (Go pairs ResponseWriter/responseWriter).
		if target.Name != simple && symbol.Language != "php" {
			continue
		}
		switch target.Kind {
		case core.KindClass, core.KindInterface, core.KindStruct, core.KindTrait, core.KindEnum, core.KindType:
		default:
			continue // constructors and methods share their class's name
		}
		if nestedQualifier && target.ParentSymbol != qualifier &&
			target.QualifiedName != qualifier+"."+simple &&
			// Leading dot keeps the boundary: NumberSerializers.Base must
			// not satisfy a qualifier of Serializers.
			!strings.HasSuffix(target.QualifiedName, "."+qualifier+"."+simple) {
			continue
		}
		cands = append(cands, target)
	}
	// Resolution tiers, most-specific first: (1) same file; (2) a file the
	// referencing file imports; (3) same directory; (4) the historical
	// cross-package fan-out. The import tier disambiguates a Capitalized
	// module-alias base (Python `class C(Mod.Base)` from `import pkg as Mod`,
	// stripped to `Base`) to the imported module's class rather than an
	// arbitrary same-named local decoy — the same misresolution the TS
	// receiver-chain fix addressed, here for supertype references. Import
	// resolution the graph cannot model still falls through to the fan-out,
	// so real cross-file hierarchies are never dropped.
	if tsFamilyLang(symbol.Language) {
		// `class Transport extends Emitter` with Emitter imported from a
		// package: an npm package's class, unless the package is one of
		// this repository's workspace packages (a directory of that name).
		// The bare-name fan-out below bound socket.io's Transport to an
		// unrelated in-repo Emitter (oracle review 2026-10-15).
		local := simple
		if qualifier != "" {
			local = qualifier // `extends ns.Emitter` with `import * as ns`
		}
		mod, _, ok := idx.jsImportAlias(symbol.FilePath, local)
		if !ok {
			mod, ok = idx.jsPackageImports[symbol.FilePath][local]
		}
		if ok && mod != "" && mod[0] != '.' && mod[0] != '/' {
			files := idx.jsWorkspaceFiles(mod)
			var inPkg []*core.SymbolRecord
			for _, c := range cands {
				if files[c.FilePath] {
					inPkg = append(inPkg, c)
				}
			}
			cands = inPkg
		}
	}
	if symbol.Language == "java" || symbol.Language == "kotlin" {
		cands = javaNamedFrom(idx, &symbol, targetName, cands)
	}
	var local []*core.SymbolRecord
	for _, c := range cands {
		if c.FilePath == symbol.FilePath {
			local = append(local, c)
		}
	}
	if local == nil && len(cands) > 1 {
		scope := idx.importedFiles(symbol.FilePath)
		for _, c := range cands {
			if _, ok := scope[c.FilePath]; ok {
				local = append(local, c)
			}
		}
	}
	if local == nil {
		dir := dirOf(symbol.FilePath)
		for _, c := range cands {
			if dirOf(c.FilePath) == dir {
				local = append(local, c)
			}
		}
	}
	if local != nil {
		cands = local
	}
	var out []core.Edge
	for _, target := range cands {
		out = append(out, core.Edge{
			From:       symbol.ID,
			To:         target.ID,
			Type:       edgeType,
			Confidence: confidence,
			Source:     core.EvidenceSourceHeuristic,
			Reason:     core.ReasonTypeRef,
		})
	}
	return out
}

// jsWorkspaceFiles returns the files of the repository directory a bare
// package specifier names ("engine.io", "@socket.io/component-emitter" ->
// a directory "component-emitter"), or none: an npm dependency.
func (idx *edgeIndex) jsWorkspaceFiles(spec string) map[string]bool {
	if v, ok := idx.workspaceFiles.Load(spec); ok {
		return v.(map[string]bool)
	}
	last := spec
	if strings.HasPrefix(last, "@") {
		if _, rest, ok := strings.Cut(last, "/"); ok {
			last = rest
		}
	}
	last, _, _ = strings.Cut(last, "/")
	out := map[string]bool{}
	if last != "" {
		for f := range idx.byFile {
			if strings.HasPrefix(f, last+"/") || strings.Contains(f, "/"+last+"/") {
				out[f] = true
			}
		}
	}
	idx.workspaceFiles.Store(spec, out)
	return out
}

// isUpperIdent reports whether the identifier starts with an uppercase
// letter — the Java/TS convention separating a nested-type qualifier
// (Outer.Inner) from a package/module path segment (java.util).
func isUpperIdent(s string) bool {
	return s != "" && s[0] >= 'A' && s[0] <= 'Z'
}

func firstLine(text string) string {
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		return strings.TrimSpace(text[:i])
	}
	return strings.TrimSpace(text)
}

// javaPackageSuffix maps a directory to its Java package path — the suffix
// after the conventional source-root marker (src/<sourceSet>/java/, covering
// Maven and Gradle main/test/it/generated source sets). ok=false when the
// path carries no such marker; directory identity is then the only
// same-package signal (handled by the caller's same-dir pass).
func javaPackageSuffix(dir string) (string, bool) {
	d := strings.ReplaceAll(dir, "\\", "/")
	if i := javaSrcRootRe.FindStringIndex(d); i != nil {
		return d[i[1]:], true
	}
	return "", false
}

var javaSrcRootRe = regexp.MustCompile(`(^|/)src/[^/]+/(?:java|kotlin)/`)

// preferSameFileParent keeps, among candidates already narrowed to a
// receiver type's members, those declared in the caller's own file when
// any are. A file that declares its own `Config` and calls
// `Config::default()` means that Config, not the six other `Config`
// structs across the workspace (ripgrep's printer/searcher/regex crates
// each declare one).
func preferSameFileParent(cands []*core.SymbolRecord, file string) []*core.SymbolRecord {
	if len(cands) < 2 {
		return cands
	}
	var same []*core.SymbolRecord
	for _, cand := range cands {
		if cand.FilePath == file {
			same = append(same, cand)
		}
	}
	if len(same) > 0 {
		return same
	}
	return cands
}

// hasUnknownArg reports whether at least one of argc argument slots has
// no extractor classification (nil Args, or an empty slot).
func hasUnknownArg(args []string, argc int) bool {
	if len(args) < argc {
		return true
	}
	for _, a := range args {
		if a == "" {
			return true
		}
	}
	return false
}

// sameOverloadSet reports whether every candidate is an overload of one
// member: same declaring type and name.
func sameOverloadSet(cands []*core.SymbolRecord) bool {
	if len(cands) == 0 {
		return false
	}
	for _, c := range cands[1:] {
		if c.ParentSymbol != cands[0].ParentSymbol || c.Name != cands[0].Name {
			return false
		}
	}
	return true
}

// pyAliasedBaseEdges resolves a base class named through an import alias
// (`from .sansio.blueprints import Blueprint as SansioBlueprint`, then
// `class Blueprint(SansioBlueprint)`): no class is named SansioBlueprint, so
// the name search found nothing and flask's Blueprint had no supertype.
func pyAliasedBaseEdges(idx *edgeIndex, symbol core.SymbolRecord, base string) []core.Edge {
	if strings.Contains(base, ".") {
		return nil
	}
	module, member, visible, _ := idx.pyImportBinding(&symbol, base)
	if !visible || member == "" || member == base {
		return nil
	}
	files := map[string]bool{}
	for _, f := range idx.pyModuleFiles(symbol.FilePath, module) {
		files[f] = true
	}
	var out []core.Edge
	for _, target := range idx.byName[strings.ToLower(member)] {
		if target.Name != member || target.Kind != core.KindClass || target.ID == symbol.ID || !files[target.FilePath] {
			continue
		}
		out = append(out, core.Edge{From: symbol.ID, To: target.ID, Type: core.EdgeExtends,
			Confidence: 0.85, Source: core.EvidenceSourceHeuristic, Reason: core.ReasonTypeRef})
	}
	return out
}

// instantiatedClasses returns the in-scope classes named name in the
// caller's language: the target of a constructor call when no constructor
// is declared.
func instantiatedClasses(idx *edgeIndex, caller *core.SymbolRecord, name string, scope map[string]struct{}) []*core.SymbolRecord {
	if name == "" || name[0] < 'A' || name[0] > 'Z' {
		return nil
	}
	var out []*core.SymbolRecord
	for _, cls := range idx.byName[strings.ToLower(name)] {
		if cls.Name != name || cls.Kind != core.KindClass || cls.Language != caller.Language {
			continue
		}
		if _, ok := scope[cls.FilePath]; !ok && cls.FilePath != caller.FilePath {
			continue
		}
		out = append(out, cls)
	}
	return out
}

// isPlainIdent reports whether s is a bare identifier.
func isPlainIdent(s string) bool {
	for i, r := range s {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return s != ""
}

// pyClassBodyMethodRefs links a class body to its own methods passed by name
// in a class-body call (`data = property(get_data, set_data)`): renaming or
// re-signing get_data breaks the property, and it was no site at all
// (werkzeug Response.get_data). Other class-body calls are resolved by the
// decorator pass, not here.
func pyClassBodyMethodRefs(idx *edgeIndex, symbol core.SymbolRecord) []core.Edge {
	var out []core.Edge
	seen := map[string]int{}
	lines := strings.Split(symbol.RawText, "\n")
	for _, cs := range symbol.CallSites {
		for _, arg := range cs.Args {
			if !isPlainIdent(arg) {
				continue
			}
			// The argument's own line: `property(\n    get_data,` puts it
			// below the call.
			pos := strconv.Itoa(cs.Line)
			if cs.Col > 0 {
				pos += ":" + strconv.Itoa(cs.Col)
			}
			word := regexp.MustCompile(`\b` + regexp.QuoteMeta(arg) + `\b`)
			for i := cs.Line - symbol.Span.Start; i >= 0 && i < len(lines) && i <= cs.Line-symbol.Span.Start+20; i++ {
				if loc := word.FindStringIndex(lines[i]); loc != nil && (i > cs.Line-symbol.Span.Start || cs.Col == 0 || loc[0] >= cs.Col) {
					pos = strconv.Itoa(symbol.Span.Start+i) + ":" + strconv.Itoa(loc[0]+1)
					break
				}
			}
			for _, m := range idx.byFile[symbol.FilePath] {
				if m.Name != arg || m.ParentSymbol != symbol.Name || m.Kind != core.KindMethod {
					continue
				}
				if i, ok := seen[m.ID]; ok {
					out[i].Lines += "," + pos
					continue
				}
				seen[m.ID] = len(out)
				out = append(out, core.Edge{From: symbol.ID, To: m.ID, Type: core.EdgeCalls, Confidence: 0.7,
					Source: core.EvidenceSourceASTKit, Reason: core.ReasonFunctionRef, Lines: pos})
			}
		}
	}
	return out
}

// csElementProducers are library methods whose result is their receiver's
// element or underlying type, which may be one of ours.
var csElementProducers = map[string]bool{
	"GetValueOrDefault": true, "First": true, "FirstOrDefault": true, "Last": true, "LastOrDefault": true,
	"Single": true, "SingleOrDefault": true, "ElementAt": true, "ElementAtOrDefault": true,
	"Max": true, "Min": true, "Aggregate": true, "Find": true, "Peek": true, "Pop": true, "Dequeue": true,
	"GetValue": true, "GetOrAdd": true, "Invoke": true, "Clone": true,
}

// csharpExtensionMethods keeps the candidates declared as extension methods
// (first parameter `this T`).
func csharpExtensionMethods(cands []*core.SymbolRecord) []*core.SymbolRecord {
	var out []*core.SymbolRecord
	for _, cand := range cands {
		params := tsDeclParams(cand.Language, cand.Signature)
		if params == "" {
			params = tsDeclParams(cand.Language, cand.RawText)
		}
		if strings.HasPrefix(strings.TrimSpace(params), "this ") {
			out = append(out, cand)
		}
	}
	return out
}

// csProducerReturnTypes returns the declared return types (normalized) of
// the C# methods named producer, and whether any exists. A producer whose
// result type is unknown (a type parameter, unparsable) yields nil types
// with exists true: nothing to narrow by.
func csProducerReturnTypes(idx *edgeIndex, producer string) ([]string, bool) {
	exists := false
	seen := map[string]bool{}
	var out []string
	for _, f := range idx.byName[strings.ToLower(producer)] {
		if f.Name != producer || f.Language != "csharp" {
			continue
		}
		switch f.Kind {
		case core.KindMethod, core.KindFunction:
		default:
			continue
		}
		exists = true
		ret := csDeclaredReturnType(f.Signature, producer)
		if ret == "void" {
			// A call used as a receiver or an argument has a value: a
			// void method of this name (a [Test] named Children) is not
			// the producer.
			continue
		}
		if ret == "" || len(ret) <= 2 && strings.ToUpper(ret) == ret {
			return nil, true // unknown or a type parameter (T, TKey)
		}
		if !seen[ret] {
			seen[ret] = true
			out = append(out, ret)
		}
	}
	return out, exists
}

// csDeclaredReturnType is the normalized type written before name( in a C#
// method signature ("public static JObject Parse(string json)" -> JObject).
func csDeclaredReturnType(sig, name string) string {
	i := strings.Index(sig, " "+name+"(")
	if i < 0 {
		i = strings.Index(sig, " "+name+"<")
	}
	if i < 0 {
		return ""
	}
	head := strings.TrimSpace(sig[:i])
	// The last whitespace-separated token, keeping generic arguments that
	// contain spaces (Dictionary<string, int>).
	depth, j := 0, len(head)-1
	for ; j >= 0; j-- {
		switch head[j] {
		case '>':
			depth++
		case '<':
			depth--
		case ' ', '\t':
			if depth == 0 {
				goto done
			}
		}
	}
done:
	return csNormalizeType(head[j+1:])
}

// goProducerReturnType is the declared first result type of the Go
// functions named producer, when they all agree.
func goProducerReturnType(idx *edgeIndex, producer string) string {
	typ := ""
	for _, f := range idx.byName[strings.ToLower(producer)] {
		if f.Name != producer || f.Language != "go" || f.Kind != core.KindFunction {
			continue
		}
		t := goReturnType(idx, f)
		if t == "" || typ != "" && t != typ {
			return ""
		}
		typ = t
	}
	return typ
}

// jsLocalVisible reports whether a JS/TS function declared inside another
// function (astkit marks it "local") is in scope for caller: only code
// within the declaring function's span sees it. A file's many nested
// `function next()` helpers are never one another's, nor another file's.
func (idx *edgeIndex) jsLocalVisible(caller, local *core.SymbolRecord) bool {
	if caller.FilePath != local.FilePath {
		return false
	}
	var encl *core.SymbolRecord
	for _, s := range idx.byFile[local.FilePath] {
		if s.ID == local.ID || s.Name == "<top-level>" || !graphCallableSymbol(s) {
			continue
		}
		if s.Span.Start <= local.Span.Start && s.Span.End >= local.Span.End &&
			(s.Span.Start != local.Span.Start || s.Span.End != local.Span.End) {
			if encl == nil || s.Span.End-s.Span.Start < encl.Span.End-encl.Span.Start {
				encl = s
			}
		}
	}
	if encl == nil {
		return true // declared in an anonymous callback of the file's top-level code
	}
	return caller.Span.Start >= encl.Span.Start && caller.Span.End <= encl.Span.End
}

// jsLexicalLocal is the innermost JS/TS local function named name visible
// from caller (declared in caller's body or an enclosing function's), or nil.
func (idx *edgeIndex) jsLexicalLocal(caller *core.SymbolRecord, name string) *core.SymbolRecord {
	var best *core.SymbolRecord
	for _, s := range idx.byFile[caller.FilePath] {
		if s.Name != name || !hasModifier(s, "local") || !tsFamilyLang(s.Language) || !idx.jsLocalVisible(caller, s) {
			continue
		}
		if best == nil || s.Span.Start > best.Span.Start {
			best = s // declared deeper or later in the scope chain
		}
	}
	return best
}
