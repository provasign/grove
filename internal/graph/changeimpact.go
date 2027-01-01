package graph

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// ChangeImpactResult is the full, deterministic change-set for a method
// signature change: the declaration, every override/implementation in the
// subtype closure, and every method with a resolved call edge into any of
// them. This is the task-shaped answer to "what must change if X changes" —
// computed in the engine so no agent has to orchestrate the traversal over
// primitives (references → overrides → callers → dedup).
type ChangeImpactResult struct {
	Query        string              // the query as given
	Declarations []core.SymbolRecord // resolved declaration(s) on the named type
	Supers       []core.SymbolRecord // same-member declarations on other contracts (supertypes of the seed OR of any family member — a sibling interface satisfied by the same implementations breaks under the change exactly like the seed contract)
	Family       []core.SymbolRecord // overrides/implementations in the subtype closure (excluding Declarations)
	Callers      []core.SymbolRecord // methods with call edges into Declarations or Family (excluding both)

	// DeclaringTypes: type declarations whose bodies contain a change-set
	// member signature that is not indexed as its own symbol (Go and TS
	// interface members in indexes built before 2026-09-26, when both became
	// real symbols). For those declarations the innermost enclosing
	// symbol in the file IS the type, so the type's declaration block is
	// the change site a diff, a scorer, or a reviewer names. Empty for
	// languages whose member declarations are real symbols (Java, Python).
	DeclaringTypes []core.SymbolRecord

	// ExternalSupers lists supertype names declared in the hierarchy's
	// extends/implements clauses that resolve to no indexed type (JDK or
	// dependency types). Informational: the clause is in project source even
	// when the type is not.
	ExternalSupers []string
	// OverridesExternal is non-empty when the queried method is a member of
	// an external supertype's contract ("java.util.Iterator#next"): changing
	// its signature breaks that contract, and the change-set below is the
	// project-local dispatch closure, not a complete must-change set (calls
	// through receivers typed as the external supertype are not indexed).
	OverridesExternal []string
	// Completeness is "closed" when the override family is fully rooted in
	// indexed types, "project-local" when it is bounded by an external
	// contract (OverridesExternal non-empty, or the query named an external
	// type directly), "callers-only" for a free function/mainframe anchor
	// with no override family to close over. A SEPARATE field
	// (HasHeuristicRefs), not a string suffix: consumers that compare
	// Completeness by exact value (widerAnchorHint, verify.go) must keep
	// working unmodified — a suffixed value broke both silently until this
	// comment (2026-08-29).
	Completeness string
	// CallerCoverage is independent of the family boundary above:
	// "indexed" means resolved edges only, "heuristic" includes uncertain
	// bindings, and "partial" also has dynamic-language resolution gaps.
	CallerCoverage string
	// HasHeuristicRefs is true when the caller/impact set includes at least
	// one name-derived edge (framework template/JPA references, evidence
	// Heuristic or Regex) rather than only AST-certain ones. The set is
	// deliberately over-inclusive rather than silently incomplete, but a
	// caller distinguishing "certain" from "probably right" should check
	// this rather than parse Completeness.
	HasHeuristicRefs bool
	// NameMatchedCallers are the IDs of callers whose every edge into the
	// change set is name-derived (Heuristic or Regex). A caller that also
	// has a compiler- or AST-resolved edge is certain, even when name
	// matching adds more targets for it. HasHeuristicRefs is true exactly
	// when this is non-empty: one name-matched caller used to label a whole
	// mostly compiler-verified answer "heuristic" (hono Router.match: 13 of
	// 14 callers compiler-resolved).
	NameMatchedCallers []string
	// CallerLines maps a caller's ID to the positions ("line:col" of the
	// called name) where a compiler resolved its calls into the change set
	// (javac): each call, not just the calling function, so an overload
	// migration reads which token calls which overload. Callers without
	// compiler positions are absent.
	CallerLines map[string][]string
	// ResolvedCallerLines is the same for callers no compiler resolved: the
	// positions grove's own resolver tied to the change set. A same-named
	// call in the caller that is absent went to another target (a typed
	// receiver of another class) or was not resolved.
	ResolvedCallerLines map[string][]string

	// Data-member anchors (fields, properties, constants, variables) only —
	// see memberimpact.go. MemberKind is non-empty exactly for those.
	MemberKind string
	// Accesses are the source lines confirmed to read/write/initialize (or
	// declare) the member; AmbiguousAccesses match by name but carry no
	// receiver evidence; ExcludedAccesses counts same-named occurrences
	// evidence attributes elsewhere.
	Accesses          []MemberAccess
	AmbiguousAccesses []MemberAccess
	ExcludedAccesses  int
	// AccessCoverage: "receiver-typed" (every occurrence decided),
	// "partial" (some ambiguous), "name-matched" (nothing beyond the
	// declaration could be typed), "declaration-only" (no source scan).
	AccessCoverage string
	AccessNote     string

	// ReExports: TS/JS export-specifier lines that re-export or alias the
	// queried function (reexports.go). Not symbols, so not in Sites().
	ReExports []MemberAccess
}

// callerEvidence records, per caller, whether any of its edges into the
// change set is certain (resolved by the AST or the compiler).
type callerEvidence map[string]bool

func (c callerEvidence) note(e core.Edge) {
	if e.Source != core.EvidenceSourceHeuristic && e.Source != core.EvidenceSourceRegex {
		c[e.From] = true
	} else if _, ok := c[e.From]; !ok {
		c[e.From] = false
	}
}

// callerLines collects, per caller, the call positions ("line:col")
// compiler edges carry.
type callerLines map[string]map[string]bool

// note records a compiler edge's positions into c and any other edge's
// into resolved.
func (c callerLines) note(e core.Edge, resolved callerLines) {
	// A compiler-resolved value reference (`f := pkg.Do`) is an edit site
	// like a call.
	nativeRef := e.Source == core.EvidenceSourceNative && (e.Type == core.EdgeReads || e.Type == core.EdgeWrites) ||
		e.Reason == core.ReasonMemberRef
	if e.Type != core.EdgeCalls && !nativeRef || e.Lines == "" {
		return
	}
	if e.Source != core.EvidenceSourceNative {
		resolved.add(e)
		return
	}
	c.add(e)
}

func (c callerLines) add(e core.Edge) {
	for _, part := range strings.Split(e.Lines, ",") {
		if part == "" {
			continue
		}
		if c[e.From] == nil {
			c[e.From] = map[string]bool{}
		}
		c[e.From][part] = true
	}
}

func (c callerLines) sorted() map[string][]string {
	if len(c) == 0 {
		return nil
	}
	out := make(map[string][]string, len(c))
	for id, set := range c {
		pos := make([]string, 0, len(set))
		for p := range set {
			pos = append(pos, p)
		}
		sort.Slice(pos, func(a, b int) bool { return positionLess(pos[a], pos[b]) })
		out[id] = pos
	}
	return out
}

// positionLess orders "line" / "line:col" positions numerically.
func positionLess(a, b string) bool {
	la, ca := splitPosition(a)
	lb, cb := splitPosition(b)
	if la != lb {
		return la < lb
	}
	return ca < cb
}

func splitPosition(p string) (int, int) {
	l, c, _ := strings.Cut(p, ":")
	line, _ := strconv.Atoi(l)
	col, _ := strconv.Atoi(c)
	return line, col
}

