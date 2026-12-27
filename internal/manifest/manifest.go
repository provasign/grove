// Package manifest reads what a repository declares about itself and what
// it requires from others, from its build manifests. It is static: no
// package manager runs and nothing is downloaded.
//
// This is what lets two separately indexed repositories be linked: one
// declares package P, the other requires P.
package manifest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
)

// Package is something the repository declares.
type Package struct {
	Dir       string `json:"dir"`       // repo-relative directory of the manifest; "" is the root
	Ecosystem string `json:"ecosystem"` // go | npm | cargo | pypi | maven | composer
	Name      string `json:"name"`      // module path, package name
	Version   string `json:"version,omitempty"`
	Manifest  string `json:"manifest"` // repo-relative manifest path
}

// Require is something the repository depends on.
type Require struct {
	Manifest  string `json:"manifest"`
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"` // as written
	// LocalPath is set when the manifest itself points at a directory on
	// disk for this dependency (go.work use, replace => ../x, file:../x).
	// Absolute and cleaned.
	LocalPath string `json:"localPath,omitempty"`
	// Evidence is the manifest line that says so, for display.
	Evidence string `json:"evidence"`
	// CoMember is true for a go.work module this repository does not itself
	// require: the two are built in one workspace, which says nothing about
	// either depending on the other.
	CoMember bool `json:"coMember,omitempty"`
}

// Result is everything Scan found.
type Result struct {
	Packages []Package `json:"packages"`
	Requires []Require `json:"requires"`
}

// Scan reads the manifests at the repository root: go.mod and go.work,
// package.json, Cargo.toml, pyproject.toml, pom.xml and composer.json. A
// manifest that does not parse is skipped: a broken go.mod must not hide a
// readable package.json.
func Scan(root string) Result {
	var r Result
	scanDir(root, &r)
	// A repository often declares more than one package: npm and pnpm
	// workspaces, Cargo workspace members, Maven modules, nested Go modules.
	// Their manifests sit below the root, a few levels down. Each is read
	// the same way; what it declares belongs to this repository, and a
	// requirement on a package the repository itself declares is internal.
	for _, dir := range nestedManifestDirs(root) {
		var sub Result
		scanDir(dir, &sub)
		rel := filepath.ToSlash(relOr(root, dir))
		for _, p := range sub.Packages {
			p.Dir, p.Manifest = rel, rel+"/"+p.Manifest
			r.Packages = append(r.Packages, p)
		}
		for _, q := range sub.Requires {
			if q.CoMember {
				continue // the go.work above was already read from the root
			}
			q.Manifest = rel + "/" + q.Manifest
			q.Evidence = rel + "/" + q.Evidence
			r.Requires = append(r.Requires, q)
		}
	}
	own := map[string]bool{}
	for _, p := range r.Packages {
		own[p.Ecosystem+":"+p.Name] = true
	}
	kept := r.Requires[:0]
	seen := map[string]bool{}
	for _, q := range r.Requires {
		id := q.Ecosystem + ":" + q.Name
		if own[id] || seen[id+"\x00"+q.Version] {
			continue
		}
		seen[id+"\x00"+q.Version] = true
		kept = append(kept, q)
	}
	r.Requires = kept
	for i := range kept {
		q := &kept[i]
		q.Version, q.Evidence = redactURLs(q.Version), redactURLs(q.Evidence)
	}
	sort.SliceStable(r.Requires, func(i, j int) bool {
		a, b := r.Requires[i], r.Requires[j]
		if a.Ecosystem != b.Ecosystem {
			return a.Ecosystem < b.Ecosystem
		}
		return a.Name < b.Name
	})
	return r
}

