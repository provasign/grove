package graph

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/provasign/grove/internal/core"
)

type CodeGraph struct {
	// markers are the stored per-symbol records (core.IsMarkerEdge), kept
	// out of the edge list and its indexes.
	markers []core.Edge
	// contracts: method ID -> library interfaces it fulfils
	// (core.EdgeExternalContract).
	contracts    map[string][]string
	mu           sync.RWMutex
	symbols      map[string]core.SymbolRecord
	edges        []core.Edge
	all          []core.Edge // edges, then markers (setEdges)
	filesIndexed int
	// generation names the store state this graph was made from
	// (SetGeneration); another process may have changed the store since.
	generation string

	// inbound maps node ID → indices into edges whose To is that node, so
	// BFS traversals (Impact, TestsFor) are O(V+E) instead of scanning the
	// whole edge list once per visited node. outbound is the mirror index
	// (node ID → indices whose From is that node) for downward walks
	// (ChangeImpact's contains/supertype traversals).
	inbound  map[string][]int
	outbound map[string][]int

	// byName maps an exact symbol Name to the IDs carrying it, SORTED. Every
	// change-set query starts by finding the symbols with a given name, and
	// each of those scans used to walk all 70k+ symbols in map order — then
	// sort the result to undo the map's randomness. The index does both once
	// per install instead of once per query.
	byName map[string][]string

	// memberScanner lists source occurrences of a data member's name for
	// field/variable change impact (see memberimpact.go). Nil in graphs
	// built without source access; member queries then say so.
	memberScanner MemberScanner
	// jsExportScanner finds TS/JS export-specifier lines (re-export
	// barrels) for function change impact (see reexports.go).
	jsExportScanner JSExportScanner
}

func New() *CodeGraph {
	return &CodeGraph{symbols: map[string]core.SymbolRecord{}}
}

func (g *CodeGraph) Replace(symbols []core.SymbolRecord, filesIndexed int) {
	g.ReplaceWithEdges(symbols, nil, filesIndexed)
}

func (g *CodeGraph) ReplaceWithEdges(symbols []core.SymbolRecord, extraEdges []core.Edge, filesIndexed int) {
	g.ReplaceWithEdgesProgress(symbols, extraEdges, filesIndexed, nil)
}

// ReplaceWithEdgesProgress is ReplaceWithEdges reporting edge-construction
// progress through report (nil for none); see ProgressFunc.
func (g *CodeGraph) ReplaceWithEdgesProgress(symbols []core.SymbolRecord, extraEdges []core.Edge, filesIndexed int, report ProgressFunc) {
	g.install(symbols, mergeEdges(BuildEdgesWithProgress(symbols, report), extraEdges), filesIndexed)
}

// ReplaceWithBaseEdges installs a precomputed BASE edge set (a
// BuildEdges/BuildEdgesDelta output) merged with native analyzer edges —
// the incremental counterpart of ReplaceWithEdges, which computes the base
// itself.
func (g *CodeGraph) ReplaceWithBaseEdges(symbols []core.SymbolRecord, base, extraEdges []core.Edge, filesIndexed int) {
	tick := edgeTimer()
	merged := mergeEdges(base, extraEdges)
	tick("merge-native")
	g.install(symbols, merged, filesIndexed)
}

// ReplaceWithStoredEdges installs a previously-computed edge set verbatim —
// the edges persisted by the last index are already the merged
// (baseline + native) set, so rehydration must not pay the BuildEdges cost
// again. Databases written before edges were persisted (symbols but no
// edges) fall back to a full rebuild.
func (g *CodeGraph) ReplaceWithStoredEdges(symbols []core.SymbolRecord, edges []core.Edge, filesIndexed int) {
	if len(edges) == 0 && len(symbols) > 0 {
		g.ReplaceWithEdges(symbols, nil, filesIndexed)
		return
	}
	g.install(symbols, append([]core.Edge(nil), edges...), filesIndexed)
}

func (g *CodeGraph) install(symbols []core.SymbolRecord, edges []core.Edge, filesIndexed int) {
	tick := edgeTimer()
	defer tick("install-maps")
	// Canonical edge order: the edge slice determines adjacency-iteration
	// order and thus every order-sensitive query surface. Sorting makes the
	// installed state a pure function of the edge SET — identical whether the
	// set was produced by a full rebuild or an incremental delta, and
	// identical run to run.
	sort.Slice(edges, func(i, j int) bool {
		a, b := &edges[i], &edges[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		if a.To != b.To {
			return a.To < b.To
		}
		if a.Confidence != b.Confidence {
			return a.Confidence > b.Confidence
		}
		return a.Source < b.Source
	})
	tick("install-sort")

	g.mu.Lock()
	defer g.mu.Unlock()

	g.symbols = make(map[string]core.SymbolRecord, len(symbols))
	g.byName = make(map[string][]string, len(symbols))
	for _, s := range symbols {
		g.symbols[s.ID] = s
		g.byName[s.Name] = append(g.byName[s.Name], s.ID)
	}
	for _, ids := range g.byName {
		sort.Strings(ids)
	}
	// Legacy stores may still carry persisted "tests" rows from before the
	// heuristic test-coverage edges were removed; drop them BEFORE the
	// inbound/outbound indexes are built so no consumer sees the dead edge
	// type and the indexes stay aligned.
	{
		kept := edges[:0]
		for _, e := range edges {
			if e.Type != core.EdgeTests {
				kept = append(kept, e)
			}
		}
		edges = kept
	}
	{
		kept := edges[:0]
		var markers []core.Edge
		contracts := map[string][]string{}
		for _, e := range edges {
			if core.IsMarkerEdge(e.Type) {
				markers = append(markers, e)
				if e.Type == core.EdgeExternalContract && e.Lines != "" {
					contracts[e.From] = strings.Split(e.Lines, ",")
				}
				continue
			}
			kept = append(kept, e)
		}
		g.contracts = contracts
		g.setEdges(kept, markers)
	}
	g.filesIndexed = filesIndexed
	// inbound and outbound key disjoint fields, so the two index builds are
	// independent — build them concurrently (2x on the multi-million-edge
	// installs that dominate monorepo deltas).
	g.inbound = make(map[string][]int, len(g.edges))
	g.outbound = make(map[string][]int, len(g.edges))
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range g.edges {
			g.inbound[g.edges[i].To] = append(g.inbound[g.edges[i].To], i)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range g.edges {
			g.outbound[g.edges[i].From] = append(g.outbound[g.edges[i].From], i)
		}
	}()
	wg.Wait()

}

// setEdges installs the graph's edges and marker records in one array, the
// markers after the edges: the graph is traversed by the first part alone,
// and the next incremental build reads the whole without a copy
// (BaselineRef). edges and markers come from one slice filtered in place, so
// its array has room for both. Callers hold g.mu.
func (g *CodeGraph) setEdges(edges, markers []core.Edge) {
	n := len(edges)
	all := append(edges, markers...)
	g.all = all
	g.edges = all[:n:n]
	g.markers = all[n:]
}

// SetGeneration records which state of the store the graph was made from
// (see index.Indexer.Generation).
func (g *CodeGraph) SetGeneration(gen string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.generation = gen
}

// Generation is what SetGeneration recorded, "" when nothing was.
func (g *CodeGraph) Generation() string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.generation
}

