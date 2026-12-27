package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/mod/modfile"
)

// A lockfile is the whole list only while it matches its build file and
// holds every package it names. lockMisses finds what a build file names
// that its lockfile does not hold, or holds for another range: the
// lockfile is older than the build file. lockDamage finds a lockfile that
// cannot be read or names packages it does not hold: damaged, or cut
// short. unreadBuildFiles names the build files of package managers that
// are not read at all. Each makes the list incomplete, and says so.

// StaleNote starts the Note of a package a build file names that its
// lockfile does not hold; the lockfile's name follows.
const StaleNote = "not in "

// lockMiss is one package a build file asks for that its lockfile does not
// answer.
type lockMiss struct {
	Ecosystem, Name, Spec string
	File                  string // the build file, in the directory
	Lock                  string // the lockfile's name
	Dev                   bool
	// Was: the range the lockfile recorded, when the package is locked and
	// only the range the build file asks for is not the one recorded.
	Was string
}

// otherRanges is a lockMiss's Was where the lockfile records ranges per
// request, not per project (Yarn): the package is held, for other ranges.
const otherRanges = "\x00"

// npmElsewhere: a range that names a directory, not a registry package.
func npmElsewhere(rng string) bool {
	for _, p := range []string{"workspace:", "link:", "file:", "portal:", "patch:"} {
		if strings.HasPrefix(rng, p) {
			return true
		}
	}
	return false
}

// npmLockDirect reads what the npm lockfile in dir holds at its top level
// (held), and the ranges it recorded for the root package (recorded, nil
// for the old format, which does not record them).
func npmLockDirect(dir string) (held map[string]bool, recorded map[string]string, name string, ok bool) {
	name, has := npmLockName(dir)
	if !has {
		return nil, nil, "", false
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, nil, name, false
	}
	type entry struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	var lock struct {
		Packages     map[string]entry           `json:"packages"`
		Dependencies map[string]json.RawMessage `json:"dependencies"`
	}
	if json.Unmarshal(data, &lock) != nil {
		return nil, nil, name, false
	}
	held = map[string]bool{}
	for k := range lock.Packages {
		if rest, ok := strings.CutPrefix(k, "node_modules/"); ok && !strings.Contains(rest, "/node_modules/") {
			held[rest] = true
		}
	}
	for k := range lock.Dependencies {
		held[k] = true
	}
	if root, ok := lock.Packages[""]; ok {
		recorded = map[string]string{}
		for _, m := range []map[string]string{root.DevDependencies, root.OptionalDependencies, root.Dependencies} {
			for n, v := range m {
				recorded[n] = v
			}
		}
	}
	return held, recorded, name, true
}

// pnpmImporter reads, from pnpm-lock.yaml in lockDir, the dependencies it
// holds for the package in rel ("." is the lockfile's own) and the ranges
// it recorded for them. ok is false when the lockfile has no such package.
func pnpmImporter(lockDir, rel string) (held map[string]bool, recorded map[string]string, ok bool) {
	data, err := readPNPMLock(filepath.Join(lockDir, "pnpm-lock.yaml"))
	if err != nil {
		return nil, nil, false
	}
	lines := yamlLines(data)
	hasImporters := false
	for _, l := range lines {
		if l.indent == 0 && l.key == "importers" {
			hasImporters = true
		}
	}
	depGroup := func(g string) bool {
		return g == "dependencies" || g == "devDependencies" || g == "optionalDependencies"
	}
	held, recorded = map[string]bool{}, map[string]string{}
	ok = !hasImporters && rel == "."
	section, imp, group, name := "", "", "", ""
	for _, l := range lines {
		if l.indent == 0 {
			section, imp, group, name = l.key, "", "", ""
			if !hasImporters {
				group = l.key
			}
			continue
		}
		ind := l.indent
		if hasImporters {
			if section != "importers" {
				continue
			}
			if ind == 2 {
				imp, group, name = l.key, "", ""
				if imp == rel {
					ok = true
				}
				continue
			}
			if imp != rel {
				continue
			}
			if ind == 4 {
				group, name = l.key, ""
				continue
			}
			ind -= 4
		} else if rel != "." {
			continue
		}
		switch {
		case ind == 2 && group == "specifiers":
			recorded[l.key] = l.value
		case ind == 2 && depGroup(group):
			name = l.key
			held[name] = true
		case ind == 4 && l.key == "specifier" && depGroup(group) && name != "":
			recorded[name] = l.value
		}
	}
	return held, recorded, ok
}

