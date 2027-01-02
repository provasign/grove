package native

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/provasign/grove/internal/core"
)

type rustAnalyzer struct{}

func (rustAnalyzer) Name() string { return "rust" }

func (rustAnalyzer) Languages() []string { return []string{"rust"} }

// Budget: an edit to a file holding macro-generated items re-runs
// rust-analyzer over the whole workspace (tokio: ~11s), well past the
// default incremental budget; a pass killed there would drop those items.
func (rustAnalyzer) Budget(int) time.Duration { return 3 * time.Minute }

func (rustAnalyzer) Available(_ context.Context, root string) Availability {
	if !anyFile(root, "Cargo.toml") {
		return Availability{Reason: "no Cargo.toml"}
	}
	if !commandExists("cargo") {
		return Availability{Reason: "cargo executable not found"}
	}
	return Availability{Available: true}
}

type cargoMetadata struct {
	Packages []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Targets []struct {
			SrcPath string   `json:"src_path"`
			Kind    []string `json:"kind"`
		} `json:"targets"`
		Dependencies []struct {
			Name string `json:"name"`
		} `json:"dependencies"`
	} `json:"packages"`
	Resolve *struct {
		Nodes []struct {
			ID   string `json:"id"`
			Deps []struct {
				Pkg string `json:"pkg"`
			} `json:"deps"`
		} `json:"nodes"`
	} `json:"resolve"`
}

// cargoMetadataCommand asks cargo what the workspace holds. cargo is
// usually rustup's proxy, which runs the cargo that rust-toolchain.toml in
// the working directory names, a path in the repository included, and cargo
// itself reads .cargo/config.toml from there. Untrusted mode runs it from
// a directory outside the repository, so neither is found.
func cargoMetadataCommand(ctx context.Context, root string) *exec.Cmd {
	args := []string{"metadata", "--format-version=1", "--no-deps", "--locked"}
	dir := root
	if untrustedMode(root) {
		args = append(args, "--offline", "--manifest-path", filepath.Join(root, "Cargo.toml"))
		dir = neutralNodeCWD(root)
	}
	cmd := oneShot(ctx, "cargo", args...)
	cmd.Dir = dir
	cmd.Env = cargoEnv(buildRunOf(withBuildOptions(ctx, root)))
	return cmd
}

