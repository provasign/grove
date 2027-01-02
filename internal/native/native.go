package native

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"errors"
	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/parser"
)

const defaultTimeout = 5 * time.Second

// compilerBudget is the incremental time budget of a compiler-backed pass:
// a process start plus attribution scales with the files analyzed.
func compilerBudget(files int) time.Duration {
	d := 30*time.Second + time.Duration(files)*25*time.Millisecond
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

// maxScaledTimeout caps the size-scaled analyzer budget.
const maxScaledTimeout = 60 * time.Second

type Config struct {
	Enabled           bool
	Languages         map[string]bool
	DisabledLanguages map[string]bool
	Timeout           time.Duration
	// TimeoutPinned marks an explicit user-set timeout (GROVE_NATIVE_TIMEOUT*)
	// — size-scaling is skipped so the pin is honored exactly.
	TimeoutPinned bool
	// RunToCompletion names analyzers that have never completed a full pass
	// on this index. They analyze every file and get completionCap, not an
	// incremental budget: the compiler pass is a one-time cost, like a
	// developer's first build, and a pass killed at a budget left TypeScript
	// with no compiler facts at all on every re-index.
	RunToCompletion map[string]bool
	// FileSetChanged: this run added or removed files. Analyzers whose
	// per-file results depend on which files exist (Python module
	// resolution) run in full instead of scoping to the changed files.
	FileSetChanged bool
	// LinkedRoots: other repositories linked to this one (absolute paths).
	// A compiler pass may read a dependency's declarations from their
	// sources when the build does not otherwise provide them (Java).
	LinkedRoots []string
	// OnPass, when set, is called before each analyzer's pass starts, with
	// its name, the number of files it reads and whether the pass is a
	// full one. Analyzers run one after another.
	OnPass func(name string, files int, full bool)
	// CompilerFacts reports whether the index holds links a compiler made
	// for the language. Without any, what a source pass finds beside a
	// compiler that did not run replaces what it found last time. Nil: they
	// are taken to be there, and kept.
	CompilerFacts func(language string) bool
	// Resident: the caller is a long-lived engine (MCP, watch) that will
	// index again, so analyzers may keep a worker process and its caches
	// between runs. One-shot CLI runs leave it false.
	Resident bool
	// PrevChanged: the changed files' symbols before this run (ID, file,
	// kind, qualified name, signature). Analyzers that scope to the edited
	// package compare them with the current symbols: when declarations
	// changed, other packages' bindings may change too.
	PrevChanged []core.SymbolRecord
	// CallerFiles: files whose stored compiler edges point into the changed
	// files. When declarations changed, their calls may bind differently
	// (or the stored edges may not follow the edited declarations), so a
	// scoped analyzer re-attributes them too.
	CallerFiles []string
	// Owed holds, per analyzer, earlier changes its last incremental pass
	// did not get through (it failed, or ran out of time). Its next pass
	// covers them with this run's.
	Owed map[string]Owed
}

// Owed is what an analyzer still has to analyze from earlier runs.
type Owed struct {
	ChangedFiles   []string
	CallerFiles    []string            // see Config.CallerFiles
	PrevChanged    []core.SymbolRecord // see Config.PrevChanged
	FileSetChanged bool
	// Due: run it now, also when this run changed no file of its languages.
	Due bool
	// Timeouts counts the passes that ran out of time on them. Each one
	// doubles the next one's budget: the time it ran out of would run out
	// again. Somebody waits for a run that follows an edit, so that budget
	// stops at editCap unless the run is a scheduled retry.
	Timeouts  int
	Scheduled bool
}

// budget is what an incremental pass whose own budget is own gets.
func (o Owed) budget(own time.Duration) time.Duration {
	limit := max(own, editCap)
	if o.Scheduled {
		limit = completionCap
	}
	for n := 0; n < o.Timeouts && own < limit; n++ {
		own = min(2*own, limit)
	}
	return own
}

// editCap bounds what earlier timeouts add to the budget of an incremental
// pass after an edit.
const editCap = 5 * time.Minute

// completionCap bounds a run-to-completion pass (a safety net for a hung
// toolchain, not a performance knob).
const completionCap = 30 * time.Minute

func DefaultConfig() Config {
	return Config{Enabled: true, Timeout: defaultTimeout}
}

func ConfigFromEnv() Config {
	cfg := DefaultConfig()
	if value := strings.TrimSpace(os.Getenv("GROVE_NATIVE")); value != "" {
		cfg.Enabled = !isFalse(value)
	}
	if value := strings.TrimSpace(os.Getenv("GROVE_NATIVE_LANGUAGES")); value != "" {
		cfg.Languages = languageSet(value)
	}
	if value := strings.TrimSpace(os.Getenv("GROVE_NATIVE_DISABLED_LANGUAGES")); value != "" {
		cfg.DisabledLanguages = languageSet(value)
	}
	if value := strings.TrimSpace(os.Getenv("GROVE_NATIVE_TIMEOUT")); value != "" {
		cfg.TimeoutPinned = true
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			cfg.Timeout = d
		}
	}
	if value := strings.TrimSpace(os.Getenv("GROVE_NATIVE_TIMEOUT_MS")); value != "" {
		cfg.TimeoutPinned = true
		if ms, err := strconv.Atoi(value); err == nil && ms > 0 {
			cfg.Timeout = time.Duration(ms) * time.Millisecond
		}
	}
	return cfg
}

