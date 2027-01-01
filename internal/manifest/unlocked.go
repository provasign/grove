package manifest

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Unlocked is a build file whose dependencies no lockfile pins: what the
// package manager would install for it is not known from the repository,
// so a bill of materials listing the repository's packages is incomplete.
type Unlocked struct {
	File   string // repo-relative
	Reason string
}

var (
	cargoDepsTable = regexp.MustCompile(`(?m)^\s*\[(?:target\.[^\]]*\.)?(?:dev-|build-)?dependencies(?:\.[^\]]*)?\]`)
	cargoDepsDot   = regexp.MustCompile(`(?m)^\s*(?:dev-|build-)?dependencies\.[A-Za-z0-9_-]+\s*=`)
	pyProjectDeps  = regexp.MustCompile(`(?m)^\s*(?:dependencies\s*=\s*\[\s*["']|\[tool\.poetry\.(?:dev-|group\.[^\]]+\.)?dependencies\])`)
	podfilePods    = regexp.MustCompile(`(?m)^\s*pod\s+["']`)
	pipfilePkgs    = regexp.MustCompile(`(?m)^\s*\[(?:dev-)?packages\]\s*\n\s*[A-Za-z0-9]`)
)

// UnlockedManifests lists the build files under root, in every directory
// a bill of materials reads, that declare dependencies no lockfile pins:
// a package.json no package-lock, pnpm or yarn lock covers; a Cargo.toml
// with no Cargo.lock at or above it; a composer.json requiring packages
// without composer.lock; a C# project without packages.lock.json (its
// direct packages are listed, the ones they bring in are not); a Python
// project with no poetry, uv or Pipfile lock, or only requirements.txt; a
// Package.swift, Podfile, Cartfile or conanfile that names packages
// without its lockfile.
func UnlockedManifests(root string) []Unlocked {
	root = filepath.Clean(root)
	byScope := map[string]map[string]bool{} // scope -> ecosystems a lockfile resolves
	type seen struct {
		installed map[string]int // source -> packages read from an installed tree
		named     int            // packages only the build file names
	}
	other := map[string]*seen{}            // scope + "\x00" + ecosystem
	python := map[string]map[string]bool{} // scope -> Python packages listed
	stale := map[string]*missingSet{}      // build file + "\x00" + lockfile -> packages the lockfile does not hold
	for _, r := range scanResolved(root, false) {
		if r.Ecosystem == "pypi" {
			if python[r.Scope] == nil {
				python[r.Scope] = map[string]bool{}
			}
			python[r.Scope][r.Name] = true
		}
		if lock, ok := strings.CutPrefix(r.Note, StaleNote); ok && r.Asks != "" {
			k := r.Source + "\x00" + lock
			if stale[k] == nil {
				stale[k] = &missingSet{}
			}
			stale[k].add(r.Name)
			continue
		}
		if r.Evidence == EvidenceObserved || r.Asks != "" {
			k := r.Scope + "\x00" + r.Ecosystem
			if other[k] == nil {
				other[k] = &seen{installed: map[string]int{}}
			}
			if r.Asks != "" {
				other[k].named++
			} else {
				other[k].installed[installedSource(r)]++
			}
			continue
		}
		if r.Ecosystem == "npm" && r.Evidence != EvidenceLocked {
			continue
		}
		if byScope[r.Scope] == nil {
			byScope[r.Scope] = map[string]bool{}
		}
		byScope[r.Scope][r.Ecosystem] = true
	}
	// why adds, to the reason a build file is not pinned, what is listed
	// for it all the same.
	why := func(scope, eco, reason string) string {
		o := other[scope+"\x00"+eco]
		if o == nil {
			return reason
		}
		if len(o.installed) > 0 {
			srcs := make([]string, 0, len(o.installed))
			n := 0
			for s, c := range o.installed {
				srcs = append(srcs, s)
				n += c
			}
			sort.Strings(srcs)
			return reason + ": its " + itoa(n) + " packages are read from " + strings.Join(srcs, ", ") + ", " + InstalledNote[:strings.Index(InstalledNote, ";")]
		}
		if o.named > 0 {
			if o.named == 1 {
				return reason + ": the 1 package it names is listed, the packages it brings in are not"
			}
			return reason + ": the " + itoa(o.named) + " packages it names are listed, the packages they bring in are not"
		}
		return reason
	}
	var out []Unlocked
	add := func(dir, file, reason string) {
		out = append(out, Unlocked{File: strings.TrimPrefix(filepath.ToSlash(filepath.Join(relOr(root, dir), file)), "./"), Reason: reason})
	}
	for k, m := range stale {
		file, lock, _ := strings.Cut(k, "\x00")
		if m.n() == 1 {
			out = append(out, Unlocked{File: file, Reason: "names 1 package " + lock + " does not hold" + m.list() + ": the lockfile does not match the build file; the package is listed, what it brings in is not"})
		} else {
			out = append(out, Unlocked{File: file, Reason: "names " + itoa(m.n()) + " packages " + lock + " does not hold" + m.list() + ": the lockfile does not match the build file; they are listed, what they bring in is not"})
		}
	}
	for _, dir := range append([]string{root}, manifestDirs(root, false)...) {
		scope := filepath.ToSlash(relOr(root, dir))
		if scope == "." {
			scope = ""
		}
		// A lockfile that cannot be read, or names what it does not hold;
		// a range the build file has changed since the lockfile was
		// written; a package manager that is not read.
		for _, u := range lockDamage(dir) {
			add(dir, u.File, u.Reason)
		}
		for _, u := range unreadBuildFiles(dir) {
			add(dir, u.File, u.Reason)
		}
		changed := map[string]*missingSet{} // build file + "\x00" + lockfile
		for _, m := range lockMisses(root, dir) {
			if m.Was == "" {
				continue
			}
			k := m.File + "\x00" + m.Lock
			if changed[k] == nil {
				changed[k] = &missingSet{}
			}
			if m.Was == otherRanges {
				changed[k].add(m.Name + " " + m.Spec)
			} else {
				changed[k].add(m.Name + " " + m.Spec + ", was " + m.Was)
			}
		}
		for k, m := range changed {
			file, lock, _ := strings.Cut(k, "\x00")
			n := "asks for " + itoa(m.n()) + " packages in ranges "
			if m.n() == 1 {
				n = "asks for 1 package in a range "
			}
			add(dir, file, n+lock+" did not record"+m.list()+": the lockfile does not match the build file, and a build may use other versions than the ones listed")
		}
		if name, damaged := npmLockName(dir); damaged && npmDeclares(dir) && !byScope[scope]["npm"] && !npmWorkspaceLocked(root, dir) && !npmInstalledCovers(root, dir) {
			add(dir, "package.json", why(scope, "npm", name+" is not readable"))
		} else if npmDeclares(dir) && !byScope[scope]["npm"] && !npmWorkspaceLocked(root, dir) && !npmInstalledCovers(root, dir) {
			if _, ok := lockAbove(root, dir, "bun.lockb"); ok {
				add(dir, "package.json", why(scope, "npm", "only bun.lockb covers it: Bun's binary lockfile is not read (Bun 1.2 and later write bun.lock, which is)"))
			} else {
				add(dir, "package.json", why(scope, "npm", "no package-lock.json, npm-shrinkwrap.json, pnpm-lock.yaml, yarn.lock or bun.lock covers it"))
			}
		}
		if data, err := readFile(filepath.Join(dir, "Cargo.toml")); err == nil &&
			(cargoDepsTable.Match(data) || cargoDepsDot.Match(data)) {
			if _, ok := lockAbove(root, dir, "Cargo.lock"); !ok {
				add(dir, "Cargo.toml", why(scope, "cargo", "no Cargo.lock"))
			}
		}
		if composerRequires(dir) {
			if _, err := os.Stat(filepath.Join(dir, "composer.lock")); err != nil {
				add(dir, "composer.json", why(scope, "composer", "no composer.lock"))
			}
		}
		missing := func(name string) bool {
			_, err := os.Stat(filepath.Join(dir, name))
			return err != nil
		}
		if data, err := readFile(filepath.Join(dir, "Podfile")); err == nil && podfilePods.Match(data) && missing("Podfile.lock") {
			add(dir, "Podfile", why(scope, "cocoapods", "no Podfile.lock"))
		}
		if data, err := readFile(filepath.Join(dir, "Cartfile")); err == nil && len(strings.TrimSpace(string(data))) > 0 && missing("Cartfile.resolved") {
			add(dir, "Cartfile", "no Cartfile.resolved")
		}
		if data, err := readFile(filepath.Join(dir, "Package.swift")); err == nil && reSwiftPackageURL.Match(data) &&
			missing("Package.resolved") && len(xcodeResolved(dir)) == 0 {
			add(dir, "Package.swift", why(scope, "swift", "no Package.resolved"))
		}
		if refs, _ := conanDeclared(dir); len(refs) > 0 && missing("conan.lock") {
			file := "conanfile.txt"
			if missing(file) {
				file = "conanfile.py"
			}
			add(dir, file, "no conan.lock")
		}
		if files := cmakeFetchFiles(dir); len(files) > 0 {
			if n := len(resolvedCMakeFetch(dir, scope)); n == 1 {
				add(dir, files[0], "CMake fetches the 1 project it names when it configures: it is listed, what it fetches in turn is not")
			} else if n > 1 {
				add(dir, files[0], "CMake fetches the "+itoa(n)+" projects it names when it configures: they are listed, what they fetch in turn is not")
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "packages.lock.json")); err != nil && missing("packages.config") {
			projects, _ := filepath.Glob(filepath.Join(dir, "*.csproj"))
			sort.Strings(projects)
			for _, p := range projects {
				if _, _, restored := nugetAssetsFor(root, p); restored {
					continue
				}
				if data, err := readFile(p); err == nil && strings.Contains(string(data), "PackageReference") {
					add(dir, filepath.Base(p), "no packages.lock.json and no restore output (obj/project.assets.json): the packages its references bring in are not listed")
				}
			}
		}
		if reason := goModNotWhole(dir); reason != "" {
			add(dir, "go.mod", reason)
		}
		pyLocked := len(pylockFiles(dir)) > 0
		for _, l := range []string{"poetry.lock", "uv.lock", "Pipfile.lock", "pylock.toml"} {
			if _, ok := lockAbove(root, dir, l); ok {
				pyLocked = true
			}
		}
		if !pyLocked {
			if data, err := readFile(filepath.Join(dir, "pyproject.toml")); err == nil && pyProjectDeps.Match(data) {
				add(dir, "pyproject.toml", why(scope, "pypi", "no poetry.lock, uv.lock, Pipfile.lock or pylock.toml"))
			}
			if data, err := readFile(filepath.Join(dir, "Pipfile")); err == nil && pipfilePkgs.Match(data) {
				add(dir, "Pipfile", why(scope, "pypi", "no Pipfile.lock"))
			}
			// pip-compile's and uv's output pins everything: a lockfile.
			if data, err := readFile(filepath.Join(dir, "requirements.txt")); err == nil && !pipCompiled(data) {
				reason := why(scope, "pypi", "not a lockfile")
				if reason == "not a lockfile" {
					reason += ": packages its entries bring in are listed only when it pins them too"
				}
				add(dir, "requirements.txt", reason)
			}
		}
		// What the other files name, or a lockfile beside them left out: a
		// lockfile above covers a workspace member too.
		held := func(name string) bool {
			for s := scope; ; s = path.Dir(s) {
				if s == "." || s == "/" {
					s = ""
				}
				if python[s][name] {
					return true
				}
				if s == "" {
					return false
				}
			}
		}
		for _, u := range pythonUnread(dir, held, pyLocked) {
			add(dir, u.File, u.Reason)
		}
	}
	for i := range out {
		out[i].Reason = redactURLs(out[i].Reason) // it quotes what the build file asks for
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

func npmDeclares(dir string) bool {
	data, err := readFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return false
	}
	var pkg map[string]json.RawMessage
	if json.Unmarshal(data, &pkg) != nil {
		return false
	}
	for _, k := range []string{"dependencies", "devDependencies", "optionalDependencies"} {
		var m map[string]json.RawMessage
		if json.Unmarshal(pkg[k], &m) == nil && len(m) > 0 {
			return true
		}
	}
	return false
}

// npmWorkspacePackages is the workspace packages dir's package.json
// declares ("workspaces": [globs] or {"packages": [globs]}): name ->
// directory relative to dir.
func npmWorkspacePackages(dir string) map[string]string {
	data, err := readFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil
	}
	var pkg struct {
		Workspaces json.RawMessage `json:"workspaces"`
	}
	if json.Unmarshal(data, &pkg) != nil || len(pkg.Workspaces) == 0 {
		return nil
	}
	var globs []string
	if json.Unmarshal(pkg.Workspaces, &globs) != nil {
		var obj struct {
			Packages []string `json:"packages"`
		}
		if json.Unmarshal(pkg.Workspaces, &obj) != nil {
			return nil
		}
		globs = obj.Packages
	}
	out := map[string]string{}
	for _, g := range globs {
		if strings.HasPrefix(g, "!") {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(dir, filepath.FromSlash(strings.TrimSuffix(g, "/"))))
		for _, m := range matches {
			b, err := readFile(filepath.Join(m, "package.json"))
			if err != nil {
				continue
			}
			var w struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(b, &w) == nil && w.Name != "" {
				if rel, err := filepath.Rel(dir, m); err == nil {
					out[w.Name] = filepath.ToSlash(rel)
				}
			}
		}
	}
	return out
}

