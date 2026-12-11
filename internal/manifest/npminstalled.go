package manifest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// A JavaScript project with no lockfile still has, once installed, an
// exact record of what was installed:
//
//   - npm 7 and later write node_modules/.package-lock.json, a lockfile of
//     the installed tree;
//   - pnpm writes node_modules/.pnpm/lock.yaml, the lockfile it installed
//     from;
//   - any node_modules tree holds each package's own package.json, and
//     Node's resolution says which copy a package loads.
//
// These are read only when no lockfile covers the project. They say what
// is installed on this machine, not what the repository pins.

// InstalledNote marks a package read from an installed tree.
const InstalledNote = "as installed on this machine; no lockfile pins it"

// npmInstalled is the installed tree of the project in dir, as lockfile
// content: pnpm's (source ends in ".yaml"), or npm's format, read from the
// hidden lockfile or built from the package.json files under node_modules.
func npmInstalled(dir string) (data []byte, source string, ok bool) {
	nm := filepath.Join(dir, "node_modules")
	if st, err := os.Stat(nm); err != nil || !st.IsDir() {
		return nil, "", false
	}
	if d, err := readPNPMLock(filepath.Join(nm, ".pnpm", "lock.yaml")); err == nil && len(d) > 0 {
		return d, "node_modules/.pnpm/lock.yaml", true
	}
	pkgs := map[string]*npmInstalledEntry{}
	source = "node_modules/.package-lock.json"
	if b, err := os.ReadFile(filepath.Join(nm, ".package-lock.json")); err == nil {
		var lock struct {
			Packages map[string]*npmInstalledEntry `json:"packages"`
		}
		if json.Unmarshal(b, &lock) == nil {
			pkgs = lock.Packages
		}
	}
	if len(pkgs) == 0 {
		// pnpm's store without its lockfile: the packages are not laid
		// out where Node's resolution alone finds them.
		if _, err := os.Stat(filepath.Join(nm, ".pnpm")); err == nil {
			return nil, "", false
		}
		// A node_modules directory no package manager wrote (a test
		// fixture kept in the repository) is not an installed tree.
		if !npmManagerWrote(nm) {
			return nil, "", false
		}
		pkgs, source = map[string]*npmInstalledEntry{}, "node_modules"
		npmWalkInstalled(dir, "", pkgs, 0)
	}
	if len(pkgs) == 0 {
		return nil, "", false
	}
	// The project itself, and each directory a link points to, state
	// their dependencies in their own package.json.
	units := []string{""}
	for _, e := range pkgs {
		if e.Link && e.Resolved != "" && !strings.Contains(e.Resolved, "node_modules/") {
			units = append(units, e.Resolved)
		}
	}
	sort.Strings(units)
	for _, u := range units {
		if _, have := pkgs[u]; have {
			continue
		}
		if e, ok := npmInstalledManifest(filepath.Join(dir, filepath.FromSlash(u)), true); ok {
			pkgs[u] = e
		}
	}
	if source == "node_modules" {
		npmMarkDev(pkgs)
	}
	b, err := json.Marshal(map[string]any{"lockfileVersion": 3, "packages": pkgs})
	if err != nil {
		return nil, "", false
	}
	return b, source, true
}

type npmInstalledEntry struct {
	Version              string            `json:"version,omitempty"`
	Name                 string            `json:"name,omitempty"`
	Dev                  bool              `json:"dev,omitempty"`
	Link                 bool              `json:"link,omitempty"`
	Resolved             string            `json:"resolved,omitempty"`
	Dependencies         map[string]string `json:"dependencies,omitempty"`
	DevDependencies      map[string]string `json:"devDependencies,omitempty"`
	OptionalDependencies map[string]string `json:"optionalDependencies,omitempty"`
	PeerDependencies     map[string]string `json:"peerDependencies,omitempty"`
	PeerDependenciesMeta map[string]struct {
		Optional bool `json:"optional"`
	} `json:"peerDependenciesMeta,omitempty"`
}

// npmInstalledManifest reads a package.json as a lockfile entry; a unit
// (the project, a workspace) keeps its devDependencies.
func npmInstalledManifest(dir string, unit bool) (*npmInstalledEntry, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil, false
	}
	var e npmInstalledEntry
	if json.Unmarshal(b, &e) != nil {
		return nil, false
	}
	e.Dev, e.Link, e.Resolved = false, false, ""
	if !unit {
		e.DevDependencies = nil
	}
	return &e, true
}