// Analyzer enriches the tree-sitter/astkit symbol graph with project-native
// facts from compiler, package-manager, or language-server tooling.
type Analyzer interface {
	Name() string
	Languages() []string
	Available(context.Context, string) Availability
	Analyze(context.Context, Request) Result
}

// budgeted analyzers size their own time budget from the number of files
// they must analyze (unless the operator pinned GROVE_NATIVE_TIMEOUT).
type budgeted interface {
	Budget(files int) time.Duration
}

type Availability struct {
	Available bool
	Reason    string
}

type Request struct {
	Root    string
	Symbols []core.SymbolRecord
	Files   []string
	// ChangedFiles, when non-empty, allows the analyzer to scope expensive
	// per-package work to the packages containing these files (plus their
	// reverse importers). An analyzer that scopes MUST report the analyzed
	// package dirs in Result.Partial so the indexer carries the stored
	// native edges of every other package forward.
	ChangedFiles []string
	// FileSetChanged: see Config.FileSetChanged.
	FileSetChanged bool
	// LinkedRoots: see Config.LinkedRoots.
	LinkedRoots []string
	// Resident: see Config.Resident.
	Resident bool
	// PrevChanged: see Config.PrevChanged.
	PrevChanged []core.SymbolRecord
	// CallerFiles: see Config.CallerFiles.
	CallerFiles []string
	// CompilerFacts: see Config.CompilerFacts.
	CompilerFacts func(language string) bool
}

type Result struct {
	Edges       []core.Edge
	Diagnostics []string
	// Failed says why the pass produced nothing to go by: its tool did not
	// start, crashed, ran out of time or wrote something unreadable. The
	// stored edges stay and the pass is due again.
	Failed string
	// Unfinished says what the pass left out although its edges are good:
	// packages it had no time for, or a compiler that failed beside a source
	// pass that did not. Partial must then name the dirs it did cover.
	Unfinished string
	// NoTool: what Failed or Unfinished tells of is a missing tool, so a
	// cheap check decides whether another pass can do better
	// (Incomplete.Unavailable).
	NoTool bool
	// Symbols are declarations the compiler attributed that the parser did
	// not index (Java: anonymous classes in field initializers, 2026-10-12).
	// The indexer stores them beside the parsed symbols so edges can land
	// on them and completeness claims cover the compiler's universe, not
	// the parser's.
	Symbols []core.SymbolRecord
	// SkippedLanguages lists languages whose analyzers were skipped because
	// no files of theirs changed; the indexer carries their stored native
	// edges forward instead of dropping them.
	SkippedLanguages []string
	// Partial maps a language to the package dirs its analyzer actually
	// re-analyzed this run. The indexer carries stored native edges of that
	// language whose source file lives OUTSIDE those dirs.
	Partial map[string][]string
	// Completed names analyzers that finished a full pass this run.
	Completed []string
	// CaughtUp names analyzers whose incremental pass covered every change
	// asked of it, earlier ones (Config.Owed) included.
	CaughtUp []string
	// Incomplete names analyzers that had files to analyze this run and did
	// not get through them: unavailable, failed or timed out. The indexer
	// schedules their retry.
	Incomplete map[string]Incomplete
	// MissingTypes says, by analyzer, why a pass that ran lacks some types:
	// every reason it met, in order.
	MissingTypes map[string][]string
	// NoFiles names analyzers the repository has no file for.
	NoFiles []string
	// Disabled names analyzers the configuration turns off. Their edges are
	// not in this result, and are not carried.
	Disabled []string
	// Whole lists the languages whose edges in this result are the complete
	// set, not a part beside carried ones.
	Whole []string
	// Unavailable names the analyzers that could not run this run (their
	// compiler or runtime missing), whatever their pass was due.
	Unavailable []string
}

