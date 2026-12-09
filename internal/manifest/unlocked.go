package manifest

import (
	"encoding/json"
	"os"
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
	byScope := map[string]map[string]bool{} // scope -> ecosystems resolved
	for _, r := range scanResolved(root, false) {
		if byScope[r.Scope] == nil {
			byScope[r.Scope] = map[string]bool{}
		}
		byScope[r.Scope][r.Ecosystem] = true
	}
	var out []Unlocked
	add := func(dir, file, reason string) {
		out = append(out, Unlocked{File: strings.TrimPrefix(filepath.ToSlash(filepath.Join(relOr(root, dir), file)), "./"), Reason: reason})
	}
	for _, dir := range append([]string{root}, manifestDirs(root, false)...) {
		scope := filepath.ToSlash(relOr(root, dir))
		if scope == "." {
			scope = ""
		}
		if npmDeclares(dir) && !byScope[scope]["npm"] && !npmWorkspaceLocked(root, dir) {
			add(dir, "package.json", "no package-lock.json, pnpm-lock.yaml or yarn.lock covers it")
		}
		if data, err := os.ReadFile(filepath.Join(dir, "Cargo.toml")); err == nil &&
			(cargoDepsTable.Match(data) || cargoDepsDot.Match(data)) {
			if _, ok := lockAbove(root, dir, "Cargo.lock"); !ok {
				add(dir, "Cargo.toml", "no Cargo.lock")
			}
		}
		if composerRequires(dir) {
			if _, err := os.Stat(filepath.Join(dir, "composer.lock")); err != nil {
				add(dir, "composer.json", "no composer.lock")
			}
		}
		missing := func(name string) bool {
			_, err := os.Stat(filepath.Join(dir, name))
			return err != nil
		}
		if data, err := os.ReadFile(filepath.Join(dir, "Podfile")); err == nil && podfilePods.Match(data) && missing("Podfile.lock") {
			add(dir, "Podfile", "no Podfile.lock")
		}
		if data, err := os.ReadFile(filepath.Join(dir, "Cartfile")); err == nil && len(strings.TrimSpace(string(data))) > 0 && missing("Cartfile.resolved") {
			add(dir, "Cartfile", "no Cartfile.resolved")
		}
		if data, err := os.ReadFile(filepath.Join(dir, "Package.swift")); err == nil && reSwiftPackageURL.Match(data) &&
			missing("Package.resolved") && len(xcodeResolved(dir)) == 0 {
			add(dir, "Package.swift", "no Package.resolved")
		}
		if refs, _ := conanDeclared(dir); len(refs) > 0 && missing("conan.lock") {
			file := "conanfile.txt"
			if missing(file) {
				file = "conanfile.py"
			}
			add(dir, file, "no conan.lock")
		}
		if _, err := os.Stat(filepath.Join(dir, "packages.lock.json")); err != nil {
			projects, _ := filepath.Glob(filepath.Join(dir, "*.csproj"))
			sort.Strings(projects)
			for _, p := range projects {
				if data, err := os.ReadFile(p); err == nil && strings.Contains(string(data), "PackageReference") {
					add(dir, filepath.Base(p), "no packages.lock.json: the packages its references bring in are not listed")
				}
			}
		}
		pyLocked := false
		for _, l := range []string{"poetry.lock", "uv.lock", "Pipfile.lock"} {
			if _, ok := lockAbove(root, dir, l); ok {
				pyLocked = true
			}
		}
		if !pyLocked {
			if data, err := os.ReadFile(filepath.Join(dir, "pyproject.toml")); err == nil && pyProjectDeps.Match(data) {
				add(dir, "pyproject.toml", "no poetry.lock, uv.lock or Pipfile.lock")
			}
			if data, err := os.ReadFile(filepath.Join(dir, "Pipfile")); err == nil && pipfilePkgs.Match(data) {
				add(dir, "Pipfile", "no Pipfile.lock")
			}
			if _, err := os.Stat(filepath.Join(dir, "requirements.txt")); err == nil {
				add(dir, "requirements.txt", "not a lockfile: packages its entries bring in are listed only when it pins them too")
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

func npmDeclares(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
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

// npmWorkspaceLocked: a package-lock.json above dir records dir as one of
// its workspace packages (its packages are listed under that lock's unit).
func npmWorkspaceLocked(root, dir string) bool {
	for d := filepath.Dir(dir); strings.HasPrefix(d, root); d = filepath.Dir(d) {
		if data, err := os.ReadFile(filepath.Join(d, "package-lock.json")); err == nil {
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

func composerRequires(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "composer.json"))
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