// idsNamed returns the IDs of every symbol whose Name is exactly name, in
// sorted order. Callers must hold at least a read lock.
func (g *CodeGraph) idsNamed(name string) []string { return g.byName[name] }

// mergeEdges overlays native analyzer edges onto baseline graph edges. For a
// duplicate (from, type, to), the higher-confidence edge wins; native evidence
// wins exact ties so its stronger provenance is not discarded.
func mergeEdges(base, enriched []core.Edge) []core.Edge {
	type key struct {
		from string
		to   string
		typ  core.EdgeType
	}
	ordered := make([]key, 0, len(base)+len(enriched))
	byKey := make(map[key]core.Edge, len(base)+len(enriched))
	add := func(edge core.Edge) {
		if edge.Type == core.EdgeCalls && (edge.Reason == core.ReasonFuncField ||
			edge.Reason == core.ReasonDispatch && edge.Source == core.EvidenceSourceNative) {
			return // regenerated below from the markers (funcFieldEdges, externalIfaceEdges)
		}
		if edge.Source == "" {
			edge.Source = core.EvidenceSourceUnknown
		}
		k := key{from: edge.From, to: edge.To, typ: edge.Type}
		existing, ok := byKey[k]
		if !ok {
			ordered = append(ordered, k)
			byKey[k] = edge
			return
		}
		if core.EdgeWinsMerge(edge, existing) {
			byKey[k] = edge
		}
	}
	for _, edge := range base {
		add(edge)
	}
	for _, edge := range enriched {
		add(edge)
	}
	// A Go call the type checker resolved outranks name-narrowed guesses for
	// the same callee name from the same caller (gin wide bed 2026-09-27:
	// TestUriBinding's `b := Uri; b.Name()` resolved natively to
	// BindingUri/uriBinding.Name while astkit also bound all 13 Binding
	// implementers). A guess survives when it could still be right:
	//   - its qualified name is one the checker resolved (Go build-tag
	//     twins: binding.go / binding_nomsgpack.go both declare validate);
	//   - the call dispatched through an interface the guess's type
	//     implements (the checker's implementer list can be partial: gin
	//     json.API.Unmarshal named only a test type, not jsonApi);
	//   - the checker named no concrete target at all.
	type calleeSet struct {
		quals, ifaceOwners map[string]bool
		// files holds, per resolved qualified name, the files of the
		// targets: a same-named declaration in another file is a build-tag
		// twin (kept); one in the same file is an overload the checker did
		// not pick (gson value(1) -> value(long), not value(float)).
		files  map[string]map[string]bool
		static bool // a direct, non-dispatch concrete resolution
		// positions holds every call position ("line:col") the checker
		// resolved for this callee name from this caller.
		positions map[string]bool
	}
	resolved := map[string]map[string]*calleeSet{} // caller -> callee name -> native targets
	implements := map[string]map[string]bool{}     // type qual -> interface quals
	for _, k := range ordered {
		e := byKey[k]
		if e.Type == core.EdgeImplements {
			from, _ := symbolQual(e.From)
			to, _ := symbolQual(e.To)
			if implements[from] == nil {
				implements[from] = map[string]bool{}
			}
			implements[from][to] = true
		}
		if e.Type != core.EdgeCalls || e.Source != core.EvidenceSourceNative || !compilerResolvedNode(e.From) {
			continue
		}
		byName := resolved[e.From]
		if byName == nil {
			byName = map[string]*calleeSet{}
			resolved[e.From] = byName
		}
		name := calleeNameOf(e.To)
		set := byName[name]
		if set == nil {
			set = &calleeSet{quals: map[string]bool{}, ifaceOwners: map[string]bool{}, files: map[string]map[string]bool{}, positions: map[string]bool{}}
			byName[name] = set
		}
		for _, pos := range strings.Split(e.Lines, ",") {
			if pos != "" {
				set.positions[pos] = true
			}
		}
		qual, anchor := symbolQual(e.To)
		set.quals[qual] = true
		if set.files[qual] == nil {
			set.files[qual] = map[string]bool{}
		}
		toFile, _, _ := strings.Cut(e.To, "::")
		set.files[qual][toFile] = true
		if anchor {
			set.ifaceOwners[qualOwner(qual)] = true
		} else if e.Reason != core.ReasonMethodSet {
			set.static = true
		}
	}
	// Go type references the checker resolved, per referencing symbol and
	// type name: the directories (packages) of the resolved types. A
	// name-matched reference from the same symbol to a same-named type in
	// another package is ruled out: graphui's own Server methods were also
	// linked to httpapi.Server, a false graphui -> httpapi dependency in
	// prism map and arch (2026-11-22). In Java the type itself has to be the
	// one javac found: modules hold copies of a class, and one file several
	// local classes of a name.
	// That holds for its parents as well, apart from what it only uses.
	typeKey := func(e core.Edge) (string, bool) {
		switch e.Type {
		case core.EdgeUsesType:
			return e.From, goSymbolID(e.From) || javaSymbolID(e.From)
		case core.EdgeExtends, core.EdgeImplements:
			return "parent\x00" + e.From, javaSymbolID(e.From)
		}
		return "", false
	}
	typePlace := func(from, to string) string {
		if javaSymbolID(from) {
			return to
		}
		toFile, _, _ := strings.Cut(to, "::")
		return path.Dir(toFile)
	}
	typeDirs := map[string]map[string]map[string]bool{}
	for _, k := range ordered {
		e := byKey[k]
		from, ok := typeKey(e)
		if !ok || e.Source != core.EvidenceSourceNative {
			continue
		}
		byName := typeDirs[from]
		if byName == nil {
			byName = map[string]map[string]bool{}
			typeDirs[from] = byName
		}
		name := calleeNameOf(e.To)
		if byName[name] == nil {
			byName[name] = map[string]bool{}
		}
		byName[name][typePlace(e.From, e.To)] = true
	}
	typeRuledOut := func(e core.Edge) bool {
		from, ok := typeKey(e)
		if !ok {
			return false
		}
		dirs := typeDirs[from][calleeNameOf(e.To)]
		if dirs == nil {
			return false
		}
		return !dirs[typePlace(e.From, e.To)]
	}
	marked := resolvedCallMarks(byKey, ordered)
	superseded := func(e core.Edge) bool {
		if marked.covers(e) {
			return true
		}
		set := resolved[e.From][calleeNameOf(e.To)]
		if set == nil {
			return false
		}
		qual := calleeQualOf(e.To)
		if set.quals[qual] {
			toFile, _, _ := strings.Cut(e.To, "::")
			if set.files[qual][toFile] {
				return true // same file: an overload the checker did not pick
			}
			// Another file in a resolved target's directory is a build-tag
			// twin in the same package: kept. A same-named method in
			// another directory is another package's type (prism graphui
			// and httpapi Server.Handler, 2026-11-22): dropped where the
			// checker resolved every one of the guess's call positions to
			// something else, kept where it saw none of them (code under a
			// disabled build tag or cfg).
			for f := range set.files[qual] {
				if path.Dir(f) == path.Dir(toFile) {
					return false
				}
			}
			return positionsResolved(e.Lines, set.positions)
		}
		if len(set.ifaceOwners) > 0 {
			for iface := range set.ifaceOwners {
				if implements[qualOwner(qual)][iface] {
					return false
				}
			}
			return true
		}
		// No dispatch: a static resolution names the target; the interface
		// member itself (owner an interface we saw no anchor for) does not.
		return set.static
	}
	out := make([]core.Edge, 0, len(ordered))
	// joined: what the markers say where a guess for the same pair exists.
	// The guess stands for both, unless it is dropped below: gin's
	// w.Header() on an http.ResponseWriter reaches the test's mockWriter,
	// and with the guess went the edge.
	joined := map[key]core.Edge{}
	for _, e := range append(funcFieldEdges(byKey, ordered), externalIfaceEdges(byKey, ordered)...) {
		k := key{from: e.From, to: e.To, typ: e.Type}
		if _, exists := byKey[k]; !exists {
			byKey[k] = e
			out = append(out, e)
		} else if _, dup := joined[k]; !dup {
			joined[k] = e
		}
	}
	for _, k := range ordered {
		e := byKey[k]
		// Only a guess the compiler contradicts is dropped. rust-analyzer
		// analyzes the code active under the default features, so a call in
		// a #[cfg(...)]-disabled block (tokio's io-uring fs paths: 7 of 9
		// Handle::try_current callers) has only the parser's resolution;
		// dropping every guess in an analyzed file lost those callers.
		if e.Type == core.EdgeCalls && e.Source != core.EvidenceSourceNative && superseded(e) {
			if j, ok := joined[k]; ok {
				out = append(out, j)
			}
			continue
		}
		if e.Source != core.EvidenceSourceNative && typeRuledOut(e) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// funcFieldEdges joins the function-field markers: a call through field F
// (core.EdgeFuncFieldCall) reaches every function stored into F
// (core.EdgeFuncFieldStore). cobra: c.Args(c, args) runs NoArgs, stored by
// `Args: NoArgs` elsewhere (oracle review 2026-10-15).
func funcFieldEdges[K comparable](byKey map[K]core.Edge, order []K) []core.Edge {
	type stored struct {
		to     string
		source core.EvidenceSource
	}
	stores := map[string][]stored{}
	type site struct{ caller, pos, bind string }
	calls := map[string][]site{}
	links := map[string][]string{} // dst slot -> src slots
	for _, k := range order {
		e := byKey[k]
		switch e.Type {
		case core.EdgeFuncFieldStore:
			// One record per (storer, function): every slot it stores the
			// function into, comma-separated.
			for _, key := range strings.Split(e.Lines, ",") {
				if key != "" {
					stores[key] = append(stores[key], stored{e.To, e.Source})
				}
			}
		case core.EdgeFuncFieldCall:
			for _, part := range strings.Split(e.Lines, ",") {
				if i := strings.LastIndexByte(part, '@'); i > 0 {
					// "key@pos" or "key@pos^bind": a call whose arguments
					// were also stored under slot@@bind variants.
					pos, bind, _ := strings.Cut(part[i+1:], "^")
					calls[part[:i]] = append(calls[part[:i]], site{e.From, pos, bind})
				}
			}
		case core.EdgeFuncSlotFlow:
			for _, part := range strings.Split(e.Lines, ",") {
				if dst, src, ok := strings.Cut(part, "<-"); ok && dst != "" && src != "" {
					links[dst] = append(links[dst], src)
				}
			}
		}
	}
	if len(stores) == 0 || len(calls) == 0 {
		return nil
	}
	// A slot holds what was stored into it and into every slot linked to it,
	// transitively (cycles are fine: each slot is visited once per closure).
	// At a call bound to a site, a parameter slot's site variant
	// (slot@@site) replaces the slot: a function returning its argument
	// hands back that call's argument, not every caller's.
	closure := func(key, bind string) []stored {
		seen := map[string]bool{key: true}
		queue := []string{key}
		var out []stored
		for len(queue) > 0 {
			k := queue[0]
			queue = queue[1:]
			if bind != "" && strings.Contains(k, "#p:") {
				// A parameter at a bound call is that call's argument only;
				// none recorded means no function was passed there.
				k = k + "@@" + bind
			}
			out = append(out, stores[k]...)
			for _, src := range links[k] {
				if !seen[src] {
					seen[src] = true
					queue = append(queue, src)
				}
			}
		}
		return out
	}
	type pair struct{ from, to string }
	lines := map[pair][]string{}
	sources := map[pair]core.EvidenceSource{}
	var order2 []pair
	for field, sites := range calls {
		for _, s := range sites {
			for _, target := range closure(field, s.bind) {
				if s.caller == target.to {
					continue
				}
				p := pair{s.caller, target.to}
				if _, seen := lines[p]; !seen {
					order2 = append(order2, p)
					sources[p] = target.source
				} else if target.source == core.EvidenceSourceNative {
					sources[p] = target.source
				}
				lines[p] = append(lines[p], s.pos)
			}
		}
	}
	sort.Slice(order2, func(i, j int) bool {
		if order2[i].from != order2[j].from {
			return order2[i].from < order2[j].from
		}
		return order2[i].to < order2[j].to
	})
	out := make([]core.Edge, 0, len(order2))
	for _, p := range order2 {
		pos := lines[p]
		sort.Strings(pos)
		conf := 0.9
		if sources[p] != core.EvidenceSourceNative {
			conf = 0.75 // a value-flow guess, not a compiler's
		}
		out = append(out, core.Edge{From: p.from, To: p.to, Type: core.EdgeCalls, Confidence: conf,
			Source: sources[p], Reason: core.ReasonFuncField, Lines: strings.Join(uniqueSortedStrings(pos), ",")})
	}
	return out
}

// externalIfaceEdges joins calls through a library interface's method
// (core.EdgeExternalIfaceCall: render's w.Write on an http.ResponseWriter)
// with the project's methods whose external contract lists that interface
// (core.EdgeExternalContract: gin's responseWriter.Write), as dispatch
// edges: the call may run that method. Built from markers alone, so a full
// and an incremental index agree.
func externalIfaceEdges[K comparable](byKey map[K]core.Edge, order []K) []core.Edge {
	type site struct{ caller, pos string }
	calls := map[string][]site{} // "pkg.Iface.Method" -> sites
	implementers := map[string][]string{}
	for _, k := range order {
		e := byKey[k]
		switch e.Type {
		case core.EdgeExternalIfaceCall:
			for _, part := range strings.Split(e.Lines, ",") {
				if method, pos, ok := strings.Cut(part, "@"); ok {
					calls[method] = append(calls[method], site{e.From, pos})
				}
			}
		case core.EdgeExternalContract:
			name := calleeNameOf(e.From)
			for _, iface := range strings.Split(e.Lines, ",") {
				if iface != "" && iface != "error" {
					implementers[iface+"."+name] = append(implementers[iface+"."+name], e.From)
				}
			}
		}
	}
	if len(calls) == 0 || len(implementers) == 0 {
		return nil
	}
	type pair struct{ from, to string }
	lines := map[pair][]string{}
	var pairs []pair
	for method, sites := range calls {
		for _, target := range implementers[method] {
			for _, s := range sites {
				if s.caller == target {
					continue
				}
				p := pair{s.caller, target}
				if _, seen := lines[p]; !seen {
					pairs = append(pairs, p)
				}
				lines[p] = append(lines[p], s.pos)
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].from != pairs[j].from {
			return pairs[i].from < pairs[j].from
		}
		return pairs[i].to < pairs[j].to
	})
	out := make([]core.Edge, 0, len(pairs))
	for _, p := range pairs {
		pos := lines[p]
		sort.Strings(pos)
		out = append(out, core.Edge{From: p.from, To: p.to, Type: core.EdgeCalls, Confidence: 0.7,
			Source: core.EvidenceSourceNative, Reason: core.ReasonDispatch, Lines: strings.Join(uniqueSortedStrings(pos), ",")})
	}
	return out
}

func uniqueSortedStrings(in []string) []string {
	out := in[:0]
	for i, s := range in {
		if i == 0 || s != in[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// callMarks holds, per caller and callee name, the call positions a
// compiler pass resolved to no other indexed symbol (core.EdgeResolvedCalls).
type callMarks map[string]map[string]map[string]bool

func resolvedCallMarks[K comparable](byKey map[K]core.Edge, order []K) callMarks {
	m := callMarks{}
	for _, k := range order {
		e := byKey[k]
		// A call through a library interface (resp.Body.Close() on an
		// io.ReadCloser) is resolved too: its name-matched guess onto a
		// project method of the same name is wrong (prism assist
		// postJSON -> ollamaProvider.Close, 2026-11-22). A project method
		// that does fulfil the interface still arrives as a dispatch edge
		// built from these same records (externalIfaceEdges).
		external := e.Type == core.EdgeExternalIfaceCall
		if (e.Type != core.EdgeResolvedCalls && !external) || e.Lines == "" {
			continue
		}
		byName := m[e.From]
		if byName == nil {
			byName = map[string]map[string]bool{}
			m[e.From] = byName
		}
		for _, part := range strings.Split(e.Lines, ",") {
			name, pos, ok := strings.Cut(part, "@")
			if !ok || name == "" || pos == "" {
				continue
			}
			if external {
				name = name[strings.LastIndexByte(name, '.')+1:] // io.ReadCloser.Close -> Close
			}
			if byName[name] == nil {
				byName[name] = map[string]bool{}
			}
			byName[name][pos] = true
		}
	}
	return m
}

// covers reports whether every call position of the guessed edge e is one
// the compiler resolved elsewhere for the same name: gin's
// c.Request.Header.Get(key) is net/http's Header.Get, not Context.Get, and
// commons-lang's isAssignable recursing is not a call to its overloads.
// A guess without positions is never covered.
func (m callMarks) covers(e core.Edge) bool {
	if len(m) == 0 || e.Lines == "" {
		return false
	}
	set := m[e.From][calleeNameOf(e.To)]
	if set == nil {
		return false
	}
	for _, pos := range strings.Split(e.Lines, ",") {
		if set[pos] {
			continue
		}
		line, _, hasCol := strings.Cut(pos, ":")
		if hasCol && set[line] {
			continue // the compiler gave no column
		}
		if !hasCol && markedOnLine(set, line) {
			// The guess gave no column (zod default.test.ts: result1.get
			// guessed $ZodRegistry.get at 358; tsc resolved Map.get at 358:18).
			continue
		}
		return false
	}
	return true
}

// positionsResolved reports whether the guess names call positions and the
// checker resolved every one of them.
func positionsResolved(lines string, resolved map[string]bool) bool {
	if lines == "" || len(resolved) == 0 {
		return false
	}
	for _, pos := range strings.Split(lines, ",") {
		if !resolved[pos] {
			return false
		}
	}
	return true
}

// markedOnLine reports whether set holds a position on line ("line" or
// "line:col").
func markedOnLine(set map[string]bool, line string) bool {
	if set[line] {
		return true
	}
	for p := range set {
		if l, _, ok := strings.Cut(p, ":"); ok && l == line {
			return true
		}
	}
	return false
}

// qualOwner is the type part of a qualified member name ("" for a function).
func qualOwner(qual string) string {
	if i := strings.LastIndexByte(qual, '.'); i >= 0 {
		return qual[:i]
	}
	return ""
}

// calleeQualOf is the qualified name in a symbol ID: "f.go::T@sha#Name" and
// "g.go::T.Name@sha" both give "T.Name".
func calleeQualOf(id string) string {
	qual, _ := symbolQual(id)
	return qual
}

// compilerResolvedNode: callers whose native call edges come from a real
// compiler (go/types, javac, rust-analyzer), so a native resolution is
// authoritative. Rust callers have native call edges only where
// rust-analyzer ran; elsewhere nothing is superseded.
func compilerResolvedNode(id string) bool {
	file, _, _ := strings.Cut(id, "::")
	return strings.HasSuffix(file, ".go") || strings.HasSuffix(file, ".java") || strings.HasSuffix(file, ".rs")
}

// goSymbolID reports whether a symbol ID is declared in a Go file, where
// go/types checks every type reference in a body it analyzes.
func goSymbolID(id string) bool {
	file, _, _ := strings.Cut(id, "::")
	return strings.HasSuffix(file, ".go")
}

func javaSymbolID(id string) bool {
	file, _, _ := strings.Cut(id, "::")
	return strings.HasSuffix(file, ".java")
}

// symbolQual splits a symbol ID into its qualified name and whether it is a
// method-set anchor. Symbols are "f.go::T.Name@sha"; anchors append the
// member after the owner's ID: "f.go::T@sha#Name" (or "f.go::T#Name").
func symbolQual(id string) (qual string, anchor bool) {
	_, rest, ok := strings.Cut(id, "::")
	if !ok {
		return "", false
	}
	owner, member, anchor := strings.Cut(rest, "#")
	if at := strings.LastIndexByte(owner, '@'); at >= 0 {
		owner = owner[:at]
	}
	// "T.value@sha#2" is the second same-named declaration (an overload),
	// not an interface-dispatch anchor "T@sha#Name": a member name never
	// starts with a digit. Read as an anchor it named the callee "2", so a
	// name-guessed call to JsonTreeWriter.value(boolean) survived javac
	// resolving the same call to JsonWriter.value(String).
	if anchor && member != "" && member[0] >= '0' && member[0] <= '9' {
		return owner, false
	}
	if anchor {
		return owner + "." + member, true
	}
	return owner, false
}

// calleeNameOf is the member name in a symbol ID: "f.go::T.Name@sha" and the
// anchor "f.go::T@sha#Name" both give "Name".
// CalleeName is the member name a symbol ID names ("T.Name" -> "Name").
func CalleeName(id string) string { return calleeNameOf(id) }

func calleeNameOf(id string) string {
	qual, _ := symbolQual(id)
	if i := strings.LastIndexByte(qual, '.'); i >= 0 {
		return qual[i+1:]
	}
	return qual
}

// BuildEdges constructs all 8 edge types from the symbol set.
//
// Edge construction order (matches Implementation Plan §3.1):
//  1. defines      (file        → symbol)         confidence 1.0
//  2. contains     (parent      → child)          confidence 1.0
//  3. imports      (file        → import:path)    confidence 0.9
//  4. extends      (subtype     → supertype)      confidence 0.85
//  5. implements   (concrete    → interface/trait) confidence 0.85
//  6. uses-type    (symbol      → referenced type) confidence 0.5
//  7. calls        (caller      → callee)         confidence 0.85 same-file, 0.6 cross-file
//  8. tests        (test sym    → tested sym)     confidence 0.8
//
// "calls" and "uses-type" are scoped to same-file + imported-file symbols
// per the non-negotiable accuracy rule in the plan.
func BuildEdges(symbols []core.SymbolRecord) []core.Edge {
	return BuildEdgesWithProgress(symbols, nil)
}

// ProgressFunc receives edge-construction progress: the builder step now
// running and, for the call resolver (the step that takes minutes on a
// monorepo), how many of total symbols it has resolved so far. Calls are
// made from the constructing goroutine, at most a few per second.
type ProgressFunc func(step string, done, total int)

// BuildEdgesWithProgress is BuildEdges reporting through report (nil for
// none).
func BuildEdgesWithProgress(symbols []core.SymbolRecord, report ProgressFunc) []core.Edge {
	if report == nil {
		report = func(string, int, int) {}
	}
	tick := edgeTimer()
	report("edge-index", 0, len(symbols))
	idx := newEdgeIndex(symbols)
	tick("edge-index")

	edges := make([]core.Edge, 0, len(symbols)*4)
	report("defines+imports", 0, len(symbols))
	edges = append(edges, buildDefinesAndImports(symbols)...)
	tick("defines+imports")
	report("contains", 0, len(symbols))
	edges = append(edges, buildContains(idx, symbols)...)
	tick("contains")
	report("extends+implements", 0, len(symbols))
	inheritanceEdges := buildExtendsImplements(idx, symbols)
	edges = append(edges, inheritanceEdges...)
	edges = append(edges, buildJavaOverrideEdges(idx, symbols, inheritanceEdges)...)
	tick("extends+implements")
	report("uses-type", 0, len(symbols))
	edges = append(edges, buildUsesType(idx, symbols)...)
	tick("uses-type")
	report("interface-satisfaction", 0, len(symbols))
	sat, satEdges := buildInterfaceSatisfaction(idx, symbols)
	edges = append(edges, satEdges...)
	tick("interface-satisfaction")
	callEdges := buildCalls(idx, symbols, sat, report)
	edges = append(edges, callEdges...)
	tick("calls")
	report("post-call builders", len(symbols), len(symbols))
	edges = append(edges, buildMainframeDataEdges(idx, symbols)...)
	tick("mainframe-data")
	edges = append(edges, buildFrameworkEdges(idx, symbols)...)
	tick("framework")
	edges = append(edges, buildImplicitSuperCalls(idx, symbols)...)
	tick("implicit-super")
	decoEdges := buildDecoratorEdges(idx, symbols, callEdges)
	edges = append(edges, decoEdges...)
	tick("decorators")
	return dropGuessesIntoCompilerDeclared(symbols, edges)
}

// dropGuessesIntoCompilerDeclared removes name-guessed reference edges
// (calls, uses-type, reads, writes) into compiler-declared symbols. Such a
// symbol exists because a compiler declared it, and the same compiler resolved
// the references to it; a guess by name only adds the unrelated callers of
// every same-named method (typeorm: nine getConnectionManager().get(...)
// callers and a Map.get became callers of the container's anonymous get,
// 2026-10-12). Structural edges (contains, extends, implements, overrides)
// come from the symbol's own declaration and stay.
func dropGuessesIntoCompilerDeclared(symbols []core.SymbolRecord, edges []core.Edge) []core.Edge {
	declared := map[string]bool{}
	for i := range symbols {
		if slices.Contains(symbols[i].Modifiers, "compiler-declared") {
			declared[symbols[i].ID] = true
		}
	}
	if len(declared) == 0 {
		return edges
	}
	out := edges[:0]
	for _, e := range edges {
		if declared[e.To] && e.Source != core.EvidenceSourceNative {
			switch e.Type {
			case core.EdgeCalls, core.EdgeUsesType, core.EdgeReads, core.EdgeWrites:
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// edgeTimer prints per-builder durations to stderr when GROVE_TIMING=1.
func edgeTimer() func(string) {
	if os.Getenv("GROVE_TIMING") == "" {
		return func(string) {}
	}
	last := time.Now()
	return func(phase string) {
		now := time.Now()
		fmt.Fprintf(os.Stderr, "[timing]   edge/%-22s %8.2fs\n", phase, now.Sub(last).Seconds())
		last = now
	}
}

// EdgesSnapshot returns a copy of the edge list only — the store write path
// needs no symbols, and deep-copying 100k symbol records to discard them
// dominated the write phase on monorepos.
func (g *CodeGraph) EdgesSnapshot() []core.Edge {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]core.Edge, 0, len(g.edges)+len(g.markers))
	return append(append(out, g.edges...), g.markers...)
}

// DropBelowConfidence removes every edge whose confidence is below min and
// rebuilds the adjacency indexes. Returns the number dropped. The stored
// edge set is written from EdgesSnapshot afterwards, so store and graph
// stay set-equal.
func (g *CodeGraph) DropBelowConfidence(min float64) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	kept := g.edges[:0]
	for _, e := range g.edges {
		if e.Confidence >= min {
			kept = append(kept, e)
		}
	}
	dropped := len(g.edges) - len(kept)
	if dropped == 0 {
		return 0
	}
	g.setEdges(kept, g.markers)
	g.inbound = make(map[string][]int, len(g.edges))
	g.outbound = make(map[string][]int, len(g.edges))
	for i := range g.edges {
		g.inbound[g.edges[i].To] = append(g.inbound[g.edges[i].To], i)
		g.outbound[g.edges[i].From] = append(g.outbound[g.edges[i].From], i)
	}
	return dropped
}

// SortBaselineSymbols orders symbols the way BaselineRef returns them, for
// callers that build an incremental baseline from the store instead of a
// resident graph.
func SortBaselineSymbols(symbols []core.SymbolRecord) {
	sort.Slice(symbols, func(i, j int) bool { return lessSymbols(&symbols[i], &symbols[j]) })
}

// BaselineRef returns the live symbol and edge slices WITHOUT copying, for
// read-only baseline use by incremental edge construction (deep-copying a
// 6M-edge monorepo graph doubles peak heap and its GC cost dwarfs the delta
// itself). The caller must treat both slices as immutable and drop them as
// soon as the delta completes. Symbols are materialized from the map (order
// is irrelevant to the delta path, which indexes by ID and file).
//
// The edges include the marker records, as the store's do: an incremental
// build that saw none rebuilt the edges without them, and the store check
// that follows then deleted them for good (every Python callback link, from
// the first edit in a long-lived server).
func (g *CodeGraph) BaselineRef() ([]core.SymbolRecord, []core.Edge) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	symbols := make([]core.SymbolRecord, 0, len(g.symbols))
	for _, s := range g.symbols {
		symbols = append(symbols, s)
	}
	// SORTED for the same reason Snapshot is: identityRemap pairs old and
	// new symbols positionally within a content-identity bucket, so the
	// baseline's order is an INPUT to the delta. Map order made that input
	// vary run to run.
	sort.Slice(symbols, func(i, j int) bool { return lessSymbols(&symbols[i], &symbols[j]) })
	return symbols, g.all
}

func (g *CodeGraph) Snapshot() ([]core.SymbolRecord, []core.Edge) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	symbols := make([]core.SymbolRecord, 0, len(g.symbols))
	for _, s := range g.symbols {
		symbols = append(symbols, deepCopySymbol(s))
	}
	// SORTED: g.symbols is a map, so an unsorted snapshot handed every
	// consumer — cert's derived facts, Prism's component views, Diff — a
	// different symbol order on every call. Same reasoning as install's edge
	// sort: a snapshot must be a pure function of the graph STATE, not of
	// this run's map seed. lessSymbols is the one total order.
	sort.Slice(symbols, func(i, j int) bool { return lessSymbols(&symbols[i], &symbols[j]) })
	return symbols, append([]core.Edge(nil), g.edges...)
}

// deepCopySymbol copies all slice fields so callers cannot corrupt the graph's
// internal backing arrays via append-within-capacity.
func deepCopySymbol(s core.SymbolRecord) core.SymbolRecord {
	if s.Imports != nil {
		c := make([]string, len(s.Imports))
		copy(c, s.Imports)
		s.Imports = c
	}
	if s.Modifiers != nil {
		c := make([]string, len(s.Modifiers))
		copy(c, s.Modifiers)
		s.Modifiers = c
	}
	if s.TypeParameters != nil {
		c := make([]string, len(s.TypeParameters))
		copy(c, s.TypeParameters)
		s.TypeParameters = c
	}
	if s.Annotations != nil {
		c := make([]string, len(s.Annotations))
		copy(c, s.Annotations)
		s.Annotations = c
	}
	if s.CallSites != nil {
		c := make([]core.CallSite, len(s.CallSites))
		copy(c, s.CallSites)
		s.CallSites = c
	}
	if s.AttrSites != nil {
		c := make([]core.CallSite, len(s.AttrSites))
		copy(c, s.AttrSites)
		s.AttrSites = c
	}
	return s
}

// FileSymbols returns deep copies of the symbols defined in filePath
// (slash-separated, repo-relative), ordered by span. Cheap relative to
// Snapshot: only the one file's symbols are copied.
func (g *CodeGraph) FileSymbols(filePath string) []core.SymbolRecord {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var out []core.SymbolRecord
	for _, s := range g.symbols {
		if s.FilePath == filePath {
			out = append(out, deepCopySymbol(s))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Span.Start < out[j].Span.Start })
	return out
}

func (g *CodeGraph) Status() core.Status {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return core.Status{
		FilesIndexed: g.filesIndexed,
		SymbolCount:  len(g.symbols),
		EdgeCount:    len(g.edges),
	}
}

// Search returns symbols matching the query (case-insensitive), ranked by
// match quality: exact name > exact qualified name > name prefix > name
// substring > qualified-name substring > path/signature substring. Ranking
// matters because results are truncated at limit — with the previous
// alphabetical-by-path ordering, the exact-name match for a common query
// could be cut off by substring hits in files that happened to sort earlier.
func (g *CodeGraph) Search(query string, limit int) []core.SymbolRecord {
	return g.SearchScoped(query, limit, nil, nil)
}

// SearchScoped is Search with repository-relative path and glob predicates
// applied before name matching and ranking. This matters on large graphs:
// callers that filter after Search must repeatedly materialize ever-larger
// global prefixes just to discover a small result inside one directory.
func (g *CodeGraph) SearchScoped(query string, limit int, paths, globs []string) []core.SymbolRecord {
	g.mu.RLock()
	defer g.mu.RUnlock()

	rawQuery := strings.TrimSpace(query)
	query = strings.ToLower(rawQuery)
	if limit <= 0 {
		limit = 50
	}
	hasCaseExact := false
	for _, symbol := range g.symbols {
		if !symbolPathInScope(symbol.FilePath, paths, globs) {
			continue
		}
		if symbol.Name == rawQuery || symbol.QualifiedName == rawQuery || symbol.ID == rawQuery || symbol.FilePath == rawQuery {
			hasCaseExact = true
			break
		}
	}

	type rankedSymbol struct {
		symbol core.SymbolRecord
		rank   int
	}
	var results []rankedSymbol
	for _, symbol := range g.symbols {
		if !symbolPathInScope(symbol.FilePath, paths, globs) {
			continue
		}
		if hasCaseExact && (strings.EqualFold(symbol.Name, rawQuery) || strings.EqualFold(symbol.QualifiedName, rawQuery) ||
			strings.EqualFold(symbol.ID, rawQuery) || strings.EqualFold(symbol.FilePath, rawQuery)) &&
			symbol.Name != rawQuery && symbol.QualifiedName != rawQuery && symbol.ID != rawQuery && symbol.FilePath != rawQuery {
			continue
		}
		rank := searchRank(symbol, query)
		if rank < 0 {
			continue
		}
		results = append(results, rankedSymbol{symbol, rank})
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].rank != results[j].rank {
			return results[i].rank > results[j].rank
		}
		if results[i].symbol.FilePath == results[j].symbol.FilePath {
			return results[i].symbol.Span.Start < results[j].symbol.Span.Start
		}
		return results[i].symbol.FilePath < results[j].symbol.FilePath
	})
	if len(results) > limit {
		results = results[:limit]
	}
	out := make([]core.SymbolRecord, 0, len(results))
	for _, r := range results {
		out = append(out, r.symbol)
	}
	return out
}

func symbolPathInScope(file string, paths, globs []string) bool {
	file = strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "./")
	ok := len(paths) == 0
	for _, want := range paths {
		want = strings.TrimSuffix(strings.TrimPrefix(strings.ReplaceAll(want, "\\", "/"), "./"), "/")
		if file == want || strings.HasPrefix(file, want+"/") {
			ok = true
			break
		}
	}
	if !ok || len(globs) == 0 {
		return ok
	}
	base := file
	if slash := strings.LastIndexByte(base, '/'); slash >= 0 {
		base = base[slash+1:]
	}
	for _, glob := range globs {
		if matched, _ := path.Match(glob, base); matched {
			return true
		}
		if matched, _ := path.Match(glob, file); matched {
			return true
		}
		if scopeGlobMatch(glob, file) {
			return true
		}
	}
	return false
}

// scopeGlobMatch applies ripgrep --glob semantics to a repository-relative
// path so symbol scope agrees with text scope: a "**" segment crosses any
// number of directories (including zero) and a slash-free glob matches the
// base name. path.Match alone treats "**" as "*", so "**/types.py" matched
// no file in symbol scope while rg matched every types.py.
func scopeGlobMatch(glob, file string) bool {
	glob = strings.TrimPrefix(strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(glob), "\\", "/"), "./"), "/")
	if glob == "" || !strings.Contains(glob, "/") {
		return false // base-name globs are handled by the caller
	}
	if strings.HasSuffix(glob, "/") {
		glob += "**"
	}
	return scopeGlobSegments(strings.Split(glob, "/"), strings.Split(file, "/"))
}