// Incomplete describes why an analyzer's full pass did not complete.
type Incomplete struct {
	// Unavailable: the analyzer never started (toolchain or project
	// configuration missing), so a cheap availability check decides
	// whether a retry can succeed.
	Unavailable bool
	// Full: the pass was a full one, so a full one is due again; otherwise
	// the changes it was asked about are.
	Full bool
	// TimedOut: it ran out of time.
	TimedOut bool
	Reason   string
}

// PartialResult is the reason of a full pass that covered only part of the
// repository by its own account; its diagnostics say which part.
const PartialResult = "partial result"

// failed is the result of a pass that did not run to its end.
func failed(why string) Result {
	return Result{Failed: why, Diagnostics: []string{why}}
}

func (r *Result) incomplete(name string, why Incomplete) {
	if r.Incomplete == nil {
		r.Incomplete = map[string]Incomplete{}
	}
	r.Incomplete[name] = why
}

// AnalyzerAvailable runs the named analyzer's availability check for root.
// ok is false when no such analyzer exists or cfg disables it (natively
// disabled analyzers are never retried).
func AnalyzerAvailable(ctx context.Context, root, name string, cfg Config) (avail Availability, ok bool) {
	if !cfg.Enabled {
		return Availability{}, false
	}
	for _, a := range PriorityAnalyzers() {
		if a.Name() == name {
			if !analyzerEnabled(a, cfg) {
				return Availability{}, false
			}
			avail := a.Available(ctx, root)
			if avail.Available && name == "java" && findJDK() == nil {
				// Without a JDK the pass runs but attributes nothing.
				return Availability{Reason: noJDKReason}, true
			}
			return avail, true
		}
	}
	return Availability{}, false
}

func PriorityAnalyzers() []Analyzer {
	return []Analyzer{
		goAnalyzer{},
		jsTSAnalyzer{},
		pythonAnalyzer{},
		javaAnalyzer{},
		kotlinAnalyzer{},
		rustAnalyzer{},
		cFamilyAnalyzer{},
		csharpAnalyzer{},
		phpAnalyzer{},
	}
}

func Analyze(ctx context.Context, root string, symbols []core.SymbolRecord) Result {
	return AnalyzeWithConfig(ctx, root, symbols, ConfigFromEnv())
}

func AnalyzeWithConfig(ctx context.Context, root string, symbols []core.SymbolRecord, cfg Config) Result {
	return AnalyzeChanged(ctx, root, symbols, cfg, nil)
}

// AnalyzeChanged is AnalyzeWithConfig scoped to the languages that actually
// changed. changedLanguages == nil means "analyze everything" (cold index,
// --force). An analyzer whose languages saw no changed files is skipped and
// reported as such — its previous edges are carried forward by the indexer.
// On a polyglot monorepo this is the difference between a one-file Go edit
// re-running the whole TypeScript program check and not.
func AnalyzeChanged(ctx context.Context, root string, symbols []core.SymbolRecord, cfg Config, changedLanguages map[string]bool) Result {
	return AnalyzeChangedFiles(ctx, root, symbols, cfg, changedLanguages, nil, nil)
}