// nameMatched returns the callers with no certain edge, sorted.
func (c callerEvidence) nameMatched() []string {
	var out []string
	for id, certain := range c {
		if !certain {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Sites returns every METHOD in the change-set — declarations, family,
// callers, and supers — as one deduplicated, file-ordered list. Supers are
// included because a same-member declaration on another contract (a sibling
// interface satisfied by the same implementations, or a supertype when the
// query seeded on an implementation) must change exactly like the seed:
// omitting it silently dropped the interface's own member from rename-plan.
// DeclaringTypes is deliberately NOT unioned here — those are TYPE
// declarations, not methods; rename-plan consumes them separately (they are
// edit sites), and a caller counting METHOD sites must not.
func (r *ChangeImpactResult) Sites() []core.SymbolRecord {
	seen := make(map[string]bool)
	var out []core.SymbolRecord
	for _, group := range [][]core.SymbolRecord{r.Declarations, r.Family, r.Callers, r.Supers} {
		for _, s := range group {
			if !seen[s.ID] {
				seen[s.ID] = true
				out = append(out, s)
			}
		}
	}
	sortSymbols(out)
	return out
}

// ChangeImpact resolves a "Type.method" or "Type.method(ParamType, ...)"
// query to the exact change-set for that method's signature. Unlike Impact
// (name-substring seeded, type-erased BFS), seeding here is type-resolved:
// the named type's declaration is found via contains edges, the family via
// the extends/implements subtype closure filtered by signature
// compatibility, and callers via inbound call edges to those exact symbol
// IDs — never to same-named methods on unrelated types.
func (g *CodeGraph) ChangeImpact(query string) (*ChangeImpactResult, error) {
	return g.ChangeImpactScoped(query, "")
}

// ChangeImpactScoped is ChangeImpact with an optional declaring-file filter:
// when file is non-empty, only types declared in a file whose path contains
// it seed the closure. This is the disambiguator for same-named types in
// distinct packages — measured 2026-09-02 (prism BACKLOG addendum #5, grove
// repo): "Engine.Query" merged pkg/grove/grove.go's Engine with
// internal/embeddings/model2vec's Engine into ONE result whose 13 callers
// all belonged to the embeddings type and zero to the queried one; the
// agent distrusted the answer and re-derived it manually. The filter
// applies to the type-seeded path (the ambiguous case); loose/field/free-
// function resolution is already unambiguous-or-error and ignores it.
func (g *CodeGraph) ChangeImpactScoped(query, file string) (*ChangeImpactResult, error) {
	result, err := g.changeImpactScoped(query, file)
	if result != nil {
		result.CallerCoverage = impactCallerCoverage(result)
	}
	return result, err
}

func (g *CodeGraph) changeImpactScoped(query, file string) (*ChangeImpactResult, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	// A bare TYPE name intercepts BEFORE resolveLooseQueryLocked: its
	// bare-member matcher includes KindConstructor, so "ClassName" silently
	// pinned to "ClassName.ClassName" (the constructor) whenever one
	// existed — then containedMethods, which excludes constructors,
	// couldn't find it again, producing "declares no method X" for a type
	// that plainly exists (field-reported, 2026-08-30: change_impact on the
	// class an agent had just edited dead-ended this way). A bare class
	// name deserves the more useful type-level answer (all structural
	// dependents), not a silent narrowing to just its constructor's
	// callers — so this runs first and wins outright when it matches.
	if ty := g.typeImpactScopedLocked(query, file); ty != nil {
		return ty, nil
	}

	// Mainframe anchors must resolve before the modern loose-query parser:
	// COBOL identifiers may contain hyphens and qualified data paths or JCL
	// dataset names contain dots that are hierarchy, not Type.member syntax.
	if mf := g.mainframeImpactLocked(query); mf != nil {
		return mf, nil
	}

	// Data members (fields, properties, constants, module variables) have
	// no override family and no call edges: their impact is the set of
	// source lines that read or write them. Methods of the same name keep
	// priority — memberAnchorLocked returns nil for those.
	if anchor, err := g.memberAnchorLocked(query, file); err != nil {
		return nil, err
	} else if anchor != nil {
		return g.memberImpactLocked(anchor), nil
	}

	// Accept a bare member name or file:line and pin it to the canonical
	// Type.method form (unambiguous only — see resolveLooseQueryLocked).
	// Already-canonical queries pass through untouched.
	resolved, err := g.resolveLooseQueryScopedLocked(query, file)
	if err != nil {
		return nil, err
	}
	query = resolved

	// A package-level function has no declaring type, so there is no override
	// family to close over and the Type.method parser below cannot represent
	// it. Its blast radius is exactly its callers — reported as such, with
	// completeness downgraded so no consumer mistakes it for a closed set.
	if free := g.freeFunctionImpactLocked(query, file); free != nil {
		return free, nil
	}

	typeName, methodName, queryParams, err := parseChangeImpactQuery(query)
	if err != nil {
		return nil, err
	}

	// 1. The named type(s). Same-named types in distinct files all seed —
	// the caller disambiguates by file path in the result.
	//
	// SORTED: g.symbols is a map, so an unsorted seed list makes
	// containedMethods return declarations in map order. decls[0] anchors
	// declParams/wildcards for the whole family filter below, so an unstable
	// order silently drops legitimate overrides on some runs and not others
	// (measured before this fix: 300 identical queries over two same-named
	// types returned an empty family 231 times and the correct family 69).
	// Determinism is the product's core claim; it starts here.
	// idsNamed is pre-sorted, so the seed order is stable without a scan.
	var typeIDs []string
	seenTypeID := map[string]bool{}
	for _, id := range g.idsNamed(typeName) {
		switch g.symbols[id].Kind {
		case core.KindClass, core.KindInterface, core.KindType, core.KindStruct, core.KindTrait, core.KindEnum:
			if !g.seedInFileLocked(id, methodName, file) {
				continue
			}
			typeIDs = append(typeIDs, id)
			seenTypeID[id] = true
		}
	}
	// C++ exposes namespace-qualified owners with :: while the name index is
	// intentionally keyed by the simple class name. Honor the qualified form
	// emitted in ambiguity hints so users can actually disambiguate it.
	if strings.Contains(typeName, "::") {
		for id, symbol := range g.symbols {
			if seenTypeID[id] || symbol.Language != "cpp" || symbol.QualifiedName != typeName {
				continue
			}
			switch symbol.Kind {
			case core.KindClass, core.KindInterface, core.KindType, core.KindStruct, core.KindTrait, core.KindEnum:
				if file == "" || strings.Contains(symbol.FilePath, file) {
					typeIDs = append(typeIDs, id)
					seenTypeID[id] = true
				}
			}
		}
		sort.Strings(typeIDs)
	}
	// A Rust or PHP path owner ("crate::shapes::Shape") is not a C++
	// qualified name: fall back to its simple name.
	if len(typeIDs) == 0 && strings.Contains(typeName, "::") {
		simple := typeName[strings.LastIndex(typeName, "::")+2:]
		for _, id := range g.idsNamed(simple) {
			switch g.symbols[id].Kind {
			case core.KindClass, core.KindInterface, core.KindType, core.KindStruct, core.KindTrait, core.KindEnum:
				if g.seedInFileLocked(id, methodName, file) {
					typeIDs = append(typeIDs, id)
				}
			}
		}
		if len(typeIDs) > 0 {
			typeName = simple
		}
	}
	if len(typeIDs) == 0 && file != "" {
		return nil, fmt.Errorf("change-impact: no type named %q declared in a file matching %q — drop file= to search every declaration", typeName, file)
	}
	if len(typeIDs) == 0 {
		// External-rooted query: the named type is not in the index (a JDK or
		// dependency type, e.g. "java.util.Iterator.next"). The well-posed
		// project question is the implementation closure: every indexed type
		// whose declared extends/implements clause names it, transitively.
		return g.externalRootedImpact(query, typeName, methodName, queryParams)
	}
	typeIDs, err = g.selectSeedsLocked("change-impact", query, typeName, methodName, file, typeIDs)
	if err != nil {
		return nil, err
	}

	// 2. Declaration(s): methods named methodName contained in the named type,
	// filtered by the query's parameter list when one was given.
	decls := g.containedMethods(typeIDs, methodName)
	// Belt and braces on the anchor: sort the declarations themselves so
	// decls[0] is a pure function of the graph content, independent of how
	// the seeds were gathered.
	sortSymbols(decls)
	if len(queryParams) > 0 && len(decls) > 0 {
		if byParams := filterByParamTypes(decls, queryParams); len(byParams) > 0 {
			decls = byParams
		} else {
			return nil, fmt.Errorf("change-impact: %s.%s declares no overload matching (%s)",
				typeName, methodName, strings.Join(queryParams, ", "))
		}
	}
	// TS and Go interface member signatures are indexed as symbols since
	// 2026-09-26; an index built earlier (or a form the extractor still
	// misses) has none, so when no declaration was found, synthesize them
	// BEFORE anchoring the family so their source-declared
	// parameter types constrain structural satisfaction just like a real
	// declaration. Waiting until after the family walk made an unqualified Go
	// query accept every same-named method, regardless of signature.
	declaringTypes := map[string]core.SymbolRecord{}
	if len(decls) == 0 {
		for _, tid := range typeIDs {
			t, ok := g.symbols[tid]
			if !ok || !g.typeDeclaresMember(&t, methodName) {
				continue
			}
			decls = append(decls, synthesizeMemberDecl(&t, methodName))
			declaringTypes[t.ID] = t
		}
	}

	// The declaration's signature anchors family compatibility. Type
	// parameters of the declaring type (and single-letter placeholders) are
	// wildcards: an override binds them to concrete types. With no indexed
	// declaration, the query's own parameter list (possibly nil) anchors.
	declParams := queryParams
	wildcards := map[string]bool{}
	if len(decls) > 0 && len(queryParams) == 0 {
		declParams = paramTypesOf(&decls[0])
		wildcards = typeParamWildcards(g.symbols, &decls[0])
	}
	// Every seeded declaration is an anchor, not just the first. Same-named
	// types in distinct files all seed (see step 1), and they may declare
	// DIFFERENT signatures — anchoring only on decls[0] silently dropped the
	// implementations of every other seed from the family. A member is kept
	// when it is compatible with ANY declaration in the change-set, which is
	// the only reading consistent with returning all of them as sites.
	anchors := []signatureAnchor{{params: declParams, wildcards: wildcards}}
	for i := 1; i < len(decls) && len(queryParams) == 0; i++ {
		anchors = append(anchors, signatureAnchor{
			params:    paramTypesOf(&decls[i]),
			wildcards: typeParamWildcards(g.symbols, &decls[i]),
		})
	}
	compatibleWithAnyDecl := func(cand []string) bool {
		for _, a := range anchors {
			if signatureCompatible(a.params, cand, a.wildcards) {
				return true
			}
		}
		return false
	}

	// 3. Subtype closure (downward): inbound extends/implements edges.
	closure := make(map[string]bool, len(typeIDs))
	frontier := make([]string, 0, len(typeIDs))
	for _, id := range typeIDs {
		closure[id] = true
		frontier = append(frontier, id)
	}
	for len(frontier) > 0 {
		node := frontier[0]
		frontier = frontier[1:]
		for _, ei := range g.inbound[node] {
			edge := g.edges[ei]
			if edge.Type != core.EdgeExtends && edge.Type != core.EdgeImplements {
				continue
			}
			if !closure[edge.From] {
				closure[edge.From] = true
				frontier = append(frontier, edge.From)
			}
		}
	}

	// 4. Family: same-named, signature-compatible methods on closure types.
	declIDs := make(map[string]bool, len(decls))
	for _, d := range decls {
		declIDs[d.ID] = true
	}
	closureIDs := make([]string, 0, len(closure))
	for id := range closure {
		closureIDs = append(closureIDs, id)
	}
	sort.Strings(closureIDs) // closure is a map; family order must not vary
	var family []core.SymbolRecord
	for _, m := range g.containedMethods(closureIDs, methodName) {
		if declIDs[m.ID] {
			continue
		}
		if compatibleWithAnyDecl(paramTypesOf(&m)) {
			family = append(family, m)
		}
	}
	if len(decls) == 0 && len(family) == 0 {
		return nil, fmt.Errorf("change-impact: type %q declares no method or data member %q and no subtype implements it", typeName, methodName)
	}

	// 5. Supers (upward, informational): same-signature declarations on
	// supertypes — changing a mid-hierarchy override usually forces these.
	superTypes := make(map[string]bool)
	frontier = append(frontier[:0], typeIDs...)
	visitedUp := make(map[string]bool, len(typeIDs))
	for len(frontier) > 0 {
		node := frontier[0]
		frontier = frontier[1:]
		if visitedUp[node] {
			continue
		}
		visitedUp[node] = true
		for _, ei := range g.outbound[node] {
			edge := g.edges[ei]
			if edge.Type != core.EdgeExtends && edge.Type != core.EdgeImplements {
				continue
			}
			if !visitedUp[edge.To] {
				superTypes[edge.To] = true
				frontier = append(frontier, edge.To)
			}
		}
	}
	// 5b. Contract candidates reachable from the WHOLE closure, not just the
	// seed: a family member may also satisfy other contracts (Go structural
	// satisfaction, Java/TS multi-implements). A sibling interface that
	// declares the same member and is satisfied by the same implementations
	// breaks under the signature change exactly like the seed contract — but
	// an upward walk rooted only at the seed never reaches it (the grafana
	// routeService miss). Candidates carry the same evidence the family walk
	// uses: an extends/implements edge from a closure member plus the member
	// declared on the type.
	contractTypes := make(map[string]bool, len(superTypes))
	for id := range superTypes {
		contractTypes[id] = true
	}
	for id := range closure {
		for _, ei := range g.outbound[id] {
			edge := g.edges[ei]
			if edge.Type != core.EdgeExtends && edge.Type != core.EdgeImplements {
				continue
			}
			if !closure[edge.To] {
				contractTypes[edge.To] = true
			}
		}
	}
	var supers []core.SymbolRecord
	superSeen := make(map[string]bool)
	if len(contractTypes) > 0 {
		contractIDs := make([]string, 0, len(contractTypes))
		for id := range contractTypes {
			contractIDs = append(contractIDs, id)
		}
		for _, m := range g.containedMethods(contractIDs, methodName) {
			if !declIDs[m.ID] && !superSeen[m.ID] && compatibleWithAnyDecl(paramTypesOf(&m)) {
				superSeen[m.ID] = true
				supers = append(supers, m)
			}
		}
		// Members declared in the type body but not indexed as symbols
		// (Go/TS interface specs): synthesize the declaration and surface
		// the declaring type, as in step 4. Types that already contributed
		// a real member symbol are skipped — nothing to synthesize.
		for _, tid := range contractIDs {
			t, ok := g.symbols[tid]
			if !ok || !g.typeDeclaresMember(&t, methodName) {
				continue
			}
			if _, dup := declaringTypes[t.ID]; dup {
				continue
			}
			if len(g.containedMethods([]string{tid}, methodName)) > 0 {
				continue
			}
			if syn := synthesizeMemberDecl(&t, methodName); !superSeen[syn.ID] && !declIDs[syn.ID] {
				superSeen[syn.ID] = true
				supers = append(supers, syn)
				declaringTypes[t.ID] = t
			}
		}
	}

	// 6. Callers: inbound call edges to any declaration, family member, OR
	// super — resolved by symbol ID, never by name.
	//
	// Supers MUST be included. Sites() reports them as must-change sites and
	// RenamePlan rewrites them at their declaration line, so a caller that
	// reaches the member through a sibling contract is a real break: without
	// this, the rename renamed the super's declaration and left its callers
	// pointing at a method that no longer exists.
	memberIDs := make(map[string]bool, len(decls)+len(family)+len(supers))
	for id := range declIDs {
		memberIDs[id] = true
	}
	for _, m := range family {
		memberIDs[m.ID] = true
	}
	for _, s := range supers {
		memberIDs[s.ID] = true
	}
	callerSeen := make(map[string]bool)
	evidence := callerEvidence{}
	callLines, resolvedLines := callerLines{}, callerLines{}
	var callers []core.SymbolRecord
	for id := range memberIDs {
		for _, ei := range g.inbound[id] {
			edge := g.edges[ei]
			// Compiler-resolved non-call references also break under a
			// rename/signature change: this.match = match, Router<T>['match'],
			// an object literal's match: (m, p) => ... typed as Router.
			nativeRef := edge.Source == core.EvidenceSourceNative &&
				(edge.Type == core.EdgeReads || edge.Type == core.EdgeWrites) ||
				edge.Reason == core.ReasonMemberRef // inst._zod.parse = ...
			if edge.Type != core.EdgeCalls && !nativeRef {
				continue
			}
			if !memberIDs[edge.From] {
				evidence.note(edge)
			}
			// A member's own calls into the set are edit sites too:
			// super().highlight(text) inside an override changes with the
			// signature. The member is listed as a site already; its call
			// positions were dropped (19 of 21 Python misses, 2026-10-14).
			callLines.note(edge, resolvedLines)
			if memberIDs[edge.From] || callerSeen[edge.From] {
				continue
			}
			callerSeen[edge.From] = true
			if s, ok := g.symbols[edge.From]; ok {
				callers = append(callers, s)
			}
		}
	}

	// 7. Contract boundary: supertype names declared anywhere in the upward
	// closure (seed types + indexed supertypes) that resolve to no indexed
	// type are external. If the queried method is a member of a well-known
	// external contract, the result is the project-local closure of a
	// contract the project does not own — flag it. Deliberately fed by the
	// SEED's hierarchy only (not the sibling contracts of step 5b), so the
	// completeness semantics of the queried contract are unchanged.
	hierarchyIDs := make([]string, 0, len(typeIDs)+len(superTypes))
	hierarchyIDs = append(hierarchyIDs, typeIDs...)
	for id := range superTypes {
		hierarchyIDs = append(hierarchyIDs, id)
	}
	externalSupers, overridesExternal := g.externalContract(hierarchyIDs, methodName)
	// Implicitly satisfied library interfaces (Go): calls typed against them
	// are not indexed callers (gin: render's w.Write on an
	// http.ResponseWriter reaches responseWriter.Write).
	seenContract := map[string]bool{}
	for _, group := range [][]core.SymbolRecord{decls, family} {
		for _, m := range group {
			for _, iface := range g.contracts[m.ID] {
				key := iface + "#" + methodName
				if !seenContract[key] {
					seenContract[key] = true
					overridesExternal = append(overridesExternal, key)
				}
			}
		}
	}
	sort.Strings(overridesExternal)
	completeness := "closed"
	if len(overridesExternal) > 0 {
		completeness = "project-local"
	}

	declTypes := make([]core.SymbolRecord, 0, len(declaringTypes))
	for _, t := range declaringTypes {
		declTypes = append(declTypes, t)
	}
	sortSymbols(decls)
	sortSymbols(family)
	sortSymbols(supers)
	sortSymbols(callers)
	sortSymbols(declTypes)
	return &ChangeImpactResult{
		Query:               query,
		Declarations:        decls,
		Supers:              supers,
		Family:              family,
		Callers:             callers,
		DeclaringTypes:      declTypes,
		ExternalSupers:      externalSupers,
		OverridesExternal:   overridesExternal,
		Completeness:        completeness,
		HasHeuristicRefs:    len(evidence.nameMatched()) > 0,
		NameMatchedCallers:  evidence.nameMatched(),
		CallerLines:         callLines.sorted(),
		ResolvedCallerLines: resolvedLines.sorted(),
	}, nil
}

func impactCallerCoverage(r *ChangeImpactResult) string {
	for _, group := range [][]core.SymbolRecord{r.Declarations, r.Supers, r.Family, r.DeclaringTypes} {
		for _, s := range group {
			switch s.Language {
			case "python", "javascript", "php", "ruby":
				return "partial"
			}
		}
	}
	if r.HasHeuristicRefs {
		return "heuristic"
	}
	return "indexed"
}

// synthesizeMemberDecl builds the declaration record for a member that
// exists in a type's source body but not as an indexed symbol (Go interface
// specs, TS interface members in pre-2026-09-26 indexes). The record carries the declaring file so the
// change-set names it even without a real symbol.
func synthesizeMemberDecl(t *core.SymbolRecord, methodName string) core.SymbolRecord {
	signature := ""
	if signatures := interfaceMemberSignatures(t, methodName); len(signatures) > 0 {
		signature = signatures[0]
	}
	return core.SymbolRecord{
		ID:            t.ID + "#" + methodName,
		FilePath:      t.FilePath,
		Language:      t.Language,
		Kind:          core.KindMethod,
		Name:          methodName,
		QualifiedName: t.Name + "." + methodName,
		ParentSymbol:  t.Name,
		Signature:     signature,
		Span:          t.Span,
	}
}

// externalContract inspects the extends/implements clauses of the given type
// symbols: names that resolve to no indexed type are external supertypes, and
// when methodName is a member of a well-known external contract (jdkContract)
// the override is flagged as "Type#method". Caller must hold g.mu.
func (g *CodeGraph) externalContract(typeIDs []string, methodName string) (externalSupers, overridesExternal []string) {
	seenSuper := make(map[string]bool)
	seenOverride := make(map[string]bool)
	for _, tid := range typeIDs {
		t, ok := g.symbols[tid]
		if !ok {
			continue
		}
		for _, name := range declaredSuperNames(&t) {
			simple := name
			if j := strings.LastIndexByte(simple, '.'); j >= 0 {
				simple = simple[j+1:]
			}
			if g.hasIndexedType(simple) {
				continue
			}
			if !seenSuper[name] {
				seenSuper[name] = true
				externalSupers = append(externalSupers, name)
			}
			if members, known := jdkContract[simple]; known && members[methodName] {
				key := name + "#" + methodName
				if !seenOverride[key] {
					seenOverride[key] = true
					overridesExternal = append(overridesExternal, key)
				}
			}
		}
	}
	return externalSupers, overridesExternal
}

// externalRootedImpact answers a change-impact query whose type is not in the
// index: the project-local implementation closure of an external member —
// every indexed type declaring the external name in its extends/implements
// clause, its subtype closure, their matching methods, and their callers.
// This is the deprecation/migration question ("what implements Iterator
// here?"); a signature change to the external member itself is out of the
// project's hands, so Completeness is always "project-local". Caller must
// hold g.mu.
func (g *CodeGraph) externalRootedImpact(query, typeName, methodName string, queryParams []string) (*ChangeImpactResult, error) {
	var seedIDs []string
	for id, s := range g.symbols {
		switch s.Kind {
		case core.KindClass, core.KindInterface, core.KindType, core.KindStruct, core.KindTrait, core.KindEnum:
		default:
			continue
		}
		for _, name := range declaredSuperNames(&s) {
			simple := name
			if j := strings.LastIndexByte(simple, '.'); j >= 0 {
				simple = simple[j+1:]
			}
			if simple == typeName {
				seedIDs = append(seedIDs, id)
				break
			}
		}
	}
	if len(seedIDs) == 0 {
		return nil, fmt.Errorf("change-impact: no type named %q in the graph and no indexed type declares it as a supertype", typeName)
	}

	// Subtype closure below the seeds (the seeds themselves implement the
	// external contract, so they are family roots, not declarations).
	closure := make(map[string]bool, len(seedIDs))
	frontier := append([]string(nil), seedIDs...)
	for _, id := range seedIDs {
		closure[id] = true
	}
	for len(frontier) > 0 {
		node := frontier[0]
		frontier = frontier[1:]
		for _, ei := range g.inbound[node] {
			edge := g.edges[ei]
			if edge.Type != core.EdgeExtends && edge.Type != core.EdgeImplements {
				continue
			}
			if !closure[edge.From] {
				closure[edge.From] = true
				frontier = append(frontier, edge.From)
			}
		}
	}
	closureIDs := make([]string, 0, len(closure))
	for id := range closure {
		closureIDs = append(closureIDs, id)
	}
	sort.Strings(closureIDs) // closure is a map; family order must not vary

	family := g.containedMethods(closureIDs, methodName)
	if len(queryParams) > 0 {
		if byParams := filterByParamTypes(family, queryParams); len(byParams) > 0 {
			family = byParams
		}
	}
	if len(family) == 0 {
		return nil, fmt.Errorf("change-impact: no indexed implementation of %s.%s (external type; %d project types declare it as a supertype)",
			typeName, methodName, len(seedIDs))
	}

	memberIDs := make(map[string]bool, len(family))
	for _, m := range family {
		memberIDs[m.ID] = true
	}
	callerSeen := make(map[string]bool)
	evidence := callerEvidence{}
	callLines, resolvedLines := callerLines{}, callerLines{}
	var callers []core.SymbolRecord
	for id := range memberIDs {
		for _, ei := range g.inbound[id] {
			edge := g.edges[ei]
			if edge.Type != core.EdgeCalls {
				continue
			}
			if !memberIDs[edge.From] {
				evidence.note(edge)
			}
			callLines.note(edge, resolvedLines) // members' own calls too (see changeImpactScoped)
			if memberIDs[edge.From] || callerSeen[edge.From] {
				continue
			}
			callerSeen[edge.From] = true
			if s, ok := g.symbols[edge.From]; ok {
				callers = append(callers, s)
			}
		}
	}

	sortSymbols(family)
	sortSymbols(callers)
	return &ChangeImpactResult{
		Query:               query,
		Family:              family,
		Callers:             callers,
		ExternalSupers:      []string{typeName},
		OverridesExternal:   []string{typeName + "#" + methodName},
		Completeness:        "project-local",
		HasHeuristicRefs:    len(evidence.nameMatched()) > 0,
		NameMatchedCallers:  evidence.nameMatched(),
		CallerLines:         callLines.sorted(),
		ResolvedCallerLines: resolvedLines.sorted(),
	}, nil
}

// declaredSuperNames extracts the supertype names written in a type's
// declaration clause — the same sources buildExtendsImplements reads — so
// external names (which produce no edges) are still visible for boundary
// reporting.
func declaredSuperNames(s *core.SymbolRecord) []string {
	switch s.Language {
	case "typescript", "tsx", "javascript", "java", "php":
		// PHP uses the same `extends`/`implements` keywords. Without this
		// case a PHP class extending a vendor base always reported
		// Completeness "closed" even though the contract left the index.
		// Java and PHP enums implement interfaces too.
		if s.Kind != core.KindClass && s.Kind != core.KindInterface &&
			!(s.Kind == core.KindEnum && (s.Language == "java" || s.Language == "php")) {
			return nil
		}
		text := declHeader(s)
		text = stripAngleBrackets(text)
		names := matchNameList(extendsRe, text)
		return append(names, matchNameList(implementsRe, text)...)
	case "csharp":
		// `class Foo : Base, IThing` — base classes AND interfaces both
		// carry the contract here, unlike classExtendsNames (missingimpl.go)
		// which deliberately keeps only the base for inheritance purposes.
		if s.Kind != core.KindClass && s.Kind != core.KindInterface && s.Kind != core.KindStruct {
			return nil
		}
		text := declHeader(s)
		return csharpBaseNames(stripAngleBrackets(text))
	case "swift":
		if s.Kind != core.KindClass && s.Kind != core.KindStruct &&
			s.Kind != core.KindEnum && s.Kind != core.KindInterface {
			return nil
		}
		text := declHeader(s)
		return swiftBaseNames(text)
	case "kotlin":
		if s.Kind != core.KindClass && s.Kind != core.KindInterface && s.Kind != core.KindEnum {
			return nil
		}
		text := declHeader(s)
		var out []string
		for _, raw := range kotlinBaseNames(text) {
			if name, _ := kotlinBaseNameAndCtor(raw); name != "" {
				out = append(out, name)
			}
		}
		return out
	case "objc":
		if s.Kind != core.KindClass && s.Kind != core.KindInterface {
			return nil
		}
		text := declHeader(s)
		var out []string
		if m := objcSuperclassRe.FindStringSubmatch(text); len(m) == 2 {
			out = append(out, m[1])
		}
		return append(out, objcProtocolNames(text)...)
	case "python":
		if s.Kind != core.KindClass {
			return nil
		}
		return pythonClassBases(s)
	}
	// Go and Rust have NO declared-supertype clause on the type: Go interface
	// satisfaction is structural (derived by method-set inclusion, and only
	// for interfaces we index) and Rust's is on separate `impl Trait for T`
	// blocks. So there is no text to read here, and a type satisfying an
	// EXTERNAL contract (io.Reader, a crate trait) cannot be detected — such
	// a change-set is reported "closed" though it is really project-local.
	// Detecting it needs method-set matching against unindexed dependency
	// interfaces, which the index does not carry. Documented, not silently
	// assumed.
	return nil
}

// hasIndexedType reports whether any indexed symbol of a type kind has the
// given simple name. Caller must hold g.mu.
func (g *CodeGraph) hasIndexedType(name string) bool {
	for _, id := range g.idsNamed(name) {
		switch g.symbols[id].Kind {
		case core.KindClass, core.KindInterface, core.KindType, core.KindStruct, core.KindTrait, core.KindEnum:
			return true
		}
	}
	return false
}

// jdkContract maps well-known java.lang / java.util / java.util.function /
// java.io interface simple names to their member methods, so an override of
// an external contract can be flagged definitively rather than guessed. The
// table is deliberately small: absence here only means "not flagged", never
// "not external" (ExternalSupers still reports the name).
var jdkContract = map[string]map[string]bool{
	"Iterator":      set("hasNext", "next", "remove", "forEachRemaining"),
	"ListIterator":  set("hasNext", "next", "remove", "forEachRemaining", "hasPrevious", "previous", "nextIndex", "previousIndex", "set", "add"),
	"Iterable":      set("iterator", "forEach", "spliterator"),
	"Enumeration":   set("hasMoreElements", "nextElement", "asIterator"),
	"Collection":    set("size", "isEmpty", "contains", "iterator", "toArray", "add", "remove", "containsAll", "addAll", "removeAll", "retainAll", "clear", "removeIf", "spliterator", "stream", "parallelStream", "forEach"),
	"List":          set("size", "isEmpty", "contains", "iterator", "toArray", "add", "remove", "containsAll", "addAll", "removeAll", "retainAll", "clear", "get", "set", "indexOf", "lastIndexOf", "listIterator", "subList", "replaceAll", "sort"),
	"Set":           set("size", "isEmpty", "contains", "iterator", "toArray", "add", "remove", "containsAll", "addAll", "removeAll", "retainAll", "clear"),
	"Queue":         set("add", "offer", "remove", "poll", "element", "peek"),
	"Deque":         set("addFirst", "addLast", "offerFirst", "offerLast", "removeFirst", "removeLast", "pollFirst", "pollLast", "getFirst", "getLast", "peekFirst", "peekLast", "push", "pop", "descendingIterator"),
	"Map":           set("size", "isEmpty", "containsKey", "containsValue", "get", "put", "remove", "putAll", "clear", "keySet", "values", "entrySet", "getOrDefault", "forEach", "replaceAll", "putIfAbsent", "replace", "computeIfAbsent", "computeIfPresent", "compute", "merge"),
	"SortedMap":     set("comparator", "subMap", "headMap", "tailMap", "firstKey", "lastKey"),
	"NavigableMap":  set("lowerEntry", "lowerKey", "floorEntry", "floorKey", "ceilingEntry", "ceilingKey", "higherEntry", "higherKey", "firstEntry", "lastEntry", "pollFirstEntry", "pollLastEntry", "descendingMap", "navigableKeySet", "descendingKeySet"),
	"SortedSet":     set("comparator", "subSet", "headSet", "tailSet", "first", "last"),
	"NavigableSet":  set("lower", "floor", "ceiling", "higher", "pollFirst", "pollLast", "descendingSet", "descendingIterator"),
	"Entry":         set("getKey", "getValue", "setValue"),
	"Comparable":    set("compareTo"),
	"Comparator":    set("compare", "reversed", "thenComparing"),
	"Runnable":      set("run"),
	"Callable":      set("call"),
	"AutoCloseable": set("close"),
	"Closeable":     set("close"),
	"Flushable":     set("flush"),
	"CharSequence":  set("length", "charAt", "subSequence", "chars", "codePoints"),
	"Appendable":    set("append"),
	"Function":      set("apply", "compose", "andThen"),
	"BiFunction":    set("apply", "andThen"),
	"Supplier":      set("get"),
	"Consumer":      set("accept", "andThen"),
	"BiConsumer":    set("accept", "andThen"),
	"Predicate":     set("test", "and", "or", "negate"),
	"BiPredicate":   set("test", "and", "or", "negate"),
	"UnaryOperator": set("apply"),
	"Spliterator":   set("tryAdvance", "forEachRemaining", "trySplit", "estimateSize", "characteristics", "getComparator"),
}

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// typeDeclaresMember reports whether source text or native override evidence
// establishes a member on a type whose parser does not emit member symbols.
func (g *CodeGraph) typeDeclaresMember(t *core.SymbolRecord, method string) bool {
	if t.RawText == "" {
		return false
	}
	var re *regexp.Regexp
	switch t.Language {
	case "go":
		re = goIfaceMethodRe
	case "typescript", "tsx", "javascript":
		re = tsIfaceMethodRe
	default:
		return false
	}
	body := maskCode(t.Language, t.RawText)
	if i := strings.IndexByte(body, '{'); i >= 0 {
		body = body[i+1:]
	}
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		if m[1] == method {
			return true
		}
	}
	for _, ei := range g.outbound[t.ID] {
		edge := g.edges[ei]
		if edge.Type == core.EdgeContains && edge.Source == core.EvidenceSourceNative && edge.To == t.ID+"#"+method {
			return true
		}
	}
	// Native analyzers can prove members inherited through embedded external
	// interfaces even when the member text is absent from this declaration.
	for _, ei := range g.inbound[t.ID] {
		edge := g.edges[ei]
		if edge.Type != core.EdgeOverrides || edge.Source != core.EvidenceSourceNative {
			continue
		}
		if source, ok := g.symbols[edge.From]; ok && source.Kind == core.KindMethod && source.Name == method {
			return true
		}
	}
	return false
}

// containedMethods returns methods/functions named methodName reached from
// the given type symbol IDs via contains edges.
func (g *CodeGraph) containedMethods(typeIDs []string, methodName string) []core.SymbolRecord {
	var out []core.SymbolRecord
	// Go joins a receiver's methods to every same-named type in its package
	// (build-tag twins), so two seeds can contain the same method; list it
	// once.
	seen := map[string]bool{}
	for _, tid := range typeIDs {
		for _, ei := range g.outbound[tid] {
			edge := g.edges[ei]
			if edge.Type != core.EdgeContains {
				continue
			}
			s, ok := g.symbols[edge.To]
			if !ok || s.Name != methodName || seen[s.ID] {
				continue
			}
			seen[s.ID] = true
			// Constructors count: Rust's Type::new and C#/Java constructors
			// are KindConstructor, and "GlobSetBuilder.new declares no
			// method new" while listing new among its members was the
			// symptom of leaving them out.
			if s.Kind == core.KindMethod || s.Kind == core.KindFunction || s.Kind == core.KindConstructor {
				out = append(out, s)
			} else if s.Kind == core.KindField && (s.Language == "typescript" || s.Language == "tsx" || s.Language == "javascript") {
				// TS/JS: a function-valued property implements a method
				// (hono RegExpRouter: match: typeof match<Router<T>, T> = match
				// implements Router.match); it is part of the family.
				out = append(out, s)
			}
		}
		out = g.outOfLineDefinitions(tid, methodName, seen, out)
	}
	return out
}

// outOfLineDefinitions adds a C/C++ type's member definitions written
// outside the class body ("double Circle::area() const { ... }" in a .cpp
// next to the class in its header). They carry ParentSymbol but no contains
// edge, so the family listed only the header declarations and named the
// definitions "code naming another area (not in this change)" (GAP-11,
// 2026-11-28).
func (g *CodeGraph) outOfLineDefinitions(tid, methodName string, seen map[string]bool, out []core.SymbolRecord) []core.SymbolRecord {
	t, ok := g.symbols[tid]
	if !ok || (t.Language != "cpp" && t.Language != "c") {
		return out
	}
	for _, id := range g.idsNamed(methodName) {
		s := g.symbols[id]
		if seen[s.ID] || s.Language != t.Language || s.FilePath == t.FilePath ||
			(s.ParentSymbol != t.Name && s.ParentSymbol != t.QualifiedName) {
			continue
		}
		if s.Kind != core.KindMethod && s.Kind != core.KindFunction && s.Kind != core.KindConstructor {
			continue
		}
		seen[s.ID] = true
		out = append(out, s)
	}
	return out
}

// signatureAnchor is one declaration's parameter list plus the type
// parameters that act as wildcards when matching overrides against it.
type signatureAnchor struct {
	params    []string
	wildcards map[string]bool
}

// maxLooseCandidates bounds how many candidates a bare-name error lists —
// enough to disambiguate by hand, short enough to stay readable.
const maxLooseCandidates = 10

// resolveLooseQueryLocked turns a caller-friendly query into the canonical
// "Type.method" form the change-set parser requires. The caller must hold at
// least g.mu.RLock.
//
// Rationale: change_impact/rename_plan/missing_implementations demanded
// "Type.method" and rejected everything else, so a perfectly unambiguous
// `change-impact Render` failed outright — a real ergonomic wall (it is what
// broke the gin task in our own benchmark harness).
//
// Deliberately never guesses. A name that resolves to exactly one member
// symbol is pinned silently; anything ambiguous returns the candidates and
// makes the caller choose, because the completeness claim these tools carry
// is worthless if the tool silently answered about a different symbol.
//
// Accepted forms:
//   - "Type.method", "Type.method(P)", "pkg.Type.method" — returned unchanged
//     (fast path: an interior dot means it is already canonical).
//   - "method"      — pinned to "Type.method" when exactly one member matches.
//   - "file.go:120" — the member whose span contains that line.
func (g *CodeGraph) resolveLooseQueryLocked(query string) (string, error) {
	return g.resolveLooseQueryScopedLocked(query, "")
}

func (g *CodeGraph) resolveLooseQueryScopedLocked(query, file string) (string, error) {
	q := strings.TrimSpace(query)
	// A parameter list may itself contain dots ("m(java.util.Map)"), so judge
	// canonical-ness on the part before "(".
	head := q
	if i := strings.IndexByte(head, '('); i >= 0 {
		head = head[:i]
	}
	// C++, Rust and PHP spell a member Type::method; symbols are indexed
	// with dots. lookup took the native spelling and change-impact did not
	// ("no method or function named Shape::area", GAP-11, 2026-11-28). The
	// parameter list keeps its own spelling (std::string).
	// Only the member separator changes: a C++ owner keeps its namespace
	// ("ns::Shape.area"), which the type lookup below resolves.
	if i := strings.LastIndex(head, "::"); i > 0 && !strings.Contains(head[i+2:], ".") {
		dotted := head[:i] + "." + head[i+2:]
		q, head = dotted+q[len(head):], dotted
	}
	if dot := strings.LastIndexByte(head, '.'); dot > 0 && dot < len(head)-1 {
		if !looksLikeFileRef(head) {
			return q, nil // already canonical
		}
	}

	// file.go:120 — resolve through the symbol whose span covers the line.
	if path, line, ok := parseFileLineRef(q); ok {
		return g.resolveFileLineLocked(query, path, line)
	}

	if head == "" {
		return "", fmt.Errorf("change-impact: empty query")
	}
	var queryParams []string
	hasParamList := false
	if open := strings.IndexByte(q, '('); open >= 0 {
		if !strings.HasSuffix(q, ")") {
			return "", fmt.Errorf("change-impact: unbalanced parameter list in %q", query)
		}
		hasParamList = true
		inner := strings.TrimSpace(q[open+1 : len(q)-1])
		if inner != "" {
			for _, p := range splitTopLevel(inner, ',') {
				queryParams = append(queryParams, bareTypeToken(p))
			}
		}
	}

	// Bare member name: collect every function/method symbol with that name.
	type cand struct {
		sym *core.SymbolRecord
	}
	var matches []cand
	for _, i := range g.idsNamed(head) {
		s := g.symbols[i]
		if file != "" && !strings.Contains(s.FilePath, file) {
			continue
		}
		switch s.Kind {
		case core.KindMethod, core.KindFunction, core.KindConstructor:
		default:
			if !mainframeAnchorKind(s.Kind) {
				continue
			}
		}
		sym := s
		if hasParamList {
			actual := paramTypesOf(&sym)
			if len(actual) != len(queryParams) {
				continue
			}
			matched := true
			for i := range actual {
				if !sameParamType(actual[i], queryParams[i]) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		matches = append(matches, cand{sym: &sym})
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("change-impact: no method or function named %q is indexed%s",
			query, g.didYouMeanLocked(head))
	}

	// Collapse to the distinct canonical queries the matches imply: several
	// files declaring the same Type.method (overrides) are ONE query, and
	// resolving it is exactly what change_impact then expands.
	canonical := map[string][]*core.SymbolRecord{}
	var order []string
	for _, m := range matches {
		c := canonicalQueryFor(m.sym)
		if _, seen := canonical[c]; !seen {
			order = append(order, c)
		}
		canonical[c] = append(canonical[c], m.sym)
	}
	if len(order) == 1 {
		return order[0], nil
	}
	// A bare name scoped to a file names the top-level function of that
	// name there: a member of the same name is addressable as Type.method,
	// a package-level function has no other spelling. Without this, chi's
	// URLParam (func, context.go) and Context.URLParam (method, same file)
	// stayed ambiguous under the very retry the ambiguity suggested, and
	// the function and its 24 callers were unreachable (2026-10-12).
	if file != "" && !hasParamList && strings.IndexByte(head, '.') < 0 {
		if _, ok := canonical[head]; ok {
			return head, nil
		}
	}
	// Production declarations first, anonymous and test-file ones last: the
	// list is capped at ten, and commons-lang's `accept` showed ten
	// anonymous FailableTest classes while the Failable* interfaces were
	// among the "35 more".
	weak := func(q string) bool {
		syms := canonical[q]
		if strings.Contains(q, "<anonymous") {
			return true
		}
		for _, s := range syms {
			if !core.IsTestPath(s.FilePath) {
				return false
			}
		}
		return len(syms) > 0
	}
	sort.SliceStable(order, func(i, j int) bool {
		if wi, wj := weak(order[i]), weak(order[j]); wi != wj {
			return !wi
		}
		return order[i] < order[j]
	})
	return "", fmt.Errorf("change-impact: %q is ambiguous — %d candidates:%s\nre-run with one of these",
		query, len(order), formatCandidates(order, canonical))
}

// freeFunctionImpactLocked returns the callers-only change-set for a
// package-level function (a query with no dot that resolved to symbols
// carrying no ParentSymbol), or nil when the query is not that shape.
//
// Completeness is "callers-only": there is no type hierarchy to close over,
// so the answer is every resolved inbound call edge and nothing more. Callers
// must not read it as the closed guarantee Type.method queries carry.
func (g *CodeGraph) freeFunctionImpactLocked(query, file string) *ChangeImpactResult {
	if strings.ContainsAny(query, ".(") {
		return nil
	}
	var decls []core.SymbolRecord
	declIDs := map[string]bool{}
	for id := range g.symbols {
		s := g.symbols[id]
		if s.Name != query || s.ParentSymbol != "" {
			continue
		}
		if file != "" && !strings.Contains(s.FilePath, file) {
			continue
		}
		switch s.Kind {
		case core.KindFunction, core.KindMethod, core.KindConstructor:
		default:
			if !mainframeAnchorKind(s.Kind) {
				continue
			}
		}
		decls = append(decls, s)
		declIDs[s.ID] = true
	}
	if len(decls) == 0 {
		return nil
	}
	dataAnchor := false
	for _, d := range decls {
		if mainframeDataKind(d.Kind) {
			dataAnchor = true
			break
		}
	}
	evidence := callerEvidence{}
	callLines, resolvedLines := callerLines{}, callerLines{}
	seen := map[string]bool{}
	var callers []core.SymbolRecord
	for id := range declIDs {
		for _, ei := range g.inbound[id] {
			edge := g.edges[ei]
			// A compiler-resolved value reference to a function
			// (`apply(Handle)`) breaks under a signature change like a call.
			nativeRef := edge.Source == core.EvidenceSourceNative && (edge.Type == core.EdgeReads || edge.Type == core.EdgeWrites) ||
				edge.Reason == core.ReasonMemberRef
			accept := edge.Type == core.EdgeCalls || nativeRef ||
				(dataAnchor && (edge.Type == core.EdgeReads || edge.Type == core.EdgeWrites || edge.Type == core.EdgeRedefines))
			if !accept {
				continue
			}
			callLines.note(edge, resolvedLines) // recursion is an edit site too
			if declIDs[edge.From] {
				continue
			}
			evidence.note(edge)
			if seen[edge.From] {
				continue
			}
			seen[edge.From] = true
			if s, ok := g.symbols[edge.From]; ok {
				callers = append(callers, s)
			}
		}
	}
	sortSymbols(decls)
	sortSymbols(callers)
	return &ChangeImpactResult{
		Query:               query,
		Declarations:        decls,
		Callers:             callers,
		Completeness:        "callers-only",
		HasHeuristicRefs:    len(evidence.nameMatched()) > 0,
		NameMatchedCallers:  evidence.nameMatched(),
		CallerLines:         callLines.sorted(),
		ResolvedCallerLines: resolvedLines.sorted(),
		ReExports:           g.jsReExportsLocked(decls),
	}
}

// canonicalQueryFor renders the canonical query for a symbol: "Type.method"
// for members, and the bare name for a package-level function (which has no
// declaring type — change_impact handles those through its callers-only path).
func canonicalQueryFor(s *core.SymbolRecord) string {
	if s.ParentSymbol != "" {
		return s.ParentSymbol + "." + s.Name
	}
	return s.Name
}

func (g *CodeGraph) rejectCrossLanguageSeedsLocked(operation, query string, typeIDs []string) error {
	if len(typeIDs) < 2 {
		return nil
	}
	firstLanguage := g.symbols[typeIDs[0]].Language
	var candidates []string
	crossesFamily := false
	for _, id := range typeIDs {
		symbol := g.symbols[id]
		candidates = append(candidates, fmt.Sprintf("%s (%s, %s)", symbol.QualifiedName, symbol.Language, symbol.FilePath))
		if !callLanguagesCompatible(firstLanguage, symbol.Language) {
			crossesFamily = true
		}
	}
	if !crossesFamily {
		return nil
	}
	sort.Strings(candidates)
	return fmt.Errorf("%s: %q is ambiguous across language families; scope the query by declaring file: %s",
		operation, query, strings.Join(candidates, "; "))
}

// formatCandidates renders one line per candidate query with a sample location.
func formatCandidates(order []string, byQuery map[string][]*core.SymbolRecord) string {
	var b strings.Builder
	for i, q := range order {
		if i >= maxLooseCandidates {
			fmt.Fprintf(&b, "\n  … and %d more", len(order)-maxLooseCandidates)
			break
		}
		syms := byQuery[q]
		fmt.Fprintf(&b, "\n  %s", q)
		if len(syms) > 0 {
			fmt.Fprintf(&b, "  (%s:%d", syms[0].FilePath, syms[0].Span.Start)
			if n := len(syms); n > 1 {
				fmt.Fprintf(&b, " +%d more", n-1)
			}
			b.WriteString(")")
		}
	}
	return b.String()
}

// didYouMeanLocked appends a short list of indexed member names sharing the
// query's case-insensitive prefix, so a typo is self-correcting.
func (g *CodeGraph) didYouMeanLocked(name string) string {
	if len(name) < 3 {
		return ""
	}
	lower := strings.ToLower(name)
	// One suggestion per member name: of the owners that declare it, the
	// first in sorted order, so the list does not depend on map order.
	byName := map[string]string{}
	for id := range g.symbols {
		s := g.symbols[id]
		switch s.Kind {
		case core.KindMethod, core.KindFunction, core.KindConstructor:
		default:
			if !mainframeAnchorKind(s.Kind) {
				continue
			}
		}
		ls := strings.ToLower(s.Name)
		if ls == lower {
			continue
		}
		if strings.HasPrefix(ls, lower) || strings.HasPrefix(lower, ls) {
			q := canonicalQueryFor(&s)
			if have, ok := byName[s.Name]; !ok || q < have {
				byName[s.Name] = q
			}
		}
	}
	if len(byName) == 0 {
		return ""
	}
	near := make([]string, 0, len(byName))
	for _, q := range byName {
		near = append(near, q)
	}
	sort.Strings(near)
	if len(near) > maxLooseCandidates {
		near = near[:maxLooseCandidates]
	}
	return " — did you mean: " + strings.Join(near, ", ")
}

// looksLikeFileRef reports whether a dotted token is really a path reference
// ("render/json.go:12", "config.py:40") rather than a Type.method query.
func looksLikeFileRef(s string) bool {
	_, _, ok := parseFileLineRef(s)
	return ok
}

// parseFileLineRef splits "path/to/file.ext:120".
func parseFileLineRef(s string) (path string, line int, ok bool) {
	i := strings.LastIndexByte(s, ':')
	if i <= 0 || i == len(s)-1 {
		return "", 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(s[i+1:]))
	if err != nil || n <= 0 {
		return "", 0, false
	}
	p := strings.TrimSpace(s[:i])
	if p == "" || !strings.Contains(p, ".") {
		return "", 0, false
	}
	return p, n, true
}

// resolveFileLineLocked pins the innermost member whose span contains line.
func (g *CodeGraph) resolveFileLineLocked(query, path string, line int) (string, error) {
	var best *core.SymbolRecord
	for id := range g.symbols {
		s := g.symbols[id]
		if s.FilePath != path {
			continue
		}
		switch s.Kind {
		case core.KindMethod, core.KindFunction, core.KindConstructor:
		default:
			if !mainframeAnchorKind(s.Kind) {
				continue
			}
		}
		if line < s.Span.Start || line > s.Span.End {
			continue
		}
		// Innermost wins: the tightest span containing the line.
		if best == nil || (s.Span.End-s.Span.Start) < (best.Span.End-best.Span.Start) {
			sym := s
			best = &sym
		}
	}
	if best == nil {
		return "", fmt.Errorf("change-impact: no method or function at %s covering line %d", path, line)
	}
	return canonicalQueryFor(best), nil
}

// parseChangeImpactQuery splits "Type.method" / "Type.method(A, B)" /
// "Outer.Inner.method(...)" into the type's simple name, the method name, and
// optional bare parameter types.
func parseChangeImpactQuery(query string) (typeName, methodName string, params []string, err error) {
	q := strings.TrimSpace(query)
	if i := strings.IndexByte(q, '('); i >= 0 {
		if !strings.HasSuffix(q, ")") {
			return "", "", nil, fmt.Errorf("change-impact: unbalanced parameter list in %q", query)
		}
		inner := strings.TrimSpace(q[i+1 : len(q)-1])
		if inner != "" {
			for _, p := range splitTopLevel(inner, ',') {
				params = append(params, bareTypeToken(p))
			}
		}
		q = q[:i]
	}
	dot := strings.LastIndexByte(q, '.')
	if dot <= 0 || dot == len(q)-1 {
		return "", "", nil, fmt.Errorf("change-impact: query must be Type.method or Type.method(Params), got %q", query)
	}
	methodName = q[dot+1:]
	typeName = q[:dot]
	// Nested types keep only the innermost segment: symbols are indexed by
	// simple name, and contains edges do the precise scoping.
	if j := strings.LastIndexByte(typeName, '.'); j >= 0 {
		typeName = typeName[j+1:]
	}
	return typeName, methodName, params, nil
}

// paramTypesOf returns the bare parameter types of a method, or nil when the
// signature is unparseable (neutral evidence).
func paramTypesOf(s *core.SymbolRecord) []string {
	if s.Language == "java" {
		return javaParamTypes(s)
	}
	if s.Language == "python" {
		// Python has no overloading: a same-named method in a subclass
		// overrides whatever its annotations say, and narrowing them is
		// routine (werkzeug UUIDConverter.to_url(value: uuid.UUID) overrides
		// BaseConverter.to_url(value: t.Any) and was dropped from the family).
		return nil
	}
	src := s.Signature
	if !strings.Contains(src, ")") {
		src = s.RawText
	}
	inner := tsDeclParams(s.Language, src)
	if s.Language == "go" {
		gi, ok := goDeclParamsOK(src)
		if !ok {
			return nil // unparsable: genuinely unknown, stays neutral
		}
		if gi == "" {
			// A PARSED empty parameter list is hard evidence, not absence
			// of evidence. Returning nil here made every zero-param Go
			// member compatible with everything: a synthesized interface
			// anchor like `Status() int` accepted same-named methods of ANY
			// arity into the family — measured on a single-method-interface
			// fixture, where Context.Status(int) joined ResponseWriter.
			// Status()'s family and the rename plan edited the wrong
			// method's declaration.
			return []string{}
		}
		return goParamTokens(gi)
	}
	if inner == "" {
		return nil
	}
	if s.Language == "python" {
		return pyParamTypeTokens(inner)
	}
	var out []string
	for _, gr := range splitParams(s.Language, inner) {
		token := bareTypeToken(gr)
		switch s.Language {
		case "typescript", "tsx", "javascript":
			token = tsParamTypeToken(gr)
		}
		if token == "" {
			return nil
		}
		out = append(out, token)
	}
	return out
}

// pyParamTypeTokens reads Python parameters by their annotations. An
// unannotated parameter has no type evidence at all -- reading its NAME as a
// type made `def invoke(self, ctx)` incompatible with `def invoke(self, ctx:
// Context)`, dropping click's OptParseCommand.invoke override from
// Command.invoke's family (2026-09-27 wide bed). Python has no overloading,
// so one unannotated parameter makes the whole list neutral (nil).
func pyParamTypeTokens(inner string) []string {
	var out []string
	for i, gr := range splitParams("python", inner) {
		gr = strings.TrimSpace(gr)
		name, ann, annotated := strings.Cut(gr, ":")
		name = strings.TrimSpace(name)
		if i == 0 && !annotated && (name == "self" || name == "cls") {
			continue
		}
		if name == "*" || name == "/" {
			continue // keyword-only / positional-only markers
		}
		if !annotated {
			return nil
		}
		if eq := strings.Index(ann, "="); eq >= 0 {
			ann = ann[:eq]
		}
		token := bareTypeToken(strings.TrimSpace(ann))
		if token == "" {
			return nil
		}
		out = append(out, token)
	}
	return out
}

// goParamTokens tokenizes a Go parameter list into comparable type tokens.
// Three Go-specific shapes a naive per-group split gets wrong:
//   - grouped parameters share the trailing type: "a, b string" → [string string]
//     (per-group, the bare "a" would tokenize as a type named "a");
//   - function-typed parameters ("fn func(ctx context.Context) error") reduce
//     to the canonical token "func" — strings.Fields would return "error";
//   - unnamed lists (interface specs: "(context.Context, DBTransactionFunc)")
//     tokenize each group as a bare type. Go forbids mixing named and unnamed
//     parameters, so "any group carries name+type" decides the reading.
//
// Returns nil (neutral evidence, like paramTypesOf) when a token cannot be
// recovered.
func goParamTokens(inner string) []string {
	groups := splitParams("go", inner)
	n := len(groups)
	types := make([]string, n)
	named := false
	for i, gr := range groups {
		fields := strings.Fields(strings.TrimSpace(gr))
		if len(fields) == 0 {
			return nil
		}
		if len(fields) >= 2 {
			named = true
			types[i] = strings.Join(fields[1:], " ")
		}
	}
	if !named {
		for i, gr := range groups {
			types[i] = strings.TrimSpace(gr)
		}
	} else {
		// Right-to-left: a name-only group inherits the next declared type.
		carry := ""
		for i := n - 1; i >= 0; i-- {
			if types[i] != "" {
				carry = types[i]
			} else {
				types[i] = carry
			}
		}
	}
	out := make([]string, n)
	for i, t := range types {
		t = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "..."))
		t = strings.TrimPrefix(t, "*")
		if strings.HasPrefix(t, "func") {
			out[i] = "func"
			continue
		}
		out[i] = bareTypeToken(goUnqualified(t))
		if out[i] == "" {
			return nil
		}
	}
	return out
}

// goUnqualified drops package qualifiers from a Go type expression, keeping
// its shape: "[]*age.Stanza" -> "[]*Stanza", "map[string]http.Header" ->
// "map[string]Header". An implementation in another package spells the
// interface's parameter types with the qualifier; bareTypeToken alone cut
// everything before the last dot, so "[]*age.Stanza" became "Stanza" and
// never matched the interface's "[]*Stanza".
func goUnqualified(t string) string {
	var b strings.Builder
	start := 0
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c == '.' {
			// Drop the identifier just written before the dot.
			j := i
			for j > start && isGoIdentByte(t[j-1]) {
				j--
			}
			if j < i {
				b.WriteString(t[start:j])
				start = i + 1
			}
		}
	}
	b.WriteString(t[start:])
	return b.String()
}

func isGoIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// parenthesizedAt returns the content and closing offset of the balanced
// parenthesis beginning at open. Nested function types are supported.
func parenthesizedAt(text string, open int) (string, int, bool) {
	if open < 0 || open >= len(text) || text[open] != '(' {
		return "", 0, false
	}
	depth := 0
	for i := open; i < len(text); i++ {
		switch text[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return text[open+1 : i], i, true
			}
		}
	}
	return "", 0, false
}

