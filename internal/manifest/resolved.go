package manifest

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

// How a dependency's version is known.
const (
	EvidenceDeclared = "declared" // a manifest requirement, possibly a range
	EvidenceLocked   = "locked"   // a lockfile or build list selects it
	EvidenceObserved = "observed" // an analyzer saw that copy or artifact
	EvidenceUnknown  = "unknown"
)

// Resolved is one dependency at the version a build unit uses.
type Resolved struct {
	// Scope is the repo-relative directory of the build unit ("" is the
	// root): the Go module, or the directory of the npm lockfile.
	Scope     string `json:"scope"`
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"`
	Evidence  string `json:"evidence"`
	// Source is the repo-relative file the version was read from.
	Source string `json:"source"`
	// Direct: the build unit's own manifest names it.
	Direct bool `json:"direct,omitempty"`
	// Dev: needed only to develop or test (npm devDependencies).
	Dev bool `json:"dev,omitempty"`
	// Path is npm's install location ("node_modules/a/node_modules/b"),
	// relative to Scope: two copies of a package can be installed.
	Path string `json:"path,omitempty"`
	// Local: built from a directory (go.work use, replace => ../x, npm
	// link or workspace); Version is not what was built.
	Local bool `json:"local,omitempty"`
	// Note says how the version was chosen when that is not plain.
	Note string `json:"note,omitempty"`
	// Fetched: the module the build fetches when a replace directive names
	// another one than Name, the path that code imports. Version is that
	// module's.
	Fetched string `json:"fetched,omitempty"`
	// Provides: for pypi, the top-level import names the installed
	// distribution provides, when a virtual environment was read.
	Provides []string `json:"provides,omitempty"`
	// Current: what the build files say now, when it differs from Version,
	// the version the index was built against (ResolvedAsIndexed).
	Current string `json:"current,omitempty"`
	// Asks: for a package only a build file names (no lockfile, nothing
	// installed), the versions it accepts as written ("^18.2.0"); Version
	// is set only when that is one exact version.
	Asks string `json:"asks,omitempty"`
	// Qualifiers: purl qualifiers the lockfile fixes (Conan's recipe
	// revision rrev, vcpkg's registry baseline repository_revision).
	Qualifiers map[string]string `json:"qualifiers,omitempty"`
}

// GoWorkspaceUsedFile records, under .grove, the go.work the last Go pass
// listed packages with ("" when it ran without one): a go.work above the
// repository that uses it, unless untrusted mode or a failed listing turned
// it off.
const GoWorkspaceUsedFile = "go-workspace-used.json"

// GoWorkspaceUsed is the content of GoWorkspaceUsedFile.
type GoWorkspaceUsed struct {
	GoWork string `json:"goWork"` // absolute path, or "" for none
	At     string `json:"at"`
}

// WriteGoWorkspaceUsed records the go.work the Go pass used under root.
func WriteGoWorkspaceUsed(root, goWork string) {
	b, err := json.Marshal(GoWorkspaceUsed{GoWork: goWork, At: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Join(root, ".grove"), 0o755)
	_ = os.WriteFile(filepath.Join(root, ".grove", GoWorkspaceUsedFile), b, 0o644)
}

// goWorkFor is the go.work that decides the root module's versions: the one
// the Go pass recorded, else the nearest go.work strictly above root that
// uses it (a go.work inside the repository is part of it and not followed).
func goWorkFor(root string) (string, bool) {
	if b, err := readFile(filepath.Join(root, ".grove", GoWorkspaceUsedFile)); err == nil {
		var rec GoWorkspaceUsed
		if json.Unmarshal(b, &rec) == nil {
			return rec.GoWork, rec.GoWork != ""
		}
	}
	return goWorkDiscovered(root)
}

// goWorkDiscovered is the nearest go.work strictly above root that uses
// it, whatever the Go pass recorded.
func goWorkDiscovered(root string) (string, bool) {
	workDir, data := findUp(filepath.Dir(root), "go.work")
	if data == nil {
		return "", false
	}
	w, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return "", false
	}
	for _, u := range w.Use {
		d := u.Path
		if !filepath.IsAbs(d) {
			d = filepath.Join(workDir, filepath.FromSlash(d))
		}
		if filepath.Clean(d) == root {
			return filepath.Join(workDir, "go.work"), true
		}
	}
	return "", false
}