func (rustAnalyzer) Analyze(ctx context.Context, req Request) Result {
	cmd := cargoMetadataCommand(ctx, req.Root)
	out, err := cmd.Output()
	if err != nil {
		return failed("cargo metadata failed: " + err.Error())
	}
	var meta cargoMetadata
	if err := json.Unmarshal(out, &meta); err != nil {
		return failed("cargo metadata JSON decode failed: " + err.Error())
	}
	pkgTargets := map[string][]string{}
	pkgByName := map[string]string{}
	isolatedRoots := map[string]bool{}
	for _, pkg := range meta.Packages {
		pkgByName[pkg.Name] = pkg.ID
		for _, target := range pkg.Targets {
			rel, ok := relFile(req.Root, target.SrcPath)
			if ok {
				pkgTargets[pkg.ID] = append(pkgTargets[pkg.ID], rel)
				if slices.ContainsFunc(target.Kind, func(k string) bool { return k == "test" || k == "bench" || k == "example" }) {
					isolatedRoots[rel] = true
				}
			}
		}
	}
	var edges []core.Edge
	for _, pkg := range meta.Packages {
		fromTargets := pkgTargets[pkg.ID]
		for _, dep := range pkg.Dependencies {
			depID := pkgByName[dep.Name]
			if depID == "" {
				continue
			}
			for _, from := range fromTargets {
				for _, to := range pkgTargets[depID] {
					if from == to {
						continue
					}
					edges = append(edges, nativeImportEdge(from, to, 0.96))
				}
			}
		}
	}
	edges = append(edges, rustModuleEdges(req.Root, req.Files)...)
	importCount := len(edges)
	semanticEdges := rustSemanticEdges(req.Symbols, req.Files)
	edges = append(edges, semanticEdges...)
	res := Result{
		Diagnostics: []string{
			"cargo metadata resolved " + itoa(len(meta.Packages)) + " package(s)",
			"resolved " + itoa(importCount) + " native import edge(s)",
			"resolved " + itoa(countNativeEdges(semanticEdges, core.EdgeCalls)) + " native call edge(s)",
			"resolved " + itoa(countNativeEdges(semanticEdges, core.EdgeUsesType)) + " native type-use edge(s)",
			"resolved " + itoa(countNativeEdges(semanticEdges, core.EdgeImplements)) + " native implements edge(s)",
		},
	}
	record := readRustScipCache(req.Root)
	reuse := func(why string) {
		if record == nil || len(req.ChangedFiles) == 0 {
			return
		}
		cached := rustCachedEdges(record, req.Symbols)
		// This record predates the edits: positions in an edited file may
		// have moved, so those edges keep no positions until the next pass.
		changed := fileSet(req.ChangedFiles)
		for i := range cached {
			if file, _, _ := strings.Cut(cached[i].From, "::"); changed[file] {
				cached[i].Lines = ""
			}
		}
		edges = append(edges, cached...)
		res.Diagnostics = append(res.Diagnostics, "rust-analyzer edges reused from the last run ("+why+"): "+itoa(len(cached)))
	}
	if untrustedMode(req.Root) {
		// rust-analyzer (resident or scip) runs the crate's build scripts and
		// proc macros: repository code. Untrusted mode keeps the cargo
		// metadata and parser edges only (SEC-01).
		res.Diagnostics = append(res.Diagnostics, missingTypes(ctx, "rust-analyzer pass skipped: untrusted mode will not run this repository's build scripts or proc macros"))
		reuse("untrusted mode")
		res.Edges = edges
		return rustPartialAll(req, res)
	}
	macroFiles := rustItemMacroFiles(req.Root, req.Files, req.Symbols)
	if workerEdges, why, ok := rustWorkerUpdate(ctx, req, record, macroFiles); ok {
		edges = append(edges, workerEdges...)
		res.Diagnostics = append(res.Diagnostics,
			"rust-analyzer resolved "+itoa(countNativeEdges(workerEdges, core.EdgeCalls))+" call edge(s) and "+itoa(countNativeEdges(workerEdges, core.EdgeUsesType))+" type use(s) of compiler-declared symbols (resident server, "+itoa(len(req.ChangedFiles))+" edited file(s))")
		if err := saveRustScipCache(req.Root, req.Symbols, workerEdges, record.Scope); err != nil {
			res.Diagnostics = append(res.Diagnostics, "rust-analyzer edge record not saved: "+err.Error())
		}
		res.Edges = edges
		return rustPartialAll(req, res)
	} else if why != "" {
		res.Diagnostics = append(res.Diagnostics, "rust-analyzer resident server not used: "+why)
	}
	if rustScipNeeded(req, macroFiles, record) {
		rustWorkerWarm(req)
		if bin, reason := rustAnalyzerBin(); bin == "" {
			res.Diagnostics = append(res.Diagnostics, missingTypes(ctx, "rust-analyzer pass skipped: "+reason))
			reuse("rust-analyzer unavailable")
		} else if raw, err := runRustAnalyzerScip(ctx, bin, req.Root); err != nil {
			res.Unfinished = "rust-analyzer scip failed: " + err.Error()
			res.Diagnostics = append(res.Diagnostics, res.Unfinished)
			reuse("this run failed")
		} else if docs, err := decodeScip(raw); err != nil {
			res.Unfinished = "rust-analyzer scip decode failed: " + err.Error()
			res.Diagnostics = append(res.Diagnostics, res.Unfinished)
			reuse("this run failed")
		} else {
			declared, scipEdges := rustScipPass(req, docs, isolatedRoots)
			res.Symbols = declared
			edges = append(edges, scipEdges...)
			res.Diagnostics = append(res.Diagnostics,
				"rust-analyzer declared "+itoa(len(declared))+" symbol(s) the parser did not index (macro-generated items)",
				"rust-analyzer resolved "+itoa(countNativeEdges(scipEdges, core.EdgeCalls))+" call edge(s) and "+itoa(countNativeEdges(scipEdges, core.EdgeUsesType))+" type use(s) of compiler-declared symbols")
			if err := saveRustScipCache(req.Root, append(append([]core.SymbolRecord(nil), req.Symbols...), declared...), scipEdges, rustScopes(req.Root, req.Files)); err != nil {
				res.Diagnostics = append(res.Diagnostics, "rust-analyzer edge record not saved: "+err.Error())
			}
		}
	}
	res.Edges = edges
	return rustPartialAll(req, res)
}