// npmWorkspaceLocked: a package-lock.json above dir records dir as one of
// its workspace packages (its packages are listed under that lock's unit),
// or dir is a workspace of a project above it with a lockfile and depends
// only on sibling workspaces: nothing of its own is left to lock (Yarn 1
// does not list workspaces in yarn.lock).
func npmWorkspaceLocked(root, dir string) bool {
	for d := filepath.Dir(dir); strings.HasPrefix(d, root); d = filepath.Dir(d) {
		if npmOnlySiblings(d, dir) {
			return true
		}
		lockName, _ := npmLockName(d)
		if data, err := readFile(filepath.Join(d, lockName)); err == nil && lockName != "" {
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

// npmOnlySiblings: d has a JavaScript lockfile and declares dir as one of
// its workspaces, and every dependency dir declares is another of them.
func npmOnlySiblings(d, dir string) bool {
	locked := false
	for _, f := range []string{"yarn.lock", "pnpm-lock.yaml", "bun.lock", "package-lock.json", "npm-shrinkwrap.json"} {
		if _, err := os.Stat(filepath.Join(d, f)); err == nil {
			locked = true
			break
		}
	}
	if !locked {
		return false
	}
	ws := npmWorkspacePackages(d)
	rel, err := filepath.Rel(d, dir)
	if err != nil || len(ws) == 0 {
		return false
	}
	member := false
	for _, r := range ws {
		if r == filepath.ToSlash(rel) {
			member = true
			break
		}
	}
	if !member {
		return false
	}
	data, err := readFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return false
	}
	var pkg map[string]json.RawMessage
	if json.Unmarshal(data, &pkg) != nil {
		return false
	}
	for _, k := range []string{"dependencies", "devDependencies", "optionalDependencies"} {
		var m map[string]json.RawMessage
		if json.Unmarshal(pkg[k], &m) != nil {
			continue
		}
		for name := range m {
			if _, ok := ws[name]; !ok {
				return false
			}
		}
	}
	return true
}

func composerRequires(dir string) bool {
	data, err := readFile(filepath.Join(dir, "composer.json"))
	if err != nil {
		return false
	}
	var c struct {
		Require    map[string]string `json:"require"`
		RequireDev map[string]string `json:"require-dev"`
	}
	if json.Unmarshal(data, &c) != nil {
		return false
	}
	for _, m := range []map[string]string{c.Require, c.RequireDev} {
		for name := range m {
			// php, ext-*, lib-*, composer-plugin-api: the platform, not packages.
			if strings.Contains(name, "/") {
				return true
			}
		}
	}
	return false
}

// installedSource names where an installed package was read from: the
// file, or for a virtual environment its directory.
func installedSource(r Resolved) string {
	if r.Ecosystem == "pypi" {
		for _, lib := range []string{"/lib/", "/Lib/"} {
			if i := strings.Index(r.Source, lib); i >= 0 {
				return r.Source[:i]
			}
		}
	}
	return r.Source
}

// goModNotWhole says why the go.mod in dir does not hold every module the
// build needs, when nothing else lists them: a go.mod written for Go
// below 1.17 names direct requirements only, and one that is not tidy
// lacks modules its imports need. "" when the list is whole: the vendored
// modules, or the build list the Go pass recorded for the root module.
func goModNotWhole(dir string) string {
	v, old := GoModDirectOnly(dir)
	if goVendored(dir) != nil {
		return ""
	}
	if rec, ok := readGoModules(dir); ok {
		return rec.Problem
	}
	if old {
		return "written for go " + v + ", which lists direct requirements only: the modules they bring in are not listed (indexing the module itself records them)"
	}
	return ""
}