// goDeclParams skips a method receiver before returning its parameter list.
// Interface specs have no "func (receiver)" prefix and use the first list.
func goDeclParams(signature string) string {
	params, _ := goDeclParamsOK(signature)
	return params
}

// goDeclParamsOK distinguishes "parsed, zero parameters" (ok=true, "") from
// "no parameter list found" (ok=false) — signatureCompatible treats the two
// completely differently (evidence vs neutrality).
func goDeclParamsOK(signature string) (string, bool) {
	trimmed := strings.TrimSpace(signature)
	open := strings.IndexByte(trimmed, '(')
	if open < 0 {
		return "", false
	}
	if strings.HasPrefix(trimmed, "func (") {
		_, receiverClose, ok := parenthesizedAt(trimmed, open)
		if !ok {
			return "", false
		}
		open = strings.IndexByte(trimmed[receiverClose+1:], '(')
		if open < 0 {
			return "", false
		}
		open += receiverClose + 1
	}
	params, _, ok := parenthesizedAt(trimmed, open)
	if !ok {
		return "", false
	}
	return params, true
}

func tsParamTypeToken(param string) string {
	depth := 0
	for i, r := range param {
		switch r {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			if depth > 0 {
				depth--
			}
		case ':':
			if depth == 0 {
				return bareTypeToken(param[i+1:])
			}
		}
	}
	return ""
}

