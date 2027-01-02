package index

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/manifest"
	"github.com/provasign/grove/internal/native"
	"github.com/provasign/grove/internal/parser"
	"github.com/provasign/grove/internal/regular"
	"github.com/provasign/grove/internal/store"
)

type Indexer struct {
	parser       *parser.Engine
	store        *store.Store
	nativeConfig native.Config
	onProgress   func(phase, text string) // SetProgressFunc
	// now is the clock for native retry scheduling (tests); nil = time.Now.
	now func() time.Time

	// pendingSpliceCheck is the store fingerprint check of the last splice
	// write when Options.DeferSpliceCheck was set; see TakeSpliceCheck.
	pendingSpliceCheck SpliceCheck
	// spliceCheck is that check before it is bound to the run's generation
	// (guardSpliceCheck).
	spliceCheck func(ctx context.Context) (string, error)

	generation string // see Generation
}

// SpliceCheck verifies a splice write against the in-memory edge set and
// heals the store through the full diff on a mismatch. It returns a note
// when it healed, "" otherwise. It waits for the index lock until waiting
// ends and then returns ErrIndexBusy, as it does when ctx ends: it can be
// tried again.
type SpliceCheck func(ctx, waiting context.Context) (string, error)

// TakeSpliceCheck returns and clears the check deferred by the last index
// run, or nil. The caller must run it before the next index run touches the
// store: it compares the store with that run's edge set.
func (i *Indexer) TakeSpliceCheck() SpliceCheck {
	c := i.pendingSpliceCheck
	i.pendingSpliceCheck = nil
	return c
}

func New(parser *parser.Engine, store *store.Store) *Indexer {
	return &Indexer{parser: parser, store: store, nativeConfig: native.ConfigFromEnv()}
}

func NewWithNativeConfig(parser *parser.Engine, store *store.Store, cfg native.Config) *Indexer {
	return &Indexer{parser: parser, store: store, nativeConfig: cfg}
}

func (i *Indexer) SetNativeConfig(cfg native.Config) {
	i.nativeConfig = cfg
}

// SetProgressFunc sets a function that is told each phase of an index run
// and its progress text as they happen ("parsing", "120/900 changed files
// parsed"); the last call of a run has phase "complete" or "failed: ...".
// It is called from the indexing goroutines and must not block. Set it
// before indexing starts.
func (i *Indexer) SetProgressFunc(fn func(phase, text string)) {
	i.onProgress = fn
}

// Options controls a single Index run.
type Options struct {
	// Force re-runs native analyzers and rebuilds edges even when no files
	// changed — needed after toolchain availability changes (e.g. installing
	// go/node makes richer native edges possible without any file edits).
	Force bool
	// SkipNoopGraph makes a no-change index return a nil graph instead of
	// rehydrating the stored one from AllSymbols/AllEdges (a multi-second
	// load on monorepos). Callers that already hold a resident graph — or
	// none at all, like one-shot CLI runs — opt in; result counts still come
	// from the store. The stored-edge invariant (stored == what a rebuild
	// would produce) is untouched.
	SkipNoopGraph bool

	// DeferSpliceCheck hands the post-splice store fingerprint check (a full
	// read of the edges table, ~1s on a 776k-edge index) to the caller via
	// TakeSpliceCheck instead of running it before Index returns. The
	// in-memory graph is final either way; the check only guards the store
	// against a write-set enumeration bug. Resident engines run it after
	// answering and before their next index run.
	DeferSpliceCheck bool

	// StillNeeded, when set, is asked once the index lock is held. A false
	// answer ends the run with Result.AlreadyCurrent: another process built
	// the index while this one waited (parallel first commands, BUG-11).
	StillNeeded func(ctx context.Context) (bool, error)

	// Resident marks a long-lived caller: native analyzers may keep worker
	// processes and caches between runs (see native.Config.Resident).
	Resident bool

	// PrevBaseline, when PrevEdges is nil, loads the previous state from the
	// store. It is called only when the walk found changed files and before
	// they are persisted (afterwards the store no longer holds the previous
	// state), so a no-change run never pays the load.
	PrevBaseline func(context.Context) ([]core.SymbolRecord, []core.Edge, error)

	// PrevEdges/PrevSymbols enable incremental edge construction on delta
	// runs (gated additionally by GROVE_INCREMENTAL=1): the caller's
	// resident graph state from the previous index. PrevEdges may be the
	// MERGED (base+native) set — the delta path re-merges fresh native
	// results, and the affected set is widened to every natively
	// re-analyzed package so a vanished native edge cannot strand a stale
	// kept edge. Nil disables the incremental path (full rebuild).
	PrevEdges   []core.Edge
	PrevSymbols []core.SymbolRecord
	// PrevGeneration is the store generation they were made from
	// (graph.CodeGraph.Generation). They are used only when it is still the
	// store's.
	PrevGeneration string

	// Vacuum runs SQLite VACUUM after the edge write, returning the space
	// a re-index's deleted rows left behind. Off by default: it rewrites
	// the whole database file (needs that much free disk, and minutes on
	// a multi-GB index).
	Vacuum bool
	// MinConfidence, when MinConfidenceSet, drops every edge below it from
	// the graph and the store and persists the threshold, so later runs
	// keep applying it until reset with MinConfidenceSet and 0. Heuristic
	// tiers (dispatch fan-out at 0.7, uses-type at 0.5) are the bulk of a
	// monorepo's rows; a consumer that only reads resolved calls can halve
	// the database. Query results change accordingly.
	MinConfidence    float64
	MinConfidenceSet bool
}

// MetaMinConfidence is the persisted edge-confidence floor (see
// Options.MinConfidence); absent or "0" means keep everything.
const MetaMinConfidence = "edge-min-confidence"

// spliceEdgeWrite persists an incremental delta's write-set: rows touching
// changed files were already deleted by the persist phase; here the
// recomputed owners' rows are deleted and every row the delta could have
// altered is upserted with merge semantics. A COUNT(*) invariant guards the
// splice — any content or cardinality divergence from the in-memory edge set
// self-heals through the full ReplaceEdges diff in the same run.
func (i *Indexer) spliceEdgeWrite(ctx context.Context, symbols []core.SymbolRecord, edges []core.Edge, meta *graph.DeltaMeta, result *core.IndexResult, deferCheck bool) error {
	owners := make([]string, 0, len(meta.AffectedOwners))
	for id := range meta.AffectedOwners {
		owners = append(owners, id)
	}

	var nativeFiles []string
	if len(meta.NativeAnalyzedDirs) > 0 {
		seen := map[string]bool{}
		for si := range symbols {
			f := symbols[si].FilePath
			if !seen[f] && meta.NativeAnalyzedDirs[fileDir(f)] {
				seen[f] = true
				nativeFiles = append(nativeFiles, f)
			}
		}
	}

	nodePath := func(n string) string {
		if rest, ok := strings.CutPrefix(n, "file:"); ok {
			return rest
		}
		if idx := strings.Index(n, "::"); idx >= 0 {
			return n[:idx]
		}
		return ""
	}
	ownerSet := make(map[string]bool, len(owners))
	for _, id := range owners {
		ownerSet[id] = true
	}
	var inserts []core.Edge
	for _, e := range edges {
		fp, tp := nodePath(e.From), nodePath(e.To)
		switch {
		case meta.ChangedFiles[fp], meta.ChangedFiles[tp]:
			inserts = append(inserts, e)
		case ownerSet[e.From]:
			inserts = append(inserts, e)
		case e.Source == core.EvidenceSourceNative && (meta.NativeAnalyzedDirs[fileDir(fp)] || meta.NativeAnalyzedDirs[fileDir(tp)]):
			inserts = append(inserts, e)
		}
	}

	tick := phaseTimer()
	if err := i.store.SpliceEdges(ctx, owners, nativeFiles, inserts); err != nil {
		return err
	}
	tick(fmt.Sprintf("  splice/write (%d owners, %d native files, %d inserts)", len(owners), len(nativeFiles), len(inserts)))
	check := func(ctx context.Context) (string, error) {
		tick := phaseTimer()
		stored, err := i.store.EdgeFingerprint(ctx)
		if err != nil {
			return "", err
		}
		tick("  splice/fingerprint-stored")
		memory := store.FingerprintEdges(edges)
		tick("  splice/fingerprint-memory")
		if stored != memory {
			// Write-set miss: self-heal with the full diff and record it —
			// a persistent mismatch is a bug in the splice enumeration.
			note := fmt.Sprintf("edge splice mismatch (stored %d/%x != memory %d/%x): healed via full diff",
				stored.Count, stored.Digest[:6], memory.Count, memory.Digest[:6])
			return note, i.store.ReplaceEdges(ctx, edges)
		}
		return "", nil
	}
	summary := fmt.Sprintf("edge splice: %d owners, %d native files, %d upserts", len(owners), len(nativeFiles), len(inserts))
	if deferCheck {
		i.spliceCheck = check
		result.Native = append(result.Native, summary+" (store check deferred)")
		return nil
	}
	note, err := check(ctx)
	if err != nil {
		return err
	}
	if note != "" {
		result.Native = append(result.Native, note)
		return nil
	}
	result.Native = append(result.Native, summary)
	return nil
}