// rustPartialAll: an incremental Rust run returns the complete native edge
// set, so it reports every Rust dir as re-analyzed — otherwise the
// incremental edge build keeps unchanged callers' previous native call
// edges verbatim (graph.BuildEdgesDeltaMeta) and an edge rust-analyzer no
// longer resolves (a renamed callee's caller) would survive.
func rustPartialAll(req Request, res Result) Result {
	if len(req.ChangedFiles) == 0 {
		return res
	}
	seen := map[string]bool{}
	var dirs []string
	for _, f := range req.Files {
		if d := packageDir(f); !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	sort.Strings(dirs)
	res.Partial = map[string][]string{"rust": dirs}
	return res
}

func rustModuleEdges(root string, files []string) []core.Edge {
	fileScope := fileSet(files)
	var edges []core.Edge
	for _, file := range files {
		content, err := osReadFile(filepath.Join(root, file))
		if err != nil {
			continue
		}
		for _, mod := range rustModuleNames(maskCode("rust", string(content))) {
			for _, target := range rustModuleCandidates(file, mod) {
				if fileScope[target] {
					edges = append(edges, nativeImportEdge(file, target, 0.93))
					break
				}
			}
		}
	}
	return edges
}

// rustModuleNames returns the `mod x;` declarations of masked file content
// (see maskCode), so a commented-out declaration is not a module edge.
func rustModuleNames(content string) []string {
	lines := strings.Split(content, "\n")
	var mods []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "pub(") {
			if end := strings.IndexByte(line, ')'); end >= 0 {
				line = strings.TrimSpace(line[end+1:])
			}
		} else {
			line = strings.TrimPrefix(line, "pub ")
		}
		if !strings.HasPrefix(line, "mod ") || !strings.HasSuffix(line, ";") {
			continue
		}
		name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "mod "), ";"))
		if name != "" && !strings.ContainsAny(name, " \t:{") {
			mods = append(mods, name)
		}
	}
	return mods
}

func rustModuleCandidates(from, mod string) []string {
	dir := packageDir(from)
	return []string{
		filepath.ToSlash(filepath.Join(dir, mod+".rs")),
		filepath.ToSlash(filepath.Join(dir, mod, "mod.rs")),
	}
}

