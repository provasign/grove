package manifest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// ---- Go: go.mod, and each required module's go.mod in the module cache ----

// goModCache is GOMODCACHE as the go command defaults it.
func goModCache() string {
	if c := os.Getenv("GOMODCACHE"); c != "" {
		return c
	}
	if p := os.Getenv("GOPATH"); p != "" {
		return filepath.Join(filepath.SplitList(p)[0], "pkg", "mod")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "go", "pkg", "mod")
}

// goModOf reads a module version's go.mod from the module cache: the
// download cache's .mod file, else the extracted module's go.mod.
func goModOf(path, version string) ([]byte, bool) {
	ep, err1 := module.EscapePath(path)
	ev, err2 := module.EscapeVersion(version)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	cache := goModCache()
	if b, err := readFile(filepath.Join(cache, "cache", "download", filepath.FromSlash(ep), "@v", ev+".mod")); err == nil {
		return b, true
	}
	if b, err := readFile(filepath.Join(cache, filepath.FromSlash(ep)+"@"+ev, "go.mod")); err == nil {
		return b, true
	}
	return nil, false
}

func (g *graphScan) goGraph(dir, scope string) {
	data, err := readFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return
	}
	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil || f.Module == nil {
		return
	}
	source := joinScope(scope, "go.mod")
	type sel struct {
		node             GraphNode
		modPath, version string // the module whose go.mod gives its requirements
		localDir         string
	}
	selected := map[string]*sel{}
	for _, r := range f.Require {
		selected[r.Mod.Path] = &sel{node: GraphNode{Ecosystem: "go", Name: r.Mod.Path, Version: r.Mod.Version}, modPath: r.Mod.Path, version: r.Mod.Version}
	}
	// Modules the build uses that go.mod does not list (vendored, or the
	// recorded build list): reached through the modules that require them.
	more, _, _ := goModulesBeyond(g.root, dir)
	for p, v := range more {
		if _, ok := selected[p]; !ok && p != f.Module.Mod.Path {
			selected[p] = &sel{node: GraphNode{Ecosystem: "go", Name: p, Version: v}, modPath: p, version: v}
		}
	}
	for _, rep := range f.Replace {
		s, ok := selected[rep.Old.Path]
		if !ok || (rep.Old.Version != "" && rep.Old.Version != s.version) {
			continue
		}
		if rep.New.Version == "" {
			d := rep.New.Path
			if !filepath.IsAbs(d) {
				d = filepath.Join(dir, filepath.FromSlash(d))
			}
			s.localDir = filepath.Clean(d)
		} else {
			s.node.Version, s.modPath, s.version = rep.New.Version, rep.New.Path, rep.New.Version
		}
	}
	unit := unitNode("go", scope)
	for _, r := range f.Require {
		kind := ""
		if r.Indirect {
			kind = "indirect"
		}
		g.add(GraphEdge{Scope: scope, From: unit, To: selected[r.Mod.Path].node, Kind: kind, Source: source})
	}
	var missing []string
	paths := make([]string, 0, len(selected))
	for p := range selected {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		s := selected[p]
		var md []byte
		ok := false
		if s.localDir != "" {
			md, err = readFile(filepath.Join(s.localDir, "go.mod"))
			ok = err == nil
		} else {
			md, ok = goModOf(s.modPath, s.version)
		}
		if !ok {
			missing = append(missing, s.modPath+"@"+s.version)
			continue
		}
		mf, err := modfile.ParseLax("go.mod", md, nil)
		if err != nil {
			missing = append(missing, s.modPath+"@"+s.version)
			continue
		}
		for _, r := range mf.Require {
			// Its requirement, at the version this build selects; one the
			// build does not select (a pruned module graph) is not an edge
			// of this build.
			if t, ok := selected[r.Mod.Path]; ok {
				kind := ""
				if r.Indirect {
					kind = "indirect" // as that module's go.mod marks it
				}
				g.add(GraphEdge{Scope: scope, From: s.node, To: t.node, Kind: kind, Source: source})
			}
		}
	}
	if len(missing) > 0 {
		g.gap(source, fmt.Sprintf("%d required modules' go.mod not in the module cache (%s)", len(missing), strings.Join(firstN(missing, 3), ", ")))
	}
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return append(append([]string{}, s[:n]...), "...")
	}
	return s
}

