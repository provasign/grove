package core

type SymbolKind string

const (
	KindFunction    SymbolKind = "function"
	KindMethod      SymbolKind = "method"
	KindConstructor SymbolKind = "constructor"
	KindClass       SymbolKind = "class"
	KindInterface   SymbolKind = "interface"
	KindType        SymbolKind = "type"
	KindConst       SymbolKind = "const"
	KindEnum        SymbolKind = "enum"
	KindModule      SymbolKind = "module"
	KindNamespace   SymbolKind = "namespace"
	KindVariable    SymbolKind = "variable"
	KindField       SymbolKind = "field"
	KindStruct      SymbolKind = "struct"
	KindTrait       SymbolKind = "trait"
	KindDecorator   SymbolKind = "decorator"
	KindAnnotation  SymbolKind = "annotation"
	KindFile        SymbolKind = "file"
	KindMacro       SymbolKind = "macro" // C-family #define; not callable, but its body's calls attach to invokers
	KindDocument    SymbolKind = "document"
)

type LineRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// CallSite records one call expression observed inside a symbol's body.
// AST-extracted call sites enable high-confidence calls edges that do not
// rely on regex/string-stripping heuristics.
type CallSite struct {
	Callee  string   `json:"callee"` // bare name; receiver-qualified uses "Receiver.callee"
	Line    int      `json:"line"`
	Col     int      `json:"col,omitempty"`     // 1-based character column of the called name (0 = unknown)
	Argc    int      `json:"argc,omitempty"`    // argument count; advisory (0 = none or unknown)
	Args    []string `json:"args,omitempty"`    // bare-identifier argument names ("" for complex exprs)
	Generic bool     `json:"generic,omitempty"` // call supplies explicit type args (Foo<T>()); splits generic vs non-generic overloads
	Write   bool     `json:"write,omitempty"`   // attribute site is an assignment target
	// ReferenceOnly is a callable reference, not an execution at this site.
	// It participates in rename/reference analysis but never becomes a calls edge.
	ReferenceOnly bool `json:"reference_only,omitempty"`
}

type SymbolRecord struct {
	ID             string     `json:"id"`
	FilePath       string     `json:"filePath"`
	BlobSHA        string     `json:"blobSha"`
	Language       string     `json:"language"`
	Kind           SymbolKind `json:"kind"`
	Name           string     `json:"name"`
	QualifiedName  string     `json:"qualifiedName"`
	Signature      string     `json:"signature"`
	Docstring      string     `json:"docstring,omitempty"`
	Span           LineRange  `json:"span"`
	Imports        []string   `json:"imports,omitempty"`
	Exports        bool       `json:"exports"`
	RawText        string     `json:"rawText,omitempty"`
	ParentSymbol   string     `json:"parentSymbol,omitempty"`
	TokenEstimate  int        `json:"tokenEstimate"`
	Modifiers      []string   `json:"modifiers,omitempty"`      // public/private/static/async/abstract/pub/...
	TypeParameters []string   `json:"typeParameters,omitempty"` // generics
	Annotations    []string   `json:"annotations,omitempty"`    // @Override, #[derive(...)], decorators
	CallSites      []CallSite `json:"callSites,omitempty"`      // AST-extracted call invocations
	AttrSites      []CallSite `json:"attrSites,omitempty"`      // attribute accesses outside call position (property reads)
}

type EdgeType string

const (
	EdgeDefines    EdgeType = "defines"
	EdgeImports    EdgeType = "imports"
	EdgeCalls      EdgeType = "calls"
	EdgeExtends    EdgeType = "extends"
	EdgeImplements EdgeType = "implements"
	EdgeUsesType   EdgeType = "uses-type"
	EdgeTests      EdgeType = "tests"
	EdgeContains   EdgeType = "contains"
	// EdgeOverrides links a concrete method to the interface symbol that
	// declares it. Derived for Go by method-set inclusion, since Go
	// interface satisfaction is implicit.
	EdgeOverrides EdgeType = "overrides"

	// Mainframe data-flow vocabulary.
	EdgeReads     EdgeType = "reads"         // symbol reads a data item
	EdgeWrites    EdgeType = "writes"        // symbol writes a data item
	EdgeRedefines EdgeType = "redefines"     // alternate view over the same storage
	EdgeBinds     EdgeType = "binds-dataset" // logical file bound to a physical dataset

	// EdgeResolvedCalls is a compiler pass's record, on the caller itself
	// (From == To), of calls it resolved to no other indexed symbol: a
	// library method, or the caller recursing. Lines lists them as
	// "name@line:col". It is not a graph edge: the graph sets these apart
	// at install and only stores them, so a name-based guess at the same
	// call position can be dropped in a full and an incremental build alike.
	EdgeResolvedCalls EdgeType = "resolved-calls"
	// EdgeExternalContract is a compiler pass's record, on a method itself
	// (From == To), of the library interfaces whose contract the method
	// fulfils (Lines: "net/http.ResponseWriter,io.Writer"). Go satisfies
	// interfaces implicitly, so no extends/implements clause says so; calls
	// typed against those interfaces may reach the method at run time. Set
	// apart at install like EdgeResolvedCalls.
	EdgeExternalContract EdgeType = "external-contract"
)