func scopeGlobSegments(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if scopeGlobSegments(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], segs[0]); !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// searchRank scores how well a symbol matches a lowercase query; negative
// means no match. An empty query matches everything at equal rank.
func searchRank(symbol core.SymbolRecord, query string) int {
	if query == "" {
		return 0
	}
	name := strings.ToLower(symbol.Name)
	qualified := strings.ToLower(symbol.QualifiedName)
	switch {
	case name == query:
		return 100
	case qualified == query:
		return 90
	case strings.HasPrefix(name, query):
		return 80
	case strings.Contains(name, query):
		return 70
	case strings.Contains(qualified, query):
		return 60
	}
	if strings.Contains(strings.ToLower(symbol.FilePath), query) ||
		strings.Contains(strings.ToLower(symbol.Signature), query) {
		return 40
	}
	return -1
}

// Deps returns all edges that touch the given file path.
// Uses exact-prefix matching: edges from "file:<path>" or whose node ID
// begins with "<path>::" (symbol IDs in that file).
func (g *CodeGraph) Deps(filePath string) []core.Edge {
	g.mu.RLock()
	defer g.mu.RUnlock()

	fileNode := "file:" + filePath
	importNode := "import:" + filePath
	idPrefix := filePath + "::"

	var deps []core.Edge
	for _, edge := range g.edges {
		if edge.From == fileNode || edge.To == fileNode || edge.To == importNode ||
			strings.HasPrefix(edge.From, idPrefix) ||
			strings.HasPrefix(edge.To, idPrefix) {
			deps = append(deps, edge)
		}
	}
	return deps
}

