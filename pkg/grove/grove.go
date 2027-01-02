// Package grove is the public, in-process Go API for the Grove code knowledge
// graph. Prism, Fuse, and Relay import this package and call it directly —
// there is no HTTP server, no port, no shared-secret token, no auto-start.
//
// Index data lives in <repoRoot>/.grove/grove.db. SQLite WAL mode handles
// concurrent readers; only one writer at a time per database file.
package grove

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/provasign/grove/internal/cert"
	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/index"
	"github.com/provasign/grove/internal/native"
	"github.com/provasign/grove/internal/parser"
	"github.com/provasign/grove/internal/scipexport"
	"github.com/provasign/grove/internal/store"
)

// Re-exported core types — Prism/Fuse/Relay can use these directly without
// mirroring shapes.
type (
	Symbol               = core.SymbolRecord
	MemberAccess         = graph.MemberAccess
	RelatedSite          = graph.RelatedSite
	Reference            = parser.Reference
	ReferenceResult      = parser.ReferenceResult
	Edge                 = core.Edge
	EdgeType             = core.EdgeType
	IndexResult          = core.IndexResult
	PendingAnalysis      = core.PendingAnalysis
	Status               = core.Status
	IsolatedChangeRegion = core.IsolatedChangeRegion
	GraphDiff            = core.GraphDiff
	SymbolChange         = core.SymbolChange
	DiffInput            = core.DiffInput
	CertificationPolicy  = core.CertificationPolicy
	CertificationReport  = core.CertificationReport
	CertificationFinding = core.CertificationFinding
	EvidenceRef          = core.EvidenceRef
	Verdict              = core.Verdict
	CapabilityManifest   = core.CapabilityManifest
	LanguageCapability   = core.LanguageCapability
	OperationCapability  = core.OperationCapability
)

// CurrentCapabilities returns Grove's release-level per-language and
// per-operation quality manifest (indexing/resolution tier, limitations,
// caveats). `grove doctor` reports it directly; consumers embedding Grove
// (Prism's `prism doctor`) can surface the same manifest without duplicating
// or hand-tracking it.
var CurrentCapabilities = core.CurrentCapabilities

// Edge-type constants re-exported so consumers can filter Neighbors() without
// importing internal/core.
const (
	EdgeDefines    = core.EdgeDefines
	EdgeImports    = core.EdgeImports
	EdgeCalls      = core.EdgeCalls
	EdgeExtends    = core.EdgeExtends
	EdgeImplements = core.EdgeImplements
	EdgeUsesType   = core.EdgeUsesType
	EdgeContains   = core.EdgeContains
	EdgeOverrides  = core.EdgeOverrides
)

// Config controls how Engine opens a repository's Grove index.
type Config struct {
	// RepoRoot is the absolute path to the repository whose .grove/ directory
	// holds the index. Required.
	RepoRoot string
	// NativeAnalyzers overrides native graph enrichment when non-nil.
	NativeAnalyzers *bool
	// NativeLanguages limits native analyzers to these languages/analyzer names.
	NativeLanguages []string
	// NativeDisabledLanguages disables these languages/analyzer names.
	NativeDisabledLanguages []string
	// NativeTimeout bounds each analyzer invocation. Zero uses Grove's default.
	NativeTimeout time.Duration
	// ForceIndex makes every Index call re-extract every file and rebuild
	// every edge, bypassing the blobSHA/version shortcuts. For callers that
	// must measure the CURRENT binary's behavior (the eval harness): the
	// shortcuts are keyed on ExtractorVersion/ResolverVersion stamps, so a
	// rebuilt binary whose stamps were not bumped is otherwise scored against
	// the previous run's persisted edges.
	ForceIndex bool
	// Untrusted: analyzers must not run anything the repository supplies
	// (its gradlew or Maven build, its own typescript, rust-analyzer build
	// scripts and proc macros, a go toolchain switch, module downloads).
	// Per root; GROVE_UNTRUSTED=1 still forces it process-wide (SEC-01).
	Untrusted bool
	// MavenArgs are added to every Maven run of the Java pass, from the
	// repository's own configuration; UserMavenArgs, from the person or CI
	// job running this, go after them. "-Drevision=local", "-s",
	// "ci/settings.xml". GROVE_MAVEN_ARGS adds to the latter.
	MavenArgs, UserMavenArgs []string
	// BuildEnv names environment variables (or patterns, "REPO_*") a Maven
	// or Gradle run may read. Builds otherwise get none of the caller's
	// secrets, so it must never be taken from the repository.
	// GROVE_BUILD_ENV adds to it.
	BuildEnv []string
	// VacuumAfterIndex compacts the database after every Index write.
	VacuumAfterIndex bool
	// MinEdgeConfidence, when non-nil, sets (or with 0 clears) the persisted
	// edge-confidence floor: edges below it are dropped from the graph and
	// the store. See index.Options.MinConfidence.
	MinEdgeConfidence *float64
	// OneShot marks an engine that indexes once and exits (a CLI command).
	// It keeps no resident analyzer workers, starts no background warm-up,
	// and verifies its store write before returning. With no resident graph
	// to diff against, an index run with changes loads the stored baseline
	// instead, so an edit still takes the incremental edge path. Long-lived
	// callers (MCP servers, watch) leave it false.
	OneShot bool
	// LinkedRoots are other repositories linked to this one (absolute
	// paths): dependencies or consumers checked out on this machine. A
	// compiler pass may read a dependency's declarations from their sources
	// when the build does not provide them. They are never indexed here.
	LinkedRoots []string
	// OnIndexProgress, when set, is told each phase of every Index run and
	// its progress as they happen, for a caller that shows a person what a
	// long index is doing. It is called from the indexing goroutines, many
	// times a second during parsing, and must not block.
	OnIndexProgress func(IndexProgress)
}