// ScanResolved reads the versions the repository's build units use: Go
// modules from go.mod (with go.work), npm packages from package-lock.json.
// It runs no package manager and reads nothing outside root except a
// go.work above it.
func ScanResolved(root string) []Resolved { return scanResolved(root, true) }

// ScanResolvedRepository is ScanResolved reading nothing outside root: a
// go.work above the repository (a developer's workspace) is not applied,
// so each Go module states its own go.mod's versions.
func ScanResolvedRepository(root string) []Resolved { return scanResolved(root, false) }

func scanResolved(root string, followWork bool) []Resolved {
	root = filepath.Clean(root)
	// The as-indexed view keeps the index's bounds; the repository's own
	// view (a bill of materials) walks every directory.
	dirs := append([]string{root}, manifestDirs(root, followWork)...)
	var out []Resolved
	var own []Package // what the repository's build files say they build
	for _, dir := range dirs {
		scope := filepath.ToSlash(relOr(root, dir))
		if scope == "." {
			scope = ""
		}
		from := len(out)
		out = append(out, resolvedGo(root, dir, scope, followWork)...)
		if npm := resolvedNPM(dir, scope); len(npm) > 0 {
			out = append(out, npm...)
		} else if _, err := os.Stat(filepath.Join(dir, "package.json")); err == nil {
			// pnpm and yarn keep one lockfile at the workspace root; each
			// package.json below it is its own unit.
			if pn := resolvedPNPM(root, dir, scope); len(pn) > 0 {
				out = append(out, pn...)
			} else if bun := resolvedBun(root, dir, scope); len(bun) > 0 {
				out = append(out, bun...)
			} else if y := resolvedYarn(root, dir, scope); len(y) > 0 {
				out = append(out, y...)
			} else {
				out = append(out, resolvedNPMInstalled(root, dir, scope)...)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "Cargo.toml")); err == nil {
			out = append(out, resolvedCargo(root, dir, scope)...)
		}
		out = append(out, resolvedComposer(dir, scope)...)
		out = append(out, resolvedNuGet(root, dir, scope)...)
		out = append(out, resolvedPython(dir, scope, followWork)...)
		if !followWork {
			out = append(out, resolvedMore(dir, scope)...)
			// What only a build file names; requirements.txt pins are
			// joined by the entries it does not pin.
			have := map[string]bool{}
			pinned := map[string]bool{}
			for _, r := range out[from:] {
				if r.Ecosystem == "pypi" && r.Evidence == EvidenceDeclared {
					pinned[r.Name] = true
					continue
				}
				have[r.Ecosystem] = true
			}
			named, pkgs := resolvedDeclared(root, dir, scope, have)
			own = append(own, pkgs...)
			for _, d := range named {
				if !pinned[d.Name] || d.Ecosystem != "pypi" {
					out = append(out, d)
				}
			}
		}
	}
	if !followWork {
		out = dropNamedOwn(out, own)
	}
	for i := range out {
		redactResolved(&out[i])
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Scope != b.Scope {
			return a.Scope < b.Scope
		}
		if a.Ecosystem != b.Ecosystem {
			return a.Ecosystem < b.Ecosystem
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Path < b.Path
	})
	return out
}

func joinScope(scope, file string) string {
	if scope == "" {
		return file
	}
	return scope + "/" + file
}

// fetchedAs is the replacement's path when it is another module.
func fetchedAs(old, replacement string) string {
	if replacement == old {
		return ""
	}
	return replacement
}

