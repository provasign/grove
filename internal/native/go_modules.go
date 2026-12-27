package native

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/provasign/grove/internal/core"
)

// goModuleDirs places the repository's Go packages by the go.mod files in
// it. `go list ./...` names the packages of one module (or of a workspace
// that loads); a nested module, and a file the build tags leave out, are in
// no listing. Their imports are still written in full, and the module lines
// say which directory each names (grafana: 46 nested modules, 2026-12-27).
type goModuleDirs struct {
	dirs     map[string][]string // import path -> package directories
	files    map[string][]string // package directory -> its files, tests excluded
	moduleOf map[string]string   // package directory -> its module's directory
}

func newGoModuleDirs(root string, files []string) *goModuleDirs {
	m := &goModuleDirs{dirs: map[string][]string{}, files: map[string][]string{}, moduleOf: map[string]string{}}
	modulePath := map[string]string{} // directory -> module path, "" when it has no go.mod
	module := func(dir string) string {
		p, ok := modulePath[dir]
		if !ok {
			if data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(dir), "go.mod")); err == nil {
				p = modfile.ModulePath(data)
			}
			modulePath[dir] = p
		}
		return p
	}
	seen := map[string]bool{}
	for _, f := range files {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		dir := packageDir(f)
		library := !strings.HasSuffix(f, "_test.go")
		if library {
			m.files[dir] = append(m.files[dir], f)
		}
		if seen[dir] {
			continue
		}
		seen[dir] = true
		for at := path.Clean(dir); ; at = path.Dir(at) {
			if p := module(at); p != "" {
				rel := dir
				if at != "." {
					rel = strings.TrimPrefix(strings.TrimPrefix(dir, at), "/")
				}
				imp := path.Join(p, rel)
				m.dirs[imp] = append(m.dirs[imp], dir)
				m.moduleOf[dir] = at
				break
			}
			if at == "." || at == "/" {
				break
			}
		}
	}
	return m
}

// dirOf is the directory the import path imp names in a file of fromDir, ""
// when it is outside the repository. Two modules of one name (copies kept as
// fixtures) are told apart by the importing file's own module, or not at all.
func (m *goModuleDirs) dirOf(fromDir, imp string) string {
	found := m.dirs[imp]
	if len(found) == 1 {
		return found[0]
	}
	for _, d := range found {
		if own, ok := m.moduleOf[fromDir]; ok && m.moduleOf[d] == own {
			return d
		}
	}
	return ""
}

// matches reports whether dir is the package imp names in a file of fromDir:
// the one of that file's own module when several modules have the name.
func (m *goModuleDirs) matches(fromDir, dir, imp string, listed map[string][]string) bool {
	if m != nil {
		if own := m.dirOf(fromDir, imp); own != "" {
			return own == dir
		}
	}
	return goDirMatchesImport(dir, imp, listed)
}

// dropForeign removes the edges that lead from a file to another module's
// package of a name its own module has. The type checker finds a package by
// import path, and with a copy of a module in the repository the path names
// two.
func (m *goModuleDirs) dropForeign(edges []core.Edge) []core.Edge {
	shared := map[string]string{} // package directory -> its import path, when several have it
	for imp, dirs := range m.dirs {
		if len(dirs) > 1 {
			for _, d := range dirs {
				shared[d] = imp
			}
		}
	}
	if len(shared) == 0 {
		return edges
	}
	dirOfID := func(id string) string {
		file, _, _ := strings.Cut(strings.TrimPrefix(id, "file:"), "::")
		return packageDir(file)
	}
	kept := edges[:0]
	for _, e := range edges {
		from, to := dirOfID(e.From), dirOfID(e.To)
		if imp, ok := shared[to]; ok && from != to {
			if own := m.dirOf(from, imp); own != "" && own != to {
				continue
			}
		}
		kept = append(kept, e)
	}
	return kept
}

// extend adds the packages listed does not name, and returns the result.
func (m *goModuleDirs) extend(listed map[string][]string) map[string][]string {
	out := make(map[string][]string, len(listed)+len(m.dirs))
	for imp, dirs := range m.dirs {
		out[imp] = dirs
	}
	for imp, dirs := range listed {
		out[imp] = dirs
	}
	return out
}