const (
	// EdgeFuncFieldCall records, on a caller (From == To), its calls through
	// a function-valued struct field: Lines "dir:Type.Field@line:col,...".
	EdgeFuncFieldCall EdgeType = "func-field-call"
	// EdgeFuncFieldStore records a function (To) stored into a
	// function-valued struct field by From: Lines "dir:Type.Field". The
	// graph joins stores and calls of the same field into call edges.
	EdgeFuncFieldStore EdgeType = "func-field-store"
	// EdgeExternalIfaceCall records, on a caller (From == To), its calls
	// through a library interface's method: Lines
	// "net/http.ResponseWriter.Write@line:col,...". The graph joins them
	// with the EdgeExternalContract records of the project's methods that
	// fulfil that interface into dispatch call edges.
	EdgeExternalIfaceCall EdgeType = "external-iface-call"
	// EdgeFuncSlotFlow records, on a symbol (From == To), slots that receive
	// another slot's function values: Lines "dst<-src,...", with the
	// function-field keys (a Python `self.get_converter = get_converter`
	// links the attribute slot to the parameter slot).
	EdgeFuncSlotFlow EdgeType = "func-slot-flow"
	// EdgeExternalRef records, on a caller (From == To), its calls a
	// compiler resolved to a function or method of another module: Lines
	// "go:example.com/lib/pkg#Type.Method@line:col,...". The key names the
	// target independent of where that module is checked out, so a second
	// repository that declares it can find its callers here. Standard
	// library targets are not recorded.
	EdgeExternalRef EdgeType = "external-ref"
	// EdgeInheritedMapping records, on a type or method (From == To), the
	// mapping annotations it takes from a supertype declared outside the
	// repository (a controller implementing an interface of a shared
	// library): Lines is a JSON array of InheritedMapping.
	EdgeInheritedMapping EdgeType = "inherited-mapping"
)

// InheritedMapping is what one outside supertype maps for a symbol.
type InheritedMapping struct {
	// Owner is the supertype, fully qualified.
	Owner string `json:"owner"`
	// Member, on a type, is the supertype's method these annotations are
	// on, one the type does not declare itself; "" when they are the
	// symbol's own (the type's, or the method it implements).
	Member string `json:"member,omitempty"`
	// Annotations as source writes them, without "@":
	// `GetMapping(value = {"/accounts/{id}"})`.
	Annotations []string `json:"annotations"`
}

// IsMarkerEdge reports the stored per-symbol records that are not graph edges.
func IsMarkerEdge(t EdgeType) bool {
	return t == EdgeResolvedCalls || t == EdgeExternalContract || t == EdgeFuncFieldCall || t == EdgeFuncFieldStore ||
		t == EdgeExternalIfaceCall || t == EdgeFuncSlotFlow || t == EdgeExternalRef || t == EdgeCapabilityRef || t == EdgeExternalCopy ||
		t == EdgeCapabilityArg || t == EdgeInheritedMapping
}

type Edge struct {
	From       string         `json:"from"`
	To         string         `json:"to"`
	Type       EdgeType       `json:"type"`
	Confidence float64        `json:"confidence"`
	Source     EvidenceSource `json:"source,omitempty"`
	// Lines: the caller's call positions a compiler resolved to this
	// target, "line:col" of the called name, comma-separated and ascending
	// ("127:9,140:13"). Marker records keep what they record here, and a
	// used-as edge the package directories with the use (ReasonUsedAs). A
	// string keeps Edge comparable.
	Lines string `json:"lines,omitempty"`
	// Reason is the resolver mechanism that produced the edge — the "why".
	// Source names the extraction layer (astkit/heuristic/regex/native);
	// Reason names how the candidate set was resolved. Coarse today; the
	// single-pipeline refactor (roadmap Wave 4) will split the ast-narrowed
	// bucket into receiver-self / local-type / call-result / import-qualified /
	// overload sub-reasons.
	Reason EdgeReason `json:"reason,omitempty"`
}

