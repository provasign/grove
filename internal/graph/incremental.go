package graph

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/provasign/grove/internal/core"
)

// ─── Incremental edge construction ───────────────────────────────────────────
//
// BuildEdgesDelta produces the same edge multiset BuildEdges(symbols) would,
// without re-resolving every caller. The cheap passes (defines/imports,
// contains, extends/implements, uses-type, interface-satisfaction) run
// globally exactly as in BuildEdges — their cost is ~3s even on a 160k-symbol
// monorepo and running them unmodified makes their output identical by
// construction. Only the two expensive passes are owner-scoped:
//
//	calls+decorators — recomputed only for AFFECTED caller symbols; every
//	  other caller's previous call/decorator edges are kept verbatim.
//
// A caller is affected when any input its resolution reads could have
// changed (see affectedCallers). The rules are deliberately conservative:
// over-including a caller costs a little CPU; missing one is a silent stale
// edge, which is unacceptable (change-impact/verify recall depend on it).
// When the affected set degenerates (common-name edits) the whole thing
// falls back to a full rebuild — correctness never depends on the scoping
// being tight, only on it being sound, which equivalence_test.go checks by
// comparing against the BuildEdges oracle over randomized edit sequences.
//
// maxAffectedFraction: above this share of affected symbols a full rebuild is
// both simpler and usually faster.
const maxAffectedFraction = 0.3

// deltaStats counts path decisions for observability and tests; incremented
// only under the caller's single-threaded index path.
var deltaStats struct {
	incremental int
	fallback    int
}

// BuildEdgesDelta computes the new edge set from the previous edge set (a
// prior base output, or the merged-with-native set when nativeAnalyzedDirs
// names every natively re-analyzed package dir), the previous and current
// full symbol slices, and the set of changed (added/modified/removed)
// repo-relative file paths. Falls back to BuildEdges(symbols) whenever
// soundness of the scoping cannot be guaranteed cheaply.
//
// Identity remap: symbol IDs embed the file blob SHA, so EVERY edit turns
// over every ID in the file. Symbols whose resolution-relevant content is
// unchanged (identityKey) keep their edges via an oldID→newID rewrite
// instead of caller re-resolution — a comment-level edit re-resolves almost
// nothing. Only semantically added/removed/changed symbols contribute to the
// name delta and the affected set.
// DeltaMeta describes the write-set of an incremental rebuild — everything a
// store splice needs to bring the persisted table to the new state without a
// full-table diff. Nil when the delta fell back to a full rebuild.
type DeltaMeta struct {
	// AffectedOwners: symbol IDs (in unchanged files) whose out-edges were
	// recomputed — their stored rows must be deleted and reinserted.
	AffectedOwners map[string]bool
	// ChangedFiles / NativeAnalyzedDirs: as passed in (splice needs them to
	// select insert rows and native-row deletions).
	ChangedFiles       map[string]bool
	NativeAnalyzedDirs map[string]bool
}

// BuildEdgesDelta is the []core.Edge-only form of BuildEdgesDeltaMeta.
func BuildEdgesDelta(prevEdges []core.Edge, prevSymbols, symbols []core.SymbolRecord, changedFiles map[string]bool, nativeAnalyzedDirs map[string]bool) []core.Edge {
	edges, _ := BuildEdgesDeltaMeta(prevEdges, prevSymbols, symbols, changedFiles, nativeAnalyzedDirs)
	return edges
}

func BuildEdgesDeltaMeta(prevEdges []core.Edge, prevSymbols, symbols []core.SymbolRecord, changedFiles map[string]bool, nativeAnalyzedDirs map[string]bool) ([]core.Edge, *DeltaMeta) {
	return BuildEdgesDeltaMetaWith(prevEdges, prevSymbols, symbols, changedFiles, nativeAnalyzedDirs, nil)
}