// bareTypeToken reduces a parameter fragment to a bare comparable type token:
// last dotted segment, generics stripped, arrays kept.
func bareTypeToken(p string) string {
	p = strings.TrimSpace(p)
	// "final @Nullable CharSequence seq" → take the type-looking field.
	fields := strings.Fields(p)
	for len(fields) > 1 && (fields[0] == "final" || strings.HasPrefix(fields[0], "@")) {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return ""
	}
	t := fields[0]
	if i := strings.IndexByte(t, '<'); i > 0 && strings.Contains(t, ">") {
		t = t[:i] + t[strings.LastIndexByte(t, '>')+1:]
	}
	t = strings.ReplaceAll(t, "...", "[]")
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

// typeParamWildcards collects the declaration's generic placeholders (its own
// and its declaring type's type parameters) — parameter positions holding one
// of these match any concrete type in an override.
func typeParamWildcards(symbols map[string]core.SymbolRecord, decl *core.SymbolRecord) map[string]bool {
	wild := make(map[string]bool)
	add := func(tps []string) {
		for _, tp := range tps {
			// "T extends Foo" → "T"
			name := strings.Fields(strings.TrimSpace(tp))
			if len(name) > 0 {
				wild[name[0]] = true
			}
		}
	}
	add(decl.TypeParameters)
	if decl.ParentSymbol != "" {
		for _, s := range symbols {
			if s.Name == decl.ParentSymbol && s.FilePath == decl.FilePath {
				add(s.TypeParameters)
				break
			}
		}
	}
	return wild
}

// signatureCompatible reports whether a candidate override's parameter list
// can implement the declaration's: same arity, each position equal — where a
// wildcard (type-parameter) position on the declaration side matches
// anything, and an unparseable side is neutral (kept).
func signatureCompatible(declParams, candParams []string, wildcards map[string]bool) bool {
	if declParams == nil || candParams == nil {
		return true // neutral: absence of evidence never excludes
	}
	if len(declParams) != len(candParams) {
		return false
	}
	for i := range declParams {
		if declParams[i] == candParams[i] {
			continue
		}
		if wildcards[declParams[i]] {
			continue
		}
		// Single-uppercase-letter tokens are conventionally type variables
		// even when the declaring type's parameter list wasn't captured.
		if len(declParams[i]) == 1 && declParams[i][0] >= 'A' && declParams[i][0] <= 'Z' {
			continue
		}
		return false
	}
	return true
}

// sameParamType compares two parameter type tokens. Case matters: Java's
// boolean and Boolean (long/Long, double/Double, ...) are different
// overloads, and comparing case-insensitively answered value(boolean) with
// the value(Boolean) declaration too. Only C#'s keyword aliases of the same
// type (string/String, object/Object) compare equal across case.
func sameParamType(a, b string) bool {
	if a == b {
		return true
	}
	if !strings.EqualFold(a, b) {
		return false
	}
	switch strings.ToLower(a) {
	case "string", "object":
		return true
	}
	return false
}

// filterByParamTypes keeps candidates whose parameter types equal the given
// list exactly (bare-token comparison).
func filterByParamTypes(cands []core.SymbolRecord, params []string) []core.SymbolRecord {
	var out []core.SymbolRecord
	for _, c := range cands {
		got := paramTypesOf(&c)
		if len(got) != len(params) {
			continue
		}
		match := true
		for i := range params {
			if !sameParamType(got[i], params[i]) {
				match = false
				break
			}
		}
		if match {
			out = append(out, c)
		}
	}
	return out
}

// seedInFileLocked reports whether a seed type matches a declaring-file
// fragment ("" matches every type). Go receivers and their methods may be
// declared in separate files: a containment edge to the member in a matching
// file is evidence for its owner; matching the type name alone is not.
func (g *CodeGraph) seedInFileLocked(id, methodName, file string) bool {
	if file == "" || g.symbols[id].FilePath == file {
		return true
	}
	if strings.Contains(g.symbols[id].FilePath, file) {
		// A scope that is the file of a namesake means that file only:
		// guava/X.java is also the end of android/guava/X.java.
		for _, other := range g.idsNamed(g.symbols[id].Name) {
			if g.symbols[other].FilePath == file {
				return false
			}
		}
		return true
	}
	// Go methods and C/C++ out-of-line definitions live outside the type's
	// file: the type is in scope when the file holds its member.
	if lang := g.symbols[id].Language; lang != "go" && lang != "cpp" && lang != "c" {
		return false
	}
	for _, m := range g.containedMethods([]string{id}, methodName) {
		if strings.Contains(m.FilePath, file) {
			return true
		}
	}
	return false
}