// AnalyzeChangedFiles additionally passes the changed file list so analyzers
// can scope per-package work (see Request.ChangedFiles). allFiles is the full
// supported-file inventory, including files such as TS re-export barrels that
// legitimately contain no symbols.
func AnalyzeChangedFiles(ctx context.Context, root string, symbols []core.SymbolRecord, cfg Config, changedLanguages map[string]bool, changedFiles, allFiles []string) Result {
	if !cfg.Enabled {
		off := Result{Diagnostics: []string{"native analyzers disabled"}}
		for _, a := range PriorityAnalyzers() {
			off.Disabled = append(off.Disabled, a.Name())
		}
		return off
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	files := filesByLanguage(symbols, allFiles)
	ctx = withClasspathMemo(ctx)
	var combined Result
	for _, analyzer := range PriorityAnalyzers() {
		if !analyzerEnabled(analyzer, cfg) {
			combined.Diagnostics = append(combined.Diagnostics, analyzer.Name()+": skipped: disabled by config")
			combined.Disabled = append(combined.Disabled, analyzer.Name())
			continue
		}
		owed, owes := cfg.Owed[analyzer.Name()]
		full := changedLanguages == nil || cfg.RunToCompletion[analyzer.Name()]
		if !full && !touchesLanguages(analyzer, changedLanguages) && !owed.Due {
			combined.Diagnostics = append(combined.Diagnostics, analyzer.Name()+": skipped: no changed files in its languages (previous edges carried forward)")
			combined.SkippedLanguages = append(combined.SkippedLanguages, analyzer.Languages()...)
			continue
		}
		reqFiles := filterFiles(files, analyzer.Languages())
		if len(reqFiles) == 0 {
			combined.NoFiles = append(combined.NoFiles, analyzer.Name())
			continue
		}
		avail := analyzer.Available(ctx, root)
		if !avail.Available {
			// Availability flaps with PATH/toolchain env; carrying the
			// stored edges keeps the graph stable across such flaps.
			combined.Diagnostics = append(combined.Diagnostics,
				analyzer.Name()+": skipped: "+avail.Reason+" (previous native edges carried forward)")
			combined.SkippedLanguages = append(combined.SkippedLanguages, analyzer.Languages()...)
			combined.Unavailable = append(combined.Unavailable, analyzer.Name())
			combined.incomplete(analyzer.Name(), Incomplete{Unavailable: true, Full: full, Reason: avail.Reason})
			continue
		}
		// Budget scales with input size unless the user pinned a timeout:
		// the 5s default starves real monorepos (go list alone needs ~3s on
		// 19k files) and a starved analyzer used to land PARTIAL results —
		// half a million edges flapping run to run.
		timeout := cfg.Timeout
		if !cfg.TimeoutPinned && full {
			timeout = completionCap
		} else if !cfg.TimeoutPinned {
			if b, ok := analyzer.(budgeted); ok {
				// Compiler-backed analyzers declare their own budget: the
				// default's 4ms/file was calibrated on `go list` and starved
				// the TypeScript checker on every repo in the wide bed (hono,
				// 434 files: needs ~6s, got 5s, killed every index).
				if own := b.Budget(len(reqFiles)); own > timeout {
					timeout = own
				}
			} else {
				if scaled := time.Duration(len(reqFiles)) * 4 * time.Millisecond; scaled > timeout {
					timeout = scaled
				}
				if timeout > maxScaledTimeout {
					timeout = maxScaledTimeout
				}
			}
		}
		if !full && !cfg.TimeoutPinned {
			timeout = owed.budget(timeout)
		}
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		runCtx, missing := withMissingTypes(runCtx)
		req := Request{Root: root, Symbols: symbols, Files: reqFiles, ChangedFiles: changedFiles, FileSetChanged: cfg.FileSetChanged, LinkedRoots: cfg.LinkedRoots, Resident: cfg.Resident, PrevChanged: cfg.PrevChanged, CallerFiles: cfg.CallerFiles, CompilerFacts: cfg.CompilerFacts}
		if full {
			req.ChangedFiles = nil // a full pass analyzes every package
		} else if owes {
			req.takeOn(owed)
		}
		began := time.Now()
		if cfg.OnPass != nil {
			cfg.OnPass(analyzer.Name(), len(reqFiles), full)
		}
		result := guarded(runCtx, analyzer, req)
		timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		mode := "incremental"
		if full {
			mode = "full"
		}
		combined.Diagnostics = append(combined.Diagnostics, fmt.Sprintf("%s: %s pass over %d file(s) took %s",
			analyzer.Name(), mode, len(reqFiles), time.Since(began).Round(10*time.Millisecond)))
		for _, diag := range result.Diagnostics {
			combined.Diagnostics = append(combined.Diagnostics, analyzer.Name()+": "+diag)
		}
		// An analyzer that failed leaves its stored edges in place: its
		// languages are reported as skipped and the indexer carries them
		// forward. That is safe because edge endpoints embed blob SHAs, so a
		// carried edge whose endpoint is gone drops. A result with edges is
		// good even if the deadline expired at the boundary: never discard
		// computed facts. No edges and no failure is a repository with
		// nothing to resolve, and that is done too: it used to count as a
		// failure, to be tried again for as long as the index lived.
		reason := result.Failed
		if reason == "" && len(result.Edges) == 0 && timedOut {
			reason = "timed out"
		}
		if reason != "" {
			verdict := "no edges produced"
			if timedOut {
				verdict = "timed out after " + timeout.String()
				reason = verdict
			}
			combined.Diagnostics = append(combined.Diagnostics,
				analyzer.Name()+": "+verdict+" — previous native edges carried forward")
			combined.SkippedLanguages = append(combined.SkippedLanguages, analyzer.Languages()...)
			combined.incomplete(analyzer.Name(), Incomplete{Full: full, TimedOut: timedOut, Unavailable: result.NoTool, Reason: reason})
			if result.NoTool {
				combined.Unavailable = append(combined.Unavailable, analyzer.Name())
			}
			continue
		}
		if len(*missing) > 0 {
			if combined.MissingTypes == nil {
				combined.MissingTypes = map[string][]string{}
			}
			combined.MissingTypes[analyzer.Name()] = *missing
		}
		combined.Edges = append(combined.Edges, result.Edges...)
		combined.Symbols = append(combined.Symbols, result.Symbols...)
		switch {
		case result.Unfinished != "":
			combined.incomplete(analyzer.Name(), Incomplete{Full: full, TimedOut: timedOut, Unavailable: result.NoTool, Reason: result.Unfinished})
			if result.NoTool {
				combined.Unavailable = append(combined.Unavailable, analyzer.Name())
			}
		case !full:
			combined.CaughtUp = append(combined.CaughtUp, analyzer.Name())
		case timedOut:
			combined.incomplete(analyzer.Name(), Incomplete{Full: true, TimedOut: true, Reason: "timed out after " + timeout.String()})
		case len(result.Partial) > 0:
			combined.incomplete(analyzer.Name(), Incomplete{Full: true, Reason: PartialResult})
		default:
			combined.Completed = append(combined.Completed, analyzer.Name())
		}
		if len(result.Partial) == 0 {
			combined.Whole = append(combined.Whole, analyzer.Languages()...)
		}
		for lang, dirs := range result.Partial {
			if combined.Partial == nil {
				combined.Partial = map[string][]string{}
			}
			combined.Partial[lang] = append(combined.Partial[lang], dirs...)
		}
	}
	return combined
}

// takeOn adds what an analyzer owes from earlier runs to this one's request.
// A file changed in both keeps the symbols it had before the earlier change:
// that is the state the analyzer's stored edges describe.
func (r *Request) takeOn(o Owed) {
	owed := fileSet(o.ChangedFiles)
	union := func(a, b []string) []string {
		out := append([]string(nil), a...)
		have := fileSet(a)
		for _, f := range b {
			if !have[f] {
				out = append(out, f)
			}
		}
		sort.Strings(out)
		return out
	}
	r.ChangedFiles = union(r.ChangedFiles, o.ChangedFiles)
	r.CallerFiles = union(r.CallerFiles, o.CallerFiles)
	r.FileSetChanged = r.FileSetChanged || o.FileSetChanged
	prev := append([]core.SymbolRecord(nil), o.PrevChanged...)
	for _, s := range r.PrevChanged {
		if !owed[s.FilePath] {
			prev = append(prev, s)
		}
	}
	r.PrevChanged = prev
}

func touchesLanguages(analyzer Analyzer, changed map[string]bool) bool {
	for _, lang := range analyzer.Languages() {
		if changed[lang] {
			return true
		}
	}
	return false
}

func analyzerEnabled(analyzer Analyzer, cfg Config) bool {
	for _, lang := range analyzer.Languages() {
		if cfg.DisabledLanguages[lang] || cfg.DisabledLanguages[analyzer.Name()] {
			return false
		}
	}
	if len(cfg.Languages) == 0 {
		return true
	}
	if cfg.Languages[analyzer.Name()] {
		return true
	}
	for _, lang := range analyzer.Languages() {
		if cfg.Languages[lang] {
			return true
		}
	}
	return false
}

func isFalse(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "no", "off", "disabled":
		return true
	default:
		return false
	}
}

