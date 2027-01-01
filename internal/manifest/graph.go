package manifest

import (
	"encoding/json"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// GraphNode is a package at one version, as Resolved names it (an alias
// is the package it installs), or a build unit of the repository (Unit
// set: the root ".", a workspace member, a path dependency).
type GraphNode struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name,omitempty"`
	Version   string `json:"version,omitempty"`
	Unit      string `json:"unit,omitempty"`
}

// GraphEdge is one "depends on": a build unit or package on a package or
// unit, as the lockfile (or the Go module cache) records it.
type GraphEdge struct {
	// Scope: the build unit whose lockfile gives the edge ("" the root).
	Scope string    `json:"scope"`
	From  GraphNode `json:"from"`
	To    GraphNode `json:"to"`
	// Kind: "" (a runtime dependency), "dev", "optional", "peer", or
	// "indirect" (a Go requirement go.mod marks // indirect).
	Kind string `json:"kind,omitempty"`
	// Note: a condition the lockfile states (a Python marker, a target).
	Note   string `json:"note,omitempty"`
	Source string `json:"source"`
}

// GraphGap is a build file or lockfile whose edges are not all read.
type GraphGap struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

func unitNode(eco, scope string) GraphNode {
	if scope == "" {
		scope = "."
	}
	return GraphNode{Ecosystem: eco, Unit: scope}
}

// ScanGraphRepository reads which package depends on which, for every
// build unit RepositoryDependencies lists, from the same files: npm, pnpm
// and yarn locks, Cargo.lock, composer.lock, packages.lock.json,
// poetry.lock and uv.lock, and for Go the go.mod of each required module
// in the module cache, and Podfile.lock. It runs nothing. A file whose
// edges cannot all be read is a gap: Package.resolved, Cartfile.resolved,
// a Conan 2 lockfile and vcpkg.json list packages without saying which
// needs which.
func ScanGraphRepository(root string) ([]GraphEdge, []GraphGap) {
	root = filepath.Clean(root)
	g := &graphScan{root: root, seen: map[string]bool{}, yarn: map[string]*yarnLock{}}
	g.dirs = append([]string{root}, manifestDirs(root, false)...)
	for _, dir := range g.dirs {
		scope := filepath.ToSlash(relOr(root, dir))
		if scope == "." {
			scope = ""
		}
		g.goGraph(dir, scope)
		if _, ok := npmLockName(dir); ok {
			g.npmGraph(dir, scope)
		} else if _, err := os.Stat(filepath.Join(dir, "package.json")); err == nil {
			if lockDir, ok := lockAbove(root, dir, "pnpm-lock.yaml"); ok {
				if lockDir == dir {
					g.pnpmGraph(dir, scope)
				}
			} else if lockDir, ok := lockAbove(root, dir, "bun.lock"); ok {
				g.bunGraph(lockDir, dir, scope)
			} else if lockDir, ok := lockAbove(root, dir, "yarn.lock"); ok {
				g.yarnGraph(lockDir, dir, scope)
			} else if data, source, ok := npmInstalled(dir); ok {
				// No lockfile: the tree a package manager installed.
				if strings.HasSuffix(source, ".yaml") {
					g.pnpmLockGraph(data, dir, scope, joinScope(scope, source))
				} else {
					g.npmLockGraph(data, dir, scope, joinScope(scope, source))
				}
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "Cargo.lock")); err == nil {
			g.cargoGraph(dir, scope)
		}
		g.composerGraph(dir, scope)
		g.nugetGraph(dir, scope)
		g.pythonGraph(dir, scope)
		g.conanGraph(dir, scope)
		g.podGraph(dir, scope)
		g.swiftCheckoutGraph(dir, scope)
		g.vcpkgGraph(dir, scope)
	}
	g.coverResolved()
	for i := range g.edges {
		e := &g.edges[i]
		redactNode(&e.From)
		redactNode(&e.To)
		e.Note = redactURLs(e.Note)
	}
	for i := range g.gaps {
		g.gaps[i].Reason = redactURLs(g.gaps[i].Reason)
	}
	sort.SliceStable(g.edges, func(i, j int) bool {
		a, b := g.edges[i], g.edges[j]
		if a.Scope != b.Scope {
			return a.Scope < b.Scope
		}
		if ka, kb := nodeKey(a.From), nodeKey(b.From); ka != kb {
			return ka < kb
		}
		return nodeKey(a.To) < nodeKey(b.To)
	})
	// By file, then reason: a file with several gaps lists them in the
	// same order on every run.
	sort.Slice(g.gaps, func(i, j int) bool {
		if g.gaps[i].File != g.gaps[j].File {
			return g.gaps[i].File < g.gaps[j].File
		}
		return g.gaps[i].Reason < g.gaps[j].Reason
	})
	return g.edges, g.gaps
}