// BuildEdgesDeltaMetaWith also re-resolves the owners in reResolve. Stored
// edges are the merged set: a name-based guess the compiler superseded is
// not stored, so when an owner's compiler edges go away (its package stops
// type-checking mid-edit) its guesses must be computed again, as a full
// build does (fuzz, 2026-10-15: cobra callers of a half-typed file).
func BuildEdgesDeltaMetaWith(prevEdges []core.Edge, prevSymbols, symbols []core.SymbolRecord, changedFiles map[string]bool, nativeAnalyzedDirs map[string]bool, reResolve map[string]bool) ([]core.Edge, *DeltaMeta) {
	if len(prevEdges) == 0 || len(changedFiles) == 0 || hasMainframeSymbols(symbols) {
		// Mainframe estates force a full rebuild: the include closure makes
		// per-file invalidation wrong until plan phase 0.4 lands, and these
		// corpora are few-files so the full build is cheap.
		deltaStats.fallback++
		return BuildEdges(symbols), nil
	}

	tick := edgeTimer()
	idx := newEdgeIndex(symbols)
	tick("edge-index")

	remap, semanticOld, semanticNew := identityRemap(prevSymbols, symbols, changedFiles)
	bodyOnly := bodyOnlyRemap(prevSymbols, symbols, semanticOld, semanticNew, remap)

	// Names whose resolution meaning may have changed: names and parent-type
	// names of SEMANTICALLY changed symbols only, on both sides. Lowercased:
	// edgeIndex.byName buckets are lowercase-keyed, so name-rule membership
	// must compare in the same fold.
	nameDelta := map[string]bool{}
	changedSemFiles := map[string]bool{}
	collectNames := func(list []core.SymbolRecord, semantic map[string]bool) {
		for i := range list {
			s := &list[i]
			if semantic[s.ID] {
				nameDelta[strings.ToLower(s.Name)] = true
				if s.ParentSymbol != "" {
					nameDelta[strings.ToLower(s.ParentSymbol)] = true
				}
				changedSemFiles[s.FilePath] = true
			}
		}
	}
	collectNames(prevSymbols, semanticOld)
	collectNames(symbols, semanticNew)

	affected, ok := affectedCallers(idx, symbols, changedSemFiles, nameDelta)
	for id := range reachedThroughRemoved(prevSymbols, symbols, changedFiles) {
		affected[id] = true
	}
	for id := range javaHeirCallers(prevSymbols, symbols, changedFiles) {
		affected[id] = true
	}
	for id := range semanticNew {
		affected[id] = true
	}
	for id := range bodyOnly {
		affected[id] = true // its own call sites changed
	}
	// Every symbol of an edited file is re-resolved: an edit shifts the
	// lines of everything below it, and resolver edges carry call positions,
	// so an unchanged method kept positions one line off (51 stale edges
	// after a one-line body edit in ObjectMapper, 2026-10-14). One file's
	// symbols are cheap next to the fallback.
	for i := range symbols {
		if changedFiles[symbols[i].FilePath] || reResolve[symbols[i].ID] {
			affected[symbols[i].ID] = true
		}
	}
	if !ok || len(affected) > int(maxAffectedFraction*float64(len(symbols))) {
		deltaStats.fallback++
		if os.Getenv("GROVE_TIMING") != "" {
			fmt.Fprintf(os.Stderr, "[timing] delta-fallback: affected=%d/%d changedFiles=%d nameDelta=%d ok=%v\n",
				len(affected), len(symbols), len(changedFiles), len(nameDelta), ok)
		}
		return BuildEdges(symbols), nil
	}
	deltaStats.incremental++
	if os.Getenv("GROVE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "[timing] delta-scope: affected=%d/%d changedFiles=%d nameDelta=%d\n",
			len(affected), len(symbols), len(changedFiles), len(nameDelta))
	}
	tick("delta-affected-set")

	// Cheap passes: identical to BuildEdges.
	edges := make([]core.Edge, 0, len(prevEdges))
	edges = append(edges, buildDefinesAndImports(symbols)...)
	edges = append(edges, buildContains(idx, symbols)...)
	inheritanceEdges := buildExtendsImplements(idx, symbols)
	edges = append(edges, inheritanceEdges...)
	edges = append(edges, buildJavaOverrideEdges(idx, symbols, inheritanceEdges)...)
	edges = append(edges, buildUsesType(idx, symbols)...)
	sat, satEdges := buildInterfaceSatisfaction(idx, symbols)
	edges = append(edges, satEdges...)
	tick("delta-cheap-passes")

	// Partition the previous edges once, normalizing endpoints into the new
	// ID space via the identity remap. An edge that cannot be normalized
	// (an endpoint's symbol was semantically changed or removed) is dropped
	// here — its owner is in the affected set by construction, so the
	// recomputation below replaces it. Previous native-source edges owned by
	// a natively re-analyzed package are also dropped: this round's fresh
	// native results replace them, and keeping them could strand an edge the
	// re-analysis no longer produces.
	currentID := make(map[string]bool, len(symbols))
	for i := range symbols {
		currentID[symbols[i].ID] = true
	}
	normalize := func(id string) (string, bool) {
		if currentID[id] {
			return id, true
		}
		if nid, ok := remap[id]; ok {
			return nid, true
		}
		return "", false
	}
	// Post-call builders (framework, implicit super calls) are global
	// functions of the symbol set, exactly like decorators: an owner's
	// output can change when a DIFFERENT file changes (a template's target,
	// a base class's constructors), so their previous edges are never
	// carried; they are regenerated over the full set below. Carrying them
	// for unaffected owners while dropping them for affected ones silently
	// lost edges: one body edit in guava's Strings.java dropped 2 implicit
	// super() edges, three django edits dropped 521 template edges.
	//
	// Framework edges are identifiable by reason. Implicit-super edges share
	// every field with call-pass constructor edges, so the previous set is
	// recomputed from the previous symbols and dropped by key.
	oldImplicit := previousImplicitSuperKeys(prevSymbols)
	postOwners := map[string]bool{}
	for _, e := range prevEdges {
		if e.Type != core.EdgeCalls || !(e.Reason == core.ReasonCrossArtifact || oldImplicit[e.From+"\x00"+e.To]) {
			continue
		}
		owner, ok := normalize(e.From)
		if !ok {
			continue
		}
		postOwners[owner] = true
		if e.Reason == core.ReasonConstructor && !affected[owner] {
			// A `new Base()` in the same constructor can produce the
			// identical key from the call pass; dropping the key would
			// lose that edge, so re-resolve the owner.
			if s, ok := idx.byID[owner]; ok && callsClassOf(s, e.To) {
				affected[owner] = true
			}
		}
	}

	var prevCalls []core.Edge
	for _, e := range prevEdges {
		if e.Type != core.EdgeCalls && !resolverMarker(e) && e.Reason != core.ReasonMemberRef {
			continue // member refs come from the call pass (tsMemberRefEdges)
		}
		if e.Type == core.EdgeCalls && (e.Reason == core.ReasonFuncField ||
			e.Reason == core.ReasonDispatch && e.Source == core.EvidenceSourceNative) {
			// Joined from markers at install (mergeEdges), never a call-pass
			// result: carried, it fed the decorator builder a call the full
			// build's never saw (flask Blueprint.register -> setupmethod).
			continue
		}
		// Decorator edges are regenerated wholesale below, never carried:
		// they are a function of the FULL call-edge set, not of any one
		// owner, so carrying a subset produced a different multiset than a
		// full rebuild.
		if e.Reason == core.ReasonDecorator {
			continue
		}
		if e.Reason == core.ReasonCrossArtifact || oldImplicit[e.From+"\x00"+e.To] {
			continue // regenerated globally with the post-call builders
		}
		if e.Source == core.EvidenceSourceNative && nativeAnalyzedDirs[fileDirOfNode(e.From)] {
			continue
		}
		from, ok := normalize(e.From)
		if !ok {
			continue
		}
		to, ok := normalize(e.To)
		if !ok {
			continue
		}
		e.From, e.To = from, to
		prevCalls = append(prevCalls, e)
	}

	// calls + decorators, owner-scoped. An owner's edges are a pure function
	// of inputs the affected-set rules cover, so keeping unaffected owners'
	// previous edges verbatim reproduces the full rebuild's multiset.
	affectedSyms := make([]core.SymbolRecord, 0, len(affected))
	for i := range symbols {
		if affected[symbols[i].ID] {
			affectedSyms = append(affectedSyms, symbols[i])
		}
	}
	callsNew := scopedCalls(idx, affectedSyms, sat)

	keptCalls := make([]core.Edge, 0, len(prevCalls))
	for _, e := range prevCalls {
		if !affected[e.From] { // endpoints already normalized to current IDs
			keptCalls = append(keptCalls, e)
		}
	}
	allCalls := make([]core.Edge, 0, len(keptCalls)+len(callsNew))
	allCalls = append(allCalls, keptCalls...)
	allCalls = append(allCalls, callsNew...)
	// Decorators over the FULL symbol and call sets, exactly as BuildEdges
	// does. buildDecoratorEdges emits two families: wrapper->wrapped (from
	// annotations) and caller->wrapper for every call edge into a wrapped
	// symbol. Scoping it to affectedSyms/callsNew could only regenerate the
	// second family for callers in the affected set, while the carry path
	// had already dropped the previous edge because the wrapper's ID turned
	// over — so editing the file that DEFINES a decorator silently lost
	// every caller->wrapper edge. Equivalence with a full rebuild is the
	// contract this function owes.
	decoAll := buildDecoratorEdges(idx, symbols, allCalls)
	allCalls = append(allCalls, decoAll...)
	edges = append(edges, allCalls...)
	tick("delta-calls")
	post := append(buildFrameworkEdges(idx, symbols), buildImplicitSuperCalls(idx, symbols)...)
	edges = append(edges, post...)
	for _, e := range post {
		postOwners[e.From] = true
	}
	tick("delta-post-call")
	// Owners whose post-call edges were dropped or regenerated get their
	// stored rows rewritten from memory, like recomputed owners.
	metaOwners := make(map[string]bool, len(affected)+len(postOwners))
	for id := range affected {
		metaOwners[id] = true
	}
	for id := range postOwners {
		metaOwners[id] = true
	}
	return dropGuessesIntoCompilerDeclared(symbols, edges), buildDeltaMeta(symbols, metaOwners, changedFiles, nativeAnalyzedDirs)
}