// Neighbor is a symbol reached from a seed by exactly one typed edge.
type Neighbor struct {
	Symbol     core.SymbolRecord
	EdgeType   core.EdgeType
	Direction  string // "out" = seed→symbol (callee, uses-type); "in" = symbol→seed (caller, test)
	Confidence float64
}

// Neighbors returns the seed symbol's direct typed neighbors — one graph hop,
// edge types preserved (unlike Impact, which flattens the blast radius). This is
// what lets a caller ask precisely for "what does X call" (direction "out",
// kind calls), "who calls X" (direction "in", kind calls), or "what tests X"
// (direction "in", kind tests) instead of a relevance-ranked blob.
//
// direction is "out", "in", or "both"/"". kinds filters by edge type; an empty
// set returns every kind. Seeds are matched by exact name / qualified name / ID.
func (g *CodeGraph) Neighbors(query, direction string, kinds map[core.EdgeType]bool) []Neighbor {
	g.mu.RLock()
	defer g.mu.RUnlock()

	if strings.TrimSpace(query) == "" {
		return nil
	}
	seeds := make(map[string]bool)
	for id, s := range g.symbols {
		if strings.EqualFold(s.Name, query) ||
			strings.EqualFold(s.QualifiedName, query) ||
			strings.EqualFold(s.ID, query) {
			seeds[id] = true
		}
	}
	if len(seeds) == 0 {
		return nil
	}
	wantKind := func(t core.EdgeType) bool { return len(kinds) == 0 || kinds[t] }
	if direction == "" {
		direction = "both"
	}

	// SORTED: seeds is a map, and both branches below walk it. Unsorted,
	// the emitted neighbor order varied run to run for any query matching
	// more than one symbol — and the first occurrence of a (neighbor, type,
	// direction) is the one kept, so the CONTENT was stable but its order
	// was not, which is exactly the kind of drift that makes a diff of two
	// identical queries look like a change.
	seedIDs := make([]string, 0, len(seeds))
	for id := range seeds {
		seedIDs = append(seedIDs, id)
	}
	sort.Strings(seedIDs)

	var out []Neighbor
	seen := make(map[string]bool)
	add := func(neighborID string, t core.EdgeType, dir string, conf float64) {
		sym, ok := g.symbols[neighborID]
		if !ok { // skip file: nodes and unresolved targets
			return
		}
		key := neighborID + "|" + string(t) + "|" + dir
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, Neighbor{Symbol: sym, EdgeType: t, Direction: dir, Confidence: conf})
	}

	// outbound/inbound are the by-node edge indexes; the "out" branch used
	// to scan the WHOLE edge list (600k+ on a mid-size repo) to find the
	// handful of edges leaving one symbol, while the "in" branch right
	// beside it already used the index.
	if direction == "out" || direction == "both" {
		for _, seedID := range seedIDs {
			for _, idx := range g.outbound[seedID] {
				if e := g.edges[idx]; wantKind(e.Type) {
					add(e.To, e.Type, "out", e.Confidence)
				}
			}
		}
	}
	if direction == "in" || direction == "both" {
		for _, seedID := range seedIDs {
			for _, idx := range g.inbound[seedID] {
				if e := g.edges[idx]; wantKind(e.Type) {
					add(e.From, e.Type, "in", e.Confidence)
				}
			}
		}
	}
	return out
}