func rustSemanticEdges(symbols []core.SymbolRecord, files []string) []core.Edge {
	byFile := map[string][]core.SymbolRecord{}
	typesByName := map[string][]core.SymbolRecord{}
	methodsByType := map[string][]core.SymbolRecord{}
	moduleFiles := rustModuleFileIndex(files)
	for _, symbol := range symbols {
		// Edges to or from compiler-declared symbols are rust-analyzer's
		// (rust_scip.go); a fresh pass declares them after this one runs, so
		// matching them here would differ between cold and incremental runs.
		if symbol.Language == "rust" && !slices.Contains(symbol.Modifiers, "compiler-declared") {
			byFile[symbol.FilePath] = append(byFile[symbol.FilePath], symbol)
			if typeKind(symbol.Kind) {
				typesByName[symbol.Name] = append(typesByName[symbol.Name], symbol)
			}
			if callableKind(symbol.Kind) && symbol.ParentSymbol != "" {
				methodsByType[symbol.ParentSymbol] = append(methodsByType[symbol.ParentSymbol], symbol)
			}
		}
	}
	var edges []core.Edge
	seen := map[string]bool{}
	add := func(edge core.Edge) {
		key := edge.From + "\x00" + string(edge.Type) + "\x00" + edge.To
		if seen[key] {
			return
		}
		seen[key] = true
		edges = append(edges, edge)
	}
	// Mask each body once; the impl and type-use passes below read only
	// masked text.
	masked := make([]string, len(symbols))
	for i, symbol := range symbols {
		// Compiler-declared symbols (rust_scip.go) carry rust-analyzer's own
		// edges; text matching over their macro invocation would add guesses
		// on incremental runs only (a fresh pass declares them after this).
		if slices.Contains(symbol.Modifiers, "compiler-declared") {
			continue
		}
		if symbol.Language == "rust" && symbol.RawText != "" {
			masked[i] = maskCode("rust", symbol.RawText)
			for _, ref := range rustImplRefs(masked[i]) {
				concrete, okConcrete := rustBestType(typesByName, ref.TypeName, symbol.FilePath)
				trait, okTrait := rustBestType(typesByName, ref.TraitName, symbol.FilePath)
				if okConcrete && okTrait && concrete.ID != trait.ID {
					add(symbolEdge(concrete, trait, core.EdgeImplements, 0.96))
				}
			}
		}
	}
	for i, caller := range symbols {
		if caller.Language != "rust" || caller.RawText == "" || !callableKind(caller.Kind) || masked[i] == "" {
			continue
		}
		body := masked[i]
		// Call edges intentionally NOT emitted here (same lesson as the Java
		// native pass): the text-matching approach edged every same-named
		// function/method it saw, a multi-x edge explosion on a crate with
		// 100+ same-named trait methods (ripgrep's flag `update`s: P 0.19).
		// astkit emits qualified call sites for Rust, so the graph layer's
		// type-narrowed resolution is authoritative. This pass keeps only
		// what text matching is still reliable for: type-usage evidence.
		// (This analyzer only runs when `cargo` is on PATH — CI runners and
		// dev machines with rustup — so the explosion was invisible wherever
		// cargo was absent.)
		for _, file := range append([]string{caller.FilePath}, rustModuleScopeFiles(caller.FilePath, body, moduleFiles)...) {
			for _, target := range byFile[file] {
				if target.ID == caller.ID {
					continue
				}
				if typeKind(target.Kind) && rustContainsType(body, target, file != caller.FilePath) {
					add(symbolEdge(caller, target, core.EdgeUsesType, 0.93))
				}
			}
		}
		for _, typeName := range rustSignatureTypes(maskCode("rust", caller.Signature) + "\n" + body) {
			if target, ok := rustBestType(typesByName, typeName, caller.FilePath); ok && target.ID != caller.ID {
				add(symbolEdge(caller, target, core.EdgeUsesType, 0.94))
			}
		}
	}
	return edges
}

type rustImplRef struct {
	TraitName string
	TypeName  string
}

// rustImplRefs returns the `impl Trait for Type` pairs of masked (see
// maskCode).
func rustImplRefs(rawText string) []rustImplRef {
	var out []rustImplRef
	for search := 0; search < len(rawText); {
		rel := strings.Index(rawText[search:], "impl")
		if rel < 0 {
			break
		}
		start := search + rel
		search = start + len("impl")
		if start > 0 && isRustIdentByte(rawText[start-1]) || search < len(rawText) && isRustIdentByte(rawText[search]) {
			continue
		}
		i := skipRustSpace(rawText, search)
		if i < len(rawText) && rawText[i] == '<' {
			var ok bool
			i, ok = skipRustAngles(rawText, i)
			if !ok {
				continue
			}
			i = skipRustSpace(rawText, i)
		}
		forPos := rustTopLevelFor(rawText, i)
		if forPos < 0 {
			continue // inherent impl, or malformed header
		}
		traitName := rustImplBaseName(rawText[i:forPos])
		typeStart := skipRustSpace(rawText, forPos+len("for"))
		typeEnd := rustImplTypeEnd(rawText, typeStart)
		typeName := rustImplBaseName(rawText[typeStart:typeEnd])
		if traitName != "" && typeName != "" {
			out = append(out, rustImplRef{TraitName: traitName, TypeName: typeName})
		}
		search = typeEnd
	}
	return out
}

func isRustIdentByte(ch byte) bool {
	return ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9'
}

func skipRustSpace(text string, i int) int {
	for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r' || text[i] == '\n') {
		i++
	}
	return i
}

func skipRustAngles(text string, start int) (int, bool) {
	depth := 0
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return start, false
}

func rustTopLevelFor(text string, start int) int {
	depth := 0
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			if depth > 0 {
				depth--
			}
		case '{', ';':
			if depth == 0 {
				return -1
			}
		case 'f':
			if depth == 0 && strings.HasPrefix(text[i:], "for") &&
				(i == start || !isRustIdentByte(text[i-1])) &&
				(i+3 == len(text) || !isRustIdentByte(text[i+3])) {
				return i
			}
		}
	}
	return -1
}