// npmWalkInstalled adds every package under <dir>/<prefix>node_modules,
// keyed by its install path as a lockfile keys it. A link to a directory
// of the project is a link entry, as npm records a workspace.
func npmWalkInstalled(dir, prefix string, pkgs map[string]*npmInstalledEntry, depth int) {
	if depth > 24 {
		return
	}
	nm := filepath.Join(dir, filepath.FromSlash(prefix), "node_modules")
	entries, err := os.ReadDir(nm)
	if err != nil {
		return
	}
	add := func(name string) {
		key := prefix + "node_modules/" + name
		abs := filepath.Join(nm, filepath.FromSlash(name))
		if st, err := os.Lstat(abs); err == nil && st.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(abs)
			if err != nil {
				return
			}
			base, _ := filepath.EvalSymlinks(dir)
			rel, err := filepath.Rel(base, target)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return
			}
			pkgs[key] = &npmInstalledEntry{Link: true, Resolved: filepath.ToSlash(rel)}
			return
		}
		e, ok := npmInstalledManifest(abs, false)
		if !ok || e.Version == "" {
			return
		}
		if e.Name == name {
			e.Name = "" // set only for an alias, as in a lockfile
		}
		pkgs[key] = e
		npmWalkInstalled(dir, key+"/", pkgs, depth+1)
	}
	for _, ent := range entries {
		n := ent.Name()
		if strings.HasPrefix(n, ".") {
			continue
		}
		if strings.HasPrefix(n, "@") {
			scoped, _ := os.ReadDir(filepath.Join(nm, n))
			for _, s := range scoped {
				if !strings.HasPrefix(s.Name(), ".") {
					add(n + "/" + s.Name())
				}
			}
			continue
		}
		add(n)
	}
}

// resolvedNPMInstalled lists the installed tree of the project in dir
// when no lockfile covers it.
func resolvedNPMInstalled(root, dir, scope string) []Resolved {
	data, source, ok := npmInstalled(dir)
	if !ok {
		return nil
	}
	var out []Resolved
	if strings.HasSuffix(source, ".yaml") {
		out = resolvedPNPMLock(data, root, dir, dir, scope, joinScope(scope, source), EvidenceObserved)
	} else {
		out = resolvedNPMLock(data, dir, scope, joinScope(scope, source), EvidenceObserved)
	}
	for i := range out {
		if out[i].Note == "" {
			out[i].Note = InstalledNote
		}
	}
	return out
}

// npmInstalledCovers: a directory above dir, up to root, holds an
// installed tree that lists dir as one of its linked packages (a
// workspace installed without a lockfile).
func npmInstalledCovers(root, dir string) bool {
	for d := filepath.Dir(dir); strings.HasPrefix(d, root); d = filepath.Dir(d) {
		if data, source, ok := npmInstalled(d); ok && !strings.HasSuffix(source, ".yaml") {
			var lock struct {
				Packages map[string]json.RawMessage `json:"packages"`
			}
			rel, _ := filepath.Rel(d, dir)
			if json.Unmarshal(data, &lock) == nil && lock.Packages[filepath.ToSlash(rel)] != nil {
				return true
			}
		}
		if d == root || filepath.Dir(d) == d {
			break
		}
	}
	return false
}

// npmMarkDev marks, in a tree read from node_modules (which records no
// dev flag), the packages only devDependencies reach: everything the
// project and its linked packages do not reach through their
// dependencies, optional and peer dependencies.
func npmMarkDev(pkgs map[string]*npmInstalledEntry) {
	reached := map[string]bool{}
	var queue []string
	visit := func(from string, deps ...map[string]string) {
		for _, m := range deps {
			for name := range m {
				if key, ok := npmResolveKey(pkgs, from, name); ok && !reached[key] {
					reached[key] = true
					queue = append(queue, key)
				}
			}
		}
	}
	for key, e := range pkgs {
		if !strings.Contains(key, "node_modules/") { // the project, a linked directory
			visit(key, e.Dependencies, e.OptionalDependencies, e.PeerDependencies)
		}
	}
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		e := pkgs[key]
		if e.Link {
			if t, ok := pkgs[e.Resolved]; ok {
				visit(e.Resolved, t.Dependencies, t.OptionalDependencies, t.PeerDependencies)
			}
			continue
		}
		visit(key, e.Dependencies, e.OptionalDependencies, e.PeerDependencies)
	}
	for key, e := range pkgs {
		if strings.Contains(key, "node_modules/") && !reached[key] {
			e.Dev = true
		}
	}
}

// npmManagerWrote reports whether a package manager installed the tree:
// Yarn leaves .yarn-integrity (1.x) or .yarn-state.yml, pnpm
// .modules.yaml, and npm before 7 writes _resolved and _id into each
// installed package.json.
func npmManagerWrote(nm string) bool {
	for _, f := range []string{".yarn-integrity", ".yarn-state.yml", ".modules.yaml"} {
		if _, err := os.Stat(filepath.Join(nm, f)); err == nil {
			return true
		}
	}
	entries, err := os.ReadDir(nm)
	if err != nil {
		return false
	}
	stamped := func(dir string) bool {
		b, err := os.ReadFile(filepath.Join(dir, "package.json"))
		return err == nil && (bytes.Contains(b, []byte(`"_resolved"`)) || bytes.Contains(b, []byte(`"_id"`)))
	}
	for _, ent := range entries {
		n := ent.Name()
		if strings.HasPrefix(n, ".") {
			continue
		}
		if !strings.HasPrefix(n, "@") {
			if stamped(filepath.Join(nm, n)) {
				return true
			}
			continue
		}
		scoped, _ := os.ReadDir(filepath.Join(nm, n))
		for _, sc := range scoped {
			if stamped(filepath.Join(nm, n, sc.Name())) {
				return true
			}
		}
	}
	return false
}