// Impact returns all symbols reachable from the seed (identified by query)
// by traversing inbound edges up to maxDepth.
// "Inbound" means: things that call, test, or contain the seed symbol —
// i.e., the blast radius if the seed changes.
func (g *CodeGraph) Impact(query string, maxDepth int) []core.SymbolRecord {
	// Default stays PolicyDiagnostic: blast radius is recall-first, and an
	// earlier measured experiment found confidence-pruning impact net-negative
	// (gin depth-2 F1 0.878 without pruning). Callers wanting a tighter,
	// guarantee-grade radius pass a stricter policy via ImpactWithPolicy.
	return g.ImpactWithPolicy(query, maxDepth, PolicyDiagnostic)
}

// ImpactWithPolicy is Impact with an explicit traversal policy — e.g.
// PolicyCertification for a blast radius that only follows guarantee-grade
// edges.
func (g *CodeGraph) ImpactWithPolicy(query string, maxDepth int, policy TraversalPolicy) []core.SymbolRecord {
	g.mu.RLock()
	defer g.mu.RUnlock()

	if maxDepth <= 0 {
		maxDepth = 3
	}
	rawQuery := strings.TrimSpace(query)
	needle := strings.ToLower(rawQuery)

	// Find seed symbol IDs. Prefer exact casing when it exists: COBOL/JCL are
	// case-insensitive while modern languages commonly are not, and folding
	// both at once made `impact User` seed an unrelated COBOL program USER.
	seeds := make(map[string]bool)
	for id, symbol := range g.symbols {
		if needle != "" && (symbol.Name == rawQuery || symbol.QualifiedName == rawQuery || symbol.ID == rawQuery || symbol.FilePath == rawQuery) {
			seeds[id] = true
		}
	}
	if len(seeds) == 0 {
		for id, symbol := range g.symbols {
			if needle != "" && (strings.EqualFold(symbol.Name, rawQuery) ||
				strings.EqualFold(symbol.QualifiedName, rawQuery) ||
				strings.EqualFold(symbol.ID, rawQuery) ||
				strings.EqualFold(symbol.FilePath, rawQuery)) {
				seeds[id] = true
			}
		}
	}
	// Fallback: substring over symbol names and path suffix only. Matching
	// the whole ID/path by substring (the previous behaviour) silently
	// over-seeded — a fuzzy query whose text appeared anywhere in a path
	// pulled entire unrelated files into the blast radius.
	if len(seeds) == 0 && needle != "" {
		for id, symbol := range g.symbols {
			if strings.Contains(strings.ToLower(symbol.Name), needle) ||
				strings.Contains(strings.ToLower(symbol.QualifiedName), needle) ||
				strings.HasSuffix(strings.ToLower(symbol.FilePath), needle) {
				seeds[id] = true
			}
		}
	}

	// BFS over inbound edges (things that depend on the seed)
	visited := make(map[string]int) // node → depth
	queue := make([]string, 0, len(seeds))
	for seed := range seeds {
		visited[seed] = 0
		queue = append(queue, seed)
	}

	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		depth := visited[node]
		if depth >= maxDepth {
			continue
		}
		for _, ei := range g.inbound[node] {
			edge := g.edges[ei]
			// Only traverse meaningful inbound edge types for blast radius
			if edge.Type != core.EdgeCalls &&
				edge.Type != core.EdgeContains && edge.Type != core.EdgeImplements &&
				edge.Type != core.EdgeExtends && edge.Type != core.EdgeUsesType &&
				edge.Type != core.EdgeOverrides && edge.Type != core.EdgeReads &&
				edge.Type != core.EdgeWrites && edge.Type != core.EdgeRedefines &&
				edge.Type != core.EdgeBinds {
				continue
			}
			if !policy.Allows(edge) {
				continue
			}
			if _, ok := visited[edge.From]; ok {
				continue
			}
			visited[edge.From] = depth + 1
			queue = append(queue, edge.From)
		}
	}

	var impacted []core.SymbolRecord
	for id := range visited {
		if symbol, ok := g.symbols[id]; ok && !seeds[id] {
			impacted = append(impacted, symbol)
		}
	}
	sort.Slice(impacted, func(i, j int) bool {
		if impacted[i].FilePath == impacted[j].FilePath {
			return impacted[i].Span.Start < impacted[j].Span.Start
		}
		return impacted[i].FilePath < impacted[j].FilePath
	})
	return impacted
}