// ---- Cargo (Cargo.lock) ----

func (g *graphScan) cargoGraph(dir, scope string) {
	data, err := readFile(filepath.Join(dir, "Cargo.lock"))
	if err != nil {
		return
	}
	source := joinScope(scope, "Cargo.lock")
	pkgs := tomlPackages(data)
	// The repository's own crates (no source): their directories, by
	// name. A lockfile's own tree first; then the rest of the repository
	// (a fuzz crate's lock records the crate above it), nearest first.
	unitDir := map[string]string{}
	dirs := append([]string{dir}, manifestDirsUnder(g.root, dir)...)
	for d := filepath.Dir(dir); strings.HasPrefix(d, g.root) && d != dir; d = filepath.Dir(d) {
		dirs = append(dirs, d)
		if d == g.root {
			break
		}
	}
	dirs = append(dirs, append([]string{g.root}, manifestDirs(g.root, false)...)...)
	for _, d := range dirs {
		var r Result
		scanCargo(d, &r)
		for _, p := range r.Packages {
			u := filepath.ToSlash(relOr(g.root, d))
			if _, dup := unitDir[p.Name]; !dup {
				unitDir[p.Name] = u
			}
		}
	}
	type crate struct {
		name, version, source string
		deps                  []string
	}
	byName := map[string][]crate{}
	var all []crate
	for _, p := range pkgs {
		c := crate{name: tomlString(p.fields["name"]), version: tomlString(p.fields["version"]), source: tomlString(p.fields["source"]), deps: p.arrays["dependencies"]}
		byName[c.name] = append(byName[c.name], c)
		all = append(all, c)
	}
	var unknownUnits missingSet
	node := func(c crate) GraphNode {
		if c.source == "" {
			if u, ok := unitDir[c.name]; ok {
				return unitNode("cargo", u)
			}
			unknownUnits.add(c.name)
			return unitNode("cargo", joinUnit(scope, c.name))
		}
		return GraphNode{Ecosystem: "cargo", Name: c.name, Version: c.version}
	}
	var missing missingSet
	for _, c := range all {
		from := node(c)
		for _, d := range c.deps {
			// "name", "name version" or "name version (source)".
			parts := strings.Fields(d)
			if len(parts) == 0 {
				continue
			}
			cands := byName[parts[0]]
			if len(parts) >= 2 {
				var m []crate
				for _, x := range cands {
					if x.version == parts[1] && (len(parts) < 3 || strings.Trim(strings.Join(parts[2:], " "), "()") == x.source) {
						m = append(m, x)
					}
				}
				cands = m
			}
			if len(cands) != 1 {
				missing.add(c.name + " -> " + d)
				continue
			}
			g.add(GraphEdge{Scope: scope, From: from, To: node(cands[0]), Source: source})
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" dependencies not resolved to one package"+missing.list())
	}
	if unknownUnits.n() > 0 {
		g.gap(source, itoa(unknownUnits.n())+" local crates whose directory was not found"+unknownUnits.list())
	}
}

// manifestDirsUnder is every manifest directory below dir.
func manifestDirsUnder(root, dir string) []string {
	var out []string
	for _, d := range manifestDirs(root, false) {
		if strings.HasPrefix(d, dir+string(filepath.Separator)) {
			out = append(out, d)
		}
	}
	return out
}

// ---- Composer (composer.lock) ----

func composerPlatform(name string) bool {
	return !strings.Contains(name, "/") // php, ext-*, lib-*, composer-plugin-api, ...
}