// previousImplicitSuperKeys returns the "from\x00to" keys the implicit super
// call builder produced for the previous symbol set, recomputed over an
// index of those symbols in store order (the order the build that produced
// them saw). Only Java and C# have implicit super calls.
func previousImplicitSuperKeys(prevSymbols []core.SymbolRecord) map[string]bool {
	keys := map[string]bool{}
	jvm := false
	for i := range prevSymbols {
		if l := prevSymbols[i].Language; l == "java" || l == "csharp" {
			jvm = true
			break
		}
	}
	if !jvm {
		return keys
	}
	ordered := append([]core.SymbolRecord(nil), prevSymbols...)
	sort.Slice(ordered, func(a, b int) bool {
		x, y := &ordered[a], &ordered[b]
		if x.FilePath != y.FilePath {
			return x.FilePath < y.FilePath
		}
		if x.Span.Start != y.Span.Start {
			return x.Span.Start < y.Span.Start
		}
		return x.ID < y.ID
	})
	for _, e := range buildImplicitSuperCalls(newEdgeIndex(ordered), ordered) {
		keys[e.From+"\x00"+e.To] = true
	}
	return keys
}

// callsClassOf reports whether caller has a call site naming the class whose
// constructor target is (a `new Target()`), the one way the call pass can
// emit the same edge key as an implicit super call.
func callsClassOf(caller *core.SymbolRecord, target string) bool {
	class := target
	if i := strings.Index(class, "::"); i >= 0 {
		class = class[i+2:]
	}
	if i := strings.LastIndexByte(class, '@'); i >= 0 {
		class = class[:i]
	}
	if i := strings.LastIndexByte(class, '.'); i >= 0 {
		class = class[:i] // Outer.Base.Base -> Outer.Base
	}
	if i := strings.LastIndexByte(class, '.'); i >= 0 {
		class = class[i+1:]
	}
	for _, cs := range caller.CallSites {
		if _, n := splitCallSiteName(cs.Callee); n == class {
			return true
		}
	}
	return false
}