func languageSet(value string) map[string]bool {
	out := map[string]bool{}
	for _, part := range strings.Split(value, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" {
			out[part] = true
		}
	}
	return out
}

func filesByLanguage(symbols []core.SymbolRecord, allFiles []string) map[string][]string {
	seen := map[string]bool{}
	out := map[string][]string{}
	for _, symbol := range symbols {
		if symbol.FilePath == "" || symbol.Language == "" {
			continue
		}
		key := symbol.Language + "\x00" + symbol.FilePath
		if seen[key] {
			continue
		}
		seen[key] = true
		out[symbol.Language] = append(out[symbol.Language], symbol.FilePath)
	}
	for _, file := range allFiles {
		language := parser.DetectLanguage(file)
		if file == "" || language == "" {
			continue
		}
		key := language + "\x00" + file
		if seen[key] {
			continue
		}
		seen[key] = true
		out[language] = append(out[language], file)
	}
	for language := range out {
		sort.Strings(out[language])
	}
	return out
}

func filterFiles(files map[string][]string, languages []string) []string {
	var out []string
	for _, lang := range languages {
		out = append(out, files[lang]...)
	}
	return out
}

func commandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func anyFile(root string, names ...string) bool {
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			return true
		}
	}
	return false
}

func firstExistingExecutable(names ...string) string {
	for _, name := range names {
		if commandExists(name) {
			return name
		}
	}
	return ""
}