// TraversalPolicy decides which edges a consumer closure may walk, by
// confidence floor and resolver reason. Profiles let tests / impact /
// certification / diagnostic consumers opt into different strictness instead of
// one hard-coded threshold, and make the choice explainable (every excluded
// edge has a reason). See roadmap Wave 4 / Sweep #4.
type TraversalPolicy struct {
	Name          string
	MinConfidence float64
	ExcludeReason map[core.EdgeReason]bool
}

// Allows reports whether an edge passes the policy.
func (p TraversalPolicy) Allows(e core.Edge) bool {
	if e.Confidence < p.MinConfidence {
		return false
	}
	if p.ExcludeReason[e.Reason] {
		return false
	}
	return true
}

var (
	// PolicyDiagnostic walks every edge — debugging / full blast radius.
	PolicyDiagnostic = TraversalPolicy{Name: "diagnostic"}
	// PolicyImpact: blast radius keeps dynamic dispatch (real edges) but drops
	// the regex fallback and the weakest type-use guesses (0.5).
	PolicyImpact = TraversalPolicy{Name: "impact", MinConfidence: 0.6,
		ExcludeReason: map[core.EdgeReason]bool{core.ReasonRegexFallbck: true}}
	// PolicyCertification backs guarantees: only AST-exact / structural /
	// native edges (≥0.9). The 0.9 floor already drops heuristic dispatch
	// (0.7) and constructor/inheritance guesses (0.85); the reason exclusions
	// state the intent.
	PolicyCertification = TraversalPolicy{Name: "certification", MinConfidence: 0.9,
		ExcludeReason: map[core.EdgeReason]bool{
			core.ReasonDispatch: true, core.ReasonRegexFallbck: true,
			core.ReasonInheritance: true, core.ReasonConstructor: true,
		}}
)