func scanGo(root string, r *Result) {
	if data, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
		if f, err := modfile.Parse("go.mod", data, nil); err == nil && f.Module != nil {
			r.Packages = append(r.Packages, Package{Ecosystem: "go", Name: f.Module.Mod.Path, Manifest: "go.mod"})
			local := map[string]Require{}
			for _, rep := range f.Replace {
				if rep.New.Version != "" { // module replacement, not a directory
					continue
				}
				p := rep.New.Path
				if !filepath.IsAbs(p) {
					p = filepath.Join(root, filepath.FromSlash(p))
				}
				local[rep.Old.Path] = Require{
					Manifest: "go.mod", Ecosystem: "go", Name: rep.Old.Path, LocalPath: filepath.Clean(p),
					Evidence: fmt.Sprintf("go.mod:%d replace %s => %s", rep.Syntax.Start.Line, rep.Old.Path, rep.New.Path),
				}
			}
			for _, req := range f.Require {
				if req.Indirect {
					continue // not imported by this module's own code
				}
				out := Require{
					Manifest: "go.mod", Ecosystem: "go", Name: req.Mod.Path, Version: req.Mod.Version,
					Evidence: fmt.Sprintf("go.mod:%d require %s %s", req.Syntax.Start.Line, req.Mod.Path, req.Mod.Version),
				}
				if l, ok := local[req.Mod.Path]; ok {
					out.LocalPath, out.Evidence = l.LocalPath, l.Evidence+" (required "+req.Mod.Version+")"
					delete(local, req.Mod.Path)
				}
				r.Requires = append(r.Requires, out)
			}
		}
	}
	// go.work, here or in an ancestor, the way the go command finds it. When
	// this repository is one of its modules, the others are built from their
	// directories: explicit local links.
	workDir, data := findUp(root, "go.work")
	if data == nil {
		return
	}
	w, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return
	}
	member := false
	var others []Require
	for _, u := range w.Use {
		dir := u.Path
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(workDir, filepath.FromSlash(dir))
		}
		dir = filepath.Clean(dir)
		if dir == filepath.Clean(root) {
			member = true
			continue
		}
		mod := goModulePath(filepath.Join(dir, "go.mod"))
		if mod == "" {
			continue
		}
		others = append(others, Require{
			Manifest: filepath.ToSlash(relOr(root, filepath.Join(workDir, "go.work"))), Ecosystem: "go",
			Name: mod, LocalPath: dir,
			Evidence: fmt.Sprintf("%s:%d use %s", filepath.ToSlash(relOr(root, filepath.Join(workDir, "go.work"))), u.Syntax.Start.Line, u.Path),
		})
	}
	if !member {
		return
	}
	// A go.work link overrides the version pin of a module this repository
	// requires; a workspace module it does not require is still a link.
	for _, o := range others {
		merged := false
		for i := range r.Requires {
			if r.Requires[i].Ecosystem == "go" && r.Requires[i].Name == o.Name && r.Requires[i].LocalPath == "" {
				r.Requires[i].LocalPath = o.LocalPath
				r.Requires[i].Evidence = o.Evidence + " (required " + r.Requires[i].Version + ")"
				merged = true
			}
		}
		if !merged {
			o.CoMember = true
			r.Requires = append(r.Requires, o)
		}
	}
}

func scanNPM(root string, r *Result) {
	data, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return
	}
	var pkg struct {
		Name            string            `json:"name"`
		Version         string            `json:"version"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
		PeerDeps        map[string]string `json:"peerDependencies"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return
	}
	if pkg.Name != "" {
		r.Packages = append(r.Packages, Package{Ecosystem: "npm", Name: pkg.Name, Version: pkg.Version, Manifest: "package.json"})
	}
	for _, group := range []struct {
		field string
		deps  map[string]string
	}{{"dependencies", pkg.Dependencies}, {"devDependencies", pkg.DevDependencies}, {"peerDependencies", pkg.PeerDeps}} {
		for name, spec := range group.deps {
			req := Require{
				Manifest: "package.json", Ecosystem: "npm", Name: name, Version: spec,
				Evidence: fmt.Sprintf("package.json %s: %q: %q", group.field, name, spec),
			}
			for _, scheme := range []string{"file:", "link:"} {
				if p, ok := strings.CutPrefix(spec, scheme); ok {
					if !filepath.IsAbs(p) {
						p = filepath.Join(root, filepath.FromSlash(p))
					}
					req.LocalPath = filepath.Clean(p)
				}
			}
			r.Requires = append(r.Requires, req)
		}
	}
}

func goModulePath(gomod string) string {
	data, err := os.ReadFile(gomod)
	if err != nil {
		return ""
	}
	return modfile.ModulePath(data)
}

// findUp returns the nearest directory at or above start holding name, and
// that file's contents.
func findUp(start, name string) (string, []byte) {
	for d := filepath.Clean(start); ; {
		if data, err := os.ReadFile(filepath.Join(d, name)); err == nil {
			return d, data
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", nil
		}
		d = parent
	}
}

func relOr(base, target string) string {
	if rel, err := filepath.Rel(base, target); err == nil {
		return rel
	}
	return target
}

