package grove

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/index"
	"github.com/provasign/grove/internal/regular"
	"github.com/provasign/grove/internal/store"
	"golang.org/x/mod/modfile"
)

// Reader answers from a repository's existing index without opening an
// engine: no graph is built, no file is indexed, nothing in the repository
// is created or changed. It is for consulting a second repository on behalf
// of the one being worked in, where an Engine per repository would cost
// seconds per call and would write into a tree the caller does not own.
//
// A Reader sees the index as it was last written. It does not know whether
// files changed since; FileBlobSHA lets the caller compare.
type Reader struct {
	root string
	st   *store.Store
}

// OpenReader opens the index under root read-only. It fails when root has
// never been indexed.
func OpenReader(root string) (*Reader, error) {
	st, err := store.OpenReadOnly(root)
	if err != nil {
		return nil, err
	}
	return &Reader{root: root, st: st}, nil
}

// Close releases the index.
func (r *Reader) Close() error { return r.st.Close() }

// Root is the repository this reader answers for.
func (r *Reader) Root() string { return r.root }

// SymbolsNamed returns the indexed symbols whose name or qualified name is
// one of names.
func (r *Reader) SymbolsNamed(ctx context.Context, names []string) ([]Symbol, error) {
	return r.st.SymbolsNamed(ctx, names)
}

// FileBlobSHA returns the content hash the index recorded for a
// repository-relative file, and whether the file is indexed.
func (r *Reader) FileBlobSHA(ctx context.Context, relPath string) (string, bool, error) {
	return r.st.FileBlobSHA(ctx, relPath)
}

// ExternalRef is one place in this repository that calls a function or
// method another module declares.
type ExternalRef struct {
	Key  string `json:"key"`  // "go:example.com/lib/pkg#Type.Method"
	File string `json:"file"` // repository-relative
	From string `json:"from"` // qualified name of the calling symbol
	Line int    `json:"line"`
	Col  int    `json:"col,omitempty"`
	// Declared: for npm, the install directory of the copy that declares
	// the target, when it is not the copy Node's resolution loads from
	// File (a package re-exported through another). DependencyOfRef uses it.
	Declared string `json:"declared,omitempty"`
	// Args: for a capability call (CapabilityRefs) or a call into a
	// cryptography module, each argument's compile-time constant value, or
	// where its value comes from (ParseArgOrigin), or several of those
	// joined by ArgAlternatives; "" for one that is none; nil when none is.
	Args []string `json:"args,omitempty"`
	// RecvLine, RecvCol: for a method call, the reference in the same file
	// that made its receiver (kg.init(256): KeyGenerator.getInstance), 0
	// when the calling function's code does not fix it.
	RecvLine int `json:"recvLine,omitempty"`
	RecvCol  int `json:"recvCol,omitempty"`
}

// ArgOrigin, ArgAlternatives, ParseArgOrigin: see core.ArgOrigin.
const (
	ArgOrigin       = core.ArgOrigin
	ArgAlternatives = core.ArgAlternatives
)

func ParseArgOrigin(s string) (kind byte, a, b int, ok bool) { return core.ParseArgOrigin(s) }

// withDeclaringCopies fills ExternalRef.Declared from the declaring-copy
// records (few: only re-exported targets have one).
func (r *Reader) withDeclaringCopies(ctx context.Context, refs []ExternalRef) ([]ExternalRef, error) {
	records, err := r.st.AllExternalCopyRecords(ctx)
	if err != nil || len(records) == 0 {
		return refs, err
	}
	type site struct {
		file, from, key string
		line, col       int
	}
	dirs := map[site]string{}
	for _, x := range parseExternalRefs(records, nil) {
		key, dir, ok := strings.Cut(x.Key, "=")
		if ok {
			dirs[site{x.File, x.From, key, x.Line, x.Col}] = dir
		}
	}
	for i := range refs {
		x := &refs[i]
		x.Declared = dirs[site{x.File, x.From, x.Key, x.Line, x.Col}]
	}
	return refs, nil
}