// PolicySkips counts, per resolver reason, the edges a policy excluded during a
// traversal — so consumers (certification) can cite the evidence they did not
// trust.
type PolicySkips map[core.EdgeReason]int

// ComputeICR computes an Isolated Change Region for the given intent string.
// When no symbol matches the intent, the region is empty with floor
// confidence and no lock keys: an arbitrary fallback region (the previous
// behaviour seeded from the first 20 symbols alphabetically) would make two
// unrelated no-match intents lock and conflict on the same random files.
func (g *CodeGraph) ComputeICR(intent string) core.IsolatedChangeRegion {
	seeds := g.Search(intent, 20)

	exclusive := make(map[string]bool)
	shared := make(map[string]bool)
	boundary := make(map[string]bool)
	files := make(map[string]bool)
	readable := make(map[string]bool)

	// Deps is an O(all-edges) prefix scan. Seeds routinely share a file
	// (Search returns 20, often several per file), so scanning once per
	// UNIQUE file instead of once per seed cuts the work by the duplication
	// factor without changing the result — the sets below are unions.
	var seedFiles []string
	for _, symbol := range seeds {
		exclusive[symbol.ID] = true
		if !files[symbol.FilePath] {
			seedFiles = append(seedFiles, symbol.FilePath)
		}
		files[symbol.FilePath] = true
		readable[symbol.FilePath] = true
	}
	for _, f := range seedFiles {
		for _, edge := range g.Deps(f) {
			boundary[edge.From+"::"+string(edge.Type)+"::"+edge.To] = true
			shared[edge.From] = true
			shared[edge.To] = true
		}
	}

	intentID := "icr-" + shortSHA(intent)
	lockKeys := make([]string, 0, len(files))
	for file := range files {
		lockKeys = append(lockKeys, "grove:lock:file:"+file)
	}
	sort.Strings(lockKeys)

	return core.IsolatedChangeRegion{
		IntentID:       intentID,
		Exclusive:      mapKeys(exclusive),
		SharedRead:     mapKeys(shared),
		Boundary:       mapKeys(boundary),
		ExclusiveFiles: mapKeys(files),
		ReadableFiles:  mapKeys(readable),
		Confidence:     confidenceForSeeds(len(seeds)),
		LockKeys:       lockKeys,
	}
}