// residentSymbols rebuilds the post-persist symbol set from the caller's
// resident baseline instead of reading every row: symbols of unchanged files
// come from prev, those of reloaded (changed, failed or pruned) files from
// the store. It returns nil — the caller then loads everything — unless the
// baseline provably matches the store: every reused symbol's blob SHA equals
// its file's stored SHA, and the merged count equals the table's. The result
// is in AllSymbols order.
func (i *Indexer) residentSymbols(ctx context.Context, prev []core.SymbolRecord, fileMeta map[string]store.FileMeta, reload []string) ([]core.SymbolRecord, error) {
	if len(prev) == 0 || !incrementalEnabled() {
		return nil, nil
	}
	reloaded := make(map[string]bool, len(reload))
	for _, f := range reload {
		reloaded[f] = true
	}
	fresh, err := i.store.SymbolsForFiles(ctx, reload)
	if err != nil {
		return nil, err
	}
	symbols := make([]core.SymbolRecord, 0, len(prev)+len(fresh))
	for idx := range prev {
		s := &prev[idx]
		if reloaded[s.FilePath] {
			continue
		}
		if meta, ok := fileMeta[s.FilePath]; !ok || meta.BlobSHA != s.BlobSHA {
			return nil, nil // baseline is not this store's state
		}
		symbols = append(symbols, *s)
	}
	symbols = append(symbols, fresh...)
	if len(symbols) != i.store.SymbolCount(ctx) {
		return nil, nil
	}
	sort.Slice(symbols, func(a, b int) bool { return store.SymbolStoreLess(&symbols[a], &symbols[b]) })
	return symbols, nil
}

// residentNativeEdges returns the stored compiler (Source==native) edges as
// they are after this run's persist phase, derived from the caller's
// resident baseline instead of reading them back: the previous native edges
// minus the rows deleteFileEdges removed for each replaced or pruned file
// (from its file node, from its symbols, into its symbols) and, for a pruned
// one, the edges into its file node. It returns nil —
// the caller then reads the store — when there is no baseline or the derived
// count differs from the stored one. The result is in EdgesBySource order.
func (i *Indexer) residentNativeEdges(ctx context.Context, prev []core.Edge, reloaded map[string]bool, pruned []string) []core.Edge {
	if prev == nil || reloaded == nil || !incrementalEnabled() {
		return nil
	}
	symbolFile := func(node string) string {
		if idx := strings.Index(node, "::"); idx >= 0 {
			return node[:idx]
		}
		return ""
	}
	gone := make(map[string]bool, len(pruned))
	for _, f := range pruned {
		gone["file:"+f] = true
	}
	out := make([]core.Edge, 0, len(prev)/4)
	for _, e := range prev {
		if e.Source != core.EvidenceSourceNative {
			continue
		}
		if f, ok := strings.CutPrefix(e.From, "file:"); ok && reloaded[f] {
			continue
		}
		if reloaded[symbolFile(e.From)] || reloaded[symbolFile(e.To)] || gone[e.To] {
			continue
		}
		out = append(out, e)
	}
	if len(out) != i.store.EdgeCountBySource(ctx, string(core.EvidenceSourceNative)) {
		return nil
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].From != out[b].From {
			return out[a].From < out[b].From
		}
		if out[a].Type != out[b].Type {
			return out[a].Type < out[b].Type
		}
		return out[a].To < out[b].To
	})
	return out
}

// incrementalEnabled gates incremental edge construction — ON by default,
// GROVE_INCREMENTAL=0 opts out. The path is guarded end to end: canonical
// install order makes its in-memory state identical to a full rebuild's,
// degenerate deltas fall back to a full rebuild automatically, and the store
// splice self-heals through the full diff on any edge-set fingerprint miss.
func incrementalEnabled() bool {
	return os.Getenv("GROVE_INCREMENTAL") != "0"
}

// fileDir returns the slash-path directory of a repo-relative file path.
func fileDir(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return "."
}

// phaseTimer prints per-phase durations to stderr when GROVE_TIMING=1 —
// the profiling surface for index/delta performance work.
func phaseTimer() func(string) {
	if os.Getenv("GROVE_TIMING") == "" {
		return func(string) {}
	}
	last := time.Now()
	return func(phase string) {
		now := time.Now()
		fmt.Fprintf(os.Stderr, "[timing] %-28s %8.2fs\n", phase, now.Sub(last).Seconds())
		last = now
	}
}

func (i *Indexer) Index(ctx context.Context, root string) (*graph.CodeGraph, core.IndexResult, error) {
	return i.IndexWithOptions(ctx, root, Options{})
}

// IndexWithOptions runs an index and records its phase, progress and native
// verdicts in the store's meta table as it goes (see core.Status): a
// supervisor polling `grove status` during the minutes edge construction
// takes on a monorepo sees a moving counter instead of frozen totals, and a
// consumer reading the database later sees which analyzer tier built it.
func (i *Indexer) IndexWithOptions(ctx context.Context, root string, opts Options) (*graph.CodeGraph, core.IndexResult, error) {
	prog := newIndexProgress(i.store)
	prog.notify = i.onProgress
	prog.root = root
	prog.linked = i.nativeConfig.LinkedRoots
	cg, result, err := i.indexWithOptions(ctx, root, opts, prog)
	// SQLite keeps freed pages: after a full re-extract (an upgrade that
	// changes the stored format) the file stays at its old size, mostly
	// partly empty. Compact automatically when over a quarter of the file
	// and over 8MB is free space (django upgrade 2026-10-13: 27% free,
	// VACUUM 3.5s after a 22s rebuild, 593MB -> 420MB). The floor was 64MB,
	// which left an upgraded small index at twice its size for good (prism
	// after the integer-edge format: 26MB, 14MB fresh, 2026-11-28); a VACUUM
	// of a file that size takes well under a second.
	autoVacuum := false
	if err == nil && !opts.Vacuum {
		if frac, size := i.store.FreeFraction(ctx); frac > 0.25 && frac*float64(size) > 8<<20 {
			autoVacuum = true
		}
	}
	if err == nil && (opts.Vacuum || autoVacuum) {
		prog.phase("vacuum", "")
		if verr := i.store.Vacuum(ctx); verr != nil {
			result.Native = append(result.Native, "vacuum failed: "+verr.Error())
		} else {
			result.Native = append(result.Native, "vacuum: database compacted")
		}
	}
	prog.finish(err)
	return cg, result, err
}