// resolvedGo lists the modules a Go module builds against. Since Go 1.17 a
// module's go.mod names every module that provides a package it imports,
// indirect ones included, at the selected version. In a go.work the
// selection is the highest version any member requires, and members are
// built from their directories.
func resolvedGo(root, dir, scope string, followWork bool) []Resolved {
	data, err := readFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return nil
	}
	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil || f.Module == nil {
		return nil
	}
	source := joinScope(scope, "go.mod")
	// Where go.mod does not hold the whole list: the vendored modules, or
	// the build list the Go pass recorded for the root module.
	more, moreFile, moreNote := goModulesBeyond(root, dir)
	moreSource := joinScope(scope, moreFile)
	note := ""
	if v, old := GoModDirectOnly(dir); old && more == nil {
		note = "go " + v + " module: indirect dependencies may be missing from go.mod"
	}
	byPath := map[string]*Resolved{}
	var order []string
	for _, req := range f.Require {
		r := &Resolved{Scope: scope, Ecosystem: "go", Name: req.Mod.Path, Version: req.Mod.Version,
			Evidence: EvidenceLocked, Source: source, Direct: !req.Indirect, Note: note}
		byPath[req.Mod.Path] = r
		order = append(order, req.Mod.Path)
	}
	extra := make([]string, 0, len(more))
	for p := range more {
		if _, ok := byPath[p]; !ok && p != f.Module.Mod.Path {
			extra = append(extra, p)
		}
	}
	sort.Strings(extra)
	for _, p := range extra {
		byPath[p] = &Resolved{Scope: scope, Ecosystem: "go", Name: p, Version: more[p], Evidence: EvidenceLocked,
			Source: moreSource, Note: moreNote}
		order = append(order, p)
	}
	for _, rep := range f.Replace {
		r, ok := byPath[rep.Old.Path]
		if !ok || (rep.Old.Version != "" && rep.Old.Version != r.Version) {
			continue
		}
		if rep.New.Version == "" {
			r.Local, r.Note = true, "replaced by "+localDirNote(root, dir, rep.New.Path)
		} else {
			// Code imports the old path; the build fetches the new module.
			r.Version, r.Note = rep.New.Version, "replaced by "+rep.New.Path+" "+rep.New.Version
			r.Fetched = fetchedAs(rep.Old.Path, rep.New.Path)
		}
	}

	// go.work: only the repository's root module is built in a workspace,
	// and only one above the repository (as the Go pass decides).
	workFile, inWork := "", false
	if followWork && filepath.Clean(dir) == filepath.Clean(root) {
		workFile, inWork = goWorkFor(filepath.Clean(root))
	}
	var wdata []byte
	if inWork {
		wdata, _ = readFile(workFile)
	}
	if workDir := filepath.Dir(workFile); wdata != nil {
		if w, err := modfile.ParseWork("go.work", wdata, nil); err == nil {
			members := map[string]string{} // module path -> dir
			for _, u := range w.Use {
				d := u.Path
				if !filepath.IsAbs(d) {
					d = filepath.Join(workDir, filepath.FromSlash(d))
				}
				d = filepath.Clean(d)
				if mod := goModulePath(filepath.Join(d, "go.mod")); mod != "" {
					members[mod] = d
				}
			}
			{
				workFile := filepath.ToSlash(relOr(root, filepath.Join(workDir, "go.work")))
				highest := map[string]string{}
				type replacement struct {
					dir string // of the member that states it
					*modfile.Replace
				}
				replaced := map[string]replacement{} // path@version, or path@ for any
				for _, d := range members {
					if md, err := readFile(filepath.Join(d, "go.mod")); err == nil {
						if mf, err := modfile.Parse("go.mod", md, nil); err == nil {
							for _, req := range mf.Require {
								if v := highest[req.Mod.Path]; v == "" || semver.Compare(req.Mod.Version, v) > 0 {
									highest[req.Mod.Path] = req.Mod.Version
								}
							}
							for _, rep := range mf.Replace {
								replaced[rep.Old.Path+"@"+rep.Old.Version] = replacement{d, rep}
							}
						}
					}
				}
				for _, p := range order {
					r := byPath[p]
					if _, ok := members[p]; ok {
						r.Local, r.Source, r.Note, r.Fetched = true, workFile, "a go.work member, built from its directory", ""
						continue
					}
					v := highest[p]
					if v == "" {
						continue
					}
					// The replacements of every member apply, to the version
					// that is selected.
					rep, ok := replaced[p+"@"+v]
					if !ok {
						rep, ok = replaced[p+"@"]
					}
					switch {
					case ok && rep.New.Version == "":
						r.Local, r.Fetched = true, ""
						r.Note = "replaced by " + localDirNote(root, rep.dir, rep.New.Path)
					case ok:
						r.Local, r.Version, r.Fetched = false, rep.New.Version, fetchedAs(p, rep.New.Path)
						r.Note = "replaced by " + rep.New.Path + " " + rep.New.Version
					case v != r.Version || r.Local || r.Fetched != "":
						r.Local, r.Fetched, r.Version, r.Source = false, "", v, workFile
						r.Note = "go.work selects the highest version its members require"
					}
				}
				selected := func(p string, r *Resolved) string {
					if v := highest[p]; v != "" {
						return v
					}
					return r.Version
				}
				// go.work replacements override every member's.
				for _, wr := range w.Replace {
					r, ok := byPath[wr.Old.Path]
					if !ok || (wr.Old.Version != "" && wr.Old.Version != selected(wr.Old.Path, r)) {
						continue
					}
					if _, member := members[wr.Old.Path]; member {
						continue
					}
					r.Source = workFile
					if wr.New.Version == "" {
						r.Local, r.Evidence, r.Fetched = true, EvidenceLocked, ""
						r.Note = "replaced in go.work by " + localDirNote(root, workDir, wr.New.Path)
					} else {
						r.Local = false
						r.Version, r.Note = wr.New.Version, "replaced in go.work by "+wr.New.Path+" "+wr.New.Version
						r.Fetched = fetchedAs(wr.Old.Path, wr.New.Path)
					}
				}
			}
		}
	}
	out := make([]Resolved, 0, len(order))
	for _, p := range order {
		out = append(out, *byPath[p])
	}
	return out
}