// DetectConflicts checks whether two ICRs have overlapping exclusive symbols or files.
func DetectConflicts(a, b core.IsolatedChangeRegion) core.ConflictResult {
	symbolsA := sliceSet(a.Exclusive)
	filesA := sliceSet(a.ExclusiveFiles)
	var overlapSymbols, overlapFiles []string
	for _, s := range b.Exclusive {
		if symbolsA[s] {
			overlapSymbols = append(overlapSymbols, s)
		}
	}
	for _, f := range b.ExclusiveFiles {
		if filesA[f] {
			overlapFiles = append(overlapFiles, f)
		}
	}
	sort.Strings(overlapSymbols)
	sort.Strings(overlapFiles)
	return core.ConflictResult{
		Conflicts:      len(overlapSymbols) > 0 || len(overlapFiles) > 0,
		OverlapSymbols: overlapSymbols,
		OverlapFiles:   overlapFiles,
	}
}

// ─── helpers ──────────────────────────────────────────────────────────────────

func isTestFile(path string) bool {
	return core.IsTestPath(path)
}

func mapKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sliceSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return set
}

func shortSHA(value string) string {
	sum := sha1.Sum([]byte(value))
	return hex.EncodeToString(sum[:])[:12]
}

func confidenceForSeeds(count int) float64 {
	switch {
	case count == 0:
		return 0.2
	case count == 1:
		return 0.9
	case count < 4:
		return 0.8
	case count < 10:
		return 0.65
	default:
		return 0.4
	}
}