// externalRefScanKeys is the number of keys above which ExternalRefs reads
// every record once and filters in memory. The store's key filter is a
// substring test per key over every record: on grafana (296k sites) one key
// costs about 58 ms, 70 keys 1.06 s; one full read and parse costs 0.16 s.
const externalRefScanKeys = 3

// ExternalRefs returns the places in this repository where a function
// names, by call or as a value, a function, method or type another module
// declares under one of keys, ordered by file and line. Go, Java,
// JavaScript/TypeScript and Python record them. A Go reference outside any
// function body (a package-level variable's type or initializer, a struct
// field's type, a function's parameters and results) is recorded on the
// declaring type, variable or function.
func (r *Reader) ExternalRefs(ctx context.Context, keys []string) ([]ExternalRef, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	var records []core.Edge
	var err error
	if len(keys) > externalRefScanKeys {
		records, err = r.st.AllExternalRefRecords(ctx)
	} else {
		records, err = r.st.ExternalRefRecords(ctx, keys)
	}
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	return r.withDeclaringCopies(ctx, parseExternalRefs(records, want))
}

// parseExternalRefs expands marker records into sites, keeping the keys in
// want (all of them when want is nil), ordered by file, line and column.
func parseExternalRefs(records []core.Edge, want map[string]bool) []ExternalRef {
	var out []ExternalRef
	for _, rec := range records {
		file, from := splitSymbolID(rec.From)
		for _, item := range strings.Split(rec.Lines, ",") {
			at := strings.LastIndexByte(item, '@')
			if at < 0 || (want != nil && !want[item[:at]]) {
				continue
			}
			lineStr, colStr, _ := strings.Cut(item[at+1:], ":")
			line, _ := strconv.Atoi(lineStr)
			col, _ := strconv.Atoi(colStr)
			out = append(out, ExternalRef{Key: item[:at], File: file, From: from, Line: line, Col: col})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Col < out[j].Col
	})
	return out
}

// ExternalImpl is a method in this repository that implements a method of
// an interface another module declares.
type ExternalImpl struct {
	Interface string `json:"interface"` // "import/path.Interface"
	File      string `json:"file"`
	Method    string `json:"method"` // Type.Method
	Line      int    `json:"line"`
}

// ExternalImplementers returns this repository's methods that fulfil the
// contract of any of ifaces ("import/path.Interface"). Go only: Go satisfies
// interfaces implicitly, and the compiler pass records, per method, the
// interfaces of directly imported packages it fulfils. A type that
// implements an interface it never imports is not found.
func (r *Reader) ExternalImplementers(ctx context.Context, ifaces []string) ([]ExternalImpl, error) {
	rows, err := r.st.ExternalContracts(ctx, ifaces)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, name := range ifaces {
		want[name] = true
	}
	var out []ExternalImpl
	for _, c := range rows {
		for _, name := range strings.Split(c.Interfaces, ",") {
			if want[name] {
				out = append(out, ExternalImpl{Interface: name, File: c.File, Method: c.Method, Line: c.Line})
			}
		}
	}
	return out, nil
}

// AllExternalRefs returns every external reference the index records, in
// the order of ExternalRefs. It is what a link bundle is built from.
func (r *Reader) AllExternalRefs(ctx context.Context) ([]ExternalRef, error) {
	records, err := r.st.AllExternalRefRecords(ctx)
	if err != nil {
		return nil, err
	}
	refs, err := r.withDeclaringCopies(ctx, parseExternalRefs(records, nil))
	if err != nil {
		return nil, err
	}
	return r.withArgs(ctx, refs)
}

// CapabilityRefs returns every call the index records into the
// standard-library capability allowlist (cryptography, process execution,
// the network, deserialization and reflection, SQL), keyed as external
// references are ("go:crypto/md5#Sum"). They are never in AllExternalRefs,
// so link bundles and cross-repository matching do not see them.
func (r *Reader) CapabilityRefs(ctx context.Context) ([]ExternalRef, error) {
	records, err := r.st.AllCapabilityRefRecords(ctx)
	if err != nil {
		return nil, err
	}
	return r.withArgs(ctx, parseExternalRefs(records, nil))
}

