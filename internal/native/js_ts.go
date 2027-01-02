package native

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/grovedir"
	"github.com/provasign/grove/internal/regular"
)

type jsTSAnalyzer struct{}

// neutralNodeCWD is a directory OUTSIDE any indexed repository. Node resolves
// `require('typescript')` by walking node_modules UP from the process working
// directory, so running node here (instead of in the repo) guarantees the
// repo's own node_modules — where a hostile clone plants a malicious
// `typescript` whose entry point runs on require() — is never on the
// resolution path. Only a typescript installed outside the repo (a trusted
// global/toolchain install) can be loaded; if none exists the analyzer
// degrades to the tree-sitter path. The repo root is passed to the script in
// its request for file access, never as the module-resolution cwd.
//
// The directory is the user's own (privateWorkDir): the system's temporary
// directory is not, and a node_modules another user put there was loaded.
func neutralNodeCWD(root string) string { return privateWorkDir(root) }

// tsPayloadSentinel precedes the resolver's JSON on stdout (see Analyze).
const tsPayloadSentinel = "@@GROVE_TS_PAYLOAD@@"

// tsPayload returns the resolver's JSON: the project's typescript, tsconfig
// plugins or node itself may print to stdout before it, so only what follows
// the last sentinel is decoded.
func tsPayload(out []byte) []byte {
	if i := bytes.LastIndex(out, []byte(tsPayloadSentinel)); i >= 0 {
		return out[i+len(tsPayloadSentinel):]
	}
	return out
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func (jsTSAnalyzer) Name() string { return "js-ts" }

// Budget: building a TypeScript program and walking it with the checker
// costs far more per file than `go list`. Measured on hono (345 program
// files): ~6s. Floor 30s, +25ms per file, capped at 5 minutes.
func (jsTSAnalyzer) Budget(files int) time.Duration {
	d := 30*time.Second + time.Duration(files)*25*time.Millisecond
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

func (jsTSAnalyzer) Languages() []string {
	return []string{"javascript", "typescript", "tsx"}
}

// untrustedMode reports whether the operator has asked grove to treat the
// indexed tree as UNTRUSTED (reviewing a hostile PR, an unvetted dependency).
// Default is trusted: grove is normally pointed at your own project — the same
// code your editor, eslint, and tsc already load — so it loads the project's
// typescript like any dev tool. Untrusted mode refuses repo-resident
// toolchains (a hostile node_modules/typescript executes on require()) and
// cuts network access. Set GROVE_UNTRUSTED=1 (or prism's --untrusted).
// Independent of this, secrets are ALWAYS scrubbed from analyzer subprocesses.
func untrustedMode(root string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("GROVE_UNTRUSTED")))
	if v == "1" || v == "true" || v == "yes" || v == "on" {
		return true
	}
	return untrustedRoot(root)
}

// untrustedRoots holds repository roots an engine opened as untrusted
// (Config.Untrusted). Trust is per root: a process may hold engines for a
// trusted repository and an untrusted linked one (SEC-01).
var untrustedRoots sync.Map

// rootKey is the one spelling of a root that what is recorded for it goes
// under. An engine is opened with the path it was given, a relative one or
// one through a link, and the analyzers ask with the resolved path: the two
// differed, and an untrusted repository was analyzed as a trusted one.
func rootKey(root string) string {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return cleanResolved(root)
}

// SetUntrusted marks root as untrusted (or clears it) for every analyzer.
func SetUntrusted(root string, untrusted bool) {
	key := rootKey(root)
	if untrusted {
		untrustedRoots.Store(key, true)
	} else {
		untrustedRoots.Delete(key)
	}
}

func untrustedRoot(root string) bool {
	if root == "" {
		return false
	}
	_, ok := untrustedRoots.Load(rootKey(root))
	return ok
}

// tsUntrustedSkipReason explains why type-analysis is skipped in untrusted
// mode, so an operator does not mistake the tree-sitter degrade for a bug.
const tsUntrustedSkipReason = "TypeScript type-analysis skipped: untrusted mode will not load this repo's own typescript (it could run code on load). Tree-sitter symbol/structure analysis IS active. For full type-resolved edges, mark the repository trusted (prism trust) and unset GROVE_UNTRUSTED, or install typescript outside the repo."

func (jsTSAnalyzer) Available(_ context.Context, root string) Availability {
	if !anyFile(root, "package.json", "tsconfig.json", "jsconfig.json") {
		return Availability{Reason: "no package.json, tsconfig.json, or jsconfig.json"}
	}
	if !commandExists("node") {
		return Availability{Reason: "node executable not found"}
	}
	// Trusted (default): resolve typescript from the repo like a normal dev
	// tool. Untrusted: resolve from a neutral cwd so a repo-resident typescript
	// is never on the module path. Either way a typescript outside the
	// repository serves a project whose own is missing or native
	// (tsmodule.go).
	if _, ok, reason := tsModuleFor(root); !ok {
		return Availability{Reason: reason}
	}
	return Availability{Available: true}
}

// tsNativeCompilerReason: TypeScript 7 is the Go port; its package has no
// JavaScript compiler API, and loading it crashed the analyzer with a raw
// stack trace (BUG-06).
func tsNativeCompilerReason(v string) string {
	return fmt.Sprintf("typescript %s is the native (Go) compiler and has no JavaScript compiler API; install typescript@5 as a dev dependency, or globally (npm install -g typescript@5), or name one with GROVE_TYPESCRIPT, for compiler-backed analysis", v)
}

// typescriptVersion reads the version from the package.json of the
// typescript package that holds the resolved entry file, or "".
func typescriptVersion(entry string) string {
	dir := filepath.Dir(strings.TrimSpace(entry))
	for i := 0; i < 6 && dir != filepath.Dir(dir); i++ {
		data, err := regular.Read(filepath.Join(dir, "package.json"))
		if err == nil {
			var pkg struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			}
			if unmarshalJSON(data, &pkg) == nil && pkg.Name == "typescript" {
				return pkg.Version
			}
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

// tsMajor returns the major version number, or 0 when v does not parse.
func tsMajor(v string) int {
	n := 0
	for _, r := range v {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// tsBootstrapFailure turns a failed Node child into one diagnostic line:
// the first error line of its output, plus the path of a log holding the
// whole output. A raw stack trace used to be printed in full.
func tsBootstrapFailure(root string, err error, output string, heapMB int64) string {
	output, project, files := tsSplitProgress(output)
	output = strings.TrimSpace(output)
	if output == "" {
		return "typescript language service bootstrap failed: " + err.Error()
	}
	if msg, ok := tsOutOfMemory(output, heapMB, project, files); ok {
		logPath := grovedir.Path(root, "ts-bootstrap.log")
		if werr := grovedir.Write(root, "ts-bootstrap.log", []byte(output+"\n"), 0o600); werr == nil {
			msg += " (full output: " + logPath + ")"
		}
		return msg
	}
	first := ""
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "Error") || strings.HasPrefix(line, "error") {
			first = line
			break
		}
	}
	if first == "" {
		first = strings.TrimSpace(strings.SplitN(output, "\n", 2)[0])
	}
	msg := "typescript language service bootstrap failed: " + err.Error() + ": " + clip(first, 300)
	logPath := grovedir.Path(root, "ts-bootstrap.log")
	if werr := grovedir.Write(root, "ts-bootstrap.log", []byte(output+"\n"), 0o600); werr == nil {
		msg += " (full output: " + logPath + ")"
	}
	return msg
}

// tsPlainJSReason marks a repo where the TypeScript checker does not apply:
// plain JavaScript that never depended on typescript (express). Tree-sitter
// is the whole analysis there, so callers must not report it as degraded or
// tell the user to install dependencies that would not bring typescript.
const tsPlainJSReason = "not applicable: the project does not use the TypeScript compiler (no typescript dependency, no tsconfig.json or jsconfig.json); tree-sitter analysis only. A typescript@5 installed globally (npm install -g typescript@5) or named by GROVE_TYPESCRIPT adds compiler-backed analysis of its JavaScript"

// plainJavaScriptProject reports whether no package.json in the repo names
// typescript and no tsconfig.json/jsconfig.json exists outside node_modules.
// A repo that declares typescript but has not installed it is NOT plain
// JavaScript: its dependencies really are missing.
func plainJavaScriptProject(root string) bool {
	plain := true
	seen := 0
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if !plain {
			return filepath.SkipAll
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".git", ".grove":
				return filepath.SkipDir
			}
			return nil
		}
		if seen++; seen > 200000 {
			plain = false // too large to tell; keep the conservative report
			return filepath.SkipAll
		}
		switch d.Name() {
		case "tsconfig.json", "jsconfig.json":
			plain = false
		case "package.json":
			if data, err := regular.Read(path); err == nil && bytes.Contains(data, []byte(`"typescript"`)) {
				plain = false
			}
		}
		return nil
	})
	return plain
}