// EdgeWinsMerge reports whether candidate should replace an edge with the same
// identity. Confidence is primary; on an exact tie native evidence wins so
// policy filters and explanations retain the strongest available provenance.
func EdgeWinsMerge(candidate, existing Edge) bool {
	return candidate.Confidence > existing.Confidence ||
		(candidate.Confidence == existing.Confidence &&
			candidate.Source == EvidenceSourceNative && existing.Source != EvidenceSourceNative)
}

type Status struct {
	FilesIndexed int `json:"filesIndexed"`
	SymbolCount  int `json:"symbolCount"`
	EdgeCount    int `json:"edgeCount"`
	SkippedFiles int `json:"skippedFiles,omitempty"`
	UpdatedFiles int `json:"updatedFiles,omitempty"`
	// Phase is the running or last index run's phase: walking, parsing,
	// persisting, native, resolving, writing-edges, complete, or failed.
	// The three counts above only move while files are being persisted;
	// during resolving they freeze for minutes on a monorepo, so Phase and
	// Progress are what tell a supervisor "busy" from "wedged".
	Phase string `json:"phase,omitempty"`
	// Progress is a monotonic counter within the phase ("12000/353362
	// symbols resolved"), refreshed at least every second while it moves.
	Progress string `json:"progress,omitempty"`
	// IndexStarted / IndexFinished are RFC 3339 timestamps of the current or
	// last run; IndexFinished is empty while a run is in progress.
	IndexStarted  string `json:"indexStarted,omitempty"`
	IndexFinished string `json:"indexFinished,omitempty"`
	// Pending lists the analysis the index still waits for. It is stored in
	// the index: a run that changes nothing, or a copy on another machine,
	// says the same.
	Pending []PendingAnalysis `json:"pending,omitempty"`
	// Native is the per-analyzer verdict of the run that produced the stored
	// edges — "csharp: skipped: no .csproj file", "go: resolved 1 native
	// call edge(s)" — so a consumer reading the database later knows which
	// tier built it. A no-change re-index leaves the previous verdict.
	Native []string `json:"native,omitempty"`
}

// Index meta keys the store persists so `grove status` can report a running
// or finished index run.
const (
	MetaIndexPhase    = "index-phase"
	MetaIndexProgress = "index-progress"
	MetaIndexStarted  = "index-started"
	MetaIndexFinished = "index-finished"
	// MetaIndexHead / MetaIndexRef: the git commit and branch checked out
	// when the last run finished ("" outside a git work tree, or detached).
	// An index describes a tree state; these say which one, so a reader of
	// the index alone can tell it from the state now on disk.
	MetaIndexHead = "index-head"
	MetaIndexRef  = "index-ref"
	// MetaIndexLinked: a digest of the linked repositories the last run was
	// given (Config.LinkedRoots). A compiler pass may have read a
	// dependency's declarations from them, so an index built with a
	// different set can be missing references the current set would give.
	MetaIndexLinked = "index-linked"
	MetaIndexNative = "index-native"
	// MetaNativeComplete: JSON list of native analyzers that have completed
	// a full pass on this index (later passes may be incremental).
	MetaNativeComplete = "native-complete"
	// MetaNativePending: JSON list of PendingAnalysis.
	MetaNativePending = "native-pending"
	// MetaNativeLastGood: JSON object analyzer -> the diagnostic lines of
	// its last pass that produced edges. A run that carries an analyzer's
	// stored edges forward reports these lines once, followed by the
	// current attempt's lines (see index.carryForwardVerdict).
	MetaNativeLastGood = "native-last-good"
)

// PendingAnalysis is compiler-backed analysis the index still waits for: an
// analyzer ran out of time or failed.
type PendingAnalysis struct {
	Analyzer  string   `json:"analyzer"`
	Languages []string `json:"languages"`
	// Files is the number of changed files to analyze, 0 when all of them
	// are.
	Files int `json:"files,omitempty"`
	// Reason is how the last attempt ended ("timed out after 12s").
	Reason   string `json:"reason"`
	TimedOut bool   `json:"timedOut,omitempty"`
	// Stale: the analyzer had finished before, so what the index holds from
	// it for the changed files is from before the change. Otherwise there is
	// nothing from it.
	Stale bool `json:"stale,omitempty"`
}