func (g *graphScan) composerGraph(dir, scope string) {
	data, file, _, ok := composerLock(dir)
	if !ok {
		return
	}
	source := joinScope(scope, file)
	type pkg struct {
		Name    string            `json:"name"`
		Version string            `json:"version"`
		Require map[string]string `json:"require"`
		Replace map[string]string `json:"replace"`
		Provide map[string]string `json:"provide"`
	}
	var lock struct {
		Packages    []pkg `json:"packages"`
		PackagesDev []pkg `json:"packages-dev"`
	}
	if json.Unmarshal(data, &lock) != nil {
		g.gap(source, "not readable")
		return
	}
	nodeOf := func(p pkg) GraphNode {
		return GraphNode{Ecosystem: "composer", Name: p.Name, Version: strings.TrimPrefix(p.Version, "v")}
	}
	byName := map[string]GraphNode{}
	all := append(append([]pkg{}, lock.Packages...), lock.PackagesDev...)
	for _, p := range all {
		byName[strings.ToLower(p.Name)] = nodeOf(p)
	}
	for _, p := range all {
		// A package that replaces or provides another satisfies it.
		for _, m := range []map[string]string{p.Replace, p.Provide} {
			for n := range m {
				if _, real := byName[strings.ToLower(n)]; !real {
					byName[strings.ToLower(n)] = nodeOf(p)
				}
			}
		}
	}
	var missing missingSet
	edge := func(from GraphNode, name, kind string) {
		if composerPlatform(name) {
			return
		}
		to, ok := byName[strings.ToLower(name)]
		if !ok {
			missing.add(name)
			return
		}
		g.add(GraphEdge{Scope: scope, From: from, To: to, Kind: kind, Source: source})
	}
	if cj, err := readFile(filepath.Join(dir, "composer.json")); err == nil {
		var c struct {
			Require    map[string]string `json:"require"`
			RequireDev map[string]string `json:"require-dev"`
		}
		if json.Unmarshal(cj, &c) == nil {
			for n := range c.Require {
				edge(unitNode("composer", scope), n, "")
			}
			for n := range c.RequireDev {
				edge(unitNode("composer", scope), n, "dev")
			}
		}
	}
	for _, p := range all {
		for n := range p.Require {
			edge(nodeOf(p), n, "")
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" requirements not in the lockfile"+missing.list())
	}
}

// ---- NuGet (packages.lock.json) ----

func (g *graphScan) nugetGraph(dir, scope string) {
	data, err := readFile(filepath.Join(dir, "packages.lock.json"))
	if err != nil {
		projects, _ := filepath.Glob(filepath.Join(dir, "*.csproj"))
		sort.Strings(projects)
		for _, p := range projects {
			if a, source, ok := nugetAssetsFor(g.root, p); ok {
				g.nugetAssetsGraph(a, scope, source)
			}
		}
		return
	}
	source := joinScope(scope, "packages.lock.json")
	var lock struct {
		Dependencies map[string]map[string]struct {
			Type         string            `json:"type"`
			Resolved     string            `json:"resolved"`
			Dependencies map[string]string `json:"dependencies"`
		} `json:"dependencies"`
	}
	if json.Unmarshal(data, &lock) != nil {
		g.gap(source, "not readable")
		return
	}
	unit := unitNode("nuget", scope)
	var missing missingSet
	fws := make([]string, 0, len(lock.Dependencies))
	for fw := range lock.Dependencies {
		fws = append(fws, fw)
	}
	sort.Strings(fws)
	for _, fw := range fws {
		entries := lock.Dependencies[fw]
		byLower := map[string]string{}
		for n := range entries {
			byLower[strings.ToLower(n)] = n
		}
		nodeOf := func(n string) (GraphNode, bool) {
			key, ok := byLower[strings.ToLower(n)]
			if !ok {
				return GraphNode{}, false
			}
			e := entries[key]
			if e.Type == "Project" {
				if d, ok := g.csprojDir(key); ok {
					return unitNode("nuget", d), true
				}
				return GraphNode{}, false
			}
			return GraphNode{Ecosystem: "nuget", Name: key, Version: e.Resolved}, true
		}
		for n, e := range entries {
			switch e.Type {
			case "Direct":
				if to, ok := nodeOf(n); ok {
					g.add(GraphEdge{Scope: scope, From: unit, To: to, Source: source})
				}
			case "Project":
				if to, ok := nodeOf(n); ok {
					g.add(GraphEdge{Scope: scope, From: unit, To: to, Source: source})
				} else {
					missing.add(n)
				}
				continue // the project's own lockfile gives its edges
			}
			from, _ := nodeOf(n)
			for d := range e.Dependencies {
				to, ok := nodeOf(d)
				if !ok {
					missing.add(n + " -> " + d)
					continue
				}
				g.add(GraphEdge{Scope: scope, From: from, To: to, Source: source})
			}
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" dependencies or project references not resolved"+missing.list())
	}
}