func scanDir(dir string, r *Result) {
	scanGo(dir, r)
	scanNPM(dir, r)
	scanCargo(dir, r)
	scanPython(dir, r)
	scanMaven(dir, r)
	scanGradle(dir, r)
	scanComposer(dir, r)
}

var manifestNames = []string{"go.mod", "package.json", "Cargo.toml", "pyproject.toml", "requirements.txt", "pom.xml",
	"build.gradle", "build.gradle.kts", "composer.json", "Pipfile"}

// buildFileNames are the entry names that can make a directory a build
// directory: every name the walk's checks look for, and the first path
// segment of the ones that sit below the directory.
var buildFileNames = func() map[string]bool {
	set := map[string]bool{"pylock.toml": true, "CMakeLists.txt": true, "setup.py": true, "setup.cfg": true, "requirements": true}
	for _, n := range manifestNames {
		set[n] = true
	}
	for _, n := range moreManifestNames {
		set[n] = true
	}
	for _, m := range unreadManagers {
		for _, f := range m.files {
			first, _, _ := strings.Cut(f, "/")
			set[first] = true
		}
	}
	return set
}()

// mayHoldBuildFile reports whether a directory with these entries can
// hold a build file. Most directories of a repository hold none, and
// their listing, already read, says so without a stat or a glob for each
// name.
func mayHoldBuildFile(entries []os.DirEntry) bool {
	for _, e := range entries {
		name := e.Name()
		if buildFileNames[name] {
			return true
		}
		switch filepath.Ext(name) {
		case ".csproj", ".xcodeproj", ".xcworkspace":
			return true
		case ".toml":
			if strings.HasPrefix(name, "pylock.") {
				return true
			}
		case ".txt":
			if strings.Contains(name, "requirements") {
				return true
			}
		}
	}
	return false
}

// nestedManifestDirs finds directories below root that hold a manifest, to
// a bounded depth and count, skipping dependency and build output trees.
func nestedManifestDirs(root string) []string { return manifestDirs(root, true) }

// manifestDirs is nestedManifestDirs; unbounded, it walks every directory
// but the skipped trees: a bill of materials may not drop a build unit for
// its depth or for the repository's size.
func manifestDirs(root string, bounded bool) []string {
	out, _ := walkManifestDirs(root, bounded)
	return out
}

// RepositoryManifestDirs lists the directories below root that hold a
// build file, as a bill of materials reads them: every depth, without
// test fixtures and dependency or build output trees. Absolute paths.
func RepositoryManifestDirs(root string) []string { return manifestDirs(filepath.Clean(root), false) }

// fixtureRoots holds the repositories whose view reads test-fixture
// directories (ReadFixtures).
var fixtureRoots sync.Map

// ReadFixtures makes the repository's view of root read the build files
// below test-fixture directories (fixtures, __fixtures__) when on, and
// leave them out when off, the default. A fixture's lockfile names
// packages a test installs, not ones the project ships; a caller that
// wants every lockfile in the tree asks for them.
func ReadFixtures(root string, on bool) {
	root = filepath.Clean(root)
	if on {
		fixtureRoots.Store(root, true)
		return
	}
	fixtureRoots.Delete(root)
}

func readsFixtures(root string) bool {
	_, ok := fixtureRoots.Load(filepath.Clean(root))
	return ok
}

// SkippedDir is a directory the repository's view does not read that holds
// build files: test fixtures, or a dot-directory that is not a tool's.
type SkippedDir struct {
	Dir    string `json:"dir"` // repo-relative
	Reason string `json:"reason"`
}

// SkippedManifestDirs lists the directories the repository's view leaves
// out that hold build files, so a bill of materials can name them.
func SkippedManifestDirs(root string) []SkippedDir {
	root = filepath.Clean(root)
	dirs, skipped := walkManifestDirs(root, false)
	var out []SkippedDir
	for _, s := range skipped {
		if holdsManifest(filepath.Join(root, filepath.FromSlash(s.Dir))) {
			out = append(out, s)
		}
	}
	for _, dir := range append([]string{root}, dirs...) {
		scope := filepath.ToSlash(relOr(root, dir))
		if scope == "." {
			scope = ""
		}
		out = append(out, supersededPylocks(dir, scope)...)
		out = append(out, supersededNodeLocks(root, dir, scope)...)
	}
	return out
}