type IndexResult struct {
	Root         string   `json:"root"`
	FilesSeen    int      `json:"filesSeen"`
	FilesUpdated int      `json:"filesUpdated"`
	FilesSkipped int      `json:"filesSkipped"`
	FilesPruned  int      `json:"filesPruned"`
	SymbolCount  int      `json:"symbolCount"`
	EdgeCount    int      `json:"edgeCount"`
	Errors       []string `json:"errors,omitempty"`
	Native       []string `json:"native,omitempty"`
	// Pending: see Status.Pending.
	Pending []PendingAnalysis `json:"pending,omitempty"`
	// AlreadyCurrent: the run was skipped because Options.StillNeeded
	// reported the index current once the lock was held.
	AlreadyCurrent bool `json:"alreadyCurrent,omitempty"`
}

type IsolatedChangeRegion struct {
	IntentID       string   `json:"intentId"`
	Exclusive      []string `json:"exclusive"`
	SharedRead     []string `json:"sharedRead"`
	Boundary       []string `json:"boundary"`
	ExclusiveFiles []string `json:"exclusiveFiles"`
	ReadableFiles  []string `json:"readableFiles"`
	Confidence     float64  `json:"confidence"`
	LockKeys       []string `json:"lockKeys"`
}

type ConflictResult struct {
	Conflicts      bool     `json:"conflicts"`
	OverlapSymbols []string `json:"overlapSymbols"`
	OverlapFiles   []string `json:"overlapFiles"`
}

type LockRecord struct {
	LockKey    string `json:"lockKey"`
	IntentID   string `json:"intentId"`
	AcquiredAt string `json:"acquiredAt"`
	ExpiresAt  string `json:"expiresAt"`
}

// SymbolChange pairs the before/after versions of one logical symbol in a
// graph diff. After is nil for removals; Before is nil for additions when a
// change surfaces in BreakingChanges context.
type SymbolChange struct {
	Before           *SymbolRecord `json:"before,omitempty"`
	After            *SymbolRecord `json:"after,omitempty"`
	SignatureChanged bool          `json:"signatureChanged"`
	BodyChanged      bool          `json:"bodyChanged"`
}

// GraphDiff is the structural delta between two symbol snapshots, keyed by
// stable identity (file path + qualified name + kind) rather than symbol ID,
// so a one-line edit — which changes every ID in the file via the content
// SHA — reports only the symbols whose signature or body actually changed.
type GraphDiff struct {
	Added   []SymbolRecord `json:"added"`
	Removed []SymbolRecord `json:"removed"`
	Changed []SymbolChange `json:"changed"`
	// Renamed pairs a removed symbol with an added one whose body is
	// identical modulo its own name — a rename or a move, not churn. Only
	// unambiguous 1:1 body matches are paired; everything else stays in
	// Added/Removed.
	Renamed []SymbolChange `json:"renamed,omitempty"`
	// BreakingChanges are exported symbols that were removed, renamed, or
	// whose signature changed — the contract surface consumers depend on.
	BreakingChanges []SymbolChange `json:"breakingChanges"`
}

// Empty reports whether the diff carries no structural change.
func (d GraphDiff) Empty() bool {
	return len(d.Added) == 0 && len(d.Removed) == 0 && len(d.Changed) == 0 && len(d.Renamed) == 0
}

type Verdict string

const (
	VerdictAllow        Verdict = "allow"
	VerdictManualReview Verdict = "manual_review"
	VerdictBlock        Verdict = "block"
)

type EvidenceSource string

const (
	EvidenceSourceASTKit     EvidenceSource = "astkit"
	EvidenceSourceTreeSitter EvidenceSource = "tree_sitter"
	EvidenceSourceNative     EvidenceSource = "native"
	EvidenceSourceHeuristic  EvidenceSource = "heuristic"
	EvidenceSourceRegex      EvidenceSource = "regex"
	EvidenceSourceUnknown    EvidenceSource = "unknown"
)

// EdgeReason names the resolver mechanism that produced an edge — the "why"
// behind it, complementary to EvidenceSource (the extraction layer). Used by
// false-positive scorecards (roadmap Sweep #6) to attribute FPs to a mechanism,
// and by the future resolution pipeline (Wave 4) to explain each edge.
type EdgeReason string