// buildDeltaMeta assembles the store-splice write-set metadata: owners in
// UNCHANGED files whose rows must be replaced (changed-file rows are already
// handled by the per-file deletes in the persist phase).
func buildDeltaMeta(symbols []core.SymbolRecord, affected map[string]bool, changedFiles, nativeAnalyzedDirs map[string]bool) *DeltaMeta {
	ownersOutsideChanged := make(map[string]bool, len(affected))
	for i := range symbols {
		s := &symbols[i]
		if changedFiles[s.FilePath] {
			continue
		}
		if affected[s.ID] {
			ownersOutsideChanged[s.ID] = true
		}
	}
	return &DeltaMeta{
		AffectedOwners:     ownersOutsideChanged,
		ChangedFiles:       changedFiles,
		NativeAnalyzedDirs: nativeAnalyzedDirs,
	}
}

// contentIdentityKey captures everything call/test resolution can read from a
// symbol EXCEPT its ID and source spans (IDs embed the file blob SHA and
// turn over on every edit; spans shift under comment/whitespace edits; edges
// carry neither). Two symbols with equal keys resolve identically.
// identityText is the part of a symbol's source its edges depend on. A Java
// type's edges read only its top-level text (header, field declarations:
// javaFieldRe runs over classBody) and its own call sites, never the bodies
// of its methods, which are symbols of their own. Keying the type on its
// whole RawText marked it changed on every method-body edit, put its name in
// the delta, and sent jackson's ObjectMapper edits to a full edge rebuild
// (24k of 29k symbols affected, 5-8s per edit, 2026-10-14).
func identityText(s *core.SymbolRecord) string {
	switch s.Language {
	case "java", "typescript", "tsx", "javascript":
		// TS/JS class fields are read from the top-level text too
		// (tsClassBodyFieldTypes skips nested bodies; constructors are
		// symbols of their own).
		switch s.Kind {
		case core.KindClass, core.KindInterface, core.KindEnum:
			// classBody blanks member bodies in place; whitespace carries
			// no meaning in Java, so the blanks of an edited body (more or
			// fewer lines) must not count.
			return strings.Join(strings.Fields(classBody(nil, s)), " ")
		}
	}
	return s.RawText
}