// InheritedMapping is what a supertype declared outside the repository
// maps for one of its symbols: the annotations of a controller's interface
// that comes in a jar.
type InheritedMapping = core.InheritedMapping

// InheritedMappings returns, by symbol ID, the mapping annotations (Spring
// MVC, JAX-RS, Feign) Java types and methods take from supertypes declared
// outside the repository, as the compiler read them. Nil when none was
// recorded: the libraries were not on the classpath, or nothing inherits.
func (r *Reader) InheritedMappings(ctx context.Context) (map[string][]InheritedMapping, error) {
	records, err := r.st.AllInheritedMappingRecords(ctx)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	out := make(map[string][]InheritedMapping, len(records))
	for _, e := range records {
		var list []InheritedMapping
		if err := json.Unmarshal([]byte(e.Lines), &list); err != nil {
			return nil, fmt.Errorf("inherited mappings of %s: %w", e.From, err)
		}
		out[e.From] = list
	}
	return out, nil
}

// withArgs fills each reference's recorded arguments and receiver.
func (r *Reader) withArgs(ctx context.Context, refs []ExternalRef) ([]ExternalRef, error) {
	argRecords, err := r.st.AllCapabilityArgRecords(ctx)
	if err != nil || len(argRecords) == 0 {
		return refs, err
	}
	type site struct {
		file, from, key string
		line, col       int
	}
	args := map[site][]string{}
	for _, x := range parseExternalRefs(argRecords, nil) {
		if key, values, ok := core.ParseCapabilityArgKey(x.Key); ok {
			args[site{x.File, x.From, key, x.Line, x.Col}] = values
		}
	}
	for i := range refs {
		x := &refs[i]
		values := args[site{x.File, x.From, x.Key, x.Line, x.Col}]
		if n := len(values); n > 0 {
			if kind, line, col, ok := core.ParseArgOrigin(values[n-1]); ok && kind == 'r' {
				x.RecvLine, x.RecvCol, values = line, col, values[:n-1]
			}
		}
		if len(values) > 0 {
			x.Args = values
		}
	}
	return refs, nil
}

// FileSymbols returns the indexed symbols of the given repository-relative
// files.
func (r *Reader) FileSymbols(ctx context.Context, files []string) ([]Symbol, error) {
	return r.st.SymbolsForFiles(ctx, files)
}

// CallSite is one call a compiler resolved to a symbol of this repository.
type CallSite struct {
	From string `json:"from"` // the calling symbol's ID
	To   string `json:"to"`   // the called symbol's ID
	File string `json:"file"` // the calling file, repository-relative
	Line int    `json:"line"`
	Col  int    `json:"col"` // 1-based character column of the called name
}