// toolDotDirs are dot-directories that hold tools' state, not a project's
// own build files.
var toolDotDirs = map[string]bool{".git": true, ".hg": true, ".svn": true, ".venv": true, ".yarn": true, ".pnpm-store": true,
	".next": true, ".nuxt": true, ".cache": true, ".gradle": true, ".m2": true, ".idea": true, ".vscode": true, ".grove": true,
	".prism": true, ".tox": true, ".nox": true, ".mypy_cache": true, ".pytest_cache": true, ".ruff_cache": true, ".terraform": true,
	".angular": true, ".svelte-kit": true, ".turbo": true, ".parcel-cache": true, ".expo": true, ".dart_tool": true, ".build": true,
	".swiftpm": true, ".bundle": true, ".npm": true, ".shale": true, ".claude": true, ".cursor": true}

// holdsManifest reports a build file at or below dir (a bounded look).
func holdsManifest(dir string) bool {
	found := false
	visited := 0
	var look func(d string, depth int)
	look = func(d string, depth int) {
		if found || depth > 6 || visited > 5000 {
			return
		}
		entries, err := os.ReadDir(d)
		if err != nil {
			return
		}
		visited += len(entries)
		if mayHoldBuildFile(entries) {
			for _, name := range manifestNames {
				if _, err := os.Stat(filepath.Join(d, name)); err == nil {
					found = true
					return
				}
			}
			if hasMoreManifest(d) || len(pylockFiles(d)) > 0 {
				found = true
				return
			}
		}
		for _, e := range entries {
			if e.IsDir() && e.Name() != "node_modules" && !strings.HasPrefix(e.Name(), ".") {
				look(filepath.Join(d, e.Name()), depth+1)
			}
		}
	}
	look(dir, 0)
	return found
}

func walkManifestDirs(root string, bounded bool) ([]string, []SkippedDir) {
	const maxDepth, maxDirs, maxVisited = 4, 200, 20000
	var out []string
	var skipped []SkippedDir
	skip := func(dir, reason string) {
		if !bounded {
			if rel, err := filepath.Rel(root, dir); err == nil {
				skipped = append(skipped, SkippedDir{Dir: filepath.ToSlash(rel), Reason: reason})
			}
		}
	}
	visited := 0
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if bounded && (depth > maxDepth || len(out) >= maxDirs || visited >= maxVisited) {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		visited += len(entries)
		if depth > 0 && mayHoldBuildFile(entries) {
			found := false
			for _, name := range manifestNames {
				if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
					found = true
					break
				}
			}
			if !found && len(pylockFiles(dir)) > 0 {
				found = true // PEP 751: pylock.toml, pylock.<name>.toml
			}
			if !found {
				// A C# project's file is named after the project.
				if m, _ := filepath.Glob(filepath.Join(dir, "*.csproj")); len(m) > 0 {
					found = true
				}
			}
			if !found && !bounded {
				// Swift, Objective-C and C/C++ build files: units of the
				// repository's view only (locks_more.go).
				found = hasMoreManifest(dir) || len(unreadBuildFiles(dir)) > 0 || hasUnreadPython(dir)
			}
			if found {
				out = append(out, dir)
			}
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			switch name := e.Name(); {
			case !bounded && name == ".github":
				// GitHub Actions and workflow tooling: projects of the
				// repository (an action's package.json).
			case strings.HasPrefix(name, "."):
				if !toolDotDirs[name] {
					skip(filepath.Join(dir, name), "a dot-directory")
				}
				continue
			case name == "node_modules", name == "vendor", name == "target",
				name == "build", name == "dist", name == "out", name == "testdata", name == "__pycache__", name == "vcpkg_installed":
				continue
			case !bounded && (strings.HasSuffix(name, ".xcodeproj") || strings.HasSuffix(name, ".xcworkspace")):
				// Xcode's bundles: the Package.resolved inside one belongs
				// to the directory holding the project (xcodeResolved).
				continue
			case !bounded && (strings.EqualFold(name, "fixtures") || name == "__fixtures__") && !readsFixtures(root):
				// A bill of materials leaves test fixtures' manifests out
				// unless asked for them (ReadFixtures); the index keeps
				// them (a unit there still attributes its files'
				// references).
				skip(filepath.Join(dir, name), "test fixtures")
				continue
			}
			walk(filepath.Join(dir, e.Name()), depth+1)
		}
	}
	walk(root, 0)
	sort.Strings(out)
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].Dir < skipped[j].Dir })
	return out, skipped
}