func contentIdentityKey(s *core.SymbolRecord) string {
	var b strings.Builder
	b.WriteString(s.FilePath)
	b.WriteByte(0)
	b.WriteString(s.Language)
	b.WriteByte(0)
	b.WriteString(string(s.Kind))
	b.WriteByte(0)
	b.WriteString(s.Name)
	b.WriteByte(0)
	b.WriteString(s.QualifiedName)
	b.WriteByte(0)
	b.WriteString(s.ParentSymbol)
	b.WriteByte(0)
	b.WriteString(s.Signature)
	b.WriteByte(0)
	b.WriteString(identityText(s))
	b.WriteByte(0)
	if s.Exports {
		b.WriteByte(1)
	}
	for _, imp := range s.Imports {
		b.WriteString(importKey(imp))
		b.WriteByte(1)
	}
	b.WriteByte(0)
	for _, cs := range s.CallSites {
		b.WriteString(cs.Callee)
		b.WriteByte(1) // Line excluded: resolution reads Callee/Argc only
		b.WriteString(fmt.Sprint(cs.Argc))
		b.WriteByte(2)
	}
	b.WriteByte(0)
	for _, as := range s.AttrSites {
		b.WriteString(as.Callee)
		b.WriteByte(1)
	}
	b.WriteByte(0)
	for _, a := range s.Annotations {
		b.WriteString(a)
		b.WriteByte(1)
	}
	return b.String()
}

// identityRemap pairs old and new symbols of the changed files by content
// identity. Equal-key groups pair positionally in span order when their
// counts match; everything unpaired on either side is semantically changed.
// Returns oldID→newID for the paired symbols plus the semantic remainder
// (old-side IDs, new-side IDs).
func identityRemap(prevSymbols, symbols []core.SymbolRecord, changedFiles map[string]bool) (map[string]string, map[string]bool, map[string]bool) {
	group := func(list []core.SymbolRecord) map[string][]*core.SymbolRecord {
		out := map[string][]*core.SymbolRecord{}
		for i := range list {
			s := &list[i]
			if changedFiles[s.FilePath] {
				out[contentIdentityKey(s)] = append(out[contentIdentityKey(s)], s)
			}
		}
		for _, g := range out {
			sort.Slice(g, func(a, b int) bool { return g[a].Span.Start < g[b].Span.Start })
		}
		return out
	}
	oldG, newG := group(prevSymbols), group(symbols)

	remap := map[string]string{}
	semanticOld := map[string]bool{}
	semanticNew := map[string]bool{}
	for key, olds := range oldG {
		news := newG[key]
		if len(news) == len(olds) {
			for i := range olds {
				remap[olds[i].ID] = news[i].ID
			}
			continue
		}
		for _, s := range olds {
			semanticOld[s.ID] = true
		}
		for _, s := range news {
			semanticNew[s.ID] = true
		}
	}
	for key, news := range newG {
		if _, seen := oldG[key]; !seen {
			for _, s := range news {
				semanticNew[s.ID] = true
			}
		}
	}
	return remap, semanticOld, semanticNew
}