type graphScan struct {
	root  string
	dirs  []string // root, then every directory with a manifest
	edges []GraphEdge
	gaps  []GraphGap
	seen  map[string]bool
	yarn  map[string]*yarnLock
	// csproj maps a lowercased C# project name to its unit directory, built
	// once: looking each project reference up by walking the repository
	// again took minutes on a solution with a few hundred references.
	csproj map[string]string
}

// csprojDir is the unit directory holding <name>.csproj; the first in dirs
// order when two projects share a name.
func (g *graphScan) csprojDir(name string) (string, bool) {
	if g.csproj == nil {
		g.csproj = map[string]string{}
		for _, d := range g.dirs {
			m, _ := filepath.Glob(filepath.Join(d, "*.csproj"))
			for _, f := range m {
				k := strings.ToLower(strings.TrimSuffix(filepath.Base(f), ".csproj"))
				if _, ok := g.csproj[k]; !ok {
					g.csproj[k] = filepath.ToSlash(relOr(g.root, d))
				}
			}
		}
	}
	d, ok := g.csproj[strings.ToLower(name)]
	return d, ok
}

func nodeKey(n GraphNode) string {
	if n.Unit != "" {
		return n.Ecosystem + ":unit:" + n.Unit
	}
	return n.Ecosystem + ":" + n.Name + "@" + n.Version
}

func (g *graphScan) add(e GraphEdge) {
	k := e.Scope + "\x00" + nodeKey(e.From) + "\x00" + nodeKey(e.To) + "\x00" + e.Kind
	if g.seen[k] || nodeKey(e.From) == nodeKey(e.To) {
		return
	}
	g.seen[k] = true
	g.edges = append(g.edges, e)
}

func (g *graphScan) gap(file, reason string) {
	g.gaps = append(g.gaps, GraphGap{File: file, Reason: reason})
}

// joinUnit is a unit directory below a lockfile's unit, repo-relative.
func joinUnit(scope, rel string) string {
	u := path.Clean(path.Join(scope, filepath.ToSlash(rel)))
	if u == "" || u == "." {
		return "."
	}
	return u
}

// ---- npm (package-lock.json) ----

