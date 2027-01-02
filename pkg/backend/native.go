package backend

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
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
	// Incomplete names the analyzers that have files here and did not
	// finish, for want of a tool, of time or of project configuration.
	Incomplete []string
	// Reasons says why, by analyzer. Like Diagnostics it can quote paths
	// and compiler messages.
	Reasons map[string]string
	// MissingTypes says, for an analyzer that finished, why some of its types
	// are missing: a classpath that did not resolve, a package that does not
	// compile. Also builder-private.
	MissingTypes map[string][]string
	edges        []Edge
	meant        func(from, to string) (string, bool)
}

// Analyzers names every compiler pass the SQLite indexer runs.
func Analyzers() []string {
	var names []string
	for _, a := range native.PriorityAnalyzers() {
		names = append(names, a.Name())
	}
	return names
}

// CompilerInputs names the analyzers whose results depend on a build file.
func CompilerInputs(path string) []string { return native.CompilerInputAnalyzers(path) }

// ScreenedToolIdentity changes when AnalyzeScreened would run these passes with
// another compiler or interpreter than before.
func ScreenedToolIdentity(ctx context.Context, passes []string) (string, error) {
	return native.ScreenedToolIdentity(ctx, passes)
}

// AnalyzeScreened runs the same compiler passes as the SQLite indexer.
// root must be an exclusive, disposable, already-screened materialization.
// files names every admitted input relative to root, including files
// without symbols. No repository-provided tools or build hooks are trusted.
// Passes that did not finish are in Incomplete.
func AnalyzeScreened(ctx context.Context, root string, symbols []Symbol, files, passes []string) (NativePass, error) {
	native.SetUntrusted(root, true)
	defer native.SetUntrusted(root, false)
	return analyze(ctx, root, symbols, files, nil, passes)
}

// AnalyzeCheckout runs the passes in the checkout itself, with its own build
// tools, exactly as the SQLite indexer does for a trusted repository. The
// tools see every file on disk. Nothing they say about a file outside files
// leaves this function: neither its declarations nor its path, nor a name that
// only such files hold (see conceal).
// The caller decides on trust. An operator's GROVE_UNTRUSTED still applies.
func AnalyzeCheckout(ctx context.Context, root string, symbols []Symbol, files, passes []string) (NativePass, error) {
	// A compiler types a package from all of its files. Name the withheld
	// ones too, or the calls that depend on them are lost in the others.
	admitted := make(map[string]bool, len(files))
	for _, f := range files {
		admitted[f] = true
	}
	var withheld, unread []string
	skipped := map[string]bool{}
	filter := NewFilter(root)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrPermission) && path != root && skipped[filepath.Dir(path)] {
			return nil // closed to the compilers as well
		}
		if err != nil || path == root {
			return err
		}
		if d.IsDir() {
			// An index leaves ignored directories out, a compiler does not: a
			// module there types its callers. Only installed packages are
			// public by nature.
			if installedPackages(path) {
				return filepath.SkipDir
			}
			if skipped[filepath.Dir(path)] || !filter.Enter(path) {
				skipped[path] = true
			}
			return ctx.Err()
		}
		if !d.Type().IsRegular() || !Supported(path) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if rel = filepath.ToSlash(rel); err != nil || admitted[rel] {
			return err
		}
		info, err := d.Info()
		if skipped[filepath.Dir(path)] || filter.FileIgnored(path) || err != nil || info.Size() > MaxFile {
			unread = append(unread, rel) // not handed over, and yet a compiler can find it
		} else {
			withheld = append(withheld, rel)
		}
		return nil
	})
	if err != nil {
		return NativePass{}, err
	}
	pass, err := analyze(ctx, root, symbols, files, withheld, passes)
	if err != nil {
		return NativePass{}, err
	}
	return pass, pass.conceal(ctx, root, files, slices.Concat(withheld, unread))
}

// installedPackages reports a directory that a package manager or a version
// control system fills.
func installedPackages(dir string) bool {
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool {
			_, err := os.Lstat(filepath.Join(dir, n))
			return err == nil
		})
	}
	switch filepath.Base(dir) {
	case ".git", ".hg", ".svn", ".grove", "node_modules", "bower_components", "site-packages":
		return true
	case "vendor":
		return has("modules.txt", "autoload.php", "bundle")
	}
	return has("pyvenv.cfg")
}

// analyze reports on files only. The passes may also read withheld.
func analyze(ctx context.Context, root string, symbols []Symbol, files, withheld, passes []string) (NativePass, error) {
	var out NativePass
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if !filepath.IsAbs(root) || len(passes) == 0 {
		return out, fmt.Errorf("expected an absolute root and at least one analyzer")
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
	cfg.Languages = map[string]bool{}
	for _, name := range passes {
		if cfg.Languages[name] || !slices.Contains(Analyzers(), name) {
			return out, fmt.Errorf("unknown or repeated Grove analyzer %q", name)
		}
		cfg.Languages[name] = true
	}
	cfg.RunToCompletion = cfg.Languages
	res := native.AnalyzeChangedFiles(ctx, root, symbols, cfg, nil, nil, slices.Concat(files, withheld))
	out.Diagnostics = res.Diagnostics
	out.Completed = res.Completed
	if err := ctx.Err(); err != nil {
		return out, err
	}
	for _, name := range passes {
		if !slices.Contains(res.Completed, name) && !slices.Contains(res.NoFiles, name) {
			out.Incomplete = append(out.Incomplete, name)
			if out.Reasons == nil {
				out.Reasons = map[string]string{}
			}
			out.Reasons[name] = res.Incomplete[name].Reason
		}
	}
	for _, d := range res.Symbols {
		if paths[d.FilePath] {
			out.Declared = append(out.Declared, d)
		}
	}
	admitted := func(id string) bool {
		if _, outside := strings.CutPrefix(id, "import:"); outside {
			return true
		}
		if file, ok := strings.CutPrefix(id, "file:"); ok {
			return paths[file]
		}
		file, _, ok := strings.Cut(id, "::")
		return ok && paths[file]
	}
	for _, e := range res.Edges {
		if admitted(e.From) && admitted(e.To) {
			out.edges = append(out.edges, e)
		}
	}
	out.MissingTypes = res.MissingTypes
	// Build files and packages tell copies of a Java class apart. Read them
	// now: root may be gone by the time of Apply.
	if copies := native.NewJavaCopies(root, symbols); copies != nil {
		out.meant = copies.Meant
	}
	return out, nil
}

// Apply runs after the caller has placed Declared in store order alongside
// parsed symbols. IndexBatch performs the same suppression, dispatch and
// merge as the laptop. Full passes never inherit a structural delta.
func (p NativePass) Apply(plan *Resolution) {
	plan.Delta = nil
	plan.Native = graph.CurrentNativeEdges(plan.Symbols, native.MergeClaims(p.edges))
	if p.meant != nil {
		plan.Meant = p.meant
	}
}