// bodyOnlyRemap pairs changed functions whose edit is invisible to every
// OTHER symbol's resolution: same declaration (name, kind, qualified name,
// parent, signature, exports, imports, modifiers, type parameters,
// decorators, header text) and the same self./this./cls. member writes,
// differing only in the body. Other files read a function's header
// (parameters, return annotation, arity) but its body only for member
// types (self.x = ..., this.x = new ...), fixtures, and constructors, so
// such an edit changes only the function's OWN outgoing edges. Each pair is
// added to remap (incoming edges follow the new ID) and removed from the
// semantic sets, so neither the import-scope nor the name rule fires for it;
// the returned new IDs must still be re-resolved. Constructors, __init__ and
// fixtures are never paired. The synthetic <top-level> symbol pairs when its
// imports are unchanged: its masked text shifts whenever any body gains a
// line, and no other symbol reads it.
func bodyOnlyRemap(prevSymbols, symbols []core.SymbolRecord, semanticOld, semanticNew map[string]bool, remap map[string]string) map[string]bool {
	group := func(list []core.SymbolRecord, semantic map[string]bool) map[string][]*core.SymbolRecord {
		out := map[string][]*core.SymbolRecord{}
		for i := range list {
			s := &list[i]
			if semantic[s.ID] && bodyOnlyCandidate(s) {
				k := bodyOnlyKey(s)
				out[k] = append(out[k], s)
			}
		}
		for _, g := range out {
			sort.Slice(g, func(a, b int) bool { return g[a].Span.Start < g[b].Span.Start })
		}
		return out
	}
	oldG, newG := group(prevSymbols, semanticOld), group(symbols, semanticNew)
	paired := map[string]bool{}
	for k, olds := range oldG {
		news := newG[k]
		if len(news) != len(olds) {
			continue
		}
		for i := range olds {
			remap[olds[i].ID] = news[i].ID
			delete(semanticOld, olds[i].ID)
			delete(semanticNew, news[i].ID)
			paired[news[i].ID] = true
		}
	}
	return paired
}

// importKey drops the source line from a Python binding entry
// ("@python-binding:112:X=mod#X" -> "@python-binding:X=mod#X"). The line
// only places the binding in a scope by span containment, which a uniform
// shift preserves, but it made every symbol below an inserted line look
// changed (django text.py: 47 symbols, 11,883 callers re-resolved).
// Entries keep their order, and a binding that moves between scopes
// changes the owning function's text or the module's import lines.
func importKey(imp string) string {
	rest, ok := strings.CutPrefix(imp, "@python-binding:")
	if !ok {
		return imp
	}
	if i := strings.IndexByte(rest, ':'); i > 0 {
		if _, err := strconv.Atoi(rest[:i]); err == nil {
			return "@python-binding:" + rest[i+1:]
		}
	}
	return imp
}

func bodyOnlyCandidate(s *core.SymbolRecord) bool {
	if s.Name == "<top-level>" {
		return true
	}
	if s.Kind != core.KindFunction && s.Kind != core.KindMethod {
		return false
	}
	if s.Name == "__init__" || s.Name == "constructor" || strings.HasPrefix(s.Name, "<") {
		return false
	}
	for _, a := range s.Annotations {
		if strings.Contains(a, "fixture") {
			return false
		}
	}
	return true
}

var memberWriteRe = regexp.MustCompile(`\b(?:self|this|cls)\.[A-Za-z_]\w*\s*(?::[^=\n]*)?=[^=]`)