type npmLockEntry struct {
	Version              string            `json:"version"`
	Name                 string            `json:"name"`
	Link                 bool              `json:"link"`
	Resolved             string            `json:"resolved"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	PeerDependenciesMeta map[string]struct {
		Optional bool `json:"optional"`
	} `json:"peerDependenciesMeta"`
}

type npmV1Entry struct {
	Version      string                `json:"version"`
	Requires     map[string]string     `json:"requires"`
	Dependencies map[string]npmV1Entry `json:"dependencies"`
	Dev          bool                  `json:"dev"`
	Optional     bool                  `json:"optional"`
}

// npmResolve finds the install path Node loads name from, for a package
// at from (a lockfile path, "" the unit itself): from/node_modules/name,
// then each directory above it that is not a node_modules directory.
func npmResolve(pkgs map[string]npmLockEntry, from, name string) (string, bool) {
	return npmResolveKey(pkgs, from, name)
}

func (g *graphScan) npmGraph(dir, scope string) {
	file, ok := npmLockName(dir)
	if !ok {
		return
	}
	data, err := readFile(filepath.Join(dir, file))
	if err != nil {
		return
	}
	g.npmLockGraph(data, dir, scope, joinScope(scope, file))
}

// npmLockGraph reads the edges of an npm lockfile's content.
func (g *graphScan) npmLockGraph(data []byte, dir, scope, source string) {
	var lock struct {
		Packages     map[string]npmLockEntry `json:"packages"`
		Dependencies map[string]npmV1Entry   `json:"dependencies"`
	}
	if json.Unmarshal(data, &lock) != nil {
		g.gap(source, "not readable")
		return
	}
	if len(lock.Packages) == 0 {
		g.npmV1Graph(dir, scope, source, lock.Dependencies)
		return
	}
	pkgs := lock.Packages
	node := func(p string) (GraphNode, bool) {
		e := pkgs[p]
		if e.Link {
			// A workspace member or local link: the unit at its directory.
			return unitNode("npm", joinUnit(scope, e.Resolved)), true
		}
		if !strings.Contains(p, "node_modules/") {
			return unitNode("npm", joinUnit(scope, p)), true // the root or a workspace directory
		}
		name := npmNameFromPath(p)
		if e.Name != "" {
			name = e.Name // an alias: the package it installs
		}
		return GraphNode{Ecosystem: "npm", Name: name, Version: e.Version}, true
	}
	var missing missingSet
	for p, e := range pkgs {
		if e.Link {
			continue // the target directory's own entry lists its dependencies
		}
		from, _ := node(p)
		isUnit := from.Unit != ""
		groups := []struct {
			deps map[string]string
			kind string
		}{{e.Dependencies, ""}, {e.OptionalDependencies, "optional"}, {e.PeerDependencies, "peer"}}
		if isUnit {
			groups = append(groups, struct {
				deps map[string]string
				kind string
			}{e.DevDependencies, "dev"})
		}
		for _, grp := range groups {
			for name := range grp.deps {
				at, ok := npmResolve(pkgs, p, name)
				if !ok {
					// Optional, platform-specific or an unmet peer: npm did
					// not install it. Anything else is a gap.
					if grp.kind == "" || grp.kind == "dev" {
						missing.add(p + " -> " + name)
					}
					continue
				}
				to, _ := node(at)
				g.add(GraphEdge{Scope: scope, From: from, To: to, Kind: grp.kind, Source: source})
			}
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" dependencies not in the lockfile"+missing.list())
	}
}

func (g *graphScan) npmV1Graph(dir, scope, source string, deps map[string]npmV1Entry) {
	// v1 nests: a package's requires resolve to its own nested
	// dependencies, then its parents', then the top level.
	type frame struct {
		name, version string
		deps          map[string]npmV1Entry
	}
	ranges, dev := npmRanges(dir)
	resolveIn := func(stack []frame, name string) (npmV1Entry, bool) {
		for i := len(stack) - 1; i >= 0; i-- {
			if e, ok := stack[i].deps[name]; ok {
				return e, true
			}
		}
		return npmV1Entry{}, false
	}
	toNode := func(installed string, e npmV1Entry) GraphNode {
		name, version := installed, e.Version
		if real, ok := strings.CutPrefix(version, "npm:"); ok {
			if at := strings.LastIndexByte(real, '@'); at > 0 {
				name, version = real[:at], real[at+1:]
			}
		}
		if strings.HasPrefix(e.Version, "file:") || strings.HasPrefix(e.Version, "link:") {
			return unitNode("npm", joinUnit(scope, strings.TrimPrefix(strings.TrimPrefix(e.Version, "file:"), "link:")))
		}
		return GraphNode{Ecosystem: "npm", Name: name, Version: version}
	}
	root := []frame{{deps: deps}}
	for name := range ranges {
		if e, ok := deps[name]; ok {
			kind := ""
			if dev[name] {
				kind = "dev"
			}
			g.add(GraphEdge{Scope: scope, From: unitNode("npm", scope), To: toNode(name, e), Kind: kind, Source: source})
		}
	}
	var missing missingSet
	var walk func(stack []frame, m map[string]npmV1Entry)
	walk = func(stack []frame, m map[string]npmV1Entry) {
		for installed, e := range m {
			from := toNode(installed, e)
			inner := append(append([]frame{}, stack...), frame{deps: e.Dependencies})
			for req := range e.Requires {
				t, ok := resolveIn(inner, req)
				if !ok {
					missing.add(installed + " -> " + req)
					continue
				}
				g.add(GraphEdge{Scope: scope, From: from, To: toNode(req, t), Source: source})
			}
			walk(inner, e.Dependencies)
		}
	}
	walk(root, deps)
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" requirements not in the lockfile"+missing.list())
	}
}

// ---- pnpm (pnpm-lock.yaml) ----

func (g *graphScan) pnpmGraph(dir, scope string) {
	data, err := readPNPMLock(filepath.Join(dir, "pnpm-lock.yaml"))
	if err != nil {
		return
	}
	g.pnpmLockGraph(data, dir, scope, joinScope(scope, "pnpm-lock.yaml"))
}

// pnpmLockGraph reads the edges of a pnpm lockfile's content.
func (g *graphScan) pnpmLockGraph(data []byte, dir, scope, source string) {
	lines := yamlLines(data)
	hasImporters, hasSnapshots := false, false
	for _, l := range lines {
		if l.indent == 0 && l.key == "importers" {
			hasImporters = true
		}
		if l.indent == 0 && l.key == "snapshots" {
			hasSnapshots = true
		}
	}
	// target names a resolved version string as a node: "1.2.3(peer@1)",
	// an alias "real@1.2.3", "link:../x" (a workspace unit relative to
	// the importer), or "file:x" (a directory relative to the lockfile),
	// the last two also as an alias's target ("real@file:x").
	target := func(importer, name, v string) GraphNode {
		if _, kind, p, ok := pnpmLocalRef(v); ok {
			if kind == "link:" {
				return unitNode("npm", joinUnit(scope, path.Join(importer, p)))
			}
			return unitNode("npm", joinUnit(scope, p))
		}
		v = pnpmVersion(strings.TrimPrefix(redactURLs(v), "/")) // as pnpmPackageKey has it
		if at := strings.LastIndexByte(v, '@'); at > 0 && !strings.Contains(v, ":") {
			return GraphNode{Ecosystem: "npm", Name: v[:at], Version: v[at+1:]}
		}
		return GraphNode{Ecosystem: "npm", Name: name, Version: v}
	}
	kindOf := func(group string) (string, bool) {
		switch group {
		case "dependencies":
			return "", true
		case "devDependencies":
			return "dev", true
		case "optionalDependencies":
			return "optional", true
		case "packageManagerDependencies", "configDependencies":
			// pnpm 10's first document locks the package manager itself.
			return "dev", true
		}
		return "", false
	}
	// Importers: each unit's direct dependencies.
	section, imp, group, name := "", "", "", ""
	for _, l := range lines {
		if l.indent == 0 {
			section, imp, group, name = l.key, "", "", ""
			if !hasImporters {
				if _, ok := kindOf(section); ok {
					imp, group = ".", section
				}
			}
			continue
		}
		set := func(v string) {
			kind, ok := kindOf(group)
			if !ok || v == "" {
				return
			}
			g.add(GraphEdge{Scope: scope, From: unitNode("npm", joinUnit(scope, imp)), To: target(imp, name, v), Kind: kind, Source: source})
		}
		if hasImporters {
			if section != "importers" {
				continue
			}
			switch l.indent {
			case 2:
				imp, group, name = l.key, "", ""
			case 4:
				group, name = l.key, ""
			case 6:
				name = l.key
				set(l.value)
			case 8:
				if l.key == "version" && name != "" {
					set(l.value)
				}
			}
			continue
		}
		switch l.indent {
		case 2:
			name = l.key
			set(l.value)
		case 4:
			if l.key == "version" && name != "" {
				set(l.value)
			}
		}
	}
	// Packages (v9: snapshots) list each package's dependencies.
	want := "packages"
	if hasSnapshots {
		want = "snapshots"
	}
	section, group = "", ""
	var from GraphNode
	for _, l := range lines {
		if l.indent == 0 {
			section = l.key
			continue
		}
		if section != want {
			continue
		}
		switch l.indent {
		case 2:
			n, v := pnpmPackageKey(l.key)
			from, group = GraphNode{Ecosystem: "npm", Name: n, Version: v}, ""
			if p, local := strings.CutPrefix(v, "file:"); local {
				from = unitNode("npm", joinUnit(scope, p)) // a directory of the repository
			}
		case 4:
			group = l.key
		case 6:
			kind := ""
			switch group {
			case "dependencies":
			case "optionalDependencies":
				kind = "optional"
			default:
				continue
			}
			if (from.Name == "" && from.Unit == "") || l.value == "" {
				continue
			}
			g.add(GraphEdge{Scope: scope, From: from, To: target(".", l.key, l.value), Kind: kind, Source: source})
		}
	}
}

// ---- yarn (yarn.lock, classic and berry) ----

type yarnEntry struct {
	name, version, workspace string
	deps                     map[string]string
	optional                 map[string]bool
}

type yarnLock struct {
	bySpec     map[string]*yarnEntry
	all        []*yarnEntry
	workspaces map[string]string // package name -> workspace path
	// resolutions: the root package.json's forced versions, by the
	// package name a key ends in ("trim", "a/trim", "**/@s/x").
	resolutions map[string]string
	source      string
	done        bool
}

func parseYarnLock(data []byte) *yarnLock {
	y := &yarnLock{bySpec: map[string]*yarnEntry{}, workspaces: map[string]string{}}
	var cur *yarnEntry
	block := ""
	for _, raw := range strings.Split(string(data), "\n") {
		raw = strings.TrimRight(raw, "\r")
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		if !strings.HasPrefix(raw, " ") {
			cur, block = nil, ""
			head := strings.TrimSuffix(raw, ":")
			if head == "__metadata" {
				continue
			}
			for _, spec := range strings.Split(head, ",") {
				n, r := yarnSpec(spec)
				if n == "" {
					continue
				}
				if cur == nil {
					cur = &yarnEntry{name: n, deps: map[string]string{}, optional: map[string]bool{}}
					if real := yarnAliasOf(r); real != "" {
						cur.name = real
					}
					if ws, ok := strings.CutPrefix(r, "workspace:"); ok && !strings.ContainsAny(ws, "*^~") {
						cur.workspace = ws
						y.workspaces[n] = ws
					} else if ok {
						cur.workspace = "." // until its resolution names the directory
					}
					y.all = append(y.all, cur)
				}
				y.bySpec[n+"@"+r] = cur
				// berry keys a directory dependency by its range and the
				// package that asks for it ("foo@portal:./lib::locator=..."):
				// the range alone finds it, and it is that directory.
				if bare, locator, ok := strings.Cut(r, "::"); ok {
					y.bySpec[n+"@"+bare] = cur
					if d, local := yarnLocalDir(bare, locator); local && cur.workspace == "" {
						cur.workspace = d
					}
				}
			}
			continue
		}
		if cur == nil {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		line := strings.TrimSpace(raw)
		if indent == 2 {
			block = ""
			k, v, _ := strings.Cut(line, " ")
			k = strings.TrimSuffix(k, ":")
			v = strings.Trim(strings.TrimSpace(v), `"`)
			switch k {
			case "version":
				cur.version = v
			case "resolution":
				// berry: "w@workspace:pkgs/w" names the workspace's directory.
				if i := strings.Index(v, "@workspace:"); i > 0 {
					cur.workspace = v[i+len("@workspace:"):]
					y.workspaces[cur.name] = cur.workspace
				}
			case "dependencies", "optionalDependencies", "dependenciesMeta":
				block = k
			}
			continue
		}
		if indent >= 4 && (block == "dependencies" || block == "optionalDependencies") {
			// classic: name "range"; berry: name: "npm:range" (keys may be quoted).
			var k, v string
			if strings.HasPrefix(line, `"`) {
				end := strings.Index(line[1:], `"`)
				if end < 0 {
					continue
				}
				k, v = line[1:end+1], line[end+2:]
			} else {
				k, v, _ = strings.Cut(line, " ")
			}
			k = strings.TrimSuffix(k, ":")
			v = strings.Trim(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), ":")), `"`)
			cur.deps[k] = v
			if block == "optionalDependencies" {
				cur.optional[k] = true
			}
		}
	}
	return y
}