func (jsTSAnalyzer) Analyze(ctx context.Context, req Request) Result {
	// Trusted (default): run node in the repo so its own typescript loads,
	// like any dev tool. Untrusted: run from a neutral cwd so the repo's
	// node_modules is never on the module-resolution path; the repo root still
	// reaches the script in its request. appendEnv scrubs grove's secrets from
	// the subprocess environment in BOTH modes.
	dir := req.Root
	if untrustedMode(req.Root) {
		dir = neutralNodeCWD(req.Root)
	}
	tsModule, _, _ := tsModuleFor(req.Root)
	var out []byte
	var workerNote, stdoutText, stderrText string
	if req.Resident && tsWorkerEnabled() && !tsWorkerOverCap(req.Root) {
		request, _ := jsonMarshal(map[string]any{"root": req.Root, "files": req.Files, "changed": tsChangedFiles(req), "fileSetChanged": req.FileSetChanged})
		w := tsWorkerFor(req.Root, dir, tsModule)
		line, werr := w.call(ctx, request)
		switch {
		case werr != nil && ctx.Err() != nil:
			return failed("typescript worker: " + werr.Error())
		case werr != nil:
			workerNote = "typescript worker failed, ran one-shot: " + clip(werr.Error(), 300)
		case bytes.HasPrefix(bytes.TrimSpace(tsPayload(line)), []byte(`{"error"`)):
			workerNote = "typescript worker failed, ran one-shot: " + clip(string(tsPayload(line)), 300)
			StopTSWorkers(req.Root)
		default:
			out = line
			stdoutText = string(line)
			var mem struct {
				RSS int64 `json:"rss"`
			}
			if unmarshalJSON(tsPayload(line), &mem) == nil && mem.RSS > tsWorkerMaxBytes() {
				markTSWorkerOverCap(req.Root)
				w.stop()
				workerNote = fmt.Sprintf("typescript worker stopped at %d MB (cap %d MB, GROVE_TS_WORKER_MAX_MB); later runs use one-shot processes",
					mem.RSS>>20, tsWorkerMaxBytes()>>20)
			}
		}
	}
	if out == nil {
		scriptEnv, err := tsScriptEnv()
		if err != nil {
			return failed("typescript resolver script: " + err.Error())
		}
		// The request goes in a file: Linux allows one environment variable
		// 128 KB, about 2,900 file names.
		request, err := jsonMarshal(map[string]any{"root": req.Root, "files": req.Files, "changed": tsChangedFiles(req)})
		if err != nil {
			return failed("failed to encode file list: " + err.Error())
		}
		requestFile, err := writeTemp("", "grove-ts-*.json", string(request))
		if err != nil {
			return failed("failed to write the file list: " + err.Error())
		}
		defer os.Remove(requestFile)
		heapMB := tsHeapMB()
		cmd := oneShot(ctx, "node", tsNodeArgs(heapMB)...)
		cmd.Dir = dir
		env := []string{scriptEnv, "GROVE_TS_REQUEST=" + requestFile, "GROVE_TS_MODULE=" + tsModule, "GROVE_TS_TYPES=" + tsExternalTypes(tsModule)}
		if share := os.Getenv("GROVE_TS_SHED_SHARE"); share != "" {
			env = append(env, "GROVE_TS_SHED_SHARE="+share)
		}
		cmd.Env = appendEnv(env...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err = cmd.Run()
		out = stdout.Bytes()
		stdoutText = stdout.String()
		if err != nil {
			return failed(tsBootstrapFailure(req.Root, err, stderr.String()+"\n"+stdout.String(), heapMB))
		}
		stderrText, _, _ = tsSplitProgress(stderr.String())
	}
	var payload struct {
		Files           int      `json:"files"`
		Configs         int      `json:"configs"`
		SolutionConfigs int      `json:"solutionConfigs"`
		InferredFiles   int      `json:"inferredFiles"`
		ScopedDirs      []string `json:"scopedDirs"`
		Narrowed        bool     `json:"narrowed"`
		Timing          struct {
			ProgramMs int `json:"programMs"`
			VisitMs   int `json:"visitMs"`
		} `json:"timing"`
		ConfigErrors []string `json:"configErrors"`
		Unresolved   []string `json:"unresolved"`
		CacheSheds   int64    `json:"cacheSheds"`
		Edges        []struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"edges"`
		Calls []struct {
			From     string `json:"from"`
			FromName string `json:"fromName"`
			FromLine int    `json:"fromLine"`
			To       string `json:"to"`
			ToName   string `json:"toName"`
			ToLine   int    `json:"toLine"`
			Line     int    `json:"line"`
			Col      int    `json:"col"`
			// Ext names a callee declared outside the project (no To),
			// ExtPkg the npm package declaring it (empty for the platform),
			// and ExtOwner the class or interface it is a member of.
			Ext      string `json:"ext"`
			ExtPkg   string `json:"extPkg"`
			ExtOwner string `json:"extOwner"`
			// ExtDir: the declaring copy's install directory, when Node's
			// resolution from the calling file loads another copy.
			ExtDir string `json:"extDir"`
			// Args: a call into Node's own modules: each argument's literal
			// value as the checker types it, "" when it has none.
			Args []string `json:"args"`
		} `json:"calls"`
		// Exts: constructions and type uses of another package's class,
		// interface or type.
		Exts []struct {
			From     string `json:"from"`
			FromName string `json:"fromName"`
			FromLine int    `json:"fromLine"`
			Line     int    `json:"line"`
			Col      int    `json:"col"`
			Ext      string `json:"ext"`
			ExtPkg   string `json:"extPkg"`
			ExtDir   string `json:"extDir"`
			// ExtOwner: the class or interface of a member read (Node's
			// KeyObject.type), as for a call.
			ExtOwner string `json:"extOwner"`
			// Args: a construction's constant arguments, as for a call.
			Args []string `json:"args"`
		} `json:"exts"`
		Types []struct {
			From     string `json:"from"`
			FromName string `json:"fromName"`
			FromLine int    `json:"fromLine"`
			To       string `json:"to"`
			ToName   string `json:"toName"`
			ToLine   int    `json:"toLine"`
			Heritage string `json:"heritage"` // "extends" or "implements": the use is the type's own heritage clause
		} `json:"types"`
		Members []struct {
			From     string `json:"from"`
			FromName string `json:"fromName"`
			FromLine int    `json:"fromLine"`
			To       string `json:"to"`
			ToName   string `json:"toName"`
			ToLine   int    `json:"toLine"`
			Write    bool   `json:"write"`
			Line     int    `json:"line"`
			Col      int    `json:"col"`
		} `json:"members"`
		Decls []compilerDecl `json:"decls"`
	}
	if err := unmarshalJSON(tsPayload(out), &payload); err != nil {
		return failed("typescript resolver JSON decode failed: " + err.Error() +
			": stdout starts " + strconv.Quote(clip(stdoutText, 160)) + "; stderr " + strconv.Quote(clip(stderrText, 160)))
	}
	tsLastCacheSheds.Store(payload.CacheSheds)
	fileScope := fileSet(req.Files)
	// The compiler's declarations the parser lacks become compiler-declared
	// symbols (as javac's and go/types'), and calls the checker resolved to
	// them land on them.
	declared := tsCompilerDeclaredSymbols(req, payload.Decls)
	located := req.Symbols
	if len(declared) > 0 {
		located = append(append(make([]core.SymbolRecord, 0, len(req.Symbols)+len(declared)), req.Symbols...), declared...)
	}
	symbols := newSymbolLocator(located, map[string]bool{"javascript": true, "typescript": true, "tsx": true})
	edges := make([]core.Edge, 0, len(payload.Edges)+len(payload.Calls)+len(payload.Types))
	for _, edge := range payload.Edges {
		from := strings.TrimSpace(edge.From)
		to := strings.TrimSpace(edge.To)
		if from == "" || to == "" || !fileScope[from] {
			continue
		}
		edges = append(edges, nativeImportEdge(from, to, 0.97))
	}
	calls := newPositionedEdges()
	marks := resolvedMarks{}
	extRefs := jsRefMarks{ext: resolvedMarks{}, cap: resolvedMarks{}, copies: resolvedMarks{}, args: resolvedMarks{}} // "npm:pkg#name@line:col" (core.EdgeExternalRef; node: modules core.EdgeCapabilityRef)
	for _, edge := range payload.Calls {
		from, okFrom := symbols.atOrTopLevel(edge.From, edge.FromName, edge.FromLine)
		if edge.Ext != "" {
			if okFrom && jsIdentifierName(edge.Ext) {
				marks.add(from.ID, edge.Ext, edge.Line, edge.Col)
				if edge.ExtPkg != "" {
					name := edge.Ext
					if edge.ExtOwner != "" {
						name = edge.ExtOwner + "." + name
					}
					extRefs.add(from.ID, "npm:"+edge.ExtPkg+"#"+name, edge.Line, edge.Col)
					extRefs.copyOf(from.ID, "npm:"+edge.ExtPkg+"#"+name, edge.ExtDir, edge.Line, edge.Col)
					extRefs.argsOf(from.ID, "npm:"+edge.ExtPkg+"#"+name, edge.Args, edge.Line, edge.Col)
				}
			}
			continue
		}
		to, okTo := symbols.at(edge.To, edge.ToName, edge.ToLine)
		if okFrom && okTo && from.ID == to.ID {
			marks.add(from.ID, to.Name, edge.Line, edge.Col)
			if edge.Line > 0 {
				// Direct recursion (`this.get(p)` inside get): a rename or
				// signature change edits it, as the resolver's self edge says.
				calls.add(symbolEdge(from, to, core.EdgeCalls, 0.98), edge.Line, edge.Col)
			}
			continue
		}
		if okFrom && okTo {
			calls.add(symbolEdge(from, to, core.EdgeCalls, 0.98), edge.Line, edge.Col)
		}
	}
	edges = append(edges, calls.finish()...)
	for _, use := range payload.Exts {
		if from, ok := symbols.atOrTopLevel(use.From, use.FromName, use.FromLine); ok && use.ExtPkg != "" && jsIdentifierName(use.Ext) {
			name := use.Ext
			if use.ExtOwner != "" {
				name = use.ExtOwner + "." + name
			}
			extRefs.add(from.ID, "npm:"+use.ExtPkg+"#"+name, use.Line, use.Col)
			extRefs.copyOf(from.ID, "npm:"+use.ExtPkg+"#"+name, use.ExtDir, use.Line, use.Col)
			extRefs.argsOf(from.ID, "npm:"+use.ExtPkg+"#"+name, use.Args, use.Line, use.Col)
		}
	}
	edges = append(edges, marks.edges()...)
	edges = append(edges, extRefs.ext.edgesOf(core.EdgeExternalRef)...)
	edges = append(edges, extRefs.cap.edgesOf(core.EdgeCapabilityRef)...)
	edges = append(edges, extRefs.copies.edgesOf(core.EdgeExternalCopy)...)
	edges = append(edges, extRefs.args.edgesOf(core.EdgeCapabilityArg)...)
	for _, edge := range payload.Types {
		from, okFrom := symbols.atOrTopLevel(edge.From, edge.FromName, edge.FromLine)
		to, okTo := symbols.at(edge.To, edge.ToName, edge.ToLine)
		if okFrom && okTo && from.ID != to.ID {
			edges = append(edges, symbolEdge(from, to, core.EdgeUsesType, 0.96))
			switch edge.Heritage {
			case "extends":
				edges = append(edges, symbolEdge(from, to, core.EdgeExtends, 0.96))
			case "implements":
				edges = append(edges, symbolEdge(from, to, core.EdgeImplements, 0.96))
			}
		}
	}
	// Member references: property reads/writes and object-literal properties
	// resolved by the checker (the literal's contextual type names the
	// member). Field-rename impact confirms occurrences through these.
	// Each edge carries the member name's positions. A member's reference
	// to itself (`this.match = router.match.bind(router)` inside
	// SmartRouter.match) is kept as a self edge: a rename edits it too.
	refs := newPositionedEdges()
	for _, m := range payload.Members {
		from, okFrom := symbols.atOrTopLevel(m.From, m.FromName, m.FromLine)
		to, okTo := symbols.at(m.To, m.ToName, m.ToLine)
		if !okFrom || !okTo || (from.ID == to.ID && m.Line <= 0) {
			continue
		}
		edgeType := core.EdgeReads
		if m.Write {
			edgeType = core.EdgeWrites
		}
		refs.add(symbolEdge(from, to, edgeType, 0.97), m.Line, m.Col)
	}
	edges = append(edges, refs.finish()...)
	res := Result{
		Edges: edges,
		Diagnostics: append([]string{
			"typescript projects loaded " + itoa(payload.Configs) + " config(s), including " + itoa(payload.SolutionConfigs) + " solution config(s), and " + itoa(payload.Files) + " indexed file(s)" + inferredNote(payload.InferredFiles) +
				" (program build " + itoa(payload.Timing.ProgramMs) + "ms, reference walk " + itoa(payload.Timing.VisitMs) + "ms)",
			"resolved " + itoa(len(payload.Edges)) + " native import candidate(s)",
			"resolved " + itoa(len(payload.Calls)) + " native call candidate(s)",
			"resolved " + itoa(len(payload.Types)) + " native type-use candidate(s)",
			"resolved " + itoa(len(payload.Members)) + " native member-reference candidate(s)",
		}, payload.ConfigErrors...),
	}
	for _, e := range payload.ConfigErrors {
		missingTypes(ctx, e)
	}
	if n := len(payload.Unresolved); n > 0 {
		list := payload.Unresolved
		if n > 5 {
			list = append(slices.Clone(list[:5]), "and "+itoa(n-5)+" more")
		}
		res.Diagnostics = append(res.Diagnostics, missingTypes(ctx, "imported package(s) not installed: "+strings.Join(list, ", ")))
	}
	if len(declared) > 0 {
		res.Symbols = declared
		files := map[string]bool{}
		for _, d := range declared {
			files[d.FilePath] = true
		}
		res.Diagnostics = append(res.Diagnostics, "typescript declared "+itoa(len(declared))+" symbol(s) in "+itoa(len(files))+" file(s) the parser did not index; added as compiler-declared symbols")
	}
	if workerNote != "" {
		res.Diagnostics = append(res.Diagnostics, workerNote)
	} else if req.Resident && tsWorkerEnabled() && !tsWorkerOverCap(req.Root) {
		res.Diagnostics = append(res.Diagnostics, "resident worker")
	}
	if payload.ScopedDirs != nil {
		res.Partial = map[string][]string{"javascript": payload.ScopedDirs, "typescript": payload.ScopedDirs, "tsx": payload.ScopedDirs}
		res.Diagnostics = append(res.Diagnostics, "scoped to "+itoa(len(payload.ScopedDirs))+" affected dir(s); other dirs' compiler edges carried forward")
		if payload.Narrowed {
			res.Diagnostics = append(res.Diagnostics, "changed files' declaration shape unchanged: importers not re-walked")
		}
	}
	return res
}

// tsCompilerDeclaredSymbols turns the resolver's decls into compiler-declared
// symbols, each in the language the parser gave its file (a .js file's
// symbols are javascript, a .tsx file's tsx).
func tsCompilerDeclaredSymbols(req Request, decls []compilerDecl) []core.SymbolRecord {
	if len(decls) == 0 {
		return nil
	}
	langOf := map[string]string{}
	for _, s := range req.Symbols {
		switch s.Language {
		case "javascript", "typescript", "tsx":
			if _, ok := langOf[s.FilePath]; !ok {
				langOf[s.FilePath] = s.Language
			}
		}
	}
	byLang := map[string][]compilerDecl{}
	for _, d := range decls {
		if lang := langOf[d.File]; lang != "" {
			byLang[lang] = append(byLang[lang], d)
		}
	}
	var out []core.SymbolRecord
	for _, lang := range []string{"javascript", "tsx", "typescript"} {
		out = append(out, compilerDeclaredSymbolsFor(req, lang, byLang[lang])...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FilePath != out[j].FilePath {
			return out[i].FilePath < out[j].FilePath
		}
		if out[i].Span.Start != out[j].Span.Start {
			return out[i].Span.Start < out[j].Span.Start
		}
		return out[i].QualifiedName < out[j].QualifiedName
	})
	return out
}

// tsChangedFiles returns the changed JS/TS files of an incremental run, or nil
// for a full run: a cold index, a rebaseline, or a deletion (importers of a
// deleted file are not visible in the import graph any more).
func tsChangedFiles(req Request) []string {
	if req.ChangedFiles == nil {
		return nil
	}
	all := fileSet(req.Files)
	var out []string
	for _, f := range req.ChangedFiles {
		switch strings.ToLower(filepath.Ext(f)) {
		case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		default:
			continue
		}
		if !all[f] {
			return nil
		}
		out = append(out, f)
	}
	return out
}

func inferredNote(n int) string {
	if n == 0 {
		return ""
	}
	return " (" + itoa(n) + " outside every config, checked in an inferred project)"
}

// tsScript is the TypeScript analysis, run once per index (environment
// input) or as a resident worker (GROVE_TS_WORKER=1, one JSON request per
// stdin line, one marked JSON payload per stdout line).
const tsScript = `const ts = require(process.env.GROVE_TS_MODULE || 'typescript');
const path = require('path');
const fs = require('fs');
const v8 = require('v8');
// STATE survives across analyze() calls in a resident worker (GROVE_TS_WORKER):
// parsed source files and each project's previous program, which
// ts.createProgram reuses for every unchanged file.
const STATE = {
  sourceFiles: new Map(),
  programs: new Map(),
  gen: 0, misses: 0, sheds: 0,
  dropFile(abs) { for (const [k, v] of this.sourceFiles) if (v.file === abs) this.sourceFiles.delete(k); },
};
// A one-shot run walks each project once, so it releases the project's
// program when its files are walked: before this every program and checker
// stayed reachable until the process ended, and a monorepo's projects added
// up past Node's heap limit (2026-12-23). A resident worker keeps them on
// purpose, for the next request; its memory is bounded by the worker cap.
const ONESHOT = process.env.GROVE_TS_WORKER !== '1';
const HEAP_LIMIT = v8.getHeapStatistics().heap_size_limit;
// The parsed files shared between projects are a cache, kept while the heap
// has room: dropping them after every project re-parsed the default libs
// and shared packages once per project (3.6x the run time on 40 small
// projects). SHED_AFTER is the share of the heap limit past which the cache
// is emptied between projects, SHED_BUILDING the share past which files the
// program being built does not hold are dropped while it is built.
const SHED_SHARE = process.env.GROVE_TS_SHED_SHARE === undefined ? NaN : Number(process.env.GROVE_TS_SHED_SHARE);
const SHED_AFTER = isNaN(SHED_SHARE) ? 0.5 : SHED_SHARE;
const SHED_BUILDING = isNaN(SHED_SHARE) ? 0.7 : SHED_SHARE;
function shedSourceFiles(share) {
  if (!ONESHOT || v8.getHeapStatistics().used_heap_size < share * HEAP_LIMIT) return;
  let dropped = 0;
  for (const [k, v] of STATE.sourceFiles) if (v.gen !== STATE.gen) { STATE.sourceFiles.delete(k); dropped++; }
  if (dropped > 0) STATE.sheds++;
}
// releaseProject ends a one-shot project: its program, its host and, when
// the heap is past SHED_AFTER, every parsed file.
function releaseProject(project, key, built) {
  if (!ONESHOT) return;
  STATE.programs.delete(key);
  if (built) built.delete(key);
  project.host = undefined;
  STATE.gen++;
  shedSourceFiles(SHED_AFTER);
}
// One line per project on stderr in a one-shot run: when the process dies
// (out of memory), the last line names the project it was in.
function announceProject(cfg, files) {
  if (ONESHOT) process.stderr.write('@@GROVE_TS_PROJECT ' + JSON.stringify([cfg, files]) + '\n');
}
function fileStamp(fileName) {
  try { const st = fs.statSync(fileName); return st.mtimeMs + ':' + st.size; } catch (e) { return 'missing'; }
}
// shapeIn returns the declaration shape of abs in the first program that
// holds it, or null.
function shapeIn(programs, abs) {
  for (const program of programs) {
    const sf = program.getSourceFile(abs);
    if (sf) return declarationShape(program.getTypeChecker(), sf);
  }
  return null;
}
// canonicalUnions sorts the members of every union in a printed type. The
// checker prints union members in type creation order, which differs between
// programs ("none" | "all" vs "all" | "none") and made identical shapes
// compare unequal. Union order carries no meaning; intersections are left
// alone (their order can matter for overloads).
const BACKTICK = String.fromCharCode(96);
function canonicalUnions(text) {
  const close = {'(': ')', '[': ']', '{': '}', '<': '>'};
  // parse normalizes one bracket level: it is split at the separators that
  // end a type position (, ; : =>), and each piece's top-level union
  // members are sorted.
  function parse(i, end) {
    let out = '';
    let parts = [];
    let cur = '';
    const flush = () => {
      parts.push(cur.trim());
      const lead = cur.match(/^\s*/)[0];
      out += (parts.length > 1 ? lead + parts.slice().sort().join(' | ') : cur);
      parts = []; cur = '';
    };
    while (i < text.length && text[i] !== end) {
      const c = text[i];
      if (c === '"' || c === "'" || c === BACKTICK) {
        let j = i + 1;
        while (j < text.length && text[j] !== c) j += text[j] === '\\' ? 2 : 1;
        cur += text.slice(i, j + 1);
        i = j + 1;
      } else if (c === '=' && text[i + 1] === '>') {
        flush(); out += '=>'; i += 2;
      } else if (close[c]) {
        const r = parse(i + 1, close[c]);
        cur += c + r[0] + (r[1] < text.length ? close[c] : '');
        i = r[1] + 1;
      } else if (c === ',' || c === ';' || c === ':') {
        flush(); out += c; i++;
      } else if (c === '|') {
        parts.push(cur.trim()); cur = ''; i++;
      } else {
        cur += c; i++;
      }
    }
    flush();
    return [out, i];
  }
  try { return parse(0, undefined)[0]; } catch (e) { return text; }
}
function declarationShape(checker, sf) {
  const F = ts.TypeFormatFlags.NoTruncation | ts.TypeFormatFlags.UseFullyQualifiedType;
  const out = [];
  const typeStr = (t, flags) => canonicalUnions(checker.typeToString(t, undefined, flags || F));
  const typeOf = (sym, at) => { try { return typeStr(checker.getTypeOfSymbolAtLocation(sym, at)); } catch (e) { return '?'; } };
  const sig = s => { try { return canonicalUnions(checker.signatureToString(s, undefined, F)); } catch (e) { return '?'; } };
  function describe(sym, at) {
    if (!sym) { out.push('?' + at.getText(sf)); return; }
    out.push('S ' + sym.getName() + ' ' + sym.flags + ' ' + typeOf(sym, at));
    if (sym.flags & (ts.SymbolFlags.Class | ts.SymbolFlags.Interface)) {
      const dt = checker.getDeclaredTypeOfSymbol(sym);
      for (const b of (checker.getBaseTypes(dt) || [])) out.push(' base ' + typeStr(b));
      for (const p of checker.getPropertiesOfType(dt)) out.push(' m ' + p.getName() + ' ' + p.flags + ' ' +
        ts.getDeclarationModifierFlagsFromSymbol(p) + ' ' + typeOf(p, at));
      for (const info of checker.getIndexInfosOfType(dt)) out.push(' idx ' + typeStr(info.keyType) + ' ' + typeStr(info.type));
      for (const s of checker.getSignaturesOfType(dt, ts.SignatureKind.Call)) out.push(' call ' + sig(s));
    }
    if (sym.flags & ts.SymbolFlags.Class) {
      const st = checker.getTypeOfSymbolAtLocation(sym, at);
      for (const s of checker.getSignaturesOfType(st, ts.SignatureKind.Construct)) out.push(' new ' + sig(s));
      for (const p of checker.getPropertiesOfType(st)) out.push(' static ' + p.getName() + ' ' + typeOf(p, at));
    }
    if (sym.flags & ts.SymbolFlags.TypeAlias) out.push(' = ' + typeStr(checker.getDeclaredTypeOfSymbol(sym), F | ts.TypeFormatFlags.InTypeAlias));
    if (sym.flags & ts.SymbolFlags.Enum) for (const d of sym.declarations || []) for (const m of d.members || []) out.push(' e ' + m.name.getText(sf) + '=' + checker.getConstantValue(m));
  }
  for (const stmt of sf.statements) {
    const mods = ts.getCombinedModifierFlags(stmt);
    if (ts.isImportDeclaration(stmt) || ts.isExportDeclaration(stmt) || ts.isExportAssignment(stmt) ||
        ts.isImportEqualsDeclaration(stmt) || ts.isModuleDeclaration(stmt)) { out.push('T ' + stmt.getText(sf)); continue; }
    if (ts.isVariableStatement(stmt)) {
      for (const d of stmt.declarationList.declarations) {
        if (ts.isIdentifier(d.name)) describe(checker.getSymbolAtLocation(d.name), d.name);
        else out.push('T ' + d.name.getText(sf));
        out.push(' mods ' + mods + ' ' + stmt.declarationList.flags);
      }
      continue;
    }
    if ((ts.isFunctionDeclaration(stmt) || ts.isClassDeclaration(stmt) || ts.isInterfaceDeclaration(stmt) ||
         ts.isTypeAliasDeclaration(stmt) || ts.isEnumDeclaration(stmt)) && stmt.name) {
      describe(checker.getSymbolAtLocation(stmt.name), stmt.name);
      out.push(' mods ' + mods);
      continue;
    }
    if (ts.isFunctionDeclaration(stmt) || ts.isClassDeclaration(stmt)) { out.push('T ' + stmt.getText(sf)); continue; }
  }
  return out.join('\n');
}
function analyze(req) {
const root = req.root;
const inputFiles = req.files || [];
const input = new Set(inputFiles.map(f => path.resolve(root, f)));
const edges = [];
const calls = [];
const types = [];
// Uses of a type another npm package declares (annotations, extends and
// implements clauses).
const exts = [];
const extKeys = new Set();
const members = [];
const decls = [];
const memberKeys = new Set();
const edgeKeys = new Set();
const callKeys = new Set();
const typeKeys = new Set();
const configErrors = [];
const unresolved = new Set();
const configByPath = new Map();
const configs = [];
const rootAbs = path.resolve(root);
function rel(abs) { return path.relative(root, path.resolve(abs)).split(path.sep).join('/'); }
function insideRoot(abs) {
  const r = path.relative(rootAbs, path.resolve(abs));
  return r === '' || (r !== '..' && !r.startsWith('..' + path.sep) && !path.isAbsolute(r));
}
function exactConfig(dir) {
  for (const name of ['tsconfig.json', 'jsconfig.json']) {
    const candidate = path.join(dir, name);
    if (ts.sys.fileExists(candidate)) return candidate;
  }
  return undefined;
}
function nearestConfig(file) {
  let dir = path.dirname(path.resolve(file));
  while (insideRoot(dir)) {
    const found = exactConfig(dir);
    if (found) return found;
    if (dir === rootAbs) break;
    const parent = path.dirname(dir);
    if (parent === dir) break;
    dir = parent;
  }
  return undefined;
}
function referenceConfig(ref, baseDir) {
  let target = typeof ts.resolveProjectReferencePath === 'function'
    ? ts.resolveProjectReferencePath(ref)
    : path.resolve(baseDir, ref.path);
  target = path.resolve(target);
  if (ts.sys.fileExists(target)) return target;
  const nested = path.join(target, 'tsconfig.json');
  return ts.sys.fileExists(nested) ? nested : target;
}
function addConfig(cfg) {
  if (!cfg) return undefined;
  cfg = path.resolve(cfg);
  if (!insideRoot(cfg) || configByPath.has(cfg)) return configByPath.get(cfg);
  // Mark before parsing so circular project-reference graphs terminate.
  configByPath.set(cfg, undefined);
  const read = ts.readConfigFile(cfg, ts.sys.readFile);
  if (read.error) {
    configErrors.push(path.relative(rootAbs, cfg) + ': unreadable or invalid config');
    return undefined;
  }
  const parsed = ts.parseJsonConfigFileContent(read.config, ts.sys, path.dirname(cfg), undefined, cfg);
  // Analysis never emits. noEmit also makes allowImportingTsExtensions legal:
  // without it that option is rejected and every "./x.ts" import resolves to
  // any (hono's benchmarks: router.match on an untyped receiver).
  parsed.options.noEmit = true;
  // allowImportingTsExtensions under Node16/NodeNext marks scripts run by
  // tsx or bun, not Node ESM output: they import project sources that use
  // extensionless relative imports, which strict ESM resolution rejects, so
  // every imported class typed as any. Resolve the way the runner does.
  const nodeEsm = [ts.ModuleKind.Node16, ts.ModuleKind.NodeNext].includes(parsed.options.module);
  if (parsed.options.allowImportingTsExtensions && nodeEsm && ts.ModuleResolutionKind.Bundler) {
    parsed.options.module = ts.ModuleKind.ESNext;
    parsed.options.moduleResolution = ts.ModuleResolutionKind.Bundler;
  }
  const project = {cfg, parsed};
  configByPath.set(cfg, project);
  configs.push(project);
  for (const ref of parsed.projectReferences || []) addConfig(referenceConfig(ref, path.dirname(cfg)));
  return project;
}
addConfig(exactConfig(rootAbs));
for (const relPath of inputFiles) addConfig(nearestConfig(path.resolve(rootAbs, relPath)));
// With no tsconfig or jsconfig at all, every file falls to the inferred
// project below (default options), as tsserver opens such a file: before,
// a repository without a config got no type-resolved analysis.
const projectByInput = new Map();
for (const project of configs) {
  for (const file of project.parsed.fileNames) {
    const abs = path.resolve(file);
    if (!input.has(abs)) continue;
    const current = projectByInput.get(abs);
    if (!current || path.dirname(project.cfg).length > path.dirname(current.cfg).length) {
      projectByInput.set(abs, project);
    }
  }
}
function projectForFile(abs) {
  abs = path.resolve(abs);
  const owning = projectByInput.get(abs);
  if (owning) return owning;
  const cfg = nearestConfig(abs);
  return cfg && configByPath.get(path.resolve(cfg));
}
// Parsed SourceFiles are shared across the programs of one run, keyed by
// file plus every option that changes parsing or binding: hono's 14
// tsconfigs re-parsed the same sources once per program. The language
// service's DocumentRegistry shares the same way (by compilation settings).
// A resident worker keeps this map across runs: an entry is reused while
// its file's mtime and size are unchanged and Grove did not report the
// file as changed, so a re-index re-parses only the edited files.
const sharedSourceFiles = STATE.sourceFiles;
for (const f of req.changed || []) STATE.dropFile(path.resolve(root, f));
if (req.changed == null) STATE.sourceFiles.clear();
function parseSettingsKey(o) {
  return JSON.stringify([o.target, o.module, o.moduleResolution, o.moduleDetection, o.jsx, o.jsxFactory,
    o.jsxImportSource, o.allowJs, o.checkJs, o.experimentalDecorators, o.useDefineForClassFields,
    o.verbatimModuleSyntax, o.allowArbitraryExtensions, o.resolveJsonModule]);
}
function projectHost(project) {
  if (project.host) return project.host;
  const host = ts.createCompilerHost(project.parsed.options, true);
  const settings = parseSettingsKey(project.parsed.options);
  const read = host.getSourceFile.bind(host);
  host.getSourceFile = (fileName, languageVersionOrOptions, onError, shouldCreate) => {
    const lv = typeof languageVersionOrOptions === 'object' ? languageVersionOrOptions : {languageVersion: languageVersionOrOptions};
    const key = settings + '\0' + lv.languageVersion + '\0' + lv.impliedNodeFormat + '\0' + lv.jsDocParsingMode + '\0' + fileName;
    const stamp = fileStamp(fileName);
    const hit = sharedSourceFiles.get(key);
    if (hit !== undefined && hit.stamp === stamp) { hit.gen = STATE.gen; return hit.sf; }
    if ((++STATE.misses & 63) === 0) shedSourceFiles(SHED_BUILDING);
    const sf = read(fileName, languageVersionOrOptions, onError, shouldCreate);
    sharedSourceFiles.set(key, {sf, stamp, file: path.resolve(fileName), gen: STATE.gen});
    return sf;
  };
  project.host = host;
  return host;
}
function addModuleEdge(spec, abs, from, options, host) {
  if (!spec) return;
  const resolved = ts.resolveModuleName(spec, abs, options, host).resolvedModule;
  if (!resolved || !resolved.resolvedFileName) {
    // A package nobody installed: everything it declares is typed any. An
    // asset, a bundler's virtual module or Node's own is no such package.
    const name = spec.split('/').slice(0, spec[0] === '@' ? 2 : 1).join('/');
    if (/^@?[a-z0-9]/i.test(spec) && !spec.includes(':') && !require('module').builtinModules.includes(name)) unresolved.add(name);
    return;
  }
  const targetRel = rel(resolved.resolvedFileName);
  if (targetRel.startsWith('..') || path.isAbsolute(targetRel)) return;
  const key = from + '\0' + targetRel;
  if (!edgeKeys.has(key)) {
    edgeKeys.add(key);
    edges.push({from, to: targetRel});
  }
}
function isCallableNode(node) {
  return ts.isFunctionDeclaration(node) || ts.isMethodDeclaration(node) ||
    ts.isConstructorDeclaration(node) || ts.isGetAccessor(node) ||
    ts.isSetAccessor(node) || ts.isFunctionExpression(node) || ts.isArrowFunction(node);
}
function hasCallableAncestor(node) {
  for (let parent = node && node.parent; parent; parent = parent.parent) {
    if (isCallableNode(parent)) return true;
  }
  return false;
}
// primaryDecl picks the declaration a reference resolves to. When the
// declarations span several files (a property of a union type, interfaces
// merged across files), TypeScript orders them -- and sets valueDeclaration
// -- by type creation order, which depends on which files the program
// checked first: a scoped incremental program and a full one picked
// different targets for the same read (typeorm: MysqlConnectionOptions vs
// MongoConnectionOptions). Order those by file and position instead.
function primaryDecl(sym) {
  const decls = sym.declarations;
  const files = new Set(decls.map(d => d.getSourceFile().fileName));
  if (files.size <= 1) {
    return decls.find(d => d.body) || sym.valueDeclaration || decls[0];
  }
  const ordered = decls.slice().sort((a, b) => {
    const fa = a.getSourceFile().fileName, fb = b.getSourceFile().fileName;
    return fa < fb ? -1 : fa > fb ? 1 : a.pos - b.pos;
  });
  return ordered.find(d => d.body) || ordered[0];
}
// externalName: the name of a symbol every declaration of which lies
// outside the project (TypeScript's default libs, node_modules, files
// outside the root), or undefined.
function externalName(checker, sym) {
  if (sym && sym.flags & ts.SymbolFlags.Alias) sym = checker.getAliasedSymbol(sym);
  if (!sym || !sym.declarations || !sym.declarations.length) return undefined;
  for (const d of sym.declarations) {
    const f = d.getSourceFile();
    if (!f) return undefined;
    const r = rel(f.fileName);
    if (!(r.startsWith('..') || path.isAbsolute(r) || r.startsWith('node_modules/') || r.includes('/node_modules/'))) return undefined;
  }
  const name = sym.getName && sym.getName();
  // A module symbol's name is its quoted file path ("/abs/node_modules/x/index"):
  // no call names it, and it would tie the index to the checkout location.
  return name && /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(name) ? name : undefined;
}
// externalPackage: the npm package that declares an external symbol, from
// its first declaration's file: the path segment after the last
// node_modules/, or, for a file outside the project that is not under
// node_modules (a linked workspace package resolved to its real path), the
// name in the nearest package.json. TypeScript's own lib files and Node's
// type package are the platform, not a dependency another repository
// declares: they give undefined.
const pkgNameCache = new Map();
function externalPackage(checker, sym) {
  if (sym && sym.flags & ts.SymbolFlags.Alias) sym = checker.getAliasedSymbol(sym);
  if (!sym || !sym.declarations || !sym.declarations.length) return undefined;
  const file = sym.declarations[0].getSourceFile().fileName.replace(/\\/g, '/');
  if (/\/typescript\/lib\/lib\.[\w.]+\.d\.ts$/.test(file) || /(^|\/)lib\.[\w.]+\.d\.ts$/.test(file) && !file.includes('/node_modules/@types/')) {
    // TypeScript's own library is the platform. Its WebCrypto (the global
    // crypto, Crypto, SubtleCrypto, CryptoKey) is the API Node declares in
    // its crypto module too: keyed as Node's, one capability.
    return webCryptoSymbol(sym) ? 'node:crypto' : undefined;
  }
  const marker = '/node_modules/';
  const at = file.lastIndexOf(marker);
  let name;
  if (at >= 0) {
    const parts = file.slice(at + marker.length).split('/');
    name = parts[0].startsWith('@') ? parts[0] + '/' + parts[1] : parts[0];
  } else {
    let dir = path.dirname(file);
    for (let i = 0; i < 40; i++) {
      if (pkgNameCache.has(dir)) { name = pkgNameCache.get(dir); break; }
      let found;
      try { found = JSON.parse(fs.readFileSync(path.join(dir, 'package.json'), 'utf8')).name; } catch (e) {}
      if (found) { pkgNameCache.set(dir, found); name = found; break; }
      const up = path.dirname(dir);
      if (up === dir) break;
      dir = up;
    }
  }
  if (name === '@types/node') {
    // Node's own modules: "node:<module>" from the enclosing
    // declare module "crypto" (or "node:crypto"). The Go side keeps them
    // only as capability records, never as external references.
    for (let n = sym.declarations[0]; n; n = n.parent) {
      if (ts.isModuleDeclaration(n) && n.name && ts.isStringLiteral(n.name)) {
        return 'node:' + n.name.text.replace(/^node:/, '');
      }
    }
    return undefined;
  }
  if (!name || name === 'typescript') return undefined;
  // DefinitelyTyped: @types/express describes express, and
  // @types/scope__name describes @scope/name. The package that declares
  // the code is the one another repository's manifest names.
  if (name.startsWith('@types/')) {
    const real = name.slice('@types/'.length);
    name = real.includes('__') ? '@' + real.replace('__', '/') : real;
  }
  return name;
}
// declaringCopy: the install directory (relative to the project) of the
// copy of pkg that declares sym, when Node's resolution from fromFile
// would load a different copy: a symbol re-exported through another
// package (wrap re-exports its own nested left-pad). Undefined otherwise,
// and for DefinitelyTyped declarations.
function declaringCopy(checker, sym, fromFile, pkg) {
  if (sym && sym.flags & ts.SymbolFlags.Alias) sym = checker.getAliasedSymbol(sym);
  if (!pkg || !sym || !sym.declarations || !sym.declarations.length) return undefined;
  const file = sym.declarations[0].getSourceFile().fileName.replace(/\\/g, '/');
  const marker = '/node_modules/';
  const at = file.lastIndexOf(marker);
  if (at < 0) return undefined;
  const declDir = file.slice(0, at + marker.length) + pkg;
  if (!file.startsWith(declDir + '/')) return undefined;
  let loads;
  for (let dir = path.dirname(fromFile); ; ) {
    const cand = path.join(dir, 'node_modules', pkg);
    if (fs.existsSync(path.join(cand, 'package.json'))) { loads = cand; break; }
    const up = path.dirname(dir);
    if (up === dir) break;
    dir = up;
  }
  const real = (p) => { try { return fs.realpathSync(p); } catch (e) { return p; } };
  if (loads && real(loads) === real(declDir)) return undefined;
  return rel(declDir);
}
// externalOwner: the class or interface that declares an external member,
// so a call is keyed Owner.name and two classes of one package with a
// same-named method do not share a key. A method of an object literal
// bound to a variable (export const api = { get() {} }) is owned by that
// variable. undefined for a top-level function or class.
// constArg: an argument's constant value for a capability call: a string
// or number literal type, or an object literal's name (WebCrypto's
// algorithm parameters, {name: 'AES-GCM'}); "" otherwise.
function constArg(checker, arg) {
  const t = checker.getTypeAtLocation(arg);
  if (t && t.isStringLiteral && t.isStringLiteral()) return t.value;
  if (t && t.isNumberLiteral && t.isNumberLiteral()) return String(t.value);
  if (ts.isObjectLiteralExpression(arg)) {
    for (const p of arg.properties) {
      if (ts.isPropertyAssignment(p) && p.name && p.name.getText() === 'name') return constArg(checker, p.initializer);
    }
  }
  return '';
}
// assignedIn: the symbols a function's code assigns after their
// declaration (x = ..., x += ..., x++, [x] = ...): their value at a use is
// not the declaration's.
const assignedSyms = new WeakMap();
function assignedIn(checker, fn) {
  let out = assignedSyms.get(fn);
  if (out) return out;
  out = new Set();
  const target = n => {
    if (ts.isIdentifier(n)) { const s = checker.getSymbolAtLocation(n); if (s) out.add(s); return; }
    if (ts.isShorthandPropertyAssignment(n)) { const s = checker.getShorthandAssignmentValueSymbol(n); if (s) out.add(s); return; }
    if (ts.isPropertyAccessExpression(n) || ts.isElementAccessExpression(n)) return;
    ts.forEachChild(n, target);
  };
  const walk = n => {
    if (ts.isBinaryExpression(n) && n.operatorToken.kind >= ts.SyntaxKind.FirstAssignment && n.operatorToken.kind <= ts.SyntaxKind.LastAssignment) target(n.left);
    else if ((ts.isPrefixUnaryExpression(n) || ts.isPostfixUnaryExpression(n)) &&
             (n.operator === ts.SyntaxKind.PlusPlusToken || n.operator === ts.SyntaxKind.MinusMinusToken)) target(n.operand);
    else if ((ts.isForInStatement(n) || ts.isForOfStatement(n)) && !ts.isVariableDeclarationList(n.initializer)) target(n.initializer);
    ts.forEachChild(n, walk);
  };
  walk(fn);
  assignedSyms.set(fn, out);
  return out;
}
// argValue: an argument's constant (constArg), else where the enclosing
// function's own code takes it from, in grove's origin form
// (core.ArgOrigin): "\u0001p:<i>" for the function's parameter i, never
// assigned in its body. A variable of the function declared with an
// initializer and never assigned again has its initializer's value.
function argValue(checker, arg, fn, depth) {
  const c = constArg(checker, arg);
  depth = depth || 0;
  if (c !== '' || !fn || depth > 8) return c;
  let e = arg;
  while (ts.isParenthesizedExpression(e) || ts.isAsExpression(e) || ts.isNonNullExpression(e)) e = e.expression;
  if (!ts.isIdentifier(e)) return '';
  const sym = checker.getSymbolAtLocation(e);
  const d = sym && sym.valueDeclaration;
  if (!d || assignedIn(checker, fn).has(sym)) return '';
  if (ts.isParameter(d) && d.parent === fn && ts.isIdentifier(d.name) && !d.dotDotDotToken) {
    const first = fn.parameters[0];
    const self = first && ts.isIdentifier(first.name) && first.name.text === 'this' ? 1 : 0;
    const i = fn.parameters.indexOf(d) - self;
    return i < 0 ? '' : '\u0001p:' + i;
  }
  if (ts.isVariableDeclaration(d) && d.initializer && ts.isIdentifier(d.name) && d.pos >= fn.pos && d.end <= fn.end) {
    return argValue(checker, d.initializer, fn, depth + 1);
  }
  return '';
}
// webCryptoSymbol: the global crypto, or a member of WebCrypto's Crypto,
// SubtleCrypto, CryptoKey or CryptoKeyPair.
function webCryptoSymbol(sym) {
  const parent = sym.parent;
  if (parent) return ['Crypto', 'SubtleCrypto', 'CryptoKey', 'CryptoKeyPair'].includes(parent.getName());
  return sym.getName() === 'crypto';
}
function externalOwner(checker, sym) {
  if (sym && sym.flags & ts.SymbolFlags.Alias) sym = checker.getAliasedSymbol(sym);
  const parent = sym && sym.parent;
  if (!parent) return undefined;
  const ident = n => (n && /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(n)) ? n : undefined;
  if (parent.flags & (ts.SymbolFlags.Class | ts.SymbolFlags.Interface)) return ident(parent.getName());
  if (parent.flags & (ts.SymbolFlags.ObjectLiteral | ts.SymbolFlags.TypeLiteral)) {
    const d = parent.declarations && parent.declarations[0];
    const holder = d && d.parent;
    if (holder && (ts.isVariableDeclaration(holder) || ts.isTypeAliasDeclaration(holder)) && holder.name && ts.isIdentifier(holder.name)) return ident(holder.name.text);
  }
  return undefined;
}
function declInfo(checker, sym) {
  if (sym && sym.flags & ts.SymbolFlags.Alias) sym = checker.getAliasedSymbol(sym);
  if (!sym || !sym.declarations || !sym.declarations.length) return undefined;
	const decl = primaryDecl(sym);
  if (ts.isVariableDeclaration(decl) && decl.initializer &&
      (ts.isArrowFunction(decl.initializer) || ts.isFunctionExpression(decl.initializer)) &&
      hasCallableAncestor(decl)) return undefined;
  const sf = decl.getSourceFile();
  const name = sym.getName && sym.getName();
  if (!sf || !name || name === '__function') return undefined;
  const r = rel(sf.fileName);
  if (r.startsWith('..') || path.isAbsolute(r)) return undefined;
  const line = sf.getLineAndCharacterOfPosition(decl.getStart(sf)).line + 1;
  return {file: r, name, line};
}
function currentName(sf, stack) {
  for (let i = stack.length - 1; i >= 0; i--) {
    const n = stack[i];
    let name = undefined;
    if ((ts.isFunctionDeclaration(n) || ts.isClassDeclaration(n) || ts.isInterfaceDeclaration(n) || ts.isTypeAliasDeclaration(n)) && n.name) name = n.name.text;
    else if (ts.isMethodDeclaration(n) && n.name && (ts.isIdentifier(n.name) || ts.isPrivateIdentifier(n.name))) name = n.name.text;
	else if (ts.isConstructorDeclaration(n)) name = 'constructor';
	else if ((ts.isGetAccessor(n) || ts.isSetAccessor(n)) && n.name && (ts.isIdentifier(n.name) || ts.isPrivateIdentifier(n.name))) name = n.name.text;
    else if (ts.isPropertyDeclaration(n) && n.name && ts.isIdentifier(n.name) && n.initializer &&
             (ts.isArrowFunction(n.initializer) || ts.isFunctionExpression(n.initializer))) name = n.name.text;
    else if (ts.isVariableDeclaration(n) && n.name && ts.isIdentifier(n.name) && n.initializer &&
	         (ts.isArrowFunction(n.initializer) || ts.isFunctionExpression(n.initializer))) {
	  // A named function value at module scope is a Grove symbol. Inside a
	  // method/function it is a closure; attribute its calls to the enclosing
	  // declaration. Falling back by its local name can otherwise bind to an
	  // unrelated method with the same name (for example a local onClose arrow
	  // becoming Socket.onClose).
	  let nested = false;
	  for (let j = i - 1; j >= 0; j--) {
	    if (isCallableNode(stack[j])) {
	      nested = true;
	      break;
	    }
	  }
	  if (!nested) name = n.name.text;
	}
    else if (ts.isVariableDeclaration(n) && n.name && ts.isIdentifier(n.name) && n.initializer) {
	  // zod: export const ZodType = core.$constructor("ZodType", (inst) => {...})
	  // is the ZodType symbol; code in its initializer belongs to it (Go side
	  // falls back to <top-level> when no symbol carries the name).
	  let nested = false;
	  for (let j = i - 1; j >= 0; j--) { if (isCallableNode(stack[j])) { nested = true; break; } }
	  if (!nested) name = n.name.text;
	}
    if (name) {
      // fn: the function the name declares, whose parameters an argument
      // can come from (argValue).
      const fn = ts.isFunctionLike(n) ? n
        : (n.initializer && (ts.isArrowFunction(n.initializer) || ts.isFunctionExpression(n.initializer))) ? n.initializer : undefined;
      return {name, line: sf.getLineAndCharacterOfPosition(n.getStart(sf)).line + 1, fn};
    }
  }
  // No named declaration encloses this node: module code, or an anonymous
  // callback at module level (describe/it bodies in tests). Grove indexes
  // that as the file's <top-level> symbol, spanning the whole file.
  return {name: '<top-level>', line: 1};
}
// collectDecls reports the declarations of a file the compiler parsed, in
// Grove's naming, for compiler-declared symbols (the Go side drops every one
// the parser already indexed): class expressions and their members (an
// unnamed one is <anonymous@line:col>, as javac's), declarations nested in
// function bodies, and the bodyless members of an ambient 'declare class'.
// typeorm (2026-10-12): 'new (class implements ContainerInterface { get() })()'
// left ContainerInterface.get's one implementation out of every index.
// Overload signatures and object-literal methods are skipped, as the parser
// skips them.
function collectDecls(sf) {
  const file = rel(sf.fileName);
  const pos = p => sf.getLineAndCharacterOfPosition(p);
  const line = p => pos(p).line + 1;
  const ident = n => n && (ts.isIdentifier(n) || ts.isPrivateIdentifier(n)) ? n.text : '';
  const overload = (n, siblings) => !n.body && (siblings || []).some(m => m !== n && m.kind === n.kind && m.body &&
    (ts.isConstructorDeclaration(n) || ident(m.name) === ident(n.name)));
  const join = (scope, name) => scope ? scope + '.' + name : name;
  function emit(n, kind, name, scope, parent, local, extra) {
    const d = {f: file, k: kind, n: name, q: join(scope, name), p: parent, s: line(n.getStart(sf)), e: line(n.end)};
    if (local) d.mods = ['local'];
    decls.push(Object.assign(d, extra || {}));
  }
  function heritage(n) {
    return (n.heritageClauses || []).map(h => (h.token === ts.SyntaxKind.ExtendsKeyword ? 'extends ' : 'implements ') +
      h.types.map(t => t.expression.getText(sf)).join(', ')).join(' ');
  }
  function classLike(n, scope, parent, local) {
    let name = ident(n.name), extra;
    if (!name) {
      const at = pos(n.getStart(sf));
      name = '<anonymous@' + (at.line + 1) + ':' + (at.character + 1) + '>';
      extra = {mods: local ? ['local', 'anonymous'] : ['anonymous']};
    }
    const h = heritage(n);
    extra = Object.assign(extra || {}, {sig: 'class ' + name + (h ? ' ' + h : '')});
    emit(n, 'class', name, scope, parent, local, extra);
    const q = join(scope, name);
    for (const m of n.members) {
      if ((ts.isMethodDeclaration(m) || ts.isConstructorDeclaration(m)) && overload(m, n.members)) continue;
      let mname = '', kind = 'method';
      if (ts.isConstructorDeclaration(m)) { mname = 'constructor'; kind = 'constructor'; }
      else if (ts.isMethodDeclaration(m) || ts.isGetAccessor(m) || ts.isSetAccessor(m)) mname = ident(m.name);
      else if (ts.isPropertyDeclaration(m)) { mname = ident(m.name); kind = 'field'; }
      if (!mname) { walk(m, q, name, local); continue; }
      emit(m, kind, mname, q, name, local);
      walk(m, join(q, mname), mname, local || !!m.body);
    }
  }
  function walk(n, scope, parent, local) {
    ts.forEachChild(n, c => {
      if (ts.isClassDeclaration(c) || ts.isClassExpression(c)) return classLike(c, scope, parent, local);
      if (ts.isInterfaceDeclaration(c)) {
        emit(c, 'interface', c.name.text, scope, parent, local);
        const q = join(scope, c.name.text);
        for (const m of c.members) {
          const mname = ident(m.name);
          if (!mname) continue;
          if (ts.isMethodSignature(m)) emit(m, 'method', mname, q, c.name.text, local, {ann: ['declaration']});
          else if (ts.isPropertySignature(m)) emit(m, 'field', mname, q, c.name.text, local);
        }
        return;
      }
      if (ts.isEnumDeclaration(c)) return emit(c, 'enum', c.name.text, scope, parent, local);
      if (ts.isTypeAliasDeclaration(c)) return emit(c, 'type', c.name.text, scope, parent, local);
      if (ts.isFunctionDeclaration(c) && c.name) {
        if (overload(c, c.parent.statements)) return;
        emit(c, 'function', c.name.text, scope, parent, local);
        return walk(c, join(scope, c.name.text), c.name.text, local || !!c.body);
      }
      if (ts.isModuleDeclaration(c) && ts.isIdentifier(c.name)) return walk(c, join(scope, c.name.text), c.name.text, local);
      if (ts.isVariableDeclaration(c) && ts.isIdentifier(c.name) && c.initializer &&
          (ts.isArrowFunction(c.initializer) || ts.isFunctionExpression(c.initializer))) {
        return walk(c, join(scope, c.name.text), c.name.text, true);
      }
      if (ts.isFunctionLike(c) && c.body) return walk(c, scope, parent, true);
      walk(c, scope, parent, local);
    });
  }
  walk(sf, '', '', false);
}
function visit(checker, options, host, sf, node, stack) {
	if (ts.isCallExpression(node) && node.arguments.length > 0 && ts.isStringLiteralLike(node.arguments[0])) {
	  const expr = node.expression;
	  if ((ts.isIdentifier(expr) && expr.text === 'require') || expr.kind === ts.SyntaxKind.ImportKeyword) {
	    addModuleEdge(node.arguments[0].text, sf.fileName, rel(sf.fileName), options, host);
	  }
	}
  const enclosing = currentName(sf, stack);
  const fromName = enclosing && enclosing.name;
  const fromLine = enclosing && enclosing.line;
  if (fromName && ts.isNewExpression(node)) {
    // new Box(): constructing another package's class. In-project
    // construction is left to the passes that already handle it.
    const expr = ts.isPropertyAccessExpression(node.expression) ? node.expression.name : node.expression;
    const sym = checker.getSymbolAtLocation(expr);
    const ext = externalName(checker, sym);
    const extPkg = ext && (ts.isIdentifier(expr) || ts.isPrivateIdentifier(expr)) ? externalPackage(checker, sym) : undefined;
    if (extPkg) {
      const at = sf.getLineAndCharacterOfPosition(expr.getStart(sf));
      const use = {from: rel(sf.fileName), fromName, fromLine, ext, extPkg, line: at.line + 1, col: at.character + 1};
      if (extPkg.startsWith('node:') && node.arguments) use.args = node.arguments.map(a => argValue(checker, a, enclosing.fn));
      const extDir = declaringCopy(checker, sym, sf.fileName, extPkg);
      if (extDir) use.extDir = extDir;
      const key = JSON.stringify(use);
      if (!extKeys.has(key)) { extKeys.add(key); exts.push(use); }
    }
  }
  if (fromName && ts.isCallExpression(node)) {
    const expr = ts.isPropertyAccessExpression(node.expression) ? node.expression.name : node.expression;
    let sym = checker.getSymbolAtLocation(expr);
    if (!sym && ts.isPropertyAccessExpression(node.expression)) sym = laterRequiredMember(checker, node.expression);
    const ext = externalName(checker, sym);
    const target = ext ? undefined : declInfo(checker, sym);
    if (ext && (ts.isIdentifier(expr) || ts.isPrivateIdentifier(expr))) {
      // Declared outside the project (TypeScript's libs, node_modules): no
      // edge, but grove drops a name-based guess at this position.
      const at = sf.getLineAndCharacterOfPosition(expr.getStart(sf));
      const call = {from: rel(sf.fileName), fromName, fromLine, ext, line: at.line + 1, col: at.character + 1};
      const extPkg = externalPackage(checker, sym);
      if (extPkg) {
        call.extPkg = extPkg;
        const extDir = declaringCopy(checker, sym, sf.fileName, extPkg);
        if (extDir) call.extDir = extDir;
        const owner = externalOwner(checker, sym);
        if (owner) call.extOwner = owner;
        if (extPkg.startsWith('node:')) call.args = node.arguments.map(a => argValue(checker, a, enclosing.fn));
      }
      const key = JSON.stringify(call);
      if (!callKeys.has(key)) { callKeys.add(key); calls.push(call); }
    }
    if (target) {
      const call = {from: rel(sf.fileName), fromName, fromLine, to: target.file, toName: target.name, toLine: target.line};
      // The called name's position (1-based line, UTF-16 column), only when
      // the callee is a name: a computed callee's start is not the token.
      if (ts.isIdentifier(expr) || ts.isPrivateIdentifier(expr)) {
        const at = sf.getLineAndCharacterOfPosition(expr.getStart(sf));
        call.line = at.line + 1;
        call.col = at.character + 1;
      }
      const key = JSON.stringify(call);
      if (!callKeys.has(key)) { callKeys.add(key); calls.push(call); }
    }
  }
  if (fromName && (ts.isTypeReferenceNode(node) || ts.isExpressionWithTypeArguments(node))) {
    const typeNode = ts.isTypeReferenceNode(node) ? node.typeName : node.expression;
    const nameNode = ts.isQualifiedName(typeNode) ? typeNode.right : typeNode;
    const typeSym = checker.getSymbolAtLocation(nameNode);
    const target = declInfo(checker, typeSym);
    if (target) {
      const typeUse = {from: rel(sf.fileName), fromName, fromLine, to: target.file, toName: target.name, toLine: target.line};
      // A class's or interface's own extends/implements clause: the checker
      // resolved the base through any alias (hono's 'export { Hono as
      // HonoBase }'), which a name-based heritage edge cannot follow.
      const clause = ts.isExpressionWithTypeArguments(node) && node.parent && ts.isHeritageClause(node.parent) ? node.parent : undefined;
      const owner = clause && clause.parent;
      if (owner && (ts.isClassDeclaration(owner) || ts.isInterfaceDeclaration(owner)) && owner.name && owner.name.text === fromName) {
        typeUse.heritage = clause.token === ts.SyntaxKind.ExtendsKeyword ? 'extends' : 'implements';
      }
      const key = JSON.stringify(typeUse);
      if (!typeKeys.has(key)) { typeKeys.add(key); types.push(typeUse); }
    } else if (ts.isIdentifier(nameNode)) {
      // A type another package declares: an annotation, or the class or
      // interface a project type extends or implements.
      const ext = externalName(checker, typeSym);
      const extPkg = ext ? externalPackage(checker, typeSym) : undefined;
      if (extPkg) {
        const at = sf.getLineAndCharacterOfPosition(nameNode.getStart(sf));
        const use = {from: rel(sf.fileName), fromName, fromLine, ext, extPkg, line: at.line + 1, col: at.character + 1};
        const extDir = declaringCopy(checker, typeSym, sf.fileName, extPkg);
        if (extDir) use.extDir = extDir;
        const key = JSON.stringify(use);
        if (!extKeys.has(key)) { extKeys.add(key); exts.push(use); }
      }
    }
  }
  if (fromName && ts.isIdentifier(node) && isValueReference(node)) {
    // A value another package exports, read through an imported binding
    // (a constant, an object, a function passed rather than called).
    // Calls and types are recorded above. In { randomUUID } the name is
    // the object's property: the value read is the binding of that name.
    const sym = ts.isShorthandPropertyAssignment(node.parent) && node.parent.name === node
      ? checker.getShorthandAssignmentValueSymbol(node.parent) : checker.getSymbolAtLocation(node);
    const ext = sym && externalName(checker, sym);
    const extPkg = ext ? externalPackage(checker, sym) : undefined;
    if (extPkg) {
      const at = sf.getLineAndCharacterOfPosition(node.getStart(sf));
      const use = {from: rel(sf.fileName), fromName, fromLine, ext, extPkg, line: at.line + 1, col: at.character + 1};
      const extDir = declaringCopy(checker, sym, sf.fileName, extPkg);
      if (extDir) use.extDir = extDir;
      const key = JSON.stringify(use);
      if (!extKeys.has(key)) { extKeys.add(key); exts.push(use); }
    }
  }
  if (fromName && ts.isPropertyAccessExpression(node) && ts.isIdentifier(node.name) &&
      !((ts.isCallExpression(node.parent) || ts.isNewExpression(node.parent)) && node.parent.expression === node)) {
    // A member of an object Node's own modules declare, read or written
    // (key.asymmetricKeyType, crypto.subtle): a capability record. Other
    // packages' members are not recorded as read.
    const sym = checker.getSymbolAtLocation(node.name);
    const ext = sym && externalName(checker, sym);
    const extPkg = ext ? externalPackage(checker, sym) : undefined;
    if (extPkg && extPkg.startsWith('node:')) {
      const at = sf.getLineAndCharacterOfPosition(node.name.getStart(sf));
      const use = {from: rel(sf.fileName), fromName, fromLine, ext, extPkg, line: at.line + 1, col: at.character + 1};
      const owner = externalOwner(checker, sym);
      if (owner) use.extOwner = owner;
      const key = JSON.stringify(use);
      if (!extKeys.has(key)) { extKeys.add(key); exts.push(use); }
    }
  }
  if (fromName) {
    let target, write = false, nameNode;
    if (ts.isPropertyAccessExpression(node) &&
        !(ts.isCallExpression(node.parent) && node.parent.expression === node)) {
      target = memberDeclInfo(checker, checker.getSymbolAtLocation(node.name));
      write = isWriteTarget(node);
      nameNode = node.name;
    } else if ((ts.isPropertyAssignment(node) || ts.isShorthandPropertyAssignment(node) || ts.isMethodDeclaration(node)) &&
               node.parent && ts.isObjectLiteralExpression(node.parent) && node.name &&
               (ts.isIdentifier(node.name) || ts.isStringLiteral(node.name))) {
      // An object literal's property counts as the member of the type it
      // is checked against: { append: true } passed to a SetHeadersOptions
      // parameter, { remote: {...} } returned as ConnInfo.
      // A union contextual type lists its members in type creation order,
      // which depends on the files the program checked first: take the
      // member declaring the property that comes first by file and line,
      // so scoped and full runs agree.
      const ct = checker.getContextualType(node.parent);
      if (ct) {
        for (const t of (ct.isUnion && ct.isUnion() ? ct.types : [ct])) {
          const p = checker.getPropertyOfType(checker.getApparentType(t), node.name.text);
          const info = p && memberDeclInfo(checker, p);
          if (info && (!target || info.file < target.file || (info.file === target.file && info.line < target.line))) target = info;
        }
      }
      write = true;
      nameNode = node.name;
    }
    else if (ts.isIndexedAccessTypeNode(node) && ts.isLiteralTypeNode(node.indexType) &&
             ts.isStringLiteral(node.indexType.literal)) {
      // Router<T>['match'] names the member as a type.
      const objType = checker.getTypeFromTypeNode(node.objectType);
      const p = objType && checker.getPropertyOfType(checker.getApparentType(objType), node.indexType.literal.text);
      if (p) target = memberDeclInfo(checker, p);
      nameNode = node.indexType.literal;
    }
    if (target) {
      const m = {from: rel(sf.fileName), fromName, fromLine, to: target.file, toName: target.name, toLine: target.line, write};
      // The member name's position (1-based line, UTF-16 column; inside the
      // quotes for Router<T>['match']), so a rename lists the token.
      if (nameNode) {
        const at = sf.getLineAndCharacterOfPosition(nameNode.getStart(sf));
        m.line = at.line + 1;
        m.col = at.character + 1 + (ts.isStringLiteral(nameNode) ? 1 : 0);
      }
      const key = JSON.stringify(m);
      if (!memberKeys.has(key)) { memberKeys.add(key); members.push(m); }
    }
  }
  const next = stack.concat(node);
  ts.forEachChild(node, child => visit(checker, options, host, sf, child, next));
}
// laterRequiredMember resolves x.f where x is declared without a module
// and given one later: var _crypto = null; ... _crypto = require('crypto').
// The checker types such a variable as any in JavaScript, so x.f has no
// symbol. Every assignment of x must require the same module.
const laterRequired = new Map();
function laterRequiredMember(checker, access) {
  const obj = access.expression;
  if (!ts.isIdentifier(obj)) return undefined;
  const vsym = checker.getSymbolAtLocation(obj);
  if (!vsym || !vsym.valueDeclaration || !ts.isVariableDeclaration(vsym.valueDeclaration)) return undefined;
  const decl = vsym.valueDeclaration;
  if (decl.initializer && decl.initializer.kind !== ts.SyntaxKind.NullKeyword &&
      !(ts.isIdentifier(decl.initializer) && decl.initializer.text === 'undefined')) return undefined;
  let mod = laterRequired.get(vsym);
  if (mod === undefined) {
    mod = null;
    let spec = undefined, ok = true;
    const walk = n => {
      if (!ok) return;
      if (ts.isBinaryExpression(n) && n.operatorToken.kind === ts.SyntaxKind.EqualsToken && ts.isIdentifier(n.left) &&
          checker.getSymbolAtLocation(n.left) === vsym) {
        const r = n.right;
        if (ts.isCallExpression(r) && ts.isIdentifier(r.expression) && r.expression.text === 'require' &&
            r.arguments.length === 1 && ts.isStringLiteralLike(r.arguments[0]) &&
            (spec === undefined || spec.text === r.arguments[0].text)) {
          spec = r.arguments[0];
        } else {
          ok = false;
        }
      }
      ts.forEachChild(n, walk);
    };
    walk(decl.getSourceFile());
    if (ok && spec) {
      const m = checker.getSymbolAtLocation(spec);
      if (m) mod = m;
    }
    laterRequired.set(vsym, mod);
  }
  if (!mod) return undefined;
  return checker.tryGetMemberInModuleExports(access.name.text, mod);
}
// isValueReference: an identifier read as a value, not a declaration,
// an import or export specifier, a callee (calls are recorded on their
// own), a property name, or a type.
function isValueReference(node) {
  const p = node.parent;
  if (!p) return false;
  if (ts.isImportSpecifier(p) || ts.isImportClause(p) || ts.isNamespaceImport(p) || ts.isImportEqualsDeclaration(p) ||
      ts.isExportSpecifier(p) || ts.isExportAssignment(p)) return false;
  if ((ts.isCallExpression(p) || ts.isNewExpression(p)) && p.expression === node) return false;
  if (ts.isTaggedTemplateExpression(p) && p.tag === node) return false;
  if (ts.isPropertyAccessExpression(p) && p.name === node) return false;
  if (ts.isQualifiedName(p) || ts.isTypeReferenceNode(p) || ts.isExpressionWithTypeArguments(p)) return false;
  if ((ts.isVariableDeclaration(p) || ts.isParameter(p) || ts.isFunctionDeclaration(p) || ts.isClassDeclaration(p) ||
       ts.isPropertyAssignment(p) || ts.isPropertyDeclaration(p) || ts.isMethodDeclaration(p) || ts.isBindingElement(p) ||
       ts.isInterfaceDeclaration(p) || ts.isTypeAliasDeclaration(p) || ts.isEnumDeclaration(p) || ts.isEnumMember(p) ||
       ts.isPropertySignature(p) || ts.isMethodSignature(p) || ts.isLabeledStatement(p)) && p.name === node) return false;
  if (ts.isJsxOpeningElement(p) || ts.isJsxSelfClosingElement(p) || ts.isJsxClosingElement(p) || ts.isJsxAttribute(p)) return false;
  // const { createHash: h } = require("crypto"): CommonJS's import, as
  // the shorthand form is. A nested pattern (constants: { X }) reads.
  if (ts.isBindingElement(p) && p.propertyName === node && ts.isIdentifier(p.name) && ts.isObjectBindingPattern(p.parent) &&
      ts.isVariableDeclaration(p.parent.parent) && p.parent.parent.initializer && ts.isCallExpression(p.parent.parent.initializer) &&
      ts.isIdentifier(p.parent.parent.initializer.expression) && p.parent.parent.initializer.expression.text === "require") return false;
  return true;
}
// memberDeclInfo is declInfo restricted to members: a property, accessor or
// method declared on a class, interface, or object type -- never a local.
function memberDeclInfo(checker, sym) {
  if (!sym || !sym.declarations || !sym.declarations.length) return undefined;
  const d = primaryDecl(sym);
  const owner = d && d.parent;
  if (!owner || !(ts.isClassLike(owner) || ts.isInterfaceDeclaration(owner) || ts.isTypeLiteralNode(owner))) return undefined;
  return declInfo(checker, sym);
}
function isWriteTarget(node) {
  const p = node.parent;
  if (!p) return false;
  if (ts.isBinaryExpression(p) && p.left === node &&
      p.operatorToken.kind >= ts.SyntaxKind.FirstAssignment && p.operatorToken.kind <= ts.SyntaxKind.LastAssignment) return true;
  return (ts.isPrefixUnaryExpression(p) || ts.isPostfixUnaryExpression(p)) &&
         (p.operator === ts.SyntaxKind.PlusPlusToken || p.operator === ts.SyntaxKind.MinusMinusToken);
}
// Import resolution does not require a Program. Resolve it for every indexed
// input using that file's nearest project options, even if a broken config
// leaves the file outside the Program; call/type resolution below still makes
// the distinction visible in diagnostics.
for (const relPath of inputFiles) {
  const abs = path.resolve(root, relPath);
  const source = ts.sys.readFile(abs);
  if (!source) continue;
  const project = projectForFile(abs);
  if (!project) continue;
  const options = project.parsed.options;
  const host = projectHost(project);
  const sf = ts.createSourceFile(abs, source, options.target || ts.ScriptTarget.Latest, false);
  for (const stmt of sf.statements) {
    let spec = undefined;
    if (ts.isImportDeclaration(stmt) || ts.isExportDeclaration(stmt)) {
      spec = stmt.moduleSpecifier && stmt.moduleSpecifier.text;
    } else if (ts.isImportEqualsDeclaration(stmt) && ts.isExternalModuleReference(stmt.moduleReference)) {
      spec = stmt.moduleReference.expression && stmt.moduleReference.expression.text;
    }
	if (spec) addModuleEdge(spec, abs, relPath, options, host);
  }
}
// Incremental run: walk only the changed files' directories and those of
// files importing them (the import graph above), and skip programs that hold
// none of them. Every other directory's stored compiler facts carry forward
// (the analyzer reports scopedDirs as a partial run).
function relDir(r) { const i = r.lastIndexOf('/'); return i >= 0 ? r.slice(0, i) : '.'; }
const changedRel = req.changed || null;
let visitDirs = null;
if (Array.isArray(changedRel) && changedRel.length > 0) {
  // Importers transitively: a type reaches a file through a barrel's
  // re-export (test/index.ts imports ../lib, which re-exports the edited
  // in-memory-adapter.ts) or a value an intermediate module hands on.
  const importersOf = new Map();
  for (const e of edges) {
    if (!importersOf.has(e.to)) importersOf.set(e.to, []);
    importersOf.get(e.to).push(e.from);
  }
  const reached = new Set(changedRel);
  const queue = [...changedRel];
  while (queue.length > 0) {
    for (const from of importersOf.get(queue.pop()) || []) {
      if (!reached.has(from)) { reached.add(from); queue.push(from); }
    }
  }
  const dirs = new Set([...reached].map(relDir));
  const inScope = inputFiles.filter(f => dirs.has(relDir(f))).length;
  if (2 * inScope <= inputFiles.length) visitDirs = dirs;
}
function inVisitScope(abs) { return visitDirs === null || visitDirs.has(relDir(rel(abs))); }
const loadedFiles = new Set();
const timing = {programMs: 0, visitMs: 0};
let solutionConfigs = 0;
const built = new Map();
function buildProgram(project) {
  if (built.has(project.cfg)) return built.get(project.cfg);
  const parsed = project.parsed;
  const host = projectHost(project);
  const began = Date.now();
  announceProject(rel(project.cfg), parsed.fileNames.length);
  const program = ts.createProgram({rootNames: parsed.fileNames, options: parsed.options,
    projectReferences: parsed.projectReferences, host, oldProgram: STATE.programs.get(project.cfg)});
  STATE.programs.set(project.cfg, program);
  timing.programMs += Date.now() - began;
  built.set(project.cfg, program);
  return program;
}
// Declaration-shape narrowing (resident worker only). An importer can only
// observe what a file declares: its top-level declarations' types (inferred
// return types included), class/interface members, enum values, and its
// imports/exports/namespaces. When every changed file is TypeScript and that
// shape is identical before and after the edit, importers' compiler facts
// cannot change: walk only the changed files' directories and carry the rest.
if (req.warm) {
  for (const project of configs) if (project.parsed.fileNames.length > 0) buildProgram(project);
  return {warm: true, files: 0, configs: configs.length, timing, edges: [], calls: [], types: [], exts: [], members: []};
}
let narrowed = false;
if (visitDirs !== null && Array.isArray(changedRel) && changedRel.length > 0 && !req.fileSetChanged &&
    changedRel.every(f => /\.(ts|tsx|mts|cts)$/.test(f) && !/\.d\.[cm]?ts$/.test(f))) {
  const oldShapes = changedRel.map(f => shapeIn([...STATE.programs.values()], path.resolve(root, f)));
  if (oldShapes.every(x => x !== null)) {
    const owners = configs.filter(p => p.parsed.fileNames.length > 0 &&
      changedRel.some(f => p.parsed.fileNames.some(n => path.resolve(n) === path.resolve(root, f))));
    const fresh = owners.map(buildProgram);
    const newShapes = changedRel.map(f => shapeIn(fresh, path.resolve(root, f)));
    if (newShapes.every((x, k) => x !== null && x === oldShapes[k])) {
      visitDirs = new Set(changedRel.map(relDir));
      narrowed = true;
    }
  }
}
// visitProject is a function of its own so that its program and checker are
// unreachable once it returns: as locals of the loop below they stayed in
// the frame while the next project's program was built, and two programs
// were live at once.
function visitProject(project) {
  const parsed = project.parsed;
  const host = projectHost(project);
  const program = buildProgram(project);
  const checker = program.getTypeChecker();
  laterRequired.clear();
  began = Date.now();
  for (const sf of program.getSourceFiles()) {
    if (sf.isDeclarationFile || !input.has(path.resolve(sf.fileName)) || !inVisitScope(sf.fileName)) continue;
    loadedFiles.add(path.resolve(sf.fileName));
    // The checker's memory grows during the walk, not while the program is
    // built, so the cache is also looked at here.
    shedSourceFiles(SHED_BUILDING);
    visit(checker, parsed.options, host, sf, sf, []);
    collectDecls(sf);
  }
  timing.visitMs += Date.now() - began;
}
for (const project of configs) {
  const parsed = project.parsed;
  if (parsed.fileNames.length === 0) {
    if ((parsed.projectReferences || []).length > 0) solutionConfigs++;
    continue;
  }
  if (visitDirs !== null && !parsed.fileNames.some(f => inVisitScope(f))) continue;
  visitProject(project);
  releaseProject(project, project.cfg, built);
}
// Files no config includes (hono's benchmarks/*.mts outside tsconfig's
// include) get an inferred project, as tsserver does for an open file: the
// nearest config's compiler options, the uncovered files as roots. Imports
// into the main project still resolve, so their calls land on its
// declarations. Before this, such files were never visited.
const uncovered = [...input].filter(abs => !loadedFiles.has(abs) && inVisitScope(abs) &&
  /\.[cm]?[jt]sx?$/.test(abs) && !/\.d\.[cm]?ts$/.test(abs) &&
  !abs.split(path.sep).includes('node_modules'));
let inferredFiles = 0;
if (uncovered.length > 0) {
  const groups = new Map();
  for (const abs of uncovered) {
    const cfg = nearestConfig(abs);
    const key = cfg ? path.resolve(cfg) : '';
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(abs);
  }
  // A function of its own, like visitProject: its program must be
  // unreachable before the next one is built.
  const visitInferred = (key, files) => {
    const base = key ? configByPath.get(key) : undefined;
    // Plain JavaScript with no config resolves as Node does (node10): under
    // Bundler a destructured require('crypto') in a .js file binds to the
    // local declaration, not to @types/node, so no call reached its module.
    const plainJS = !base && files.every(f => /\.[cm]?jsx?$/.test(f));
    const options = Object.assign({}, base ? base.parsed.options : plainJS ? {
      target: ts.ScriptTarget.ESNext, module: ts.ModuleKind.CommonJS,
      moduleResolution: ts.ModuleResolutionKind.Node10 || ts.ModuleResolutionKind.NodeJs,
      esModuleInterop: true, jsx: ts.JsxEmit.Preserve,
    } : {
      target: ts.ScriptTarget.ESNext, module: ts.ModuleKind.ESNext,
      moduleResolution: ts.ModuleResolutionKind.Bundler || ts.ModuleResolutionKind.NodeJs,
      esModuleInterop: true, jsx: ts.JsxEmit.Preserve,
    }, {allowJs: true, noEmit: true, skipLibCheck: true});
    // Node's types from beside an external typescript, when the project
    // installed none of its own.
    if (plainJS && process.env.GROVE_TS_TYPES && !fs.existsSync(path.join(rootAbs, 'node_modules', '@types', 'node'))) {
      options.typeRoots = [path.join(rootAbs, 'node_modules', '@types'), process.env.GROVE_TS_TYPES];
    }
    const project = {cfg: key || path.join(rootAbs, 'tsconfig.json'),
      parsed: {options, fileNames: files, projectReferences: base ? base.parsed.projectReferences : undefined}};
    const host = projectHost(project);
    if (!base) {
      // No config: type packages (@types/node) are found from the project's
      // directory, as tsserver's inferred project does, not from wherever
      // this process runs (a neutral directory in untrusted mode).
      const dir = path.dirname(project.cfg);
      host.getCurrentDirectory = () => dir;
    }
    announceProject('inferred:' + rel(project.cfg), files.length);
    const program = ts.createProgram({rootNames: files, options, projectReferences: project.parsed.projectReferences, host,
      oldProgram: STATE.programs.get('inferred:' + project.cfg)});
    STATE.programs.set('inferred:' + project.cfg, program);
    const checker = program.getTypeChecker();
    laterRequired.clear();
    const roots = new Set(files);
    for (const sf of program.getSourceFiles()) {
      const abs = path.resolve(sf.fileName);
      if (sf.isDeclarationFile || !roots.has(abs) || loadedFiles.has(abs)) continue;
      loadedFiles.add(abs);
      inferredFiles++;
      shedSourceFiles(SHED_BUILDING);
      visit(checker, options, host, sf, sf, []);
      collectDecls(sf);
    }
    return project;
  };
  for (const [key, files] of groups) {
    const project = visitInferred(key, files);
    releaseProject(project, 'inferred:' + project.cfg, null);
  }
}
return {files: loadedFiles.size, configs: configs.length, solutionConfigs, inferredFiles, timing, narrowed,
  scopedDirs: visitDirs === null ? null : [...visitDirs], cacheSheds: STATE.sheds,
  configErrors, unresolved: [...unresolved].sort(), edges, calls, types, exts, members, decls};
}
if (process.env.GROVE_TS_WORKER === '1') {
  const rl = require('readline').createInterface({input: process.stdin, crlfDelay: Infinity});
  rl.on('line', line => {
    let out;
    try {
      const req = JSON.parse(line);
      if (req.reset) { STATE.sourceFiles.clear(); STATE.programs.clear(); }
      out = analyze(req);
      out.rss = process.memoryUsage().rss;
    } catch (e) {
      out = {error: String(e && e.stack || e)};
    }
    process.stdout.write('@@GROVE_TS_PAYLOAD@@' + JSON.stringify(out) + '\n');
  });
  rl.on('close', () => process.exit(0));
} else {
  const out = analyze(JSON.parse(fs.readFileSync(process.env.GROVE_TS_REQUEST, 'utf8')));
  process.stdout.write("\n@@GROVE_TS_PAYLOAD@@");
  console.log(JSON.stringify(out));
}
`

// WarmTSWorker builds the TypeScript programs of a resident engine's worker
// in the background, so the session's first edit already has previous
// programs to reuse and a declaration shape to compare against (without it
// the first edit after startup re-walked every importer: typeorm 5.5s vs
// 2.2s). It is a no-op when workers are off or the repo has no TS/JS files.
func WarmTSWorker(ctx context.Context, root string, files []string) {
	root = rootKey(root) // as the index run names it
	if !tsWorkerEnabled() {
		return
	}
	var ts []string
	for _, f := range files {
		switch strings.ToLower(filepath.Ext(f)) {
		case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
			ts = append(ts, f)
		}
	}
	if len(ts) == 0 {
		return
	}
	dir := root
	if untrustedMode(root) {
		dir = neutralNodeCWD(root)
	}
	request, err := jsonMarshal(map[string]any{"root": root, "files": files, "warm": true})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	module, _, _ := tsModuleFor(root)
	_, _ = tsWorkerFor(root, dir, module).call(ctx, request)
}

// jsIdentifierName reports a plain JS identifier: the only external names a
// call position can carry. TypeScript names a module symbol by its quoted
// absolute path, which must never reach the stored markers.
func jsIdentifierName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		ok := r == '_' || r == '$' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9'
		if !ok {
			return false
		}
	}
	return true
}

// jsRefMarks routes a reference by package: Node's own modules ("node:")
// are the platform, recorded only when on the capability allowlist; every
// other package is an external reference.
type jsRefMarks struct{ ext, cap, copies, args resolvedMarks }

// argsOf records a capability call's constant arguments
// (core.EdgeCapabilityArg).
func (m jsRefMarks) argsOf(caller, key string, args []string, line, col int) {
	if strings.HasPrefix(key, "npm:node:") && core.CapabilityKey(key) {
		m.args.add(caller, core.CapabilityArgKey(key, args), line, col)
	}
}

// copyOf records, for a reference whose declaring copy is not the one
// Node's resolution loads from the calling file, that copy's directory
// (core.EdgeExternalCopy: "key=dir@line:col").
func (m jsRefMarks) copyOf(caller, key, dir string, line, col int) {
	if dir != "" && !strings.ContainsAny(dir, ",@=") {
		m.copies.add(caller, key+"="+dir, line, col)
	}
}

func (m jsRefMarks) add(caller, key string, line, col int) {
	if strings.HasPrefix(key, "npm:node:") {
		if core.CapabilityKey(key) {
			m.cap.add(caller, key, line, col)
		}
		return
	}
	m.ext.add(caller, key, line, col)
}