// yarnLockAt reads yarn.lock in lockDir as the graph does: with the root
// package.json's resolutions and, for Yarn 1, its workspace packages.
func yarnLockAt(lockDir string) *yarnLock {
	data, err := os.ReadFile(filepath.Join(lockDir, "yarn.lock"))
	if err != nil {
		return nil
	}
	y := parseYarnLock(data)
	y.resolutions = yarnResolutions(lockDir)
	for n, p := range npmWorkspacePackages(lockDir) {
		if _, ok := y.workspaces[n]; !ok {
			y.workspaces[n] = p
		}
	}
	return y
}

// lockMisses lists, for the build files in dir, each package one names
// that the lockfile covering it does not hold.
func lockMisses(root, dir string) []lockMiss {
	var out []lockMiss
	// npm, pnpm, Yarn.
	if ranges, dev := npmRanges(dir); len(ranges) > 0 {
		check := func(lock string, held map[string]bool, recorded map[string]string) {
			for n, rng := range ranges {
				if npmElsewhere(rng) {
					continue
				}
				switch was, known := recorded[n]; {
				case !held[n]:
					out = append(out, lockMiss{Ecosystem: "npm", Name: n, Spec: rng, File: "package.json", Lock: lock, Dev: dev[n]})
				case known && was != rng:
					out = append(out, lockMiss{Ecosystem: "npm", Name: n, Spec: rng, File: "package.json", Lock: lock, Dev: dev[n], Was: was})
				}
			}
		}
		if held, recorded, name, ok := npmLockDirect(dir); ok {
			check(name, held, recorded)
		} else if lockDir, ok := lockAbove(root, dir, "pnpm-lock.yaml"); ok {
			rel := filepath.ToSlash(relOr(lockDir, dir))
			if held, recorded, ok := pnpmImporter(lockDir, rel); ok {
				check("pnpm-lock.yaml", held, recorded)
			}
		} else if _, ok := lockAbove(root, dir, "bun.lock"); ok {
			// Bun's lockfile is not checked.
		} else if lockDir, ok := lockAbove(root, dir, "yarn.lock"); ok {
			if y := yarnLockAt(lockDir); y != nil {
				named := map[string]bool{}
				for _, e := range y.all {
					named[e.name] = true
				}
				for n, rng := range ranges {
					if npmElsewhere(rng) || y.lookup(n, rng) != nil {
						continue
					}
					if _, sibling := y.workspaces[n]; sibling {
						continue
					}
					m := lockMiss{Ecosystem: "npm", Name: n, Spec: rng, File: "package.json", Lock: "yarn.lock", Dev: dev[n]}
					if named[n] {
						m.Was = otherRanges // held, for other ranges than this one
					}
					out = append(out, m)
				}
			}
		}
	}
	// Cargo: the lockfile of the workspace holds every member's crates.
	if lockDir, ok := lockAbove(root, dir, "Cargo.lock"); ok {
		if data, err := os.ReadFile(filepath.Join(lockDir, "Cargo.lock")); err == nil {
			held := map[string]bool{}
			for _, p := range tomlPackages(data) {
				held[tomlString(p.fields["name"])] = true
			}
			var r Result
			scanCargo(dir, &r)
			for _, q := range r.Requires {
				// A dependency the workspace table renames is locked
				// under a name this file does not give.
				if q.LocalPath != "" || held[q.Name] || strings.Contains(q.Evidence, "workspace") {
					continue
				}
				out = append(out, lockMiss{Ecosystem: "cargo", Name: q.Name, Spec: q.Version, File: "Cargo.toml", Lock: "Cargo.lock",
					Dev: strings.Contains(q.Evidence, "[dev-dependencies]") || strings.Contains(q.Evidence, "[build-dependencies]")})
			}
		}
	}
	// Composer: a package another replaces or provides is held.
	if data, file, evidence, ok := composerLock(dir); ok && evidence == EvidenceLocked {
		type pkg struct {
			Name    string            `json:"name"`
			Replace map[string]string `json:"replace"`
			Provide map[string]string `json:"provide"`
		}
		var lock struct {
			Packages    []pkg `json:"packages"`
			PackagesDev []pkg `json:"packages-dev"`
		}
		var c struct {
			Require    map[string]string `json:"require"`
			RequireDev map[string]string `json:"require-dev"`
		}
		cj, err := os.ReadFile(filepath.Join(dir, "composer.json"))
		if err == nil && json.Unmarshal(data, &lock) == nil && json.Unmarshal(cj, &c) == nil {
			held := map[string]bool{}
			for _, p := range append(append([]pkg{}, lock.Packages...), lock.PackagesDev...) {
				held[strings.ToLower(p.Name)] = true
				for _, m := range []map[string]string{p.Replace, p.Provide} {
					for n := range m {
						held[strings.ToLower(n)] = true
					}
				}
			}
			for i, m := range []map[string]string{c.Require, c.RequireDev} {
				for n, spec := range m {
					if composerPlatform(n) || held[strings.ToLower(n)] {
						continue
					}
					out = append(out, lockMiss{Ecosystem: "composer", Name: n, Spec: spec, File: "composer.json", Lock: file, Dev: i == 1})
				}
			}
		}
	}
	// Python: uv.lock and poetry.lock hold every distribution by name.
	for _, lock := range []string{"poetry.lock", "uv.lock"} {
		lockDir, ok := lockAbove(root, dir, lock)
		if !ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(lockDir, lock))
		if err != nil {
			break
		}
		held := map[string]bool{}
		for _, p := range tomlPackages(data) {
			held[normalizePyName(tomlString(p.fields["name"]))] = true
		}
		var r Result
		scanPyproject(dir, &r)
		for _, q := range r.Requires {
			if q.LocalPath != "" || held[q.Name] {
				continue
			}
			spec := q.Version
			if i := strings.Index(spec, ";"); i >= 0 {
				spec = spec[:i] // an environment marker
			}
			if j := strings.Index(spec, "]"); strings.HasPrefix(strings.TrimSpace(spec), "[") && j >= 0 {
				spec = spec[j+1:] // extras
			}
			out = append(out, lockMiss{Ecosystem: "pypi", Name: q.Name, Spec: strings.TrimSpace(spec), File: "pyproject.toml", Lock: lock,
				Dev: strings.Contains(q.Evidence, ".dev.")})
		}
		break
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Ecosystem != out[j].Ecosystem {
			return out[i].Ecosystem < out[j].Ecosystem
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// cutShort is how a lockfile that names packages it does not hold is
// described.
func cutShort(m missingSet) string {
	if m.n() == 1 {
		return "names 1 package it does not hold" + m.list() + ": it is damaged or cut short, and packages may be missing"
	}
	return "names " + itoa(m.n()) + " packages it does not hold" + m.list() + ": it is damaged or cut short, and packages may be missing"
}

const notReadable = "not readable: it is damaged or cut short, and the packages it holds are not listed"

// lockDamage lists the lockfiles in dir that cannot be read, or that name
// packages they do not hold.
func lockDamage(dir string) []Unlocked {
	var out []Unlocked
	add := func(file, reason string) { out = append(out, Unlocked{File: file, Reason: reason}) }
	read := func(name string) ([]byte, bool) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		return data, err == nil
	}
	if data, ok := read("go.mod"); ok {
		if f, err := modfile.Parse("go.mod", data, nil); err != nil || f.Module == nil {
			add("go.mod", "not readable: the modules it requires are not listed")
		}
	}
	for _, name := range []string{"package-lock.json", "npm-shrinkwrap.json", "composer.lock", "Pipfile.lock"} {
		if data, ok := read(name); ok && !json.Valid(data) {
			add(name, notReadable)
		}
	}
	if data, ok := read("Cargo.lock"); ok {
		pkgs := tomlPackages(data)
		held := map[string]bool{}
		for _, p := range pkgs {
			held[tomlString(p.fields["name"])] = true
		}
		var missing missingSet
		for _, p := range pkgs {
			for _, d := range p.arrays["dependencies"] {
				if parts := strings.Fields(d); len(parts) > 0 && !held[parts[0]] {
					missing.add(parts[0])
				}
			}
		}
		if missing.n() > 0 {
			add("Cargo.lock", cutShort(missing))
		}
	}
	if _, ok := read("uv.lock"); ok {
		var lock struct {
			Package []struct {
				Name         string  `toml:"name"`
				Dependencies []uvDep `toml:"dependencies"`
			} `toml:"package"`
		}
		if _, err := toml.DecodeFile(filepath.Join(dir, "uv.lock"), &lock); err != nil {
			add("uv.lock", notReadable)
		} else {
			held := map[string]bool{}
			for _, p := range lock.Package {
				held[normalizePyName(p.Name)] = true
			}
			var missing missingSet
			for _, p := range lock.Package {
				for _, d := range p.Dependencies {
					if !held[normalizePyName(d.Name)] {
						missing.add(d.Name)
					}
				}
			}
			if missing.n() > 0 {
				add("uv.lock", cutShort(missing))
			}
		}
	}
	if _, ok := read("poetry.lock"); ok {
		var lock map[string]any
		if _, err := toml.DecodeFile(filepath.Join(dir, "poetry.lock"), &lock); err != nil {
			add("poetry.lock", notReadable)
		}
	}
	if data, ok := read("yarn.lock"); ok {
		y := parseYarnLock(data)
		y.resolutions = yarnResolutions(dir)
		for n, p := range npmWorkspacePackages(dir) {
			if _, ok := y.workspaces[n]; !ok {
				y.workspaces[n] = p
			}
		}
		var missing missingSet
		for _, e := range y.all {
			if e.workspace != "" {
				continue
			}
			for n, rng := range e.deps {
				if e.optional[n] || npmElsewhere(rng) || y.lookup(n, rng) != nil {
					continue
				}
				if _, sibling := y.workspaces[n]; !sibling {
					missing.add(n + "@" + rng)
				}
			}
		}
		if missing.n() > 0 {
			add("yarn.lock", cutShort(missing))
		}
	}
	if data, err := readPNPMLock(filepath.Join(dir, "pnpm-lock.yaml")); err == nil {
		if reason := pnpmLockDamage(data); reason != "" {
			add("pnpm-lock.yaml", reason)
		}
	}
	return out
}

// pnpmLockDamage checks that every package pnpm-lock.yaml names, for a
// project or for another package, is one it holds.
func pnpmLockDamage(data []byte) string {
	lines := yamlLines(data)
	sections := map[string]bool{}
	for _, l := range lines {
		if l.indent == 0 {
			sections[l.key] = true
		}
	}
	holder := "packages"
	if sections["snapshots"] {
		holder = "snapshots"
	}
	held := map[string]bool{}
	section := ""
	for _, l := range lines {
		if l.indent == 0 {
			section = l.key
			continue
		}
		if section == holder && l.indent == 2 {
			if n, v := pnpmPackageKey(l.key); n != "" {
				held[n+"@"+v] = true
			}
		}
	}
	// ref is the package a locked version string names, or "".
	ref := func(name, v string) string {
		if v == "" {
			return ""
		}
		if _, _, _, local := pnpmLocalRef(v); local {
			return ""
		}
		v = pnpmVersion(strings.TrimPrefix(v, "/"))
		if strings.Contains(v, ":") {
			return "" // a URL or a git reference: keyed another way
		}
		if at := strings.LastIndexByte(v, '@'); at > 0 {
			return v // an alias: "real@1.2.3"
		}
		if i := strings.LastIndexByte(v, '/'); i > 0 {
			return v[:i] + "@" + v[i+1:] // the old form of an alias: "real/1.2.3"
		}
		return name + "@" + v
	}
	depGroup := func(g string) bool {
		return g == "dependencies" || g == "optionalDependencies" || g == "devDependencies"
	}
	var missing missingSet
	want := func(name, v string) {
		if k := ref(name, v); k != "" && !held[k] {
			missing.add(k)
		}
	}
	section = ""
	group, name := "", ""
	for _, l := range lines {
		if l.indent == 0 {
			section, group, name = l.key, "", ""
			if !sections["importers"] && depGroup(section) {
				group = section
			}
			continue
		}
		switch {
		case section == "importers":
			switch l.indent {
			case 4:
				group, name = l.key, ""
			case 6:
				if depGroup(group) {
					name = l.key
					want(name, l.value)
				}
			case 8:
				if depGroup(group) && l.key == "version" && name != "" {
					want(name, l.value)
				}
			}
		case !sections["importers"] && depGroup(section):
			switch l.indent {
			case 2:
				name = l.key
				want(name, l.value)
			case 4:
				if l.key == "version" && name != "" {
					want(name, l.value)
				}
			}
		case section == holder:
			switch l.indent {
			case 2:
				group = ""
			case 4:
				group = l.key
			case 6:
				if group == "dependencies" {
					want(l.key, l.value)
				}
			}
		}
	}
	if missing.n() > 0 {
		return cutShort(missing)
	}
	return ""
}

// unreadManagers are package managers whose files are not read: each
// entry is the files that show one is in use, the lockfile first.
var unreadManagers = []struct {
	what  string
	files []string
}{
	{"Ruby gems", []string{"Gemfile.lock", "gems.locked", "Gemfile", "gems.rb"}},
	{"Dart and Flutter packages", []string{"pubspec.lock", "pubspec.yaml"}},
	{"Elixir packages", []string{"mix.lock", "mix.exs"}},
	{"Erlang packages", []string{"rebar.lock", "rebar.config"}},
	{"Bazel modules", []string{"MODULE.bazel.lock", "MODULE.bazel", "WORKSPACE.bazel", "WORKSPACE"}},
	{"Haskell packages", []string{"stack.yaml.lock", "stack.yaml", "cabal.project.freeze", "cabal.project"}},
	{"Deno packages", []string{"deno.lock"}},
	{"Conda packages", []string{"conda-lock.yml", "environment.yml", "environment.yaml"}},
	{"Nix inputs", []string{"flake.lock"}},
	{"Zig packages", []string{"build.zig.zon"}},
	{"R packages", []string{"renv.lock"}},
	{"Perl modules", []string{"cpanfile.snapshot", "cpanfile"}},
	{".NET tools", []string{".config/dotnet-tools.json", "dotnet-tools.json"}},
}

// unreadBuildFiles names, for each package manager in use in dir that is
// not read, one of its files.
func unreadBuildFiles(dir string) []Unlocked {
	var out []Unlocked
	for _, m := range unreadManagers {
		for _, f := range m.files {
			if st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err == nil && !st.IsDir() {
				out = append(out, Unlocked{File: f, Reason: m.what + " are not read: the packages it names are not listed"})
				break
			}
		}
	}
	return out
}