func (i *Indexer) indexWithOptions(ctx context.Context, root string, opts Options, prog *indexProgress) (*graph.CodeGraph, core.IndexResult, error) {
	var result core.IndexResult
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, result, err
	}
	// Resolve symlinks so that external tools (compile_commands.json, go list,
	// cargo metadata) which emit real paths stay consistent with our root.
	// On macOS /tmp is a symlink to /private/tmp; without this relFile() fails
	// to relativize those absolute paths.
	if resolved, err2 := filepath.EvalSymlinks(absRoot); err2 == nil {
		absRoot = resolved
	}
	root = absRoot
	result.Root = root
	releaseIndexLock, err := acquireIndexLock(ctx, root)
	if err != nil {
		return nil, result, err
	}
	defer releaseIndexLock()
	if err := i.loadGeneration(ctx); err != nil {
		return nil, result, err
	}
	if i.generation != opts.PrevGeneration {
		// Another process indexed since the caller's state was made: built
		// on that state, this run would take the other's files for unchanged
		// and write their old edges back.
		opts.PrevSymbols, opts.PrevEdges = nil, nil
	}
	if opts.StillNeeded != nil {
		needed, err := opts.StillNeeded(ctx)
		if err != nil {
			return nil, result, err
		}
		if !needed {
			result.AlreadyCurrent = true
			return nil, result, nil
		}
	}
	// Only the lock holder writes run state: a second process queued on
	// the lock must not overwrite the running index's phase.
	prog.start(ctx)
	tick := phaseTimer()
	prog.phase("walking", "")
	// Remove per-repo Go caches left behind by earlier Grove versions
	// before walking, so they are neither indexed nor left to grow.
	native.CleanupLegacyCaches(root)
	currentFiles := map[string]bool{}
	filter := NewDirFilter(root)

	// Phase 1 (serial): walk the tree, apply ignore/sensitivity rules, and
	// collect the files whose content hash changed since the last index.
	type parseTask struct {
		absPath string
		relPath string
		blobSHA string
		size    int64
		mtime   int64
	}
	var tasks []parseTask
	fileMeta, err := i.store.AllFileMeta(ctx)
	if err != nil {
		return nil, result, err
	}
	// A binary upgrade can change extraction semantics for unchanged bytes;
	// the blobSHA cache cannot see that. A stamp mismatch re-extracts
	// everything once, then records the new stamp.
	storedExtractor, _, err := i.store.GetMeta(ctx, "extractor-version")
	if err != nil {
		return nil, result, err
	}
	storedResolver, _, err := i.store.GetMeta(ctx, "resolver-version")
	if err != nil {
		return nil, result, err
	}
	forceExtract := opts.Force || storedExtractor != parser.ExtractorVersion || storedResolver != graph.ResolverVersion
	statRefresh := map[string][2]int64{}       // touched but content-identical
	var walkFailed []string                    // relPaths whose subtree could not be read this run
	compilerInputs := map[string]os.FileInfo{} // build-configuration files, see native.CompilerInputAnalyzers
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			// A failed subtree contributes nothing to currentFiles, so the
			// prune pass below would silently delete its stored records. An
			// unreadable root aborts the whole run (a nonexistent root must
			// never empty an existing index); a failed sub-path is recorded so
			// its stored files are shielded from pruning.
			if path == root {
				return walkErr
			}
			result.Errors = append(result.Errors, walkErr.Error())
			if rel, relErr := filepath.Rel(root, path); relErr == nil {
				walkFailed = append(walkFailed, filepath.ToSlash(rel))
			}
			return nil
		}
		relPath, err := filepath.Rel(root, path)
		if err != nil {
			relPath = path
		}
		relPath = filepath.ToSlash(relPath)

		if entry.IsDir() {
			// Enter loads nested ignore files from this directory downward;
			// WalkDir visits parents first, so deeper rules land later and
			// override (gitignore last-match-wins).
			if path != root && !filter.Enter(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if isSensitivePath(relPath) {
			return nil
		}
		// Compiler inputs are fingerprinted even when gitignored (a
		// generated compile_commands.json usually is): the toolchain reads
		// them either way. Only their stat is recorded here.
		if native.CompilerInputAnalyzers(relPath) != nil {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				compilerInputs[relPath] = info
			}
		}
		if filter.ignore.Ignored(relPath, false) {
			return nil
		}
		// A symbolic link to a file can point anywhere (WalkDir enters no
		// linked directory): outside the root, or to a file below it that
		// is left out under its own name.
		if entry.Type()&os.ModeSymlink != 0 && !filter.LinkRead(path) {
			return nil
		}
		// Sockets, FIFOs and devices are not source; opening a FIFO blocks.
		if t := entry.Type(); t&(os.ModeNamedPipe|os.ModeSocket|os.ModeDevice|os.ModeCharDevice|os.ModeIrregular) != 0 {
			return nil
		}
		if !parser.SupportedFile(path) {
			return nil
		}

		result.FilesSeen++
		currentFiles[relPath] = true

		// Stat cache: size+mtime match means the content is unchanged —
		// skip reading and hashing 1.4GB of sources on every rescan.
		// os.Stat (not entry.Info) so symlinked sources stat the TARGET;
		// the link's own stat never changes when the target is edited.
		// --force bypasses the shortcut: it is the recovery path for
		// mtime-preserving writers (rsync -t, tar, build caches).
		info, statErr := os.Stat(path)
		meta, found := fileMeta[relPath]
		if !forceExtract && statErr == nil && found &&
			meta.Size == info.Size() && meta.Mtime == info.ModTime().UnixNano() {
			result.FilesSkipped++
			return nil
		}
		blobSHA, err := parser.FileBlobSHA(path)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", relPath, err))
			// The stat cache above did not match, so the bytes on disk are
			// not the ones indexed (or cannot be read at all: over the size
			// cap, no longer a regular file, permission denied). As with a
			// parse failure, the stored symbols would describe content that
			// no longer exists, presented as current — drop the file from
			// currentFiles so the prune pass removes them. The error stays
			// in result.Errors on every run until the file indexes again.
			delete(currentFiles, relPath)
			return nil
		}
		var size, mtime int64 = -1, -1
		if statErr == nil {
			size, mtime = info.Size(), info.ModTime().UnixNano()
		}
		if !forceExtract && found && meta.BlobSHA == blobSHA {
			// Touched (or first run after the stat-cache migration) but
			// content-identical: refresh the stat so the next walk skips it.
			// forceExtract bypasses this too — force means force, and a
			// changed extractor stamp must re-extract identical bytes.
			result.FilesSkipped++
			statRefresh[relPath] = [2]int64{size, mtime}
			return nil
		}
		tasks = append(tasks, parseTask{absPath: path, relPath: relPath, blobSHA: blobSHA, size: size, mtime: mtime})
		return nil
	})
	if err != nil {
		return nil, result, err
	}
	if err := i.store.UpdateFileStats(ctx, statRefresh); err != nil {
		return nil, result, err
	}
	tick("walk+sha-scan")
	// Changes an earlier run took in and did not finish with (unfinished.go).
	unfinished, err := i.loadUnfinished(ctx)
	if err != nil {
		return nil, result, err
	}
	rebuildAll := false
	if unfinished != nil {
		// The stored state is between two states: no baseline to build on.
		opts.PrevSymbols, opts.PrevEdges, opts.PrevBaseline = nil, nil, nil
		rebuildAll = unfinished.All
		note := "the last index run stopped before it was done; "
		if rebuildAll {
			note += "rebuilding every edge"
		} else {
			note += fmt.Sprintf("working through its %d changed file(s) again", len(unfinished.Files))
		}
		result.Native = append(result.Native, "recovery: "+note)
	}
	if lowered, err := i.floorLowered(ctx, opts); err != nil {
		return nil, result, err
	} else if lowered {
		// What the old floor kept out is in neither the store nor a
		// caller's graph.
		opts.PrevSymbols, opts.PrevEdges, opts.PrevBaseline = nil, nil, nil
		rebuildAll = true
	}
	// A changed compiler input (tsconfig.json, go.mod, pom.xml, ...)
	// invalidates its analyzer's completed pass: it runs in full on this
	// run even when none of its source files changed, and its resident
	// worker state is dropped.
	invalidated, inputState, err := i.syncCompilerInputs(ctx, root, compilerInputs, walkFailed)
	if err != nil {
		return nil, result, err
	}
	// An index built in untrusted mode has a completed Java pass that ran
	// without the build's classpath. Asked for again in trusted mode, that
	// pass is due: nothing else would run it.
	if invalidated["java"] == nil && native.JavaClasspathWasUntrusted(root) {
		if invalidated == nil {
			invalidated = map[string][]string{}
		}
		invalidated["java"] = []string{"the last pass ran in untrusted mode, without the build's classpath"}
	}
	changedPaths := make([]string, 0, len(tasks))
	for _, t := range tasks {
		changedPaths = append(changedPaths, t.relPath)
	}
	oddPackages, moved, err := i.javaPackagesMoved(ctx, root, changedPaths, fileMeta, currentFiles)
	if err != nil {
		return nil, result, err
	}
	if moved != "" && invalidated["java"] == nil {
		if invalidated == nil {
			invalidated = map[string][]string{}
		}
		invalidated["java"] = []string{"the package of " + moved}
	}
	if len(invalidated) > 0 {
		names := make([]string, 0, len(invalidated))
		for name := range invalidated {
			names = append(names, name)
		}
		sort.Strings(names)
		if err := i.invalidateNativeComplete(ctx, names); err != nil {
			return nil, result, err
		}
		native.InvalidateResident(root, names)
		// Due now, and durable: a run interrupted before the analyzer
		// completes leaves it retried by the next index, changes or not.
		retryState := i.loadNativeRetry(ctx)
		for _, name := range names {
			retryState[name] = nativeRetry{Reason: "compiler inputs changed"}
		}
		if err := i.saveNativeRetry(ctx, retryState); err != nil {
			return nil, result, err
		}
		for _, name := range names {
			result.Native = append(result.Native, fmt.Sprintf("%s: compiler inputs changed (%s); running a full pass",
				name, strings.Join(invalidated[name], ", ")))
		}
	}
	// The inputs' new state is stored only now that the analyzers it
	// concerns are known to be due: stored first, a run stopped in between
	// forgot them.
	if inputState != "" {
		if err := i.store.SetMeta(ctx, metaNativeInputs, inputState); err != nil {
			return nil, result, err
		}
	}
	if oddPackages != "" {
		if err := i.store.SetMeta(ctx, metaJavaPackages, oddPackages); err != nil {
			return nil, result, err
		}
	}
	prog.phase("parsing", fmt.Sprintf("0/%d changed files parsed", len(tasks)))

	// Phase 2 (parallel): parse changed files. Tree-sitter parsing is the
	// dominant cold-index cost and astkit engines are safe for concurrent
	// use (a fresh parser per Parse call). Outcomes land by index so the
	// serial write phase below stays in walk order — deterministic errors
	// and store contents regardless of worker scheduling.
	type parseOutcome struct {
		symbols []core.SymbolRecord
		err     error
	}
	outcomes := make([]parseOutcome, len(tasks))
	var parsed atomic.Int64
	if len(tasks) > 0 {
		workers := runtime.GOMAXPROCS(0)
		if workers > len(tasks) {
			workers = len(tasks)
		}
		taskCh := make(chan int)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range taskCh {
					// Honor cancellation so a timed-out index stops parsing
					// instead of running the full task list past deadline.
					if err := ctx.Err(); err != nil {
						outcomes[idx] = parseOutcome{err: err}
						continue
					}
					symbols, parseErr := i.extractGuarded(tasks[idx].absPath, root)
					outcomes[idx] = parseOutcome{symbols: symbols, err: parseErr}
					if n := parsed.Add(1); n&255 == 0 {
						prog.progressAsync(fmt.Sprintf("%d/%d changed files parsed", n, len(tasks)))
					}
				}
			}()
		}
		for idx := range tasks {
			taskCh <- idx
		}
		close(taskCh)
		wg.Wait()
	}
	tick("parse-changed")
	if opts.PrevEdges == nil && opts.PrevBaseline != nil && len(tasks) > 0 && !forceExtract && incrementalEnabled() {
		if ps, pe, err := opts.PrevBaseline(ctx); err == nil && len(pe) > 0 {
			opts.PrevSymbols, opts.PrevEdges = ps, pe
		}
		tick("load-baseline")
	}
	prog.flush(ctx)
	prog.phase("persisting", fmt.Sprintf("0/%d changed files written", len(tasks)))

	// Phase 3 (serial): persist. SQLite has one writer; ordered writes keep
	// the run reproducible.
	//
	// What replacing the files deletes is read first, all of it: the store
	// then gets one note of everything this run is about to change
	// (beginWrites), and an edge between two changed files does not depend
	// on which of them is written first.
	changedLanguages := map[string]bool{}
	fileSetChanged := false // this run adds or removes files
	// unchangedNative: the stored compiler edges leaving files a forced run
	// re-extracts with their content unchanged. Replacing the file deletes
	// them; they are still true, and are carried when the file's analyzer
	// does not run (a compiler missing on this machine).
	var unchangedNative []core.Edge
	contentChanged := map[string]bool{} // languages with a file whose content changed
	// The same goes for the symbols a compiler declared in those files.
	var unchangedDeclared []core.SymbolRecord
	if forceExtract && len(fileMeta) > 0 {
		if unchangedDeclared, err = i.store.CompilerDeclaredSymbols(ctx); err != nil {
			return nil, result, err
		}
		same := map[string]bool{}
		for _, task := range tasks {
			same[task.relPath] = fileMeta[task.relPath].BlobSHA == task.blobSHA
		}
		unchangedDeclared = slices.DeleteFunc(unchangedDeclared, func(s core.SymbolRecord) bool { return !same[s.FilePath] })
	}
	run := changes{All: rebuildAll || forceExtract || len(fileMeta) == 0}
	var taking changes // the same changes with everything known of them
	for idx, task := range tasks {
		if err := ctx.Err(); err != nil {
			return nil, result, err
		}
		meta, stored := fileMeta[task.relPath]
		if outcomes[idx].err != nil {
			result.Errors = append(result.Errors, outcomes[idx].err.Error())
			// The file reached parsing only because its content changed, so
			// any stored symbols describe bytes that no longer exist. Drop it
			// from currentFiles so the prune pass removes them — queries must
			// not keep serving the last successfully parsed version.
			if stored {
				// The prune pass marks changedLanguages for every pruned file.
				delete(currentFiles, task.relPath)
			}
			continue
		}
		taking.Files = append(taking.Files, task.relPath)
		if !stored {
			fileSetChanged = true // a new file
			contentChanged[parser.DetectLanguageFile(task.absPath)] = true
			continue
		}
		keys, err := i.store.SymbolKeysForFile(ctx, task.relPath)
		if err != nil {
			return nil, result, err
		}
		for _, k := range keys {
			taking.Symbols = append(taking.Symbols, symbolKey{k.ID, k.FilePath, string(k.Kind), k.QualifiedName, k.Signature})
		}
		in, err := i.store.NativeEdgesInto(ctx, task.relPath)
		if err != nil {
			return nil, result, err
		}
		taking.Incoming = append(taking.Incoming, in...)
		if meta.BlobSHA != task.blobSHA {
			contentChanged[parser.DetectLanguageFile(task.absPath)] = true
			continue
		}
		out, err := i.store.NativeEdgesFrom(ctx, task.relPath)
		if err != nil {
			return nil, result, err
		}
		unchangedNative = append(unchangedNative, out...)
	}
	// Shield stored files under unreadable subtrees from pruning: their
	// absence from currentFiles reflects a read failure, not deletion.
	if len(walkFailed) > 0 {
		for relPath := range fileMeta {
			for _, failed := range walkFailed {
				if relPath == failed || strings.HasPrefix(relPath, failed+"/") {
					currentFiles[relPath] = true
					break
				}
			}
		}
	}
	prunedFiles, err := i.store.FilesNotIn(ctx, currentFiles)
	if err != nil {
		return nil, result, err
	}
	for _, pruned := range prunedFiles {
		changedLanguages[parser.DetectLanguage(pruned)] = true
		contentChanged[parser.DetectLanguage(pruned)] = true
	}
	fileSetChanged = fileSetChanged || len(prunedFiles) > 0
	taking.Files = append(taking.Files, prunedFiles...)
	taking.FileSet = fileSetChanged
	languageOf := func(rel string) string {
		if currentFiles[rel] {
			return parser.DetectLanguageFile(filepath.Join(root, filepath.FromSlash(rel)))
		}
		return parser.DetectLanguage(rel)
	}
	if unfinished != nil {
		// The earlier run's changes are this run's too, from the state
		// before them.
		for _, f := range unfinished.Files {
			changedLanguages[languageOf(f)] = true
			contentChanged[languageOf(f)] = true
		}
		if unfinished.All {
			// The note names no file: whatever is stored may be among them.
			for f := range fileMeta {
				contentChanged[languageOf(f)] = true
			}
		}
		merged := *unfinished
		merged.add(taking)
		taking = merged
		fileSetChanged = taking.FileSet
	} else {
		var merged changes
		merged.add(taking)
		taking = merged
	}
	replacedSymbols := taking.symbols() // the changed files' symbols before the change
	incomingNative := taking.Incoming   // stored compiler edges into them, deleted on replace
	writing := len(taking.Files) > 0 || unfinished != nil
	if writing {
		if !run.All {
			run = taking
		}
		if err := i.beginWrites(ctx, run); err != nil {
			return nil, result, err
		}
	}
	for idx, task := range tasks {
		if err := ctx.Err(); err != nil {
			return nil, result, err
		}
		if outcomes[idx].err != nil {
			continue
		}
		language := parser.DetectLanguageFile(task.absPath)
		if err := i.store.UpsertFile(ctx, task.relPath, task.blobSHA, language, task.size, task.mtime, outcomes[idx].symbols); err != nil {
			return nil, result, err
		}
		changedLanguages[language] = true
		result.FilesUpdated++
		if result.FilesUpdated&255 == 0 {
			prog.progress(fmt.Sprintf("%d/%d changed files written", result.FilesUpdated, len(tasks)))
		}
	}
	filesPruned, err := i.store.DeleteFilesNotIn(ctx, currentFiles)
	if err != nil {
		return nil, result, err
	}
	result.FilesPruned = filesPruned

	// Extraction for this walk ran under the current semantics; stamp it so
	// the next run only re-extracts on a real upgrade.
	if storedExtractor != parser.ExtractorVersion {
		if err := i.store.SetMeta(ctx, "extractor-version", parser.ExtractorVersion); err != nil {
			return nil, result, err
		}
	}

	tick("persist-changed")

	// No file changed: the persisted edges are still exactly what a rebuild
	// would produce, so reuse them instead of re-running native analyzers
	// and edge construction (which previously made a no-change reindex take
	// seconds instead of milliseconds). Force opts back into the full path.
	// The check runs BEFORE AllSymbols so a no-op never pays the full symbol
	// load; counts come from COUNT(*) queries instead of loaded slices.
	recoverMissingEdges := false
	completed := i.loadNativeComplete(ctx)
	retryState := i.loadNativeRetry(ctx)
	owed := i.loadNativeOwed(ctx)
	// The analyzers whose facts are in the index.
	was := maps.Clone(completed)
	for name := range invalidated {
		was[name] = true
	}
	noChange := !forceExtract && !writing && !rebuildAll && len(invalidated) == 0
	var retryNow map[string]bool
	if noChange {
		var pending []string
		retryNow, pending, err = i.noopRetries(ctx, root, completed, owed, retryState)
		if err != nil {
			return nil, result, err
		}
		if len(retryNow) == 0 {
			msg := "skipped: no file changes since last index"
			if len(pending) > 0 {
				msg += "; " + strings.Join(pending, "; ")
			} else {
				msg += " (run index --force to re-run analyzers)"
			}
			result.Native = append(result.Native, msg)
		}
	}
	if len(retryNow) == 0 && noChange {
		status, err := i.store.Status(ctx)
		if err != nil {
			return nil, result, err
		}
		// Same guard as the previous len(edges) > 0 || len(symbols) == 0:
		// a legacy store with symbols but no edges falls through to a full
		// rebuild.
		if status.EdgeCount > 0 || status.SymbolCount == 0 {
			result.SymbolCount = status.SymbolCount
			result.EdgeCount = status.EdgeCount
			if opts.SkipNoopGraph {
				return nil, result, nil
			}
			symbols, err := i.store.AllSymbols(ctx)
			if err != nil {
				return nil, result, err
			}
			edges, err := i.store.AllEdges(ctx)
			if err != nil {
				return nil, result, err
			}
			codeGraph := graph.New()
			codeGraph.ReplaceWithStoredEdges(symbols, edges, result.FilesSeen)
			codeGraph.SetGeneration(i.generation)
			return codeGraph, result, nil
		}
		recoverMissingEdges = true
		result.Native = append(result.Native, "recovery: persisted symbols have no edges; rebuilding all analyzers")
	}

	if !writing {
		// Nothing to replace, but edges to write: a retried or invalidated
		// analyzer, or a store that lost them.
		if err := i.beginWrites(ctx, changes{All: recoverMissingEdges || rebuildAll}); err != nil {
			return nil, result, err
		}
	}
	// learned is what this run finds out about the analyzers. It holds only
	// once the edges are stored, and is written with the note that they are.
	learned := map[string]string{}

	var symbols []core.SymbolRecord
	// Files whose stored symbols and edges this run replaced or removed.
	var reloadedFiles map[string]bool
	if !forceExtract && !recoverMissingEdges && unfinished == nil && result.FilesUpdated < result.FilesSeen {
		reload := make([]string, 0, len(tasks)+len(prunedFiles))
		for _, task := range tasks {
			reload = append(reload, task.relPath)
		}
		reload = append(reload, prunedFiles...)
		reloadedFiles = make(map[string]bool, len(reload))
		for _, f := range reload {
			reloadedFiles[f] = true
		}
		symbols, err = i.residentSymbols(ctx, opts.PrevSymbols, fileMeta, reload)
		if err != nil {
			return nil, result, err
		}
	}
	if symbols == nil {
		symbols, err = i.store.AllSymbols(ctx)
		if err != nil {
			return nil, result, err
		}
	}
	tick("load-all-symbols")

	// Scope native analysis to the languages that changed. A cold index
	// (store was empty before this run) or Force analyzes everything.
	scope := changedLanguages
	if forceExtract || result.FilesUpdated == result.FilesSeen || recoverMissingEdges || rebuildAll {
		scope = nil
	}
	var changedRel []string
	if scope != nil {
		changedRel = taking.Files
	}
	allFiles := make([]string, 0, len(currentFiles))
	for file := range currentFiles {
		allFiles = append(allFiles, file)
	}
	sort.Strings(allFiles)
	prog.phase("native", "")
	nativeCfg := i.nativeConfig
	nativeCfg.FileSetChanged = fileSetChanged
	nativeCfg.Resident = opts.Resident
	nativeCfg.PrevChanged = replacedSymbols
	nativeCfg.CallerFiles = nil
	{
		seen := map[string]bool{}
		for _, e := range incomingNative {
			if f, _, ok := strings.Cut(e.From, "::"); ok && !seen[f] {
				seen[f] = true
				nativeCfg.CallerFiles = append(nativeCfg.CallerFiles, f)
			}
		}
		sort.Strings(nativeCfg.CallerFiles)
	}
	// An analyzer without a completed pass gets a full pass when its
	// languages changed, when its retry is due, or when the no-change
	// check above chose to retry it. Otherwise it is skipped like a
	// completed one, its stored edges carried, until the retry is due —
	// a failing 30-minute compiler pass is not re-launched by every edit
	// in another language.
	// Which compiler pass is running: the longest phase of a first index.
	nativeCfg.OnPass = func(name string, files int, full bool) {
		mode := "incremental"
		if full {
			mode = "full"
		}
		prog.progress(fmt.Sprintf("%s: %s pass over %d file(s)", name, mode, files))
	}
	//
	// An analyzer that owes earlier changes gets those with this run's.
	nativeCfg.RunToCompletion = map[string]bool{}
	nativeCfg.Owed = map[string]native.Owed{}
	for _, a := range native.PriorityAnalyzers() {
		name := a.Name()
		if completed[name] && owed[name] == nil {
			continue
		}
		touched := false
		for _, lang := range a.Languages() {
			touched = touched || changedLanguages[lang]
		}
		due := retryNow[name] || touched || (retryNow == nil && i.retryDue(retryState, name))
		if !completed[name] {
			if due {
				nativeCfg.RunToCompletion[name] = true
			}
			continue
		}
		callers, err := i.nativeCallersOf(ctx, owed[name].Files)
		if err != nil {
			return nil, result, err
		}
		nativeCfg.Owed[name] = native.Owed{ChangedFiles: owed[name].Files, PrevChanged: owed[name].symbols(), CallerFiles: callers,
			FileSetChanged: owed[name].FileSet, Due: due, Timeouts: max(retryState[name].Timeouts, owed[name].Timeouts), Scheduled: retryNow[name]}
		if !due && scope != nil {
			result.Native = append(result.Native, fmt.Sprintf("%s: %d changed file(s) still wait for its pass (last attempt: %s)", name, len(owed[name].Files), retryState[name].Reason))
		}
	}
	for _, name := range sortedKeys(retryNow) {
		what := "its incomplete full pass"
		if completed[name] {
			what = "the changes its last pass did not get through"
		}
		result.Native = append(result.Native, fmt.Sprintf("%s: retrying %s (last attempt: %s)", name, what, retryState[name].Reason))
	}
	nativeResult := native.AnalyzeChangedFiles(ctx, root, symbols, nativeCfg, scope, changedRel, allFiles)
	// Compiler edges into files an analyzer still owes, from before the
	// first of their changes: a declaration renamed and then named back has
	// its callers again, and the pass that covers it sees no change.
	var owedIncoming []core.Edge
	for _, name := range sortedKeys(owed) {
		in := append([]core.Edge(nil), owed[name].Incoming...)
		remapEdgeEndpoints(in, symbolRemap(owed[name].symbols(), symbols))
		owedIncoming = append(owedIncoming, in...)
	}
	for _, name := range nativeResult.Completed {
		completed[name] = true
		delete(owed, name)
	}
	for _, name := range append(append([]string(nil), nativeResult.CaughtUp...), nativeResult.NoFiles...) {
		delete(owed, name)
		delete(retryState, name)
	}
	for _, a := range native.PriorityAnalyzers() {
		why, incomplete := nativeResult.Incomplete[a.Name()]
		if !incomplete || !completed[a.Name()] || why.Unavailable {
			continue
		}
		// It had completed a pass before, and this one failed: what it was
		// asked about is still to be done. Recorded as complete, a failed
		// pass left the changed files without compiler edges until --force.
		more := taking.in(a.Languages(), languageOf)
		if owed[a.Name()] == nil {
			owed[a.Name()] = &changes{}
		}
		owed[a.Name()].add(more)
		if why.TimedOut {
			owed[a.Name()].Timeouts++
		}
		raw, err := json.Marshal(owed[a.Name()])
		if why.Full || scope == nil || err != nil || len(raw) > maxOwedBytes {
			delete(completed, a.Name())
			delete(owed, a.Name())
		}
	}
	// An analyzer that did not run while files in its languages changed:
	// its stored facts no longer cover them, so its pass is not complete.
	for _, name := range staleCompleted(completed, nativeResult.Unavailable, contentChanged) {
		delete(completed, name)
		delete(owed, name)
	}
	i.recordNativeAttempts(retryState, nativeResult)
	for _, name := range nativeResult.Disabled {
		// Its edges are gone with this run's edge build. Turned on again it
		// is due at once; while it is off nothing asks for it.
		if completed[name] || owed[name] != nil {
			delete(completed, name)
			delete(owed, name)
			retryState[name] = nativeRetry{Reason: "it was turned off"}
		}
	}
	for name := range completed {
		if owed[name] == nil {
			delete(retryState, name) // nothing left to try again
		}
	}
	if raw, err := json.Marshal(sortedKeys(completed)); err == nil {
		learned[core.MetaNativeComplete] = string(raw)
	}
	var earlier []core.PendingAnalysis
	if raw, ok, err := i.store.GetMeta(ctx, core.MetaNativePending); err == nil && ok {
		_ = json.Unmarshal([]byte(raw), &earlier)
	}
	if raw, err := json.Marshal(pendingAnalysis(completed, was, owed, nativeResult, earlier)); err == nil {
		learned[core.MetaNativePending] = string(raw)
	}
	if raw, err := json.Marshal(owed); err == nil {
		learned[metaNativeOwed] = string(raw)
	}
	result.Native = append(result.Native, firstIndexWording(storedExtractor == "", nativeResult.Diagnostics)...)
	if raw, err := json.Marshal(retryState); err == nil {
		learned[metaNativeRetry] = string(raw)
	}
	if nativeCfg.Enabled && (scope == nil || scope["kotlin"]) {
		// A Kotlin build with no Java source runs no Java pass, which is
		// what records the JVM classpath: record it here, so a Kotlin
		// reference's version comes from the build, not only a manifest.
		hasKotlin, hasJava := false, false
		for k := range symbols {
			hasKotlin = hasKotlin || symbols[k].Language == "kotlin"
			hasJava = hasJava || symbols[k].Language == "java"
		}
		if hasKotlin && !hasJava {
			native.RecordJVMClasspath(ctx, root, nativeCfg.LinkedRoots)
		}
	}
	if nativeCfg.Enabled && (scope == nil || scope["java"]) {
		for k := range symbols {
			if symbols[k].Language == "java" {
				// With no JDK and no build tool the Java pass does not
				// run: say why there is no classpath.
				native.RecordNoJDK(root)
				break
			}
		}
	}
	// The versions this index is built against: answers keep them until
	// the next index, and show a lockfile changed since beside them.
	manifest.WriteResolvedAtIndex(root)
	nativeResult.Symbols = append(nativeResult.Symbols, declaredElsewhere(unchangedDeclared, symbols, nativeResult)...)
	if len(nativeResult.Symbols) > 0 {
		// Compiler-declared symbols (native.Result.Symbols) join the parsed
		// ones in the store and in this run's symbol set, in store order, so
		// edge construction, the baseline and later queries all see them.
		if err := i.store.InsertSymbols(ctx, nativeResult.Symbols); err != nil {
			return nil, result, err
		}
		symbols = append(symbols, nativeResult.Symbols...)
		sort.Slice(symbols, func(a, b int) bool { return store.SymbolStoreLess(&symbols[a], &symbols[b]) })
	}
	// The analyzers ran: their verdict is what this database's native
	// edges reflect from now on (a no-change re-index returns above and
	// leaves the stored verdict alone). An analyzer skipped with its edges
	// carried forward keeps its stored verdict, see carryForwardVerdict.
	verdict, lastGood := carryForwardVerdict(ctx, i.store, nativeResult.Diagnostics)
	if raw, err := json.Marshal(verdict); err == nil {
		learned[core.MetaIndexNative] = string(raw)
	}
	if lastGood != "" {
		learned[core.MetaNativeLastGood] = lastGood
	}
	tick("native-analyzers")

	// Carry forward stored native edges for the skipped analyzers' languages:
	// their facts didn't change, and rebuilding edges from scratch below
	// would otherwise drop them.
	if len(nativeResult.SkippedLanguages) > 0 || len(nativeResult.Partial) > 0 {
		// Both carry paths keep only Source==native edges, so load exactly
		// those rows. Loading the full table here used to hold millions of
		// discarded rows live through the allocation-heavy edge build below,
		// and the GC pressure alone made delta edge construction ~5x slower
		// than cold on monorepos.
		stored := i.residentNativeEdges(ctx, opts.PrevEdges, reloadedFiles, prunedFiles)
		if stored == nil {
			stored, err = i.store.EdgesBySource(ctx, string(core.EvidenceSourceNative))
			if err != nil {
				return nil, result, err
			}
		}
		tick("  carry/load-native")
		// An edit changes every symbol ID in the edited file (IDs embed the
		// blob SHA), and replacing the file deleted the stored compiler edges
		// pointing into it from unchanged files. Restore those and follow
		// each declaration that still exists to its new ID.
		stored = append(stored, incomingNative...)
		stored = append(stored, unchangedNative...)
		remapEdgeEndpoints(stored, symbolRemap(replacedSymbols, symbols))
		stored = append(stored, owedIncoming...)
		if len(nativeResult.SkippedLanguages) > 0 {
			nativeResult.Edges = append(nativeResult.Edges,
				carriedNativeEdges(stored, symbols, currentFiles, fileMeta, nativeResult.SkippedLanguages)...)
		}
		// Partially-analyzed languages: carry the stored native edges whose
		// source file lives outside the analyzed package dirs — those
		// packages' facts did not change and were not recomputed.
		if len(nativeResult.Partial) > 0 {
			nativeResult.Edges = append(nativeResult.Edges,
				carriedPartialEdges(stored, symbols, currentFiles, fileMeta, nativeResult.Partial)...)
		}
	}

	codeGraph := graph.New()
	var deltaMeta *graph.DeltaMeta
	nativeResult.Edges = graph.CurrentNativeEdges(symbols, native.MergeClaims(nativeResult.Edges))
	prog.phase("resolving", fmt.Sprintf("0/%d symbols resolved", len(symbols)))
	report := func(step string, done, total int) {
		prog.progress(fmt.Sprintf("%d/%d symbols resolved (%s)", done, total, step))
	}
	// Which copy of a class the links made by name mean. The links carried
	// over from the last run were put on the copies of that run: with others,
	// all of them are made again.
	copies := native.NewJavaCopies(root, symbols)
	var meant graph.MeantFile
	if copies != nil {
		meant = copies.Meant
	}
	copiesNow := copies.Fingerprint()
	copiesThen, _, err := i.store.GetMeta(ctx, metaJavaCopies)
	if err != nil {
		return nil, result, err
	}
	learned[metaJavaCopies] = copiesNow
	tick("java-copies")
	if incrementalEnabled() && opts.PrevEdges != nil && scope != nil && copiesNow == copiesThen {
		// Incremental edge construction: recompute only affected owners'
		// call/test edges (graph.BuildEdgesDelta). Natively re-analyzed
		// package dirs are passed separately — the delta path drops previous
		// native-source edges they own (fresh native results replace them)
		// instead of re-resolving every symbol in those packages.
		changedSet := make(map[string]bool, len(changedRel))
		for _, f := range changedRel {
			changedSet[f] = true
		}
		analyzedDirs := map[string]bool{}
		for _, dirs := range nativeResult.Partial {
			for _, d := range dirs {
				analyzedDirs[d] = true
			}
		}
		// An analyzer that ran over everything (a retried full pass, a
		// deleted TypeScript file) replaces every edge it had, wherever its
		// files are.
		whole := map[string]bool{}
		for _, l := range nativeResult.Whole {
			whole[l] = wholeCalls[l]
		}
		for idx := range symbols {
			if whole[symbols[idx].Language] {
				analyzedDirs[fileDir(symbols[idx].FilePath)] = true
			}
		}
		base, meta := graph.BuildEdgesDeltaMetaWith(opts.PrevEdges, opts.PrevSymbols, symbols, changedSet, analyzedDirs,
			lostCompilerCoverage(opts.PrevEdges, nativeResult.Edges))
		if meta != nil {
			// A used-as edge comes and goes with a package that is not the
			// one it starts in (native.MergeClaims).
			for _, list := range [][]core.Edge{opts.PrevEdges, nativeResult.Edges} {
				for _, e := range list {
					if e.Reason == core.ReasonUsedAs {
						meta.AffectedOwners[e.From] = true
					}
				}
			}
		}
		codeGraph.ReplaceWithBaseEdges(symbols, graph.SettleCopies(base, symbols, meant), nativeResult.Edges, result.FilesSeen)
		result.Native = append(result.Native, "edge construction: incremental (GROVE_INCREMENTAL=1)")
		deltaMeta = meta
	} else {
		base := graph.BuildEdgesWithProgress(symbols, report)
		codeGraph.ReplaceWithBaseEdges(symbols, graph.SettleCopies(base, symbols, meant), nativeResult.Edges, result.FilesSeen)
	}
	tick("edge-construction")
	minConf, err := i.minConfidence(ctx, opts)
	if err != nil {
		return nil, result, err
	}
	if minConf > 0 {
		dropped := codeGraph.DropBelowConfidence(minConf)
		result.Native = append(result.Native, fmt.Sprintf("edge floor: dropped %d edges below confidence %.2f", dropped, minConf))
	}
	edges := codeGraph.EdgesSnapshot()
	prog.phase("writing-edges", fmt.Sprintf("%d edges", len(edges)))
	if deltaMeta != nil {
		// Splice write: apply the known write-set instead of diffing the
		// whole table, then verify with a COUNT(*) invariant. Any mismatch
		// self-heals through the full diff path in the same run.
		if err := i.spliceEdgeWrite(ctx, symbols, edges, deltaMeta, &result, opts.DeferSpliceCheck); err != nil {
			return nil, result, err
		}
	} else if err := i.store.ReplaceEdges(ctx, edges); err != nil {
		return nil, result, err
	}
	tick("edge-store-write")
	learned["resolver-version"] = graph.ResolverVersion
	if err := i.endWrites(ctx, learned); err != nil {
		return nil, result, err
	}
	codeGraph.SetGeneration(i.generation)
	i.guardSpliceCheck(root)

	result.SymbolCount = len(symbols)
	result.EdgeCount = len(edges)
	return codeGraph, result, nil
}