// IndexProgress is one step of an index run. Phase is "walking",
// "parsing", "persisting", "native" (the compiler passes), "resolving",
// "writing-edges", "vacuum", and at the end "complete" or "failed: ...".
// Detail is the progress within it: "120/900 changed files parsed",
// "go: full pass over 532 file(s)", "4000/90000 symbols resolved (calls)";
// "" when the phase has none.
type IndexProgress struct {
	Phase  string
	Detail string
}

// Engine is the embedded Grove API consumed by Prism, Fuse, and Relay.
// Methods are safe for concurrent use.
type Engine struct {
	root   string
	store  *store.Store
	parser *parser.Engine
	idx    *index.Indexer
	force  bool // Config.ForceIndex
	cfg    Config

	// indexMu serializes Index calls: two concurrent walks would interleave
	// per-file store writes and race on the final edge rewrite.
	indexMu sync.Mutex
	// pendingCheck is the deferred store check of the last splice write,
	// guarded by indexMu. It runs in the background after Index returns and
	// always before the next Index or Close touches the store.
	pendingCheck index.SpliceCheck
	// spliceNote reports a healed deferred check on the next Index result.
	spliceNote string
	// holdPendingCheck (tests only) leaves the deferred check pending
	// instead of starting it in the background, so a test can act before
	// it runs.
	holdPendingCheck bool
	// tsWarm starts the resident TypeScript worker after the first index;
	// Close cancels it (warmCancel) before stopping the worker.
	tsWarm     sync.Once
	warmCtx    context.Context
	warmCancel context.CancelFunc
	// bg tracks the engine's background goroutines (deferred splice check,
	// TS worker warm-up); Close waits for them before closing the store, or
	// a query still in flight keeps the database locked (Windows:
	// SQLITE_BUSY for the next opener).
	bg sync.WaitGroup
	// waitMu guards stopWaiting, which ends the background check's wait for
	// another process's index run. That wait holds indexMu, and whoever
	// wants indexMu has more to do than it.
	waitMu      sync.Mutex
	stopWaiting context.CancelFunc

	mu    sync.RWMutex
	graph *graph.CodeGraph
}

// RemoveIndex deletes the index under <repoRoot>/.grove (the store, its
// SQLite sidecars and the Go analyzer caches) while holding the index lock,
// so the next Open starts from an empty index. It is the repair for an
// index that will not open or fails an integrity check. Call it with no
// Engine open on repoRoot in this process. It returns the files removed.
func RemoveIndex(ctx context.Context, repoRoot string) ([]string, error) {
	if repoRoot == "" {
		return nil, errors.New("grove: RepoRoot is required")
	}
	return index.RemoveIndex(ctx, repoRoot)
}

// Open initialises the on-disk store, runs migrations, and rebuilds the
// in-memory graph from whatever symbols are already persisted.
func Open(ctx context.Context, cfg Config) (*Engine, error) {
	if cfg.RepoRoot == "" {
		return nil, errors.New("grove: RepoRoot is required")
	}
	native.SetUntrusted(cfg.RepoRoot, cfg.Untrusted)
	native.SetBuildOptions(cfg.RepoRoot, native.BuildOptions{MavenArgs: cfg.MavenArgs, UserMavenArgs: cfg.UserMavenArgs, PassEnv: cfg.BuildEnv})
	if cfg.Untrusted {
		if err := index.DropShipped(ctx, cfg.RepoRoot); err != nil {
			return nil, err
		}
	}
	// store.Open runs schema migrations itself; no second Migrate needed.
	st, err := store.Open(cfg.RepoRoot)
	if err != nil {
		return nil, err
	}
	p := parser.NewEngine()
	e := &Engine{
		cfg:    cfg,
		root:   cfg.RepoRoot,
		store:  st,
		parser: p,
		idx:    index.NewWithNativeConfig(p, st, nativeConfigFromPublic(cfg)),
		force:  cfg.ForceIndex,
	}
	if fn := cfg.OnIndexProgress; fn != nil {
		e.idx.SetProgressFunc(func(phase, text string) { fn(IndexProgress{Phase: phase, Detail: text}) })
	}
	// The graph starts nil and is rehydrated lazily on first access (see
	// currentGraph). Eager rehydration here made every Open pay the full
	// AllSymbols+AllEdges load — tens of seconds on a monorepo — even for
	// callers that never query the graph (one-shot `index`, status).
	return e, nil
}

// LimitMemory sets the Go runtime's soft memory limit from the memory of the
// machine or container, unless GOMEMLIMIT is set. It is for the main function
// of a program that indexes: the limit holds for the whole process.
func LimitMemory() { native.LimitMemory() }

func nativeConfigFromPublic(cfg Config) native.Config {
	nativeCfg := native.ConfigFromEnv()
	if cfg.NativeAnalyzers != nil {
		nativeCfg.Enabled = *cfg.NativeAnalyzers
	}
	if len(cfg.NativeLanguages) > 0 {
		nativeCfg.Languages = publicLanguageSet(cfg.NativeLanguages)
	}
	if len(cfg.NativeDisabledLanguages) > 0 {
		nativeCfg.DisabledLanguages = publicLanguageSet(cfg.NativeDisabledLanguages)
	}
	if cfg.NativeTimeout > 0 {
		nativeCfg.Timeout = cfg.NativeTimeout
	}
	nativeCfg.LinkedRoots = cfg.LinkedRoots
	return nativeCfg
}

func publicLanguageSet(values []string) map[string]bool {
	out := map[string]bool{}
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "" {
			out[value] = true
		}
	}
	return out
}

// Close releases the underlying SQLite handle.
func (e *Engine) Close() error {
	if e.store == nil {
		return nil
	}
	e.lockIndex()
	// Another process may be in the middle of an index: closing does not
	// wait for it. What it writes makes this check pointless anyway.
	waiting, stop := context.WithTimeout(context.Background(), closeCheckWait)
	e.runPendingCheck(context.Background(), waiting)
	stop()
	e.pendingCheck = nil
	if e.warmCancel != nil {
		e.warmCancel()
	}
	e.indexMu.Unlock()
	e.bg.Wait()
	native.StopTSWorkers(e.root)
	return e.store.Close()
}