// lookup finds the entry for a dependency name and range as the lock keys
// it: "name@range", or berry's "name@npm:range".
func (y *yarnLock) lookup(name, rng string) *yarnEntry {
	if e := y.bySpec[name+"@"+rng]; e != nil {
		return e
	}
	if e := y.bySpec[name+"@npm:"+rng]; e != nil {
		return e
	}
	if r, ok := y.resolutions[name]; ok && r != rng {
		return y.lookup(name, r)
	}
	return nil
}

// yarnLocalDir is the directory a "portal:" or "link:" range names,
// relative to the lockfile. The range is relative to the workspace that
// asks for it, which the locator names
// ("locator=member%40workspace%3Apackages%2Fmember").
func yarnLocalDir(rng, locator string) (string, bool) {
	for _, k := range []string{"portal:", "link:"} {
		d, ok := strings.CutPrefix(rng, k)
		if !ok {
			continue
		}
		from := "."
		if loc, err := url.QueryUnescape(strings.TrimPrefix(locator, "locator=")); err == nil {
			if i := strings.Index(loc, "@workspace:"); i > 0 {
				from = loc[i+len("@workspace:"):]
			}
		}
		return path.Clean(path.Join(from, d)), true
	}
	return "", false
}

// yarnResolutions reads package.json "resolutions", keyed by the package
// each entry forces.
func yarnResolutions(dir string) map[string]string {
	data, err := readFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil
	}
	var pkg struct {
		Resolutions map[string]string `json:"resolutions"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range pkg.Resolutions {
		parts := strings.Split(k, "/")
		name := parts[len(parts)-1]
		if len(parts) >= 2 && strings.HasPrefix(parts[len(parts)-2], "@") {
			name = parts[len(parts)-2] + "/" + name
		}
		if at := strings.LastIndexByte(name, '@'); at > 0 {
			name = name[:at] // "trim@0.0.1": only that range; any range will do here
		}
		out[name] = v
	}
	return out
}

func (y *yarnLock) node(e *yarnEntry, lockScope string) GraphNode {
	if e.workspace != "" {
		return unitNode("npm", joinUnit(lockScope, e.workspace))
	}
	return GraphNode{Ecosystem: "npm", Name: e.name, Version: e.version}
}

func (g *graphScan) yarnGraph(lockDir, dir, scope string) {
	y := g.yarn[lockDir]
	lockScope := filepath.ToSlash(relOr(g.root, lockDir))
	if lockScope == "." {
		lockScope = ""
	}
	if y == nil {
		data, err := readFile(filepath.Join(lockDir, "yarn.lock"))
		if err != nil {
			return
		}
		y = parseYarnLock(data)
		y.resolutions = yarnResolutions(lockDir)
		// Yarn 1 does not write workspaces into yarn.lock: the root
		// package.json's workspace packages are linked by name.
		for n, p := range npmWorkspacePackages(lockDir) {
			if _, ok := y.workspaces[n]; !ok {
				y.workspaces[n] = p
			}
		}
		y.source = joinScope(lockScope, "yarn.lock")
		g.yarn[lockDir] = y
	}
	// The unit's own dependencies, from its package.json ranges.
	ranges, dev := npmRanges(dir)
	var missing missingSet
	for n, rng := range ranges {
		var to GraphNode
		if ws, ok := strings.CutPrefix(rng, "workspace:"); ok {
			p, known := y.workspaces[n]
			if !known {
				p = strings.TrimPrefix(ws, "^")
			}
			if strings.ContainsAny(p, "*^~") || p == "" {
				p = y.workspaces[n]
			}
			to = unitNode("npm", joinUnit(lockScope, p))
		} else if l, ok := strings.CutPrefix(rng, "link:"); ok {
			to = unitNode("npm", joinUnit(scope, l))
		} else if l, ok := strings.CutPrefix(rng, "file:"); ok {
			to = unitNode("npm", joinUnit(scope, l))
		} else if e := y.lookup(n, rng); e != nil {
			to = y.node(e, lockScope)
		} else if p, ok := y.workspaces[n]; ok {
			to = unitNode("npm", joinUnit(lockScope, p)) // a sibling workspace (Yarn 1)
		} else {
			missing.add(n + "@" + rng)
			continue
		}
		kind := ""
		if dev[n] {
			kind = "dev"
		}
		g.add(GraphEdge{Scope: lockScope, From: unitNode("npm", scope), To: to, Kind: kind, Source: y.source})
	}
	if missing.n() > 0 {
		g.gap(joinScope(scope, "package.json"), itoa(missing.n())+" dependencies not in "+y.source+missing.list())
	}
	if y.done {
		return
	}
	y.done = true
	missing = missingSet{}
	for _, e := range y.all {
		if e.workspace != "" {
			continue // its package.json gives its edges, read as a unit
		}
		from := y.node(e, lockScope)
		for n, rng := range e.deps {
			t := y.lookup(n, rng)
			if t == nil {
				if p, ok := y.workspaces[n]; ok {
					g.add(GraphEdge{Scope: lockScope, From: from, To: unitNode("npm", joinUnit(lockScope, p)), Source: y.source})
					continue
				}
				if !e.optional[n] {
					missing.add(e.name + " -> " + n + "@" + rng)
				}
				continue
			}
			kind := ""
			if e.optional[n] {
				kind = "optional"
			}
			g.add(GraphEdge{Scope: lockScope, From: from, To: y.node(t, lockScope), Kind: kind, Source: y.source})
		}
	}
	if missing.n() > 0 {
		g.gap(y.source, itoa(missing.n())+" dependencies with no entry"+missing.list())
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// missingSet collects what a lockfile names but does not resolve, so a
// gap can say which.
type missingSet map[string]bool

func (m *missingSet) add(s string) {
	if *m == nil {
		*m = missingSet{}
	}
	(*m)[s] = true
}

func (m missingSet) n() int { return len(m) }

func (m missingSet) list() string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return " (" + strings.Join(firstN(keys, 3), ", ") + ")"
}

// coverResolved holds the graph to the packages RepositoryDependencies
// lists: a package no edge reaches is, if the build file declares it, an
// edge from its unit (a C# project without packages.lock.json); otherwise
// a gap naming it (found installed, with no lockfile edge to it).
func (g *graphScan) coverResolved() {
	inGraph := map[string]bool{}
	for _, e := range g.edges {
		inGraph[nodeKey(e.To)] = true
	}
	declared := map[string]missingSet{} // source -> packages with edges below them unknown
	unreached := map[string]missingSet{}
	for _, r := range scanResolved(g.root, false) {
		// Java's graph is the recorded classpath's, read elsewhere.
		if r.Local || r.Ecosystem == "maven" {
			continue
		}
		n := GraphNode{Ecosystem: r.Ecosystem, Name: r.Name, Version: r.Version}
		if inGraph[nodeKey(n)] {
			continue
		}
		if r.Direct {
			g.add(GraphEdge{Scope: r.Scope, From: unitNode(r.Ecosystem, r.Scope), To: n, Source: r.Source})
			m := declared[r.Source]
			m.add(r.Name + "@" + r.Version)
			declared[r.Source] = m
			continue
		}
		m := unreached[r.Source]
		m.add(r.Name + "@" + r.Version)
		unreached[r.Source] = m
	}
	for src, m := range declared {
		g.gap(src, itoa(m.n())+" packages with no lockfile edges: what they depend on is not known"+m.list())
	}
	for src, m := range unreached {
		g.gap(src, itoa(m.n())+" packages found with no recorded edge to them"+m.list())
	}
}