func packageDir(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return "."
}

func fileSet(files []string) map[string]bool {
	out := make(map[string]bool, len(files))
	for _, file := range files {
		out[filepath.ToSlash(file)] = true
	}
	return out
}

func relFile(root, abs string) (string, bool) {
	rel, err := filepath.Rel(root, abs)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func nativeImportEdge(from, to string, confidence float64) core.Edge {
	return core.Edge{
		From:       "file:" + filepath.ToSlash(from),
		To:         "file:" + filepath.ToSlash(to),
		Type:       core.EdgeImports,
		Confidence: confidence,
		Source:     core.EvidenceSourceNative,
	}
}

func symbolByFileAndName(symbols []core.SymbolRecord, languages map[string]bool) map[string]core.SymbolRecord {
	out := map[string]core.SymbolRecord{}
	// A (file, name) key can collide — a method and a same-named function
	// nested in its body (socket.io's Socket.run / function run). The
	// winner must not depend on input order (symbols arrive from the store
	// in no fixed order; this flipped 3 edges run-to-run on socket.io): the
	// earliest span wins, ties by ID.
	better := func(a, b core.SymbolRecord) bool {
		if a.Span.Start != b.Span.Start {
			return a.Span.Start < b.Span.Start
		}
		return a.ID < b.ID
	}
	put := func(key string, symbol core.SymbolRecord) {
		if cur, ok := out[key]; !ok || better(symbol, cur) {
			out[key] = symbol
		}
	}
	for _, symbol := range symbols {
		if !languages[symbol.Language] {
			continue
		}
		put(symbol.FilePath+"\x00"+symbol.Name, symbol)
		if symbol.ParentSymbol != "" {
			put(symbol.FilePath+"\x00"+symbol.ParentSymbol+"."+symbol.Name, symbol)
		}
	}
	return out
}

// symbolLocator resolves a native analyzer's (file, name, line) reference to
// the indexed symbol whose span contains the line — the only correct answer
// when a file declares the same name twice (Socket.run and the `function
// run` nested inside it). Falls back to the name map when no span matches
// (line 0 from an older script, or a span the extractor did not record).
type symbolLocator struct {
	byName map[string]core.SymbolRecord
	byFile map[string][]core.SymbolRecord
}

func newSymbolLocator(symbols []core.SymbolRecord, languages map[string]bool) symbolLocator {
	loc := symbolLocator{
		byName: symbolByFileAndName(symbols, languages),
		byFile: map[string][]core.SymbolRecord{},
	}
	for _, symbol := range symbols {
		if languages[symbol.Language] {
			loc.byFile[symbol.FilePath] = append(loc.byFile[symbol.FilePath], symbol)
		}
	}
	for f := range loc.byFile {
		syms := loc.byFile[f]
		sort.Slice(syms, func(i, j int) bool {
			if syms[i].Span.Start != syms[j].Span.Start {
				return syms[i].Span.Start < syms[j].Span.Start
			}
			return syms[i].ID < syms[j].ID
		})
	}
	return loc
}

// at returns the tightest symbol named name in file whose span contains
// line; with line <= 0, or no containing span, the name map answers.
func (loc symbolLocator) at(file, name string, line int) (core.SymbolRecord, bool) {
	if line > 0 {
		var best core.SymbolRecord
		found := false
		for _, s := range loc.byFile[file] {
			if s.Name != name || s.Span.Start > line || (s.Span.End > 0 && s.Span.End < line) {
				continue
			}
			if !found || (s.Span.End-s.Span.Start) < (best.Span.End-best.Span.Start) {
				best, found = s, true
			}
		}
		if found {
			return best, true
		}
		// No span contains the line (javac's line can sit on an annotation
		// above the parsed declaration): the same-named symbol starting
		// nearest it, not whichever the name map holds. That map's winner
		// depended on input order, so a full and an incremental build bound
		// FastDateParser.parse's calls to different methods (fuzz,
		// 2026-10-16: CopyQuotedStrategy.parse).
		dist, named := -1, 0
		for _, s := range loc.byFile[file] {
			if s.Name != name {
				continue
			}
			named++
			d := s.Span.Start - line
			if d < 0 {
				d = -d
			}
			if dist < 0 || d < dist {
				best, dist = s, d
			}
		}
		if dist >= 0 && dist <= 5 {
			return best, true
		}
		if named > 1 {
			// Several same-named symbols and none near the line: the
			// compiler named a declaration the parser did not index (a
			// garbled file lost FastDateParser's later parse overloads).
			// Binding it to the earliest same-named method was a wrong edge.
			return core.SymbolRecord{}, false
		}
	}
	s, ok := loc.byName[file+"\x00"+name]
	return s, ok
}

// atOrTopLevel is at, falling back to the file's <top-level> symbol when the
// named enclosing declaration is not a grove symbol (a module-level const
// the extractor does not index), and to its <module> symbol when it has no
// <top-level> one (a file whose only code is export default () => {...}).
func (loc symbolLocator) atOrTopLevel(file, name string, line int) (core.SymbolRecord, bool) {
	if s, ok := loc.at(file, name, line); ok {
		return s, true
	}
	if s, ok := loc.at(file, "<top-level>", 1); ok {
		return s, true
	}
	s, ok := loc.byName[file+"\x00<module>"]
	return s, ok
}

func symbolEdge(from, to core.SymbolRecord, edgeType core.EdgeType, confidence float64) core.Edge {
	return core.Edge{
		From:       from.ID,
		To:         to.ID,
		Type:       edgeType,
		Confidence: confidence,
		Source:     core.EvidenceSourceNative,
	}
}

func decodeJSON[T any](data []byte) (T, error) {
	var out T
	err := json.Unmarshal(data, &out)
	return out, err
}