func rustImplTypeEnd(text string, start int) int {
	depth := 0
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			if depth > 0 {
				depth--
			}
		case '{', ';':
			if depth == 0 {
				return i
			}
		case 'w':
			if depth == 0 && strings.HasPrefix(text[i:], "where") &&
				(i == start || !isRustIdentByte(text[i-1])) &&
				(i+5 == len(text) || !isRustIdentByte(text[i+5])) {
				return i
			}
		}
	}
	return len(text)
}

func rustImplBaseName(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimSpace(strings.TrimPrefix(text, "&"))
	if strings.HasPrefix(text, "'") {
		if i := strings.IndexAny(text, " \t\r\n"); i >= 0 {
			text = strings.TrimSpace(text[i:])
		}
	}
	text = strings.TrimSpace(strings.TrimPrefix(text, "mut "))
	if i := strings.IndexByte(text, '<'); i >= 0 {
		text = text[:i]
	}
	return rustLastPathSegment(strings.TrimSpace(text))
}

var rustSignatureTypePattern = regexp.MustCompile(`(?:->|:)\s*&?(?:'[A-Za-z_][A-Za-z0-9_]*\s+)?(?:mut\s+)?([A-Z][A-Za-z0-9_:]*)`)

// rustSignatureTypes returns the `: Type` / `-> Type` names of masked text
// (see maskCode).
func rustSignatureTypes(text string) []string {
	matches := rustSignatureTypePattern.FindAllStringSubmatch(text, -1)
	seen := map[string]bool{}
	var out []string
	for _, match := range matches {
		if len(match) == 2 {
			name := rustLastPathSegment(match[1])
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}

func rustBestType(typesByName map[string][]core.SymbolRecord, name, fromFile string) (core.SymbolRecord, bool) {
	candidates := typesByName[rustLastPathSegment(name)]
	if len(candidates) == 0 {
		return core.SymbolRecord{}, false
	}
	for _, candidate := range candidates {
		if candidate.FilePath == fromFile {
			return candidate, true
		}
	}
	fromDir := packageDir(fromFile)
	for _, candidate := range candidates {
		if packageDir(candidate.FilePath) == fromDir {
			return candidate, true
		}
	}
	return candidates[0], true
}

func rustLastPathSegment(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndex(name, "::"); i >= 0 {
		name = name[i+2:]
	}
	return name
}

func rustModuleFileIndex(files []string) map[string]string {
	out := map[string]string{}
	for _, file := range files {
		if !strings.HasSuffix(file, ".rs") {
			continue
		}
		base := filepath.Base(file)
		name := strings.TrimSuffix(base, ".rs")
		if name == "mod" {
			name = filepath.Base(packageDir(file))
		}
		if name != "" {
			out[name] = file
		}
	}
	return out
}

// rustModuleScopeFiles: rawText is masked (see maskCode).
func rustModuleScopeFiles(fromFile, rawText string, moduleFiles map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, mod := range rustPathPrefixes(rawText) {
		if file := moduleFiles[mod]; file != "" && file != fromFile && !seen[file] {
			seen[file] = true
			out = append(out, file)
		}
	}
	return out
}

var rustPathPrefixPattern = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)::[A-Za-z_][A-Za-z0-9_]*`)

func rustPathPrefixes(rawText string) []string {
	matches := rustPathPrefixPattern.FindAllStringSubmatch(rawText, -1)
	seen := map[string]bool{}
	var out []string
	for _, match := range matches {
		if len(match) == 2 && !seen[match[1]] {
			seen[match[1]] = true
			out = append(out, match[1])
		}
	}
	return out
}

// rustContainsType reports whether masked (see maskCode) names target, as a
// bare token in its own file or module-qualified across files.
func rustContainsType(masked string, target core.SymbolRecord, qualified bool) bool {
	if !qualified {
		return containsTypeToken(masked, target.Name)
	}
	module := rustModuleName(target.FilePath)
	pattern := regexp.MustCompile(`\b` + regexp.QuoteMeta(module) + `::` + regexp.QuoteMeta(target.Name) + `\b`)
	return pattern.MatchString(masked)
}

func rustModuleName(file string) string {
	name := strings.TrimSuffix(filepath.Base(file), ".rs")
	if name == "mod" {
		name = filepath.Base(packageDir(file))
	}
	return name
}