// bodyOnlyKey is everything another symbol's resolution can read from a
// function: its declaration and header, and its member writes.
func bodyOnlyKey(s *core.SymbolRecord) string {
	var b strings.Builder
	for _, v := range []string{s.FilePath, s.Language, string(s.Kind), s.Name, s.QualifiedName, s.ParentSymbol, s.Signature} {
		b.WriteString(v)
		b.WriteByte(0)
	}
	if s.Exports {
		b.WriteByte(1)
	}
	for _, imp := range s.Imports {
		b.WriteString(importKey(imp))
		b.WriteByte(1)
	}
	b.WriteByte(0)
	for _, list := range [][]string{s.Modifiers, s.TypeParameters, s.Annotations} {
		for _, v := range list {
			b.WriteString(v)
			b.WriteByte(1)
		}
		b.WriteByte(0)
	}
	if s.Name == "<top-level>" {
		// Its masked text keeps module-level statements only; the import
		// lines among them decide which bindings are module-scoped.
		for _, line := range strings.Split(s.RawText, "\n") {
			if t := strings.TrimSpace(line); strings.HasPrefix(t, "import ") || strings.HasPrefix(t, "from ") {
				b.WriteString(t)
				b.WriteByte(1)
			}
		}
		return b.String()
	}
	b.WriteString(functionHeader(s))
	b.WriteByte(0)
	for _, m := range memberWriteRe.FindAllString(s.RawText, -1) {
		b.WriteString(strings.Join(strings.Fields(m), " "))
		b.WriteByte(1)
	}
	return b.String()
}

// functionHeader is a function's source up to where its body starts: the
// first line ending in ':' for Python, the first '{' otherwise (or all of it
// when neither is found, which keeps such functions out of body-only pairs
// unless their whole text is unchanged).
func functionHeader(s *core.SymbolRecord) string {
	raw := s.RawText
	if s.Language == "python" {
		for i, line := range strings.Split(raw, "\n") {
			if strings.HasSuffix(strings.TrimRight(line, " \t\r"), ":") {
				return strings.Join(strings.Split(raw, "\n")[:i+1], "\n")
			}
		}
		return raw
	}
	if i := strings.IndexByte(raw, '{'); i >= 0 {
		return raw[:i]
	}
	return raw
}

// fileDirOfNode returns the package dir of the file a node ID is anchored to
// ("path::name@sha" and "file:path" forms; anything else yields "").
func fileDirOfNode(node string) string {
	path := node
	if rest, ok := strings.CutPrefix(node, "file:"); ok {
		path = rest
	} else if i := strings.Index(node, "::"); i >= 0 {
		path = node[:i]
	} else {
		return ""
	}
	return fileDirOf(path)
}

// fileDirOf returns the slash-path directory of a repo-relative file path.
func fileDirOf(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return "."
}

// affectedCallers returns the set of symbol IDs whose call/decorator edges
// must be recomputed. Returns ok=false when a caller's inputs cannot be
// enumerated cheaply (forcing a full rebuild).
func affectedCallers(idx *edgeIndex, symbols []core.SymbolRecord, changedFiles map[string]bool, nameDelta map[string]bool) (map[string]bool, bool) {
	affected := map[string]bool{}
	for i := range symbols {
		s := &symbols[i]
		if changedFiles[s.FilePath] {
			affected[s.ID] = true
			continue
		}
		// Non-AST-language symbols resolve through the regex fallback over
		// raw text — their reference set is not cheaply enumerable, so they
		// are always re-resolved (they are rare; whole-repo-scope languages
		// are additionally caught by the scope rule below).
		if !astCallSiteLanguages[s.Language] {
			affected[s.ID] = true
			continue
		}
		// Scope rule: resolution only reads symbols in importedFiles(file),
		// so a change to any file in scope re-resolves the caller.
		scope := idx.importedFiles(s.FilePath)
		inScope := false
		for cf := range changedFiles {
			if _, ok := scope[cf]; ok {
				inScope = true
				break
			}
		}
		if inScope {
			affected[s.ID] = true
			continue
		}
		// Name rule: dispatch/interface-satisfaction resolution can bind a
		// call site to implementations OUTSIDE the caller's file scope, so a
		// caller referencing any name whose meaning changed is re-resolved
		// even when the changed file is out of scope.
		if callSitesTouchNames(s.CallSites, nameDelta) || callSitesTouchNames(s.AttrSites, nameDelta) {
			affected[s.ID] = true
			continue
		}
		// TS member reads/writes (tsMemberRefEdges) come from the body text,
		// not from sites: `inst._zod.parse = wrapped` re-binds when a `_zod`
		// or `parse` declaration changes anywhere (fuzz 2026-10-16: a new
		// file declaring another `_zod` left zod memoizer's write edges stale).
		if tsFamilyLang(s.Language) && dottedTextTouchesNames(s.RawText, nameDelta) {
			affected[s.ID] = true
		}
	}
	return affected, true
}