// How long the deferred store check waits for another process's index run.
const (
	closeCheckWait    = 2 * time.Second
	deferredCheckWait = 30 * time.Second
)

// checkInBackground runs the pending check when nobody else wants indexMu.
func (e *Engine) checkInBackground() {
	e.bg.Add(1)
	go func() {
		defer e.bg.Done()
		e.indexMu.Lock()
		defer e.indexMu.Unlock()
		waiting, stop := context.WithTimeout(context.Background(), deferredCheckWait)
		defer stop()
		e.waitMu.Lock()
		e.stopWaiting = stop
		e.waitMu.Unlock()
		e.runPendingCheck(context.Background(), waiting)
	}()
}

// lockIndex takes indexMu, ending a background check's wait for the index
// lock first. A check that has the lock runs to its end.
func (e *Engine) lockIndex() {
	for !e.indexMu.TryLock() {
		e.waitMu.Lock()
		if e.stopWaiting != nil {
			e.stopWaiting()
		}
		e.waitMu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
}

// runPendingCheck runs the deferred splice check, if any, once it gets the
// index lock; when another process still holds that as waiting ends, the check
// stays pending. Callers hold indexMu. A failed check leaves the note for the next
// Index result; the in-memory graph is unaffected either way.
func (e *Engine) runPendingCheck(ctx, waiting context.Context) {
	check := e.pendingCheck
	if check == nil {
		return
	}
	e.pendingCheck = nil
	note, err := check(ctx, waiting)
	if errors.Is(err, index.ErrIndexBusy) {
		e.pendingCheck = check
		return
	}
	if err != nil {
		note = "deferred edge splice check failed: " + err.Error()
	}
	if note != "" {
		// The store was put right to match the graph in memory.
		if g := e.residentGraph(); g != nil && err == nil {
			g.SetGeneration(e.idx.Generation())
		}
		e.spliceNote = note
		if os.Getenv("GROVE_TIMING") != "" {
			fmt.Fprintf(os.Stderr, "[timing] splice-check: %s\n", note)
		}
	}
}

// Root returns the repository root the engine is attached to.
func (e *Engine) Root() string { return e.root }

// currentGraph returns the live graph, rehydrating it from the store on
// first access. Stored edges are the merged set the last index persisted, so
// they are installed verbatim — no rebuild (same invariant the eager Open
// rehydration relied on). A load error is returned to the caller and nothing
// is cached, so the next call retries; a database failure must surface as an
// error, never as an empty-but-successful graph.
func (e *Engine) currentGraph() (*graph.CodeGraph, error) {
	return e.currentGraphContext(context.Background())
}

func (e *Engine) currentGraphContext(ctx context.Context) (*graph.CodeGraph, error) {
	e.mu.RLock()
	g := e.graph
	e.mu.RUnlock()
	if g != nil {
		return g, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.graph != nil {
		return e.graph, nil
	}
	// Read before the rows: a run that changes them meanwhile leaves the
	// graph with an old generation, and the next Index drops it.
	generation, err := index.StoredGeneration(ctx, e.store)
	if err != nil {
		return nil, fmt.Errorf("grove: graph rehydration failed: %w", err)
	}
	status, err := e.store.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("grove: graph rehydration failed: %w", err)
	}
	if status.SymbolCount > 0 && status.EdgeCount == 0 {
		return nil, errors.New("grove: persisted index has symbols but no edges; run 'grove index' to recover the incomplete index")
	}
	g = graph.New()
	symbols, err := e.store.AllSymbols(ctx)
	if err != nil {
		return nil, fmt.Errorf("grove: graph rehydration failed: %w", err)
	}
	if len(symbols) > 0 {
		edges, err := e.store.AllEdges(ctx)
		if err != nil {
			return nil, fmt.Errorf("grove: graph rehydration failed: %w", err)
		}
		version, _, err := e.store.GetMeta(ctx, "resolver-version")
		if err != nil {
			return nil, fmt.Errorf("grove: resolver version: %w", err)
		}
		if version == graph.ResolverVersion {
			g.ReplaceWithStoredEdges(symbols, edges, 0)
		} else {
			g.ReplaceWithEdges(symbols, graph.CurrentNativeEdges(symbols, edges), 0)
		}
	}
	g.SetGeneration(generation)
	g.SetMemberScanner(e.memberScanner())
	g.SetJSExportScanner(e.jsExportScanner())
	e.graph = g
	return g, nil
}

// Index walks dir (defaults to RepoRoot), parses changed files via delta SHA,
// updates the persistent store, and refreshes the in-memory graph.
func (e *Engine) Index(ctx context.Context, dir string) (IndexResult, error) {
	return e.index(ctx, dir, nil)
}

// IndexIfStale indexes dir only if IndexNeedsRefresh still reports it
// stale once this process holds the cross-process index lock. Parallel
// first commands on an unindexed repository then build it once: the rest
// wait on the lock, see a current index and return with AlreadyCurrent
// set and the stored counts (BUG-11). onRun, if set, is called just before
// this process starts indexing.
func (e *Engine) IndexIfStale(ctx context.Context, dir string, onRun func(Status)) (IndexResult, error) {
	res, err := e.index(ctx, dir, func(ctx context.Context) (bool, error) {
		stale, err := e.IndexNeedsRefresh(ctx)
		if err == nil && stale && onRun != nil {
			st, _ := e.store.Status(ctx)
			onRun(st)
		}
		return stale, err
	})
	if err == nil && res.AlreadyCurrent {
		if st, serr := e.store.Status(ctx); serr == nil {
			res.SymbolCount, res.EdgeCount, res.FilesSeen = st.SymbolCount, st.EdgeCount, st.FilesIndexed
		}
	}
	return res, err
}

func (e *Engine) index(ctx context.Context, dir string, stillNeeded func(context.Context) (bool, error)) (IndexResult, error) {
	if dir == "" {
		dir = e.root
	}
	e.lockIndex()
	defer e.indexMu.Unlock()
	e.runPendingCheck(ctx, ctx)
	// SkipNoopGraph: a no-change index returns a nil graph instead of
	// reloading all stored symbols+edges. If a resident graph exists it is
	// kept while it is still what is stored (its generation); if none
	// exists, the next query rehydrates lazily via currentGraph.
	resident := !e.cfg.OneShot
	opts := index.Options{SkipNoopGraph: true, Force: e.force, Vacuum: e.cfg.VacuumAfterIndex, DeferSpliceCheck: resident, Resident: resident}
	opts.StillNeeded = stillNeeded
	if e.cfg.MinEdgeConfidence != nil {
		opts.MinConfidence, opts.MinConfidenceSet = *e.cfg.MinEdgeConfidence, true
	}
	if os.Getenv("GROVE_INCREMENTAL") != "0" {
		// Incremental edge construction uses the resident graph as the
		// previous-state baseline. Snapshot under the read lock; the
		// indexer decides per-run whether the delta qualifies.
		if g := e.residentGraph(); g != nil {
			// Read-only baseline reference — no deep copy. The indexer only
			// reads it, and a successful delta replaces e.graph wholesale.
			opts.PrevSymbols, opts.PrevEdges = g.BaselineRef()
			opts.PrevGeneration = g.Generation()
		}
		{
			// No resident graph, or one another process has overtaken: the
			// indexer loads the stored baseline only if this run has changes,
			// before it overwrites them.
			opts.PrevBaseline = func(ctx context.Context) ([]core.SymbolRecord, []core.Edge, error) {
				symbols, err := e.store.AllSymbols(ctx)
				if err != nil {
					return nil, nil, err
				}
				edges, err := e.store.AllEdges(ctx)
				if err != nil {
					return nil, nil, err
				}
				graph.SortBaselineSymbols(symbols)
				return symbols, edges, nil
			}
		}
	}
	cg, result, err := e.idx.IndexWithOptions(ctx, dir, opts)
	if e.spliceNote != "" {
		result.Native = append(result.Native, "previous run: "+e.spliceNote)
		e.spliceNote = ""
	}
	e.tsWarm.Do(func() {
		if e.cfg.OneShot {
			return
		}
		e.warmCtx, e.warmCancel = context.WithCancel(context.Background())
		ctx := e.warmCtx
		e.bg.Add(1)
		go func() {
			defer e.bg.Done()
			meta, err := e.store.AllFileMeta(ctx)
			if err != nil {
				return
			}
			files := make([]string, 0, len(meta))
			for f := range meta {
				files = append(files, f)
			}
			sort.Strings(files)
			native.WarmTSWorker(ctx, e.root, files)
			native.WarmJavaWorker(ctx, e.root, files)
		}()
	})
	if check := e.idx.TakeSpliceCheck(); check != nil {
		e.pendingCheck = check
		if !e.holdPendingCheck {
			e.checkInBackground()
		}
	}
	if err != nil {
		return result, err
	}
	// Also after a run that changed nothing: what an earlier one left is
	// still missing.
	if raw, ok, merr := e.store.GetMeta(ctx, core.MetaNativePending); merr == nil && ok {
		_ = json.Unmarshal([]byte(raw), &result.Pending)
	}
	if cg != nil {
		cg.SetMemberScanner(e.memberScanner())
		cg.SetJSExportScanner(e.jsExportScanner())
		e.mu.Lock()
		e.graph = cg
		e.mu.Unlock()
	} else if g := e.residentGraph(); g != nil && g.Generation() != e.idx.Generation() {
		// Nothing changed for this run because another process had indexed
		// it already: the graph in memory is from before that.
		e.mu.Lock()
		e.graph = nil
		e.mu.Unlock()
	}
	return result, nil
}

func (e *Engine) residentGraph() *graph.CodeGraph {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.graph
}

// Status reports the current persisted index summary.
func (e *Engine) Status(ctx context.Context) (Status, error) {
	return e.store.Status(ctx)
}

// IndexNeedsRefresh reports whether persisted graph data was built under older
// extraction or resolution semantics, or an index run stopped before it was
// done (while one is running it reads the same; IndexIfStale waits for it).
// It does not walk source files; Index performs the one-time rebuild.
func (e *Engine) IndexNeedsRefresh(ctx context.Context) (bool, error) {
	status, err := e.store.Status(ctx)
	if err != nil {
		return false, err
	}
	if status.SymbolCount == 0 || status.EdgeCount == 0 {
		return true, nil
	}
	if unfinished, err := index.Unfinished(ctx, e.store); err != nil || unfinished {
		return unfinished, err
	}
	extractor, _, err := e.store.GetMeta(ctx, "extractor-version")
	if err != nil {
		return false, err
	}
	resolver, _, err := e.store.GetMeta(ctx, "resolver-version")
	if err != nil {
		return false, err
	}
	return extractor != parser.ExtractorVersion || resolver != graph.ResolverVersion, nil
}

// QuickStatus reports the persisted index summary without constructing an
// Engine. Open() rehydrates every stored symbol and edge into the in-memory
// graph so reads work immediately — work Status never touches (it is three
// live COUNT(*) queries against the store). Opening the store alone turns a
// ~1.3s status call on a 500k-edge index into a few milliseconds, with
// byte-identical results because both paths execute the same store.Status.
// QuickStatus makes no freshness claim: counts reflect the last persisted
// index, exactly like Engine.Status.
func QuickStatus(ctx context.Context, repoRoot string) (Status, error) {
	if repoRoot == "" {
		return Status{}, errors.New("grove: RepoRoot is required")
	}
	st, err := store.Open(repoRoot)
	if err != nil {
		return Status{}, err
	}
	defer func() { _ = st.Close() }()
	return st.Status(ctx)
}

// IntegrityReport is the result of CheckIntegrity.
type IntegrityReport struct {
	// Problems lists what SQLite's integrity_check found; empty when the
	// database file is sound.
	Problems []string `json:"problems"`
	// The engine versions stamped into the index, and the ones this build
	// writes. A mismatch means the next index rebuilds the graph.
	ExtractorVersion     string `json:"extractorVersion"`
	WantExtractorVersion string `json:"wantExtractorVersion"`
	ResolverVersion      string `json:"resolverVersion"`
	WantResolverVersion  string `json:"wantResolverVersion"`
	// Unfinished: a run that changed the index stopped before it was done,
	// or is going on now. The next index finishes it.
	Unfinished bool `json:"unfinished,omitempty"`
}

// Stale reports whether the index was built by a different engine version.
func (r IntegrityReport) Stale() bool {
	return r.ExtractorVersion != r.WantExtractorVersion || r.ResolverVersion != r.WantResolverVersion
}

// CheckIntegrity opens repoRoot's index read-only, runs SQLite's integrity
// check on it and compares its stamped engine versions with this build's. It
// writes nothing and fails when the repository has no index.
func CheckIntegrity(ctx context.Context, repoRoot string) (IntegrityReport, error) {
	if repoRoot == "" {
		return IntegrityReport{}, errors.New("grove: RepoRoot is required")
	}
	st, err := store.OpenReadOnly(repoRoot)
	if err != nil {
		return IntegrityReport{}, err
	}
	defer func() { _ = st.Close() }()
	r := IntegrityReport{WantExtractorVersion: parser.ExtractorVersion, WantResolverVersion: graph.ResolverVersion}
	if r.Problems, err = st.IntegrityCheck(ctx); err != nil {
		return r, err
	}
	if r.ExtractorVersion, _, err = st.GetMeta(ctx, "extractor-version"); err != nil {
		return r, err
	}
	if r.ResolverVersion, _, err = st.GetMeta(ctx, "resolver-version"); err != nil {
		return r, err
	}
	if r.Unfinished, err = index.Unfinished(ctx, st); err != nil {
		return r, err
	}
	return r, nil
}

// Symbols returns symbols whose name/qualified-name matches query (substring).
// This is the only lexical/name search Engine exposes: the embedding-based
// Query/Semantic ops were removed (measured: an agent guessing one keyword
// through this beats them on 12/15 concept queries — see the 2026-08-01
// evaluation). A caller with no candidate name should derive one (grep a
// domain term, read directory structure) rather than hand a raw sentence
// here — Search is substring-only and a full sentence will not match.
func (e *Engine) Symbols(ctx context.Context, query string, limit int) ([]Symbol, error) {
	if limit <= 0 {
		limit = 50
	}
	g, err := e.currentGraph()
	if err != nil {
		return nil, err
	}
	return g.Search(query, limit), nil
}

// SymbolsScoped is Symbols with path/glob predicates evaluated inside the
// graph search, before ranking and limiting. Paths are repository-relative
// file or directory prefixes; globs match either the basename or full path.
func (e *Engine) SymbolsScoped(ctx context.Context, query string, limit int, paths, globs []string) ([]Symbol, error) {
	if limit <= 0 {
		limit = 50
	}
	g, err := e.currentGraphContext(ctx)
	if err != nil {
		return nil, err
	}
	return g.SearchScoped(query, limit, paths, globs), nil
}

// Deps returns the outgoing dependency edges for filePath.
func (e *Engine) Deps(ctx context.Context, filePath string) ([]Edge, error) {
	g, err := e.currentGraph()
	if err != nil {
		return nil, err
	}
	return g.Deps(filePath), nil
}

// Impact returns the blast radius for a symbol/file query.
func (e *Engine) Impact(ctx context.Context, query string, maxDepth int) ([]Symbol, error) {
	g, err := e.currentGraph()
	if err != nil {
		return nil, err
	}
	return g.Impact(query, maxDepth), nil
}

// ChangeImpactResult is the deterministic change-set for a method signature
// change: declaration(s), the override/implementation family in the subtype
// closure, super-declarations up the hierarchy, and every method with a
// resolved call edge into the set. Computed in the engine so no agent has to
// orchestrate references → overrides → callers over primitives.
type ChangeImpactResult struct {
	Query        string
	Declarations []Symbol
	Supers       []Symbol
	Family       []Symbol
	Callers      []Symbol

	// DeclaringTypes: type declarations whose bodies contain a change-set
	// member signature that is not indexed as its own symbol (Go and TS
	// interface members) — the type's declaration block is itself a change
	// site. Empty for languages whose member declarations are real symbols.
	DeclaringTypes []Symbol

	// ExternalSupers: supertype names declared in the hierarchy that resolve
	// to no indexed type (JDK / dependency types). Informational.
	ExternalSupers []string
	// OverridesExternal: "Type#method" entries when the queried method is a
	// member of an external supertype's contract — changing its signature
	// breaks a contract the project does not own, and the change-set is the
	// project-local closure only.
	OverridesExternal []string
	// Completeness: "closed" (family fully rooted in indexed types) or
	// "project-local" (bounded by an external contract).
	Completeness string
	// CallerCoverage describes resolved call evidence separately from
	// family closure: indexed, heuristic, or partial (dynamic languages).
	CallerCoverage string
	// HasHeuristicRefs is true when at least one caller is reached only by
	// name-derived edges (framework template/JPA references, name matches)
	// rather than AST- or compiler-resolved ones — over-inclusive by
	// design, not certain. NameMatchedCallers lists those callers' IDs; a
	// caller with any resolved edge into the set is certain.
	HasHeuristicRefs   bool
	NameMatchedCallers []string
	// CallerLines: per caller ID, the positions ("line:col" of the called
	// name) where a compiler resolved its calls into the change set
	// (javac). Absent for callers without them.
	CallerLines map[string][]string
	// ResolvedCallerLines: the same for callers no compiler resolved, from
	// grove's own resolver. A same-named call absent here went elsewhere.
	ResolvedCallerLines map[string][]string

	// Data-member anchors only (fields, properties, constants, variables):
	// MemberKind is non-empty, Accesses are the confirmed read/write/init/
	// declaration lines, AmbiguousAccesses match by name without receiver
	// evidence, ExcludedAccesses counts same-named occurrences attributed
	// elsewhere. AccessCoverage: receiver-typed | partial | name-matched |
	// declaration-only.
	MemberKind        string
	Accesses          []MemberAccess
	AmbiguousAccesses []MemberAccess
	ExcludedAccesses  int
	AccessCoverage    string
	AccessNote        string

	// Related is a bounded (<= 8), informational group that is NOT part of
	// the change set: other callers of what the target calls, and
	// same-named methods in one hierarchy that lack a helper call their
	// peers share. Sites() never includes it.
	Related []RelatedSite
	// ReExports are TS/JS export-specifier lines that re-export or alias
	// the queried function (`export { _gte as gte } from "../core"`). They
	// reference the declaration by name, so a rename or removal must edit
	// them; they are not symbols, so Sites() does not include them.
	ReExports []MemberAccess
}

// Sites returns the change-set methods (declarations ∪ family ∪ callers ∪
// supers) as one deduplicated, file-ordered list. Supers are included so a
// sibling/supertype contract's member is not silently dropped; DeclaringTypes
// (type declarations, not methods) is intentionally excluded here.
func (r ChangeImpactResult) Sites() []Symbol {
	seen := make(map[string]bool)
	var out []Symbol
	for _, group := range [][]Symbol{r.Declarations, r.Family, r.Callers, r.Supers} {
		for _, s := range group {
			if !seen[s.ID] {
				seen[s.ID] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// scanEngine reads the files the index reads, by the same rules.
func scanEngine() *parser.Engine { return &parser.Engine{Tree: indexFilter} }

func indexFilter(root string) parser.TreeFilter { return index.NewDirFilter(root) }

// memberScanner is the source pass data-member change impact runs over the
// engine root (see graph/memberimpact.go).
func (e *Engine) memberScanner() graph.MemberScanner {
	root := e.root
	return func(name string, languages []string) ([]core.MemberOccurrence, int) {
		occs, skipped, err := scanEngine().MemberOccurrences(root, name, languages)
		if err != nil {
			skipped++
		}
		return occs, skipped
	}
}

// jsExportScanner finds TS/JS `export { name as alias }` specifier lines
// for function change impact (see graph/reexports.go).
//
// The tree is scanned once per installed graph, on the first TS/JS
// function query: a new graph is installed whenever indexed files change,
// so the cache is exactly as fresh as the graph it answers for. Measured on
// grafana (8.8k TS/JS files): a per-query walk added ~1s to every call.
func (e *Engine) jsExportScanner() graph.JSExportScanner {
	root := e.root
	var once sync.Once
	var byName map[string][]core.JSExportSpecifier
	var skipped int
	return func(name string) ([]core.JSExportSpecifier, int) {
		once.Do(func() { byName, skipped = parser.JSExportIndex(root, indexFilter) })
		return byName[name], skipped
	}
}

// ChangeImpact resolves a "Type.method" or "Type.method(ParamType, ...)"
// query to the exact change-set for that method's signature — type-resolved
// seeding, not name-substring seeding (contrast Impact).
func (e *Engine) ChangeImpact(ctx context.Context, query string) (ChangeImpactResult, error) {
	return e.ChangeImpactScoped(ctx, query, "")
}

// ResolvedCallLines lists, by file, the lines on which a compiler resolved a
// call of name, to whatever declaration (see CodeGraph.ResolvedCallLines).
func (e *Engine) ResolvedCallLines(name string) (map[string]map[int]bool, error) {
	g, err := e.currentGraph()
	if err != nil {
		return nil, err
	}
	return g.ResolvedCallLines(name), nil
}

// ChangeImpactScoped is ChangeImpact with an optional declaring-file filter
// for same-named types in distinct packages (see CodeGraph.ChangeImpactScoped).
func (e *Engine) ChangeImpactScoped(ctx context.Context, query, file string) (ChangeImpactResult, error) {
	g, err := e.currentGraph()
	if err != nil {
		return ChangeImpactResult{}, err
	}
	raw, err := g.ChangeImpactScoped(query, file)
	if err != nil {
		return ChangeImpactResult{}, err
	}
	return ChangeImpactResult{
		Query:               raw.Query,
		Declarations:        raw.Declarations,
		Supers:              raw.Supers,
		Family:              raw.Family,
		Callers:             raw.Callers,
		DeclaringTypes:      raw.DeclaringTypes,
		ExternalSupers:      raw.ExternalSupers,
		OverridesExternal:   raw.OverridesExternal,
		Completeness:        raw.Completeness,
		CallerCoverage:      raw.CallerCoverage,
		HasHeuristicRefs:    raw.HasHeuristicRefs,
		NameMatchedCallers:  raw.NameMatchedCallers,
		CallerLines:         raw.CallerLines,
		ResolvedCallerLines: raw.ResolvedCallerLines,
		MemberKind:          raw.MemberKind,
		Accesses:            raw.Accesses,
		AmbiguousAccesses:   raw.AmbiguousAccesses,
		ExcludedAccesses:    raw.ExcludedAccesses,
		AccessCoverage:      raw.AccessCoverage,
		AccessNote:          raw.AccessNote,
		Related:             g.RelatedSites(raw),
		ReExports:           raw.ReExports,
	}, nil
}

// RenameEdit is one suggested line edit in a rename plan.
type RenameEdit struct {
	FilePath string
	Line     int    // 1-based
	Before   string // source line as indexed
	After    string // with the rename applied
	SiteID   string // containing symbol ID
	Site     string // "relpath:name" for relay
	Reason   string // data-member plans: confirming evidence, or why the edit is ambiguous
}

// RenamePlanResult converts a ChangeImpact set into concrete line edits.
// Edits are confirmed (apply as-is); Ambiguous lines belong to methods that
// also call a same-named non-family method and need receiver-type
// verification before applying. Precision-first: nothing is silently
// included or dropped.
type RenamePlanResult struct {
	Query   string
	NewName string

	Edits     []RenameEdit
	Ambiguous []RenameEdit
	// Unresolved lists change-set sites for which no line edit could be
	// derived — the agent must handle these manually.
	Unresolved []string

	SitesTotal        int
	ExternalSupers    []string
	OverridesExternal []string
	Completeness      string // "closed" | "project-local"
}

// RenamePlan computes the change-impact set for query and converts it into
// line edits renaming the member to newName.
func (e *Engine) RenamePlan(ctx context.Context, query, newName string) (RenamePlanResult, error) {
	return e.RenamePlanScoped(ctx, query, newName, "")
}

// RenamePlanScoped is RenamePlan with an optional declaring-file filter for
// same-named types in distinct packages (see ChangeImpactScoped).
func (e *Engine) RenamePlanScoped(ctx context.Context, query, newName, file string) (RenamePlanResult, error) {
	g, err := e.currentGraph()
	if err != nil {
		return RenamePlanResult{}, err
	}
	raw, err := g.RenamePlanScoped(query, newName, file)
	if err != nil {
		return RenamePlanResult{}, err
	}
	res := RenamePlanResult{
		Query:             raw.Query,
		NewName:           raw.NewName,
		Unresolved:        raw.Unresolved,
		SitesTotal:        raw.SitesTotal,
		ExternalSupers:    raw.ExternalSupers,
		OverridesExternal: raw.OverridesExternal,
		Completeness:      raw.Completeness,
	}
	for _, e := range raw.Edits {
		res.Edits = append(res.Edits, RenameEdit(e))
	}
	for _, e := range raw.Ambiguous {
		res.Ambiguous = append(res.Ambiguous, RenameEdit(e))
	}
	return res, nil
}

// MissingImplementationsResult is the deterministic answer to "which types
// claiming this contract do not implement Type.method" — the companion to
// ChangeImpact for interface evolution: ChangeImpact returns what must change
// when a signature changes; this returns who is broken once the member is
// required.
type MissingImplementationsResult struct {
	Query    string
	Contract []Symbol // the member's declaration(s) on the named type

	Missing         []Symbol // concrete closure types with no impl, own or inherited: compile errors
	AbstractMissing []Symbol // abstract classes without an impl (their concrete subtypes are in Missing)
	Unverifiable    []Symbol // types whose class-extends chain leaves the index (an external base may provide it)

	ImplementedCount int  // closure types that do carry a compatible implementation
	DefaultProvided  bool // the contract supplies a body every subtype inherits; nothing can be missing

	ExternalSupers    []string
	OverridesExternal []string
	Completeness      string // "closed" | "project-local"
}

// MissingImplementations resolves a "Type.method" or
// "Type.method(ParamType, ...)" query to every type in the subtype closure
// that fails to implement the member.
func (e *Engine) MissingImplementations(ctx context.Context, query string) (MissingImplementationsResult, error) {
	return e.MissingImplementationsScoped(ctx, query, "")
}

// MissingImplementationsScoped is MissingImplementations with an optional
// declaring-file filter for same-named types in distinct packages.
func (e *Engine) MissingImplementationsScoped(ctx context.Context, query, file string) (MissingImplementationsResult, error) {
	g, err := e.currentGraph()
	if err != nil {
		return MissingImplementationsResult{}, err
	}
	raw, err := g.MissingImplementationsScoped(query, file)
	if err != nil {
		return MissingImplementationsResult{}, err
	}
	return MissingImplementationsResult{
		Query:             raw.Query,
		Contract:          raw.Contract,
		Missing:           raw.Missing,
		AbstractMissing:   raw.AbstractMissing,
		Unverifiable:      raw.Unverifiable,
		ImplementedCount:  raw.ImplementedCount,
		DefaultProvided:   raw.DefaultProvided,
		ExternalSupers:    raw.ExternalSupers,
		OverridesExternal: raw.OverridesExternal,
		Completeness:      raw.Completeness,
	}, nil
}

// DeadCodeResult reports production functions/methods nothing reaches.
// Precision-first; Caveats are part of the result and must be relayed.
type DeadCodeResult struct {
	RootCount            int
	ReachableCount       int
	Considered           int
	Dead                 []Symbol // unreachable, non-exported, name unreferenced: deletion candidates
	ExportedUnreferenced []Symbol // exported with zero in-project reference; external liveness unknown
	Caveats              []string
}

// DeadCode computes forward reachability from every entry point (main/init,
// tests, exported symbols, plus extraRoots by name) and reports what nothing
// reaches.
func (e *Engine) DeadCode(ctx context.Context, extraRoots []string) (DeadCodeResult, error) {
	g, err := e.currentGraph()
	if err != nil {
		return DeadCodeResult{}, err
	}
	raw := g.DeadCode(extraRoots)
	return DeadCodeResult{
		RootCount:            raw.RootCount,
		ReachableCount:       raw.ReachableCount,
		Considered:           raw.Considered,
		Dead:                 raw.Dead,
		ExportedUnreferenced: raw.ExportedUnreferenced,
		Caveats:              raw.Caveats,
	}, nil
}

// ExportSCIP encodes the current graph as a SCIP index (scip.proto): a
// document per file, definition and reference occurrences, and
// implementation relationships (MKT-10). toolName and toolVersion go into
// the index metadata.
func (e *Engine) ExportSCIP(ctx context.Context, toolName, toolVersion string) ([]byte, error) {
	g, err := e.currentGraphContext(ctx)
	if err != nil {
		return nil, err
	}
	symbols, edges := g.Snapshot()
	return scipexport.Export(symbols, edges, scipexport.Options{Root: e.root, ToolName: toolName, ToolVersion: toolVersion})
}

// Neighbor is a symbol reached from a seed by one typed edge.
type Neighbor struct {
	Symbol     Symbol
	EdgeType   EdgeType
	Direction  string // "out" = seed→symbol; "in" = symbol→seed
	Confidence float64
}

// Neighbors returns a symbol's direct typed neighbors with edge types preserved
// — the precise "what does X call / who calls X / what tests X" answer, as
// opposed to Impact's flattened, type-erased blast radius. direction is "out",
// "in", or "both"; kinds filters by edge type (empty = all).
func (e *Engine) Neighbors(ctx context.Context, query, direction string, kinds ...EdgeType) ([]Neighbor, error) {
	kindSet := make(map[core.EdgeType]bool, len(kinds))
	for _, k := range kinds {
		kindSet[k] = true
	}
	g, err := e.currentGraph()
	if err != nil {
		return nil, err
	}
	raw := g.Neighbors(query, direction, kindSet)
	out := make([]Neighbor, 0, len(raw))
	for _, n := range raw {
		out = append(out, Neighbor{
			Symbol:     n.Symbol,
			EdgeType:   n.EdgeType,
			Direction:  n.Direction,
			Confidence: n.Confidence,
		})
	}
	return out, nil
}

// References answers "where is NAME used?" by scanning code occurrences of the
// name (comments/strings excluded), each attributed to its enclosing symbol.
// Unlike Impact (which walks the resolved call graph), this is the resolution-
// free reference layer: near-complete for types/classes/constants that calls
// edges never capture. ReferenceResult.Ambiguous reports whether several
// definitions share the name. Catches syntactic references only — reflection /
// dynamic usage is invisible, so "no references" is best-effort, not proof of
// dead code.
func (e *Engine) References(ctx context.Context, name string) (ReferenceResult, error) {
	return scanEngine().References(e.Root(), name)
}

// ICR computes the Isolated Change Region for a given intent.
func (e *Engine) ICR(ctx context.Context, intent string) (IsolatedChangeRegion, error) {
	g, err := e.currentGraph()
	if err != nil {
		return IsolatedChangeRegion{}, err
	}
	return g.ComputeICR(intent), nil
}

// FileSymbols returns the symbols currently indexed for one repo-relative
// file path, ordered by span. Use this instead of SnapshotSymbols when only
// a handful of files matter (e.g. working-set drift checks).
func (e *Engine) FileSymbols(ctx context.Context, relPath string) ([]Symbol, error) {
	g, err := e.currentGraph()
	if err != nil {
		return nil, err
	}
	return g.FileSymbols(relPath), nil
}

// SnapshotSymbols returns a deep copy of every symbol in the current graph.
// Capture one before a merge/reindex and pass it to Diff afterwards to get
// the structural delta.
func (e *Engine) SnapshotSymbols(ctx context.Context) ([]Symbol, error) {
	symbols, _, err := e.SnapshotGraph(ctx)
	return symbols, err
}

// SnapshotGraph returns a deep copy of every symbol plus every edge in the
// current graph. This is the bulk export consumers use to build derived
// projections (e.g. Prism's component-level views) without N per-symbol
// round-trips; edges carry their evidence Source/Reason/Confidence so
// derived results can report the tier of their constituent evidence.
func (e *Engine) SnapshotGraph(ctx context.Context) ([]Symbol, []Edge, error) {
	g, err := e.currentGraph()
	if err != nil {
		return nil, nil, err
	}
	symbols, edges := g.Snapshot()
	return symbols, edges, nil
}

// PreviewFileSymbols parses in-memory content as if it lived at relPath
// (repo-relative) and returns the symbols Grove would index for it. Combine
// with Diff to compute the structural delta of content that is not on disk
// yet — e.g. a git merge driver's result, which git writes to the worktree
// only after the driver exits.
func (e *Engine) PreviewFileSymbols(relPath string, content []byte) ([]Symbol, error) {
	return e.parser.ExtractContent(relPath, content)
}

// DiffAgainstFileContent diffs a snapshot against itself with one file's
// symbols replaced by those parsed from content: "what would change
// structurally if relPath had these bytes?".
func (e *Engine) DiffAgainstFileContent(before []Symbol, relPath string, content []byte) (GraphDiff, error) {
	preview, err := e.PreviewFileSymbols(relPath, content)
	if err != nil {
		return GraphDiff{}, err
	}
	after := make([]Symbol, 0, len(before)+len(preview))
	for _, s := range before {
		if s.FilePath != relPath {
			after = append(after, s)
		}
	}
	after = append(after, preview...)
	return Diff(before, after), nil
}

// Diff computes the structural delta between two symbol snapshots, matched
// by stable identity (file path + qualified name + kind) so line shifts and
// content-SHA churn don't register as changes. This is the primitive behind
// the stale-context loop: diff the graph across a merge, intersect the
// changed/breaking symbols with another agent's working set, and you know
// exactly whose ground shifted.
func Diff(before, after []Symbol) GraphDiff {
	return graph.DiffSymbols(before, after)
}

// DiffSince diffs a previously captured snapshot against the engine's
// current graph.
func (e *Engine) DiffSince(ctx context.Context, before []Symbol) (GraphDiff, error) {
	after, err := e.SnapshotSymbols(ctx)
	if err != nil {
		return GraphDiff{}, err
	}
	return Diff(before, after), nil
}

// CertifyDiff maps a unified diff onto the indexed graph and returns a
// conservative structural certification report. The report is additive:
// retrieval, MCP, and Provasign behavior do not change unless callers opt in.
// Changed files whose indexed content no longer matches the working tree are
// reported as index_stale and escalate the verdict to manual_review.
func (e *Engine) CertifyDiff(ctx context.Context, input DiffInput) (CertificationReport, error) {
	g, err := e.currentGraph()
	if err != nil {
		return CertificationReport{}, err
	}
	return cert.CertifyDiffWithStaleness(g, input, cert.RepoFileSHA(e.root)), nil
}

// SplitArgs splits a command line at spaces outside quotes, for
// Config.MavenArgs; SplitNames a list at commas and spaces, for BuildEnv.
func SplitArgs(s string) []string  { return native.SplitArgs(s) }
func SplitNames(s string) []string { return native.SplitNames(s) }