// resolvedNPM lists the packages installed for an npm project, from its
// package-lock.json (lockfile v1, v2 or v3). Every installed copy is listed
// with its install path; Node resolution from a file's directory picks the
// copy that file loads.
func resolvedNPM(dir, scope string) []Resolved {
	file, ok := npmLockName(dir)
	if !ok {
		return nil
	}
	data, err := readFile(filepath.Join(dir, file))
	if err != nil {
		return nil
	}
	return resolvedNPMLock(data, dir, scope, joinScope(scope, file), EvidenceLocked)
}

// resolvedNPMLock lists the packages of an npm lockfile's content: a
// committed one, or the one read from the installed tree (npmInstalled).
func resolvedNPMLock(data []byte, dir, scope, source, evidence string) []Resolved {
	var lock struct {
		LockfileVersion int `json:"lockfileVersion"`
		Packages        map[string]struct {
			Version  string `json:"version"`
			Name     string `json:"name"`
			Dev      bool   `json:"dev"`
			Link     bool   `json:"link"`
			Resolved string `json:"resolved"`
		} `json:"packages"`
		Dependencies map[string]npmV1Dep `json:"dependencies"`
	}
	if json.Unmarshal(data, &lock) != nil {
		return nil
	}
	direct := npmDirect(dir)
	var out []Resolved
	if len(lock.Packages) > 0 {
		// A workspace's own package.json names its direct packages: they
		// are installed at the root, or under the workspace's directory.
		wsDirect := map[string]bool{}
		for p := range lock.Packages {
			if p == "" || strings.Contains(p, "node_modules/") {
				continue
			}
			for name := range npmDirect(filepath.Join(dir, filepath.FromSlash(p))) {
				if at, ok := npmResolveKey(lock.Packages, p, name); ok {
					wsDirect[at] = true
				}
			}
		}
		for p, e := range lock.Packages {
			installed := npmNameFromPath(p)
			if installed == "" {
				continue // the root project, or a workspace directory
			}
			name := installed
			if e.Name != "" && e.Name != name {
				name = e.Name // an alias: "node_modules/x": {"name": "real"}
			}
			r := Resolved{Scope: scope, Ecosystem: "npm", Name: name, Version: e.Version, Evidence: evidence,
				Source: source, Path: p, Dev: e.Dev, Local: e.Link}
			// package.json names the install name, an alias's included.
			r.Direct = (direct[installed] && p == "node_modules/"+installed) || wsDirect[p]
			if e.Link {
				r.Note = "linked to a local directory"
				if e.Resolved != "" {
					r.Note = "linked to " + e.Resolved // relative to the lockfile, as pnpm's
				}
			}
			out = append(out, r)
		}
		return out
	}
	var walk func(prefix string, deps map[string]npmV1Dep)
	walk = func(prefix string, deps map[string]npmV1Dep) {
		for installed, d := range deps {
			p := prefix + "node_modules/" + installed
			name, version := installed, d.Version
			if real, ok := strings.CutPrefix(version, "npm:"); ok {
				// an alias: "x": {"version": "npm:real@1.0.0"}
				if at := strings.LastIndexByte(real, '@'); at > 0 {
					name, version = real[:at], real[at+1:]
				}
			}
			r := Resolved{Scope: scope, Ecosystem: "npm", Name: name, Version: version, Evidence: evidence,
				Source: source, Path: p, Dev: d.Dev, Direct: prefix == "" && direct[installed]}
			if strings.HasPrefix(d.Version, "file:") || strings.HasPrefix(d.Version, "link:") {
				r.Local, r.Version, r.Note = true, "", "linked to "+strings.TrimPrefix(strings.TrimPrefix(d.Version, "file:"), "link:")
			}
			out = append(out, r)
			walk(p+"/", d.Dependencies)
		}
	}
	walk("", lock.Dependencies)
	return out
}