// reachedThroughRemoved returns the callers that had a removed file in scope.
// The scope rule above asks the current index, where a removed file is in
// nobody's scope any more: an importer kept the calls it had resolved
// through a deleted barrel file (export * from './util').
func reachedThroughRemoved(prevSymbols, symbols []core.SymbolRecord, changedFiles map[string]bool) map[string]bool {
	removed := map[string]bool{}
	for i := range prevSymbols {
		if f := prevSymbols[i].FilePath; changedFiles[f] {
			removed[f] = true
		}
	}
	for i := range symbols {
		delete(removed, symbols[i].FilePath)
	}
	if len(removed) == 0 {
		return nil
	}
	before := newEdgeIndex(prevSymbols)
	reached := map[string]bool{} // file -> it had a removed file in scope
	out := map[string]bool{}
	for i := range symbols {
		f := symbols[i].FilePath
		hit, known := reached[f]
		if !known {
			if _, existed := before.byFile[f]; existed {
				scope := before.importedFiles(f)
				for r := range removed {
					if _, ok := scope[r]; ok {
						hit = true
						break
					}
				}
			}
			reached[f] = hit
		}
		if hit {
			out[symbols[i].ID] = true
		}
	}
	return out
}

// dottedTextTouchesNames reports whether any segment of a dotted chain in
// text (`a.b.c`) is in the lowercased name-delta set.
func dottedTextTouchesNames(text string, nameDelta map[string]bool) bool {
	if len(nameDelta) == 0 || !strings.Contains(text, ".") {
		return false
	}
	for _, chain := range tsDottedChainRe.FindAllString(text, -1) {
		for _, seg := range strings.Split(chain, ".") {
			if nameDelta[strings.ToLower(strings.TrimSpace(seg))] {
				return true
			}
		}
	}
	return false
}

// callSitesTouchNames reports whether any site's callee (bare name, method
// name, or receiver qualifier) appears in the lowercased name-delta set.
func callSitesTouchNames(sites []core.CallSite, nameDelta map[string]bool) bool {
	for _, cs := range sites {
		q, n := splitCallSiteName(cs.Callee)
		if nameDelta[strings.ToLower(n)] {
			return true
		}
		if q != "" {
			// The qualifier may itself be dotted (pkg.recv.method); any
			// segment matching a changed name re-resolves the caller.
			for _, seg := range strings.Split(q, ".") {
				if nameDelta[strings.ToLower(seg)] {
					return true
				}
			}
		}
	}
	return false
}

// splitCallSiteName splits "recv.method" into ("recv", "method"); bare names
// return ("", name).
func splitCallSiteName(callee string) (string, string) {
	for i := len(callee) - 1; i >= 0; i-- {
		if callee[i] == '.' {
			return callee[:i], callee[i+1:]
		}
	}
	return "", callee
}

// scopedCalls is buildCalls restricted to the given symbols (the full index
// still provides global resolution context). Mirrors buildCalls' parallel
// structure and ordering guarantees.
func scopedCalls(idx *edgeIndex, symbols []core.SymbolRecord, sat *interfaceSatisfaction) []core.Edge {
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
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range taskCh {
				results[i] = resolveCallEdges(idx, symbols[i], sat)
			}
		}()
	}
	for i := range symbols {
		taskCh <- i
	}
	close(taskCh)
	wg.Wait()
	var edges []core.Edge
	for _, r := range results {
		edges = append(edges, r...)
	}
	return edges
}

// resolverMarker reports a marker the call pass itself emits per owner
// (Python function-value flow, pyvalueflow.go; library references in Rust,
// Kotlin, PHP and C#, importrefs.go): carried for unaffected owners exactly
// like their calls. A native analyzer's markers travel with its rows.
func resolverMarker(e core.Edge) bool {
	return core.IsMarkerEdge(e.Type) && e.Source != core.EvidenceSourceNative
}