// ---- Python (poetry.lock, uv.lock) ----

// pyReqName is the distribution a PEP 508 requirement names.
func pyReqName(req string) string {
	req = strings.TrimSpace(req)
	if i := strings.IndexAny(req, " <>=!~;[(@"); i >= 0 {
		req = req[:i]
	}
	return normalizePyName(req)
}

func (g *graphScan) pythonGraph(dir, scope string) {
	if _, err := os.Stat(filepath.Join(dir, "uv.lock")); err == nil {
		g.uvGraph(dir, scope)
		return
	}
	if _, err := os.Stat(filepath.Join(dir, "poetry.lock")); err == nil {
		g.poetryGraph(dir, scope)
		return
	}
	if _, err := os.Stat(filepath.Join(dir, "Pipfile.lock")); err == nil {
		return // no edges; a pylock.toml beside it is not what is read
	}
	if len(pylockFiles(dir)) > 0 {
		g.pylockGraph(dir, scope)
		return
	}
	// pip-compile's requirements.txt names, under each pin, what needs it.
	if g.requirementsViaGraph(dir, scope) {
		return
	}
	// No lockfile: what each installed distribution says it requires.
	g.venvGraph(dir, scope)
	// Pipfile.lock and a plain requirements.txt record no edges:
	// coverResolved reports their packages.
}

type uvDep struct {
	Name    string `toml:"name"`
	Version string `toml:"version"`
	Marker  string `toml:"marker"`
	Extra   any    `toml:"extra"`
}

func (g *graphScan) uvGraph(dir, scope string) {
	source := joinScope(scope, "uv.lock")
	var lock struct {
		Package []struct {
			Name         string             `toml:"name"`
			Version      string             `toml:"version"`
			Source       map[string]any     `toml:"source"`
			Dependencies []uvDep            `toml:"dependencies"`
			Optional     map[string][]uvDep `toml:"optional-dependencies"`
			Dev          map[string][]uvDep `toml:"dev-dependencies"`
		} `toml:"package"`
	}
	if _, err := toml.DecodeFile(filepath.Join(dir, "uv.lock"), &lock); err != nil {
		g.gap(source, "not readable: "+err.Error())
		return
	}
	nodes := map[string][]GraphNode{} // normalized name -> versions
	nodeOf := make([]GraphNode, len(lock.Package))
	for i, p := range lock.Package {
		n := normalizePyName(p.Name)
		node := GraphNode{Ecosystem: "pypi", Name: n, Version: p.Version}
		for _, k := range []string{"editable", "virtual"} {
			if rel, ok := p.Source[k].(string); ok {
				node = unitNode("pypi", joinUnit(scope, rel))
			}
		}
		nodeOf[i] = node
		nodes[n] = append(nodes[n], node)
	}
	var missing missingSet
	for i, p := range lock.Package {
		from := nodeOf[i]
		edge := func(d uvDep, kind string) {
			cands := nodes[normalizePyName(d.Name)]
			if d.Version != "" {
				var m []GraphNode
				for _, c := range cands {
					if c.Version == d.Version {
						m = append(m, c)
					}
				}
				cands = m
			}
			if len(cands) == 0 {
				missing.add(d.Name)
				return
			}
			note := ""
			if d.Marker != "" {
				note = "when " + d.Marker
			}
			for _, c := range cands {
				g.add(GraphEdge{Scope: scope, From: from, To: c, Kind: kind, Note: note, Source: source})
			}
		}
		for _, d := range p.Dependencies {
			edge(d, "")
		}
		for _, ds := range p.Optional {
			for _, d := range ds {
				edge(d, "optional")
			}
		}
		for _, ds := range p.Dev {
			for _, d := range ds {
				edge(d, "dev")
			}
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" dependencies not in the lockfile"+missing.list())
	}
}