const (
	ReasonASTNarrowed EdgeReason = "ast-narrowed" // AST call site resolved by receiver/type/import narrowing
	ReasonDispatch    EdgeReason = "dispatch"     // interface/dynamic dispatch rescue (reduced confidence)
	// ReasonLambdaBody: a compiler-resolved call written inside a lambda,
	// attributed to the enclosing method (where a rename edits it). Bytecode
	// oracles attribute lambda bodies to synthetic methods instead.
	ReasonLambdaBody EdgeReason = "lambda-body"
	// ReasonMethodRef: a compiler-resolved method reference (Type::method).
	// Bytecode compiles it to invokedynamic, which javap oracles do not
	// record as a call; a rename must still edit it.
	ReasonMethodRef      EdgeReason = "method-ref"
	ReasonConstructor    EdgeReason = "constructor"     // class-instantiation / super()/this() constructor edge
	ReasonInheritance    EdgeReason = "inheritance"     // super.method()/inherited method on a base class
	ReasonProperty       EdgeReason = "property"        // attribute/property read (AttrSite)
	ReasonRegexFallbck   EdgeReason = "regex-fallback"  // body-scan fallback (non-AST-callsite languages)
	ReasonStructural     EdgeReason = "structural"      // defines/contains/imports — structural projection
	ReasonTypeRef        EdgeReason = "type-ref"        // uses-type / extends / implements by name resolution
	ReasonCrossArtifact  EdgeReason = "cross-artifact"  // derived by joining sites in different artifact types
	ReasonTestEvidence   EdgeReason = "test-evidence"   // tests edge (annotation/name/call-derived)
	ReasonMethodSet      EdgeReason = "method-set"      // overrides/implements by method-set inclusion
	ReasonDecorator      EdgeReason = "decorator"       // decorator/wrapper call edge
	ReasonFunctionRef    EdgeReason = "function-ref"    // C/C++ function passed as an argument (function-pointer reach)
	ReasonFuncField      EdgeReason = "func-field"      // a call through a function-valued field reaches a function stored in it
	ReasonImplicitDunder EdgeReason = "implicit-dunder" // language-implicit protocol method (e.g. Python __setattr__ on "x.y = v") with no call site in source
	// ReasonMemberRef: a non-call reference to a method member through a
	// resolved receiver (`inst._zod.parse = ...`, `const base =
	// inst._zod.parse`), recorded as a writes/reads edge to the member's
	// declaration: a rename or signature change breaks it.
	ReasonMemberRef EdgeReason = "member-ref"
	// ReasonUsedAs: an implements edge from a type the compiler sees used
	// as an interface it does not satisfy (`return &T{}` where the function
	// returns the interface). Go declares no implements clause, so this is
	// the type's claim on the contract: after a method is added to the
	// interface it is how missing-implementations still finds the type.
	ReasonUsedAs EdgeReason = "used-as"
)

type EvidenceRef struct {
	FilePath   string         `json:"filePath,omitempty"`
	BlobSHA    string         `json:"blobSha,omitempty"`
	Span       LineRange      `json:"span,omitempty"`
	SymbolID   string         `json:"symbolId,omitempty"`
	EdgeID     string         `json:"edgeId,omitempty"`
	Source     EvidenceSource `json:"source"`
	Confidence float64        `json:"confidence"`
	Reason     string         `json:"reason,omitempty"`
}

type FindingSeverity string

const (
	FindingInfo    FindingSeverity = "info"
	FindingWarning FindingSeverity = "warning"
	FindingError   FindingSeverity = "error"
)

type CertificationFinding struct {
	Severity FindingSeverity `json:"severity"`
	Code     string          `json:"code"`
	Message  string          `json:"message"`
	Evidence []EvidenceRef   `json:"evidence,omitempty"`
}

type CertificationPolicy struct {
	RequireTestsForCode bool `json:"requireTestsForCode"`
}

type DiffInput struct {
	UnifiedDiff string              `json:"unifiedDiff"`
	BaseRef     string              `json:"baseRef,omitempty"`
	HeadRef     string              `json:"headRef,omitempty"`
	Policy      CertificationPolicy `json:"policy,omitempty"`
}

type CertificationReport struct {
	Version         int                    `json:"version"`
	BaseRef         string                 `json:"baseRef,omitempty"`
	HeadRef         string                 `json:"headRef,omitempty"`
	ChangedFiles    []string               `json:"changedFiles"`
	ChangedSymbols  []SymbolRecord         `json:"changedSymbols"`
	ImpactedSymbols []SymbolRecord         `json:"impactedSymbols"`
	Tests           []SymbolRecord         `json:"tests"`
	Unknowns        []CertificationFinding `json:"unknowns,omitempty"`
	Findings        []CertificationFinding `json:"findings,omitempty"`
	Verdict         Verdict                `json:"verdict"`
}