// declaredElsewhere returns the stored compiler-declared symbols that this
// run's passes did not get to: their analyzer did not run, or left their
// directory out.
func declaredElsewhere(stored, symbols []core.SymbolRecord, res native.Result) []core.SymbolRecord {
	if len(stored) == 0 {
		return nil
	}
	have := map[string]bool{}
	for i := range symbols {
		have[symbols[i].ID] = true
	}
	for i := range res.Symbols {
		have[res.Symbols[i].ID] = true
	}
	return slices.DeleteFunc(stored, func(s core.SymbolRecord) bool {
		dirs, partial := res.Partial[s.Language]
		missed := slices.Contains(res.SkippedLanguages, s.Language) || partial && !slices.Contains(dirs, fileDir(s.FilePath))
		return !missed || have[s.ID]
	})
}

// wholeCalls are the languages whose analyzers resolve calls, the native
// edges an incremental build keeps from the previous state
// (graph.BuildEdgesDeltaMetaWith); all others come from the analyzer's result
// alone.
var wholeCalls = map[string]bool{"go": true, "java": true, "javascript": true, "typescript": true, "tsx": true}

// nativeCallersOf lists the files with a stored compiler edge into files.
func (i *Indexer) nativeCallersOf(ctx context.Context, files []string) ([]string, error) {
	seen := map[string]bool{}
	for _, f := range files {
		in, err := i.store.NativeEdgesInto(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, e := range in {
			seen[nodeFile(e.From)] = true
		}
	}
	return sortedKeys(seen), nil
}

// ErrIndexBusy: another process is indexing.
var ErrIndexBusy = errors.New("another process is indexing")

// guardSpliceCheck makes the deferred store check take the index lock and
// look at the generation first: the check compares the store with this run's
// edges and puts them back where they differ, which must not happen to what
// another process has indexed since.
func (i *Indexer) guardSpliceCheck(root string) {
	check, mine := i.spliceCheck, i.generation
	if check == nil {
		return
	}
	i.spliceCheck = nil
	i.pendingSpliceCheck = func(ctx, waiting context.Context) (string, error) {
		release, err := acquireIndexLock(waiting, root)
		if err != nil {
			if waiting.Err() != nil {
				return "", ErrIndexBusy
			}
			return "", err
		}
		defer func() { _ = release() }()
		if err := i.loadGeneration(ctx); err != nil {
			return "", err
		}
		if i.generation != mine {
			return "", nil // no longer this run's store
		}
		note, err := check(ctx)
		if err == nil && note != "" {
			err = i.endWrites(ctx, map[string]string{})
		}
		if err != nil && ctx.Err() != nil {
			err = ErrIndexBusy
		}
		return note, err
	}
}

// floorLowered reports whether this run sets a lower edge floor than the
// stored one.
func (i *Indexer) floorLowered(ctx context.Context, opts Options) (bool, error) {
	if !opts.MinConfidenceSet {
		return false, nil
	}
	before, err := i.minConfidence(ctx, Options{})
	return opts.MinConfidence < before, err
}

// minConfidence resolves the edge floor for this run: the option when set
// (and persists it), else the stored setting from an earlier run.
func (i *Indexer) minConfidence(ctx context.Context, opts Options) (float64, error) {
	if opts.MinConfidenceSet {
		if opts.MinConfidence < 0 || opts.MinConfidence > 1 {
			return 0, fmt.Errorf("min confidence %.2f out of range [0,1]", opts.MinConfidence)
		}
		return opts.MinConfidence, i.store.SetMeta(ctx, MetaMinConfidence, strconv.FormatFloat(opts.MinConfidence, 'f', -1, 64))
	}
	raw, ok, err := i.store.GetMeta(ctx, MetaMinConfidence)
	if err != nil || !ok || raw == "" {
		return 0, err
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, nil // an unreadable setting keeps everything rather than failing the index
	}
	return v, nil
}

// carriedNativeEdges returns the stored native-analyzer edges whose source
// endpoint belongs to one of the skipped languages and whose endpoints still
// resolve against the current symbol set. Skipping an analyzer must not
// erase the facts it produced last run.
func carriedNativeEdges(stored []core.Edge, symbols []core.SymbolRecord, files map[string]bool, indexedBefore map[string]store.FileMeta, skippedLanguages []string) []core.Edge {
	skipped := make(map[string]bool, len(skippedLanguages))
	for _, l := range skippedLanguages {
		skipped[l] = true
	}
	symLang := make(map[string]string, len(symbols))
	fileLang := map[string]string{}
	for idx := range symbols {
		s := &symbols[idx]
		symLang[s.ID] = s.Language
		if _, ok := fileLang[s.FilePath]; !ok {
			fileLang[s.FilePath] = s.Language
		}
	}
	nodeLang := func(node string) (string, bool) {
		if l, ok := symLang[node]; ok {
			return l, true
		}
		if base, _, synthetic := strings.Cut(node, "#"); synthetic {
			if l, ok := symLang[base]; ok {
				return l, true
			}
		}
		if rest, ok := strings.CutPrefix(node, "file:"); ok {
			if l, ok2 := fileLang[rest]; ok2 {
				return l, true
			}
			// A file with no symbols (an __init__.py that only imports)
			// still exists: its file-level edges carry forward too.
			if files[rest] {
				return parser.DetectLanguage(rest), true
			}
		}
		return "", false
	}
	var out []core.Edge
	for _, e := range stored {
		if e.Source != core.EvidenceSourceNative {
			continue
		}
		fromLang, ok := nodeLang(e.From)
		if !ok || !skipped[fromLang] {
			continue
		}
		if _, ok := nodeLang(e.To); !ok && !externalNode(e.To, files, indexedBefore) {
			continue // endpoint no longer exists; drop the stale edge
		}
		out = append(out, e)
	}
	return out
}

// carriedPartialEdges returns stored native edges of partially-analyzed
// languages whose SOURCE file is outside the analyzed package dirs (fresh
// facts exist for files inside them). Endpoints must still resolve — edge
// IDs embed blob SHAs, so edges into changed files drop out naturally.
func carriedPartialEdges(stored []core.Edge, symbols []core.SymbolRecord, files map[string]bool, indexedBefore map[string]store.FileMeta, partial map[string][]string) []core.Edge {
	analyzed := map[string]map[string]bool{} // lang -> dir set
	for lang, dirs := range partial {
		set := map[string]bool{}
		for _, d := range dirs {
			set[d] = true
		}
		analyzed[lang] = set
	}
	symInfo := make(map[string]*core.SymbolRecord, len(symbols))
	fileLang := map[string]string{}
	for idx := range symbols {
		s := &symbols[idx]
		symInfo[s.ID] = s
		if _, ok := fileLang[s.FilePath]; !ok {
			fileLang[s.FilePath] = s.Language
		}
	}
	nodeInfo := func(node string) (lang, file string, ok bool) {
		if s, found := symInfo[node]; found {
			return s.Language, s.FilePath, true
		}
		if base, _, synthetic := strings.Cut(node, "#"); synthetic {
			if s, found := symInfo[base]; found {
				return s.Language, s.FilePath, true
			}
		}
		if rest, found := strings.CutPrefix(node, "file:"); found {
			if l, ok2 := fileLang[rest]; ok2 {
				return l, rest, true
			}
			if files[rest] { // symbol-less file (see carriedNativeEdges)
				return parser.DetectLanguage(rest), rest, true
			}
		}
		return "", "", false
	}
	dirOf := func(f string) string {
		if i := strings.LastIndexByte(f, '/'); i >= 0 {
			return f[:i]
		}
		return "."
	}
	var out []core.Edge
	for _, e := range stored {
		if e.Source != core.EvidenceSourceNative {
			continue
		}
		lang, file, ok := nodeInfo(e.From)
		if !ok {
			continue
		}
		dirs, isPartial := analyzed[lang]
		if !isPartial {
			continue // fully analyzed language
		}
		if e.Reason == core.ReasonUsedAs {
			// The fact of the packages with the use, not of the type's own.
			var left []string
			for _, d := range strings.Split(e.Lines, ",") {
				if !dirs[d] {
					left = append(left, d)
				}
			}
			if len(left) == 0 {
				continue
			}
			e.Lines = strings.Join(left, ",")
		} else if dirs[dirOf(file)] {
			continue // a freshly analyzed dir
		}
		if _, _, ok := nodeInfo(e.To); !ok && !externalNode(e.To, files, indexedBefore) {
			continue // endpoint no longer exists; drop the stale edge
		}
		out = append(out, e)
	}
	return out
}

// externalNode reports whether a native edge endpoint lives in a file this
// index never contained — a dependency the compiler resolved into, such as
// file:node_modules/redis/dist/index.d.ts. Such endpoints are kept on carry,
// as a full build keeps them; only endpoints in files that were indexed and
// are gone now are stale. Without this every carried import into a
// dependency was dropped (typeorm: 17 per edit).
func externalNode(node string, files map[string]bool, indexedBefore map[string]store.FileMeta) bool {
	if indexedBefore == nil {
		return false
	}
	path, ok := strings.CutPrefix(node, "file:")
	if !ok {
		i := strings.Index(node, "::")
		if i < 0 {
			return false
		}
		path = node[:i]
	}
	if files[path] {
		return false // indexed now: existence is decided by its symbols
	}
	_, wasIndexed := indexedBefore[path]
	return !wasIndexed
}

// lostCompilerCoverage returns the callers whose stored compiler call
// edges (and resolved-call records) name a callee the fresh compiler result
// no longer resolves for them. Names, not IDs: an edit renames the IDs in
// the edited file while the resolution is unchanged.
func lostCompilerCoverage(prev, fresh []core.Edge) map[string]bool {
	names := func(edges []core.Edge) map[string]map[string]bool {
		out := map[string]map[string]bool{}
		add := func(from, name string) {
			if out[from] == nil {
				out[from] = map[string]bool{}
			}
			out[from][name] = true
		}
		for _, e := range edges {
			if e.Source != core.EvidenceSourceNative {
				continue
			}
			switch e.Type {
			case core.EdgeCalls:
				add(e.From, graph.CalleeName(e.To))
			case core.EdgeResolvedCalls:
				for _, part := range strings.Split(e.Lines, ",") {
					if name, _, ok := strings.Cut(part, "@"); ok {
						add(e.From, name)
					}
				}
			}
		}
		return out
	}
	before, after := names(prev), names(fresh)
	lost := map[string]bool{}
	for from, set := range before {
		for name := range set {
			if !after[from][name] {
				lost[from] = true
				break
			}
		}
	}
	return lost
}

// symbolRemap maps pre-edit symbol IDs of changed files to the current IDs of
// the same declarations: same file, kind and qualified name, disambiguated by
// signature when overloads share a name. A declaration that was removed,
// renamed, or cannot be matched unambiguously is left out, so edges to it
// drop as before.
func symbolRemap(old, current []core.SymbolRecord) map[string]string {
	if len(old) == 0 {
		return nil
	}
	type key struct{ file, kind, qn string }
	files := map[string]bool{}
	for _, o := range old {
		files[o.FilePath] = true
	}
	now := map[key][]core.SymbolRecord{}
	for _, c := range current {
		if files[c.FilePath] {
			k := key{c.FilePath, string(c.Kind), c.QualifiedName}
			now[k] = append(now[k], c)
		}
	}
	before := map[key][]core.SymbolRecord{}
	for _, o := range old {
		k := key{o.FilePath, string(o.Kind), o.QualifiedName}
		before[k] = append(before[k], o)
	}
	remap := map[string]string{}
	for k, olds := range before {
		cands := now[k]
		if len(cands) == 0 {
			continue
		}
		if len(olds) == 1 && len(cands) == 1 {
			if olds[0].ID != cands[0].ID {
				remap[olds[0].ID] = cands[0].ID
			}
			continue
		}
		bySig := map[string][]string{}
		for _, c := range cands {
			bySig[c.Signature] = append(bySig[c.Signature], c.ID)
		}
		oldSig := map[string]int{}
		for _, o := range olds {
			oldSig[o.Signature]++
		}
		for _, o := range olds {
			if ids := bySig[o.Signature]; len(ids) == 1 && oldSig[o.Signature] == 1 && ids[0] != o.ID {
				remap[o.ID] = ids[0]
			}
		}
	}
	return remap
}

// remapEdgeEndpoints rewrites edge endpoints through remap in place.
func remapEdgeEndpoints(edges []core.Edge, remap map[string]string) {
	if len(remap) == 0 {
		return
	}
	fix := func(node string) string {
		if n, ok := remap[node]; ok {
			return n
		}
		return node
	}
	for i := range edges {
		edges[i].From = fix(edges[i].From)
		edges[i].To = fix(edges[i].To)
	}
}

// firstIndexWording rewords "carried forward" for an index with no
// previous run: there were no stored edges to carry, and the note read as
// if there were (BUG-21). The analyzer text itself is left alone because
// carryForwardVerdict parses it.
func firstIndexWording(first bool, diags []string) []string {
	if !first {
		return diags
	}
	out := make([]string, len(diags))
	for k, d := range diags {
		d = strings.Replace(d, " (previous native edges carried forward)", " (no native edges yet)", 1)
		d = strings.Replace(d, " — previous native edges carried forward", " — no native edges yet", 1)
		out[k] = d
	}
	return out
}

// carryForwardVerdict builds the per-analyzer verdict this run persists.
// The persisted verdict describes the native edges in the database. An
// analyzer that ran and produced edges reports its current lines. An
// analyzer whose stored edges were carried forward (skipped because nothing
// of its changed, unavailable, failed, timed out) reports the lines of its
// last pass that produced edges — the pass those carried edges come from —
// once, followed by this run's lines saying why nothing replaced them.
// Without the carry, editing a README after a full Java index rewrote the
// verdict to "java: skipped: no changed files", and prism then marked every
// change-impact answer on the untouched Java graph as unconfirmed (all
// compiled-language cells in the 2026-10-11 bench).
//
// The last-good lines live in their own meta key, so a carry never re-reads
// its own output: re-carrying the previous merged verdict appended the
// whole history again each run, and one two-line diagnostic grew to 4, 6,
// 8, 10 lines (stack audit 2026-10-20 #10).
//
// lastGoodState is the new content of that key; the caller stores both.
func carryForwardVerdict(ctx context.Context, st *store.Store, current []string) (merged []string, lastGoodState string) {
	lastGood := loadLastGood(ctx, st)
	type group struct {
		name  string
		lines []string
	}
	var groups []*group
	byName := map[string]*group{}
	for _, line := range current {
		name, _, found := strings.Cut(line, ": ")
		if !found {
			name = "" // "native analyzers disabled": not one analyzer's line
		}
		g := byName[name]
		if g == nil || name == "" {
			g = &group{name: name}
			groups = append(groups, g)
			if name != "" {
				byName[name] = g
			}
		}
		g.lines = append(g.lines, line)
	}
	for _, g := range groups {
		if g.name == "" {
			merged = append(merged, g.lines...)
			continue
		}
		carried, disabled := false, false
		for _, line := range g.lines {
			_, rest, _ := strings.Cut(line, ": ")
			carried = carried || carriedVerdictLine(rest)
			disabled = disabled || rest == "skipped: disabled by config"
		}
		switch {
		case carried:
			inCurrent := map[string]bool{}
			for _, line := range g.lines {
				inCurrent[line] = true
			}
			for _, line := range lastGood[g.name] {
				if !inCurrent[line] {
					merged = append(merged, line)
				}
			}
		case disabled:
			delete(lastGood, g.name) // its edges are not carried
		default:
			lastGood[g.name] = append([]string(nil), g.lines...)
		}
		merged = append(merged, g.lines...)
	}
	// An analyzer with no lines at all had no files of its languages: it
	// has no edges left to carry.
	for name := range lastGood {
		if byName[name] == nil {
			delete(lastGood, name)
		}
	}
	if raw, err := json.Marshal(lastGood); err == nil {
		lastGoodState = string(raw)
	}
	return merged, lastGoodState
}

// carriedVerdictLine reports whether an analyzer diagnostic (without its
// "name: " prefix) says the analyzer's stored edges were carried forward
// instead of replaced this run.
func carriedVerdictLine(rest string) bool {
	return strings.Contains(rest, "carried forward") &&
		(strings.HasPrefix(rest, "skipped:") || strings.Contains(rest, "previous native edges carried forward"))
}

// loadLastGood returns the stored last-good lines per analyzer. An index
// written before the key existed derives them from its stored verdict: each
// analyzer's lines minus skip/carry lines and pass timings (which may
// belong to a failed attempt), deduplicated — the earlier carry format
// repeated them.
func loadLastGood(ctx context.Context, st *store.Store) map[string][]string {
	out := map[string][]string{}
	if raw, ok, err := st.GetMeta(ctx, core.MetaNativeLastGood); err == nil && ok && raw != "" {
		if json.Unmarshal([]byte(raw), &out) == nil {
			if out == nil {
				out = map[string][]string{}
			}
			return out
		}
		out = map[string][]string{}
	}
	raw, ok, err := st.GetMeta(ctx, core.MetaIndexNative)
	if err != nil || !ok || raw == "" {
		return out
	}
	var previous []string
	if json.Unmarshal([]byte(raw), &previous) != nil {
		return out
	}
	seen := map[string]bool{}
	for _, line := range previous {
		name, rest, found := strings.Cut(line, ": ")
		if !found || seen[line] || strings.HasPrefix(rest, "skipped:") || carriedVerdictLine(rest) ||
			(strings.Contains(rest, " pass over ") && strings.Contains(rest, " took ")) {
			continue
		}
		seen[line] = true
		out[name] = append(out[name], line)
	}
	return out
}

// compilerInputState is the stored fingerprint of one compiler input.
type compilerInputState struct {
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	SHA   string `json:"sha"`
}

// metaNativeInputs: JSON object relPath -> compilerInputState.
const metaNativeInputs = "native-inputs"

// metaJavaCopies is native.JavaCopies.Fingerprint of the last run.
const metaJavaCopies = "java-copies"

// metaJavaPackages holds the packages of the Java files that are not in the
// directory their package names.
const metaJavaPackages = "java-odd-packages"

// javaPackagesMoved finds a Java file, indexed before, whose package is
// another one now. No symbol tells: names are stored without the package, and
// the code that used the class kept its compiler links to it. state is what
// to store, "" when that is stored already.
func (i *Indexer) javaPackagesMoved(ctx context.Context, root string, changed []string, before map[string]store.FileMeta, current map[string]bool) (state, moved string, err error) {
	raw, known, err := i.store.GetMeta(ctx, metaJavaPackages)
	if err != nil {
		return "", "", err
	}
	odd := map[string]string{}
	if known && json.Unmarshal([]byte(raw), &odd) != nil {
		odd, known = map[string]string{}, false
	}
	for f := range odd {
		if !current[f] {
			delete(odd, f)
		}
	}
	for _, f := range changed {
		if !strings.HasSuffix(f, ".java") {
			continue
		}
		was, wasOdd := odd[f]
		pkg, isOdd := native.JavaOddPackage(root, f)
		if _, had := before[f]; had && known && moved == "" && (isOdd != wasOdd || pkg != was && isOdd) {
			moved = f
		}
		delete(odd, f)
		if isOdd {
			odd[f] = pkg
		}
	}
	now, err := json.Marshal(odd)
	if err != nil {
		return "", "", err
	}
	if known && string(now) == raw {
		return "", moved, nil
	}
	return string(now), moved, nil
}

// syncCompilerInputs compares the walked compiler inputs with the stored
// fingerprints and returns, per analyzer, the inputs that were added,
// removed or changed in content (sorted). A file whose size and mtime match
// keeps its stored hash; a touched but identical file is not a change. The
// first run that records fingerprints reports nothing: there is no earlier
// state to differ from, and a cold index runs every analyzer anyway. Inputs
// under a subtree the walk could not read keep their stored state. state is
// what the caller stores as metaNativeInputs, "" when nothing differs.
func (i *Indexer) syncCompilerInputs(ctx context.Context, root string, inputs map[string]os.FileInfo, walkFailed []string) (invalid map[string][]string, state string, err error) {
	raw, haveStored, err := i.store.GetMeta(ctx, metaNativeInputs)
	if err != nil {
		return nil, "", err
	}
	stored := map[string]compilerInputState{}
	if haveStored && raw != "" && json.Unmarshal([]byte(raw), &stored) != nil {
		stored = map[string]compilerInputState{}
		haveStored = false
	}
	current := make(map[string]compilerInputState, len(inputs))
	changed := map[string]bool{}
	for rel, info := range inputs {
		state := compilerInputState{Size: info.Size(), Mtime: info.ModTime().UnixNano()}
		prev, ok := stored[rel]
		if ok && prev.Size == state.Size && prev.Mtime == state.Mtime {
			state.SHA = prev.SHA
		} else {
			state.SHA = compilerInputHash(filepath.Join(root, filepath.FromSlash(rel)), state)
		}
		current[rel] = state
		if !ok || prev.SHA != state.SHA {
			changed[rel] = true
		}
	}
	// Inputs outside the tree (a go.work above the repository and the
	// workspace members it is built against), tracked by pseudo-name.
	external := native.ExternalCompilerInputs(root, i.nativeConfig.LinkedRoots)
	for rel := range inputs {
		if strings.HasSuffix(rel, ".csproj") {
			// Restoring NuGet packages changes what the C# pass records.
			external[native.NuGetRestoredInput] = native.NuGetRestoredFingerprint(root)
			break
		}
	}
	if native.RustAnalyzerInstalled(root) {
		external[native.RustAnalyzerInput] = "installed"
	}
	for name, fingerprint := range external {
		current[name] = compilerInputState{SHA: fingerprint}
		if prev, ok := stored[name]; !ok || prev.SHA != fingerprint {
			changed[name] = true
		}
	}
	for rel, prev := range stored {
		if _, ok := current[rel]; ok {
			continue
		}
		shielded := false
		for _, failed := range walkFailed {
			if rel == failed || strings.HasPrefix(rel, failed+"/") {
				shielded = true
				break
			}
		}
		if shielded || rel == native.RustAnalyzerInput {
			current[rel] = prev // a tool that is gone changes no result
			continue
		}
		changed[rel] = true
	}
	same := len(current) == len(stored)
	if same {
		for rel, state := range current {
			if stored[rel] != state {
				same = false
				break
			}
		}
	}
	if !same || !haveStored {
		encoded, err := json.Marshal(current)
		if err != nil {
			return nil, "", err
		}
		state = string(encoded)
	}
	if !haveStored || len(changed) == 0 {
		return nil, state, nil
	}
	out := map[string][]string{}
	for rel := range changed {
		for _, name := range native.CompilerInputAnalyzers(rel) {
			out[name] = append(out[name], rel)
		}
	}
	for name := range out {
		sort.Strings(out[name])
	}
	return out, state, nil
}

// compilerInputHash hashes a compiler input's content. Inputs are small;
// one past the indexer's size cap (or unreadable) is fingerprinted by its
// stat alone.
func compilerInputHash(path string, state compilerInputState) string {
	if state.Size <= parser.MaxFileSizeBytes {
		if data, err := regular.ReadFile(path, parser.MaxFileSizeBytes); err == nil {
			sum := sha1.Sum(data)
			return hex.EncodeToString(sum[:])
		}
	}
	return fmt.Sprintf("stat:%d:%d", state.Size, state.Mtime)
}

// invalidateNativeComplete removes analyzers from the completed-pass list,
// so the next native run gives them a full pass (RunToCompletion).
func (i *Indexer) invalidateNativeComplete(ctx context.Context, names []string) error {
	raw, ok, err := i.store.GetMeta(ctx, core.MetaNativeComplete)
	if err != nil || !ok || raw == "" {
		return err
	}
	var completed []string
	if json.Unmarshal([]byte(raw), &completed) != nil {
		return nil
	}
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	kept := completed[:0]
	for _, n := range completed {
		if !drop[n] {
			kept = append(kept, n)
		}
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return i.store.SetMeta(ctx, core.MetaNativeComplete, string(encoded))
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// staleCompleted is the completed analyzers that could not run this run
// (their compiler missing) although a file of one of their languages
// changed content: the stored facts do not cover that file. An analyzer
// that ran and produced nothing keeps its verdict.
func staleCompleted(completed map[string]bool, unavailable []string, changed map[string]bool) []string {
	var out []string
	for _, a := range native.PriorityAnalyzers() {
		if !completed[a.Name()] || !slices.Contains(unavailable, a.Name()) {
			continue
		}
		for _, l := range a.Languages() {
			if changed[l] {
				out = append(out, a.Name())
				break
			}
		}
	}
	return out
}

// extractGuarded reads one file's symbols. A panic on what is in it is an
// error for that file, not the end of the process.
func (i *Indexer) extractGuarded(path, root string) (symbols []core.SymbolRecord, err error) {
	defer func() {
		if p := recover(); p != nil {
			symbols, err = nil, fmt.Errorf("internal error: %v", p)
		}
	}()
	return i.parser.ExtractFile(path, root)
}