// CallSitesInto returns the positioned calls compilers resolved to the
// symbols with the given IDs, by file, line and column. A call resolved
// through an interface's method set, dynamic dispatch or a function-valued
// field is left out: which target runs is not fixed at the site.
func (r *Reader) CallSitesInto(ctx context.Context, ids []string) ([]CallSite, error) {
	edges, err := r.st.NativeCallsInto(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out []CallSite
	for _, e := range edges {
		if e.Reason != "" || e.Lines == "" {
			continue
		}
		file, _ := splitSymbolID(e.From)
		for _, item := range strings.Split(e.Lines, ",") {
			lineStr, colStr, _ := strings.Cut(item, ":")
			line, _ := strconv.Atoi(lineStr)
			col, _ := strconv.Atoi(colStr)
			if line > 0 && col > 0 {
				out = append(out, CallSite{From: e.From, To: e.To, File: file, Line: line, Col: col})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Col != b.Col {
			return a.Col < b.Col
		}
		return a.To < b.To
	})
	return out, nil
}

// CallEdge is one call the graph holds between two symbols of this
// repository, whatever found it.
type CallEdge struct {
	From   string `json:"from"`   // the calling symbol's ID
	To     string `json:"to"`     // the called symbol's ID
	File   string `json:"file"`   // the calling file, repository-relative
	Lines  []int  `json:"lines"`  // where in File the call is written; empty when not recorded
	Source string `json:"source"` // "native" (a compiler), "astkit", "heuristic", ...
	Reason string `json:"reason"` // the mechanism: "", "dispatch", "method-set", ...
}

// CallersInto returns every call edge whose target is one of ids: the calls
// a compiler resolved, and also those found from the syntax tree, through
// an interface's implementations or by name. A call written on a
// declaration the target overrides or implements (an interface's method, a
// base class's) is returned too, as an edge into the target with the
// reason "override": it may run the target. It answers "what may reach
// this", for a caller that walks the graph; CallSitesInto answers "which
// call sites are certain".
func (r *Reader) CallersInto(ctx context.Context, ids []string) ([]CallEdge, error) {
	// via: a declaration -> the asked targets that override it, directly or
	// through a chain of overrides.
	via := map[string][]string{}
	asked := map[string]bool{}
	for _, id := range ids {
		asked[id] = true
	}
	ask := append([]string{}, ids...)
	inAsk := map[string]bool{}
	for _, id := range ids {
		inAsk[id] = true
	}
	frontier := ids
	for depth := 0; depth < 4 && len(frontier) > 0; depth++ {
		over, err := r.st.Overridden(ctx, frontier)
		if err != nil {
			return nil, err
		}
		var next []string
		for _, impl := range frontier {
			targets := via[impl]
			if asked[impl] {
				targets = append([]string{impl}, targets...)
			}
			for _, decl := range over[impl] {
				for _, t := range targets {
					if t != decl && !slices.Contains(via[decl], t) {
						via[decl] = append(via[decl], t)
					}
				}
				if !inAsk[decl] {
					inAsk[decl] = true
					ask = append(ask, decl)
					next = append(next, decl)
				}
			}
		}
		frontier = next
	}
	edges, err := r.st.CallsInto(ctx, ask)
	if err != nil {
		return nil, err
	}
	out := make([]CallEdge, 0, len(edges))
	for _, e := range edges {
		file, _ := splitSymbolID(e.From)
		ce := CallEdge{From: e.From, To: e.To, File: file, Source: string(e.Source), Reason: string(e.Reason)}
		for _, item := range strings.Split(e.Lines, ",") {
			lineStr, _, _ := strings.Cut(item, ":")
			if line, _ := strconv.Atoi(lineStr); line > 0 && (len(ce.Lines) == 0 || ce.Lines[len(ce.Lines)-1] != line) {
				ce.Lines = append(ce.Lines, line)
			}
		}
		if asked[e.To] {
			out = append(out, ce)
		}
		for _, t := range via[e.To] {
			if t != e.From {
				o := ce
				o.To, o.Reason = t, "override"
				out = append(out, o)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.To != b.To {
			return a.To < b.To
		}
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.Reason < b.Reason
	})
	return out, nil
}

// FileImports returns, per indexed file, the modules and packages it
// imports as written: Go import paths, npm package specifiers, Python
// modules, Java imports. The parser's own annotations (aliases, imported
// names) are reduced to the path they name.
func (r *Reader) FileImports(ctx context.Context) (map[string][]string, error) {
	raw, err := r.st.AllFileImports(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(raw))
	for f, list := range raw {
		seen := map[string]bool{}
		var kept []string
		for _, imp := range list {
			if _, own := core.ParseJavaPackage(imp); own {
				continue // the package of the file itself
			}
			if strings.HasPrefix(imp, "@") && strings.Contains(imp, ":") && strings.Contains(imp, "=") {
				// "@go-alias:g=github.com/x/y", "@js-package:Name=pkg"
				_, path, _ := strings.Cut(imp, "=")
				imp = path
			}
			if imp != "" && !seen[imp] {
				seen[imp] = true
				kept = append(kept, imp)
			}
		}
		out[f] = kept
	}
	return out, nil
}

// AllSymbols returns every indexed symbol.
func (r *Reader) AllSymbols(ctx context.Context) ([]Symbol, error) {
	return r.st.AllSymbols(ctx)
}

// splitSymbolID takes "path::Qualified.Name@blob#N" apart.
func splitSymbolID(id string) (file, qualified string) {
	file, rest, ok := strings.Cut(id, "::")
	if !ok {
		return id, ""
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[:at]
	}
	return file, rest
}

// GoSymbolKey is the key other repositories record when they call sym, a Go
// function or method declared under root: the import path of its package
// and its qualified name. The import path comes from the nearest go.mod at
// or above the file. ok is false for other languages and kinds, and when no
// go.mod names the module.
func GoSymbolKey(root string, sym Symbol) (key string, ok bool) {
	if sym.Language != "go" {
		return "", false
	}
	switch sym.Kind {
	case "function", "method", "struct", "interface", "type", "class", "variable", "const", "field":
		return GoKey(root, sym.FilePath, sym.QualifiedName)
	}
	return "", false
}

// GoKey is GoSymbolKey for a Go function or method given by its
// repository-relative file and qualified name.
func GoKey(root, filePath, qualifiedName string) (key string, ok bool) {
	if qualifiedName == "" || !strings.HasSuffix(filePath, ".go") {
		return "", false
	}
	dir := path.Dir(filepath.ToSlash(filePath))
	for d := dir; ; d = path.Dir(d) {
		data, err := regular.Read(filepath.Join(root, filepath.FromSlash(d), "go.mod"))
		if err == nil {
			mod := modfile.ModulePath(data)
			if mod == "" {
				return "", false
			}
			pkg := mod
			if rel := strings.TrimPrefix(strings.TrimPrefix(dir, d), "/"); d == "." && dir != "." {
				pkg = mod + "/" + dir
			} else if d != "." && rel != "" {
				pkg = mod + "/" + rel
			}
			return "go:" + pkg + "#" + qualifiedName, true
		}
		if d == "." || d == "/" {
			return "", false
		}
	}
}

// IndexState says which tree state an index describes.
type IndexState struct {
	Head     string // commit checked out when the index was last written; "" if unknown
	Ref      string // branch at that time; "" when detached or unknown
	Finished string // RFC 3339 time the last run finished; "" while one is running
	Linked   string // LinkedDigest of the linked repositories the last run was given
	Resolver string // resolver version that wrote the edges
	// Unfinished: the last run is still going, failed, or was cut short, so
	// callers and imports may be missing. The next Index puts it right.
	Unfinished bool
	// NativeComplete names the compiler passes that have completed on this
	// index ("go", "java", "js-ts", ...). A language whose pass has not run
	// was resolved by name only, and holds no compiler-resolved external
	// references: their absence then means "not analysed", not "none". One
	// that has not got through the latest changes (it failed, or ran out of
	// time) is left out until it has.
	NativeComplete []string
	// Languages names the languages of the indexed files ("go", "java",
	// "kotlin", ...), sorted.
	Languages []string
}

// RefEvidence says how the recorder found an external reference:
// "resolved" when a compiler pass bound it (Go, Java, TypeScript),
// "import-scoped" when it is a name the file imported under that package,
// with no compiler behind it (Python, Rust, PHP, C#, and Kotlin, whose
// jvm: keys share Java's prefix; Kotlin's are typed by the build's
// classpath, but by a source pass, not kotlinc).
func RefEvidence(key, file string) string {
	switch {
	case strings.HasPrefix(key, "py:"), strings.HasPrefix(key, "rs:"), strings.HasPrefix(key, "php:"), strings.HasPrefix(key, "cs:"):
		return "import-scoped"
	case strings.HasPrefix(key, "jvm:") && (strings.HasSuffix(file, ".kt") || strings.HasSuffix(file, ".kts")):
		return "import-scoped"
	}
	return "resolved"
}

// LinkedDigest identifies a set of linked repositories, for comparing with
// IndexState.Linked.
func LinkedDigest(roots []string) string { return index.LinkedDigest(roots) }

// ResolverVersion is the resolver version this build writes. An index
// stamped with another version was resolved by different rules; one from
// before external references existed holds none.
const ResolverVersion = graph.ResolverVersion

// State reports the tree state the index was built from. An index written
// before these were recorded has an empty Head: unknown, not unchanged.
func (r *Reader) State(ctx context.Context) IndexState {
	var st IndexState
	st.Head, _, _ = r.st.GetMeta(ctx, core.MetaIndexHead)
	st.Ref, _, _ = r.st.GetMeta(ctx, core.MetaIndexRef)
	st.Finished, _, _ = r.st.GetMeta(ctx, core.MetaIndexFinished)
	st.Linked, _, _ = r.st.GetMeta(ctx, core.MetaIndexLinked)
	st.Resolver, _, _ = r.st.GetMeta(ctx, "resolver-version")
	if raw, ok, _ := r.st.GetMeta(ctx, core.MetaNativeComplete); ok && raw != "" {
		_ = json.Unmarshal([]byte(raw), &st.NativeComplete)
		if owes := index.NativeOwing(ctx, r.st); len(owes) > 0 {
			st.NativeComplete = slices.DeleteFunc(st.NativeComplete, func(name string) bool { return owes[name] })
		}
	}
	st.Languages, _ = r.st.IndexedLanguages(ctx)
	left, err := index.Unfinished(ctx, r.st)
	phase, _, _ := r.st.GetMeta(ctx, core.MetaIndexPhase)
	st.Unfinished = err != nil || left || st.Finished == "" || strings.HasPrefix(phase, "failed")
	return st
}

// FileStat returns the size and modification time (Unix nanoseconds) the
// index recorded for a repository-relative file, and whether it is indexed.
func (r *Reader) FileStat(ctx context.Context, relPath string) (size, mtime int64, ok bool) {
	return r.st.FileStat(ctx, relPath)
}

// SymbolKey is the key other repositories record when they name sym,
// declared under root. ok is false for a language or kind with no key.
func SymbolKey(root string, sym Symbol) (key string, ok bool) {
	return KeyFor(root, sym.Language, string(sym.Kind), sym.FilePath, sym.QualifiedName)
}

// KeyFor is SymbolKey for a symbol given by its fields, for one that is no
// longer in the index. An empty language is inferred from the file
// extension and an empty kind is taken to be a function.
func KeyFor(root, language, kind, filePath, qualifiedName string) (key string, ok bool) {
	if language == "" {
		switch strings.ToLower(path.Ext(filePath)) {
		case ".java":
			language = "java"
		case ".go":
			language = "go"
		case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
			language = "typescript"
		case ".kt", ".kts":
			language = "kotlin"
		case ".rs":
			language = "rust"
		case ".php":
			language = "php"
		case ".cs":
			language = "csharp"
		}
	}
	if kind == "" {
		kind = "function"
	}
	switch language {
	case "go":
		switch kind {
		case "function", "method", "struct", "interface", "type", "class", "variable", "const", "field":
			return GoKey(root, filePath, qualifiedName)
		}
	case "typescript", "tsx", "javascript":
		switch kind {
		case "function", "method", "class", "interface", "type":
			return npmKey(root, filePath, qualifiedName, kind)
		}
	case "python":
		if keys := PythonKeys(filePath, qualifiedName); len(keys) > 0 {
			return keys[0], true
		}
	case "java":
		switch kind {
		case "function", "method", "constructor", "class", "interface", "enum", "annotation", "type":
			return JavaKey(root, filePath, qualifiedName)
		}
	case "kotlin", "php", "csharp", "rust":
		switch kind {
		case "function", "method", "constructor", "class", "interface", "enum", "struct", "trait", "type", "object":
			switch language {
			case "kotlin":
				return KotlinKey(root, filePath, qualifiedName)
			case "php":
				return PHPKey(root, filePath, qualifiedName)
			case "csharp":
				return CSharpKey(root, filePath, qualifiedName)
			}
			if keys := RustKeys(root, filePath, qualifiedName); len(keys) > 0 {
				return keys[0], true
			}
		}
	}
	return "", false
}

var javaPackageDecl = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_][\w.]*)\s*;`)

// JavaKey is the key for a Java type or member: its file's package and its
// qualified name within that package, "jvm:<package>#<Outer.Inner>.<member>".
// javac reports the same two parts for a call's target, whichever jar or
// source tree it was resolved from. Overloads share a key. ok is false for
// a file with no package statement: the unnamed package cannot be imported.
func JavaKey(root, filePath, qualifiedName string) (key string, ok bool) {
	if qualifiedName == "" || !strings.HasSuffix(filePath, ".java") {
		return "", false
	}
	data, err := regular.Read(filepath.Join(root, filepath.FromSlash(filePath)))
	if err != nil {
		return "", false
	}
	m := javaPackageDecl.FindSubmatch(data)
	if m == nil {
		return "", false
	}
	return "jvm:" + string(m[1]) + "#" + qualifiedName, true
}

// KeysFor returns every key other repositories may have recorded for a
// symbol. Most languages have one. Python has several: a consumer records
// the module it imported the name from, which may be the defining module or
// any package above it that re-exports the name.
func KeysFor(root, language, kind, filePath, qualifiedName string) []string {
	if language == "" && strings.HasSuffix(strings.ToLower(filePath), ".py") {
		language = "python"
	}
	if language == "python" {
		switch kind {
		case "", "function", "method", "class":
			return PythonKeys(filePath, qualifiedName)
		}
		return nil
	}
	if language == "rust" || (language == "" && strings.HasSuffix(filePath, ".rs")) {
		switch kind {
		case "", "function", "method", "constructor", "struct", "enum", "trait", "type", "class":
			return RustKeys(root, filePath, qualifiedName)
		}
		return nil
	}
	if k, ok := KeyFor(root, language, kind, filePath, qualifiedName); ok {
		return []string{k}
	}
	return nil
}

// PythonKeys lists the keys a Python function, class or method may be
// recorded under: "py:<module>#<name>" for its own module and for each
// package above it, since `from pkg import Name` reaches a name that
// pkg/__init__.py re-exports from pkg/sub.py. A leading conventional source
// root (src/, lib/, python/) is not part of the module path. The match is
// by module and name, not resolved: a different object bound to the same
// name in a parent package would match too.
func PythonKeys(filePath, qualifiedName string) []string {
	p := strings.TrimSuffix(filepath.ToSlash(filePath), ".py")
	if p == filepath.ToSlash(filePath) || qualifiedName == "" {
		return nil
	}
	parts := strings.Split(p, "/")
	if len(parts) > 1 && (parts[0] == "src" || parts[0] == "lib" || parts[0] == "python") {
		parts = parts[1:]
	}
	if parts[len(parts)-1] == "__init__" {
		parts = parts[:len(parts)-1]
	}
	var keys []string
	for n := len(parts); n >= 1; n-- {
		keys = append(keys, "py:"+strings.Join(parts[:n], ".")+"#"+qualifiedName)
	}
	return keys
}

// NPMKey is the key for a JavaScript or TypeScript declaration: the name of
// the nearest package.json at or above the file, and the symbol's name. A
// member keeps its owner ("Box.open"), which is how the TypeScript pass
// records a call it resolved to a class or interface member; a top-level
// function, class, interface or type is its own name. Overloads share a key.
func NPMKey(root, filePath, qualifiedName string) (key string, ok bool) {
	return npmKey(root, filePath, qualifiedName, "")
}

func npmKey(root, filePath, qualifiedName, kind string) (key string, ok bool) {
	segs := strings.Split(qualifiedName, ".")
	name := segs[len(segs)-1]
	if kind == "method" && len(segs) >= 2 {
		name = segs[len(segs)-2] + "." + name
	}
	if name == "" {
		return "", false
	}
	for d := path.Dir(filepath.ToSlash(filePath)); ; d = path.Dir(d) {
		data, err := regular.Read(filepath.Join(root, filepath.FromSlash(d), "package.json"))
		if err == nil {
			var pkg struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(data, &pkg) == nil && pkg.Name != "" {
				return "npm:" + pkg.Name + "#" + name, true
			}
		}
		if d == "." || d == "/" {
			return "", false
		}
	}
}
