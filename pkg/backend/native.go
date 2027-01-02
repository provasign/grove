package backend

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/native"
)

// NativePass contains a complete set of compiler declarations and native
// evidence for the selected analyzers. Diagnostics are builder-private.
type NativePass struct {
	Declared               []Symbol
	Completed, Diagnostics []string
	edges                  []Edge
	root                   string
}

// AnalyzeScreened runs the same compiler passes as the SQLite indexer.
// root must be an exclusive, disposable, already-screened materialization.
// files names every admitted input relative to root, including files
// without symbols. No repository-provided tools or build hooks are trusted.
// Callers must discard results if any requested pass fails to complete.
func AnalyzeScreened(ctx context.Context, root string, symbols []Symbol, files, passes []string) (NativePass, error) {
	var out NativePass
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if !filepath.IsAbs(root) || len(passes) == 0 {
		return out, fmt.Errorf("expected a private absolute root and at least one analyzer")
	}
	paths := make(map[string]bool, len(files))
	for _, f := range files {
		if !fs.ValidPath(f) || f == "." || strings.ContainsAny(f, "\\:") || paths[f] {
			return out, fmt.Errorf("invalid native input path")
		}
		paths[f] = true
	}
	for _, s := range symbols {
		if !paths[s.FilePath] {
			return out, fmt.Errorf("symbol outside screened inventory")
		}
	}
	cfg := native.DefaultConfig()
	cfg.Enabled = true
	cfg.Languages = map[string]bool{}
	for _, name := range passes {
		if cfg.Languages[name] || !slices.ContainsFunc(native.PriorityAnalyzers(), func(a native.Analyzer) bool { return a.Name() == name }) {
			return out, fmt.Errorf("unknown or repeated Grove analyzer %q", name)
		}
		cfg.Languages[name] = true
	}
	cfg.RunToCompletion = cfg.Languages
	native.SetUntrusted(root, true)
	defer native.SetUntrusted(root, false)
	res := native.AnalyzeChangedFiles(ctx, root, symbols, cfg, nil, nil, files)
	out.Diagnostics = res.Diagnostics
	out.Completed = res.Completed
	if err := ctx.Err(); err != nil {
		return out, err
	}
	for _, name := range passes {
		if !slices.Contains(res.Completed, name) {
			return out, fmt.Errorf("Grove analyzer %s did not complete", name)
		}
	}
	for _, d := range res.Symbols {
		if !paths[d.FilePath] {
			return out, fmt.Errorf("compiler declaration outside screened inventory")
		}
	}
	out.Declared = res.Symbols
	out.edges = res.Edges
	out.root = root
	return out, nil
}

// Apply runs after the caller has placed Declared in store order alongside
// parsed symbols. IndexBatch performs the same suppression, dispatch and
// merge as the laptop. Full passes never inherit a structural delta.
func (p NativePass) Apply(plan *Resolution) {
	plan.Delta = nil
	plan.Native = graph.CurrentNativeEdges(plan.Symbols, native.MergeClaims(p.edges))
	if copies := native.NewJavaCopies(p.root, plan.Symbols); copies != nil {
		plan.Meant = copies.Meant
	}
}