func (g *graphScan) poetryGraph(dir, scope string) {
	source := joinScope(scope, "poetry.lock")
	var lock struct {
		Package []struct {
			Name         string         `toml:"name"`
			Version      string         `toml:"version"`
			Dependencies map[string]any `toml:"dependencies"`
		} `toml:"package"`
	}
	if _, err := toml.DecodeFile(filepath.Join(dir, "poetry.lock"), &lock); err != nil {
		g.gap(source, "not readable: "+err.Error())
		return
	}
	nodes := map[string][]GraphNode{}
	for _, p := range lock.Package {
		n := normalizePyName(p.Name)
		nodes[n] = append(nodes[n], GraphNode{Ecosystem: "pypi", Name: n, Version: p.Version})
	}
	var missing missingSet
	edge := func(from GraphNode, name, kind, note string) {
		cands := nodes[normalizePyName(name)]
		if len(cands) == 0 {
			if normalizePyName(name) != "python" {
				missing.add(name)
			}
			return
		}
		for _, c := range cands {
			g.add(GraphEdge{Scope: scope, From: from, To: c, Kind: kind, Note: note, Source: source})
		}
	}
	for _, p := range lock.Package {
		from := GraphNode{Ecosystem: "pypi", Name: normalizePyName(p.Name), Version: p.Version}
		for name, spec := range p.Dependencies {
			specs := []any{spec}
			if list, ok := spec.([]any); ok {
				specs = list // several constraints, each with its markers
			}
			for _, s := range specs {
				kind, note := "", ""
				if t, ok := s.(map[string]any); ok {
					if opt, _ := t["optional"].(bool); opt {
						kind = "optional"
					}
					if m, _ := t["markers"].(string); m != "" {
						note = "when " + m
					}
				}
				edge(from, name, kind, note)
			}
		}
	}
	// The project's own dependencies, from pyproject.toml.
	var pp struct {
		Project struct {
			Dependencies []string            `toml:"dependencies"`
			Optional     map[string][]string `toml:"optional-dependencies"`
		} `toml:"project"`
		Groups map[string][]any `toml:"dependency-groups"`
		Tool   struct {
			Poetry struct {
				Dependencies    map[string]any `toml:"dependencies"`
				DevDependencies map[string]any `toml:"dev-dependencies"`
				Group           map[string]struct {
					Dependencies map[string]any `toml:"dependencies"`
				} `toml:"group"`
			} `toml:"poetry"`
		} `toml:"tool"`
	}
	if _, err := toml.DecodeFile(filepath.Join(dir, "pyproject.toml"), &pp); err == nil {
		unit := unitNode("pypi", scope)
		for _, r := range pp.Project.Dependencies {
			edge(unit, pyReqName(r), "", "")
		}
		for _, rs := range pp.Project.Optional {
			for _, r := range rs {
				edge(unit, pyReqName(r), "optional", "")
			}
		}
		for _, rs := range pp.Groups {
			for _, r := range rs {
				if s, ok := r.(string); ok {
					edge(unit, pyReqName(s), "dev", "")
				}
			}
		}
		for n := range pp.Tool.Poetry.Dependencies {
			edge(unit, n, "", "")
		}
		for n := range pp.Tool.Poetry.DevDependencies {
			edge(unit, n, "dev", "")
		}
		for gname, grp := range pp.Tool.Poetry.Group {
			kind := "dev"
			if gname == "main" {
				kind = ""
			}
			for n := range grp.Dependencies {
				edge(unit, n, kind, "")
			}
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" dependencies not in the lockfile"+missing.list())
	}
}