type npmV1Dep struct {
	Version      string              `json:"version"`
	Dev          bool                `json:"dev"`
	Dependencies map[string]npmV1Dep `json:"dependencies"`
}

// npmLockName is the npm lockfile of the project in dir: npm reads
// npm-shrinkwrap.json before package-lock.json; both have one format.
func npmLockName(dir string) (string, bool) {
	for _, f := range []string{"npm-shrinkwrap.json", "package-lock.json"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			return f, true
		}
	}
	return "", false
}

// npmResolveKey is npmResolve over any map keyed by install path.
func npmResolveKey[V any](pkgs map[string]V, from, name string) (string, bool) {
	for d := from; ; {
		if path.Base(d) != "node_modules" {
			c := "node_modules/" + name
			if d != "" && d != "." {
				c = d + "/" + c
			}
			if _, ok := pkgs[c]; ok {
				return c, true
			}
		}
		if d == "" || d == "." {
			return "", false
		}
		d = path.Dir(d)
		if d == "." {
			d = ""
		}
	}
}

// npmNameFromPath is the package name a lockfile v2 install path holds:
// "node_modules/a/node_modules/@s/b" is "@s/b". A path without
// node_modules (the root, a workspace directory) has none.
func npmNameFromPath(p string) string {
	i := strings.LastIndex(p, "node_modules/")
	if i < 0 {
		return ""
	}
	return p[i+len("node_modules/"):]
}

// npmDirect: the names the project's package.json depends on directly.
func npmDirect(dir string) map[string]bool {
	out := map[string]bool{}
	data, err := readFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return out
	}
	var pkg map[string]json.RawMessage
	if json.Unmarshal(data, &pkg) != nil {
		return out
	}
	for _, field := range []string{"dependencies", "devDependencies", "peerDependencies", "optionalDependencies"} {
		var deps map[string]string
		if json.Unmarshal(pkg[field], &deps) == nil {
			for name := range deps {
				out[name] = true
			}
		}
	}
	return out
}

// NPMCopyFor picks, by Node's resolution, the installed copy of pkg that a
// file loads: the nearest node_modules/<pkg> from the file's directory up to
// the lockfile's directory. file is repo-relative; deps are one scope's.
func NPMCopyFor(deps []Resolved, scope, file, pkg string) (Resolved, bool) {
	byPath := map[string]Resolved{}
	for _, d := range deps {
		if d.Ecosystem == "npm" && d.Scope == scope && d.Name == pkg {
			byPath[d.Path] = d
		}
	}
	if len(byPath) == 0 {
		return Resolved{}, false
	}
	rel := file
	if scope != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(file, scope+"/"); !ok {
			return Resolved{}, false
		}
	}
	// Directories from the file's own up to the scope root. A file inside
	// node_modules/a/... first looks in node_modules/a/node_modules.
	for d := path.Dir(rel); ; d = path.Dir(d) {
		candidate := "node_modules/" + pkg
		if d != "." && d != "/" {
			candidate = d + "/node_modules/" + pkg
		}
		if r, ok := byPath[candidate]; ok {
			return r, true
		}
		if d == "." || d == "/" {
			break
		}
	}
	return Resolved{}, false
}

// localDirNote names a replacement directory portably: its path when it
// is inside the repository, else only that it is a local directory (an
// absolute or outside path would leave the machine in an upload).
func localDirNote(root, base, p string) string {
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(base, filepath.FromSlash(p))
	}
	if rel, err := filepath.Rel(root, filepath.Clean(abs)); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "the directory " + filepath.ToSlash(rel) + " in this repository"
	}
	return "a local directory outside the repository"
}
