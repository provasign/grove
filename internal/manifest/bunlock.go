package manifest

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// ---- Bun (bun.lock, Bun 1.2's text lockfile) ----
//
// {"lockfileVersion": 1,
//  "workspaces": {"": {"name": "app", "dependencies": {"axios": "^1"}},
//                 "packages/x": {...}},
//  "packages": {"axios": ["axios@1.7.9", "", {"dependencies": {...}}, "sha512-..."],
//               "axios/form-data": ["form-data@4.0.1", ...]}}
//
// A package's key is its install path: "a/b" is b installed inside a's own
// node_modules, as npm nests. JSON with trailing commas. (bun.lockb, the
// older binary format, is not read.)

type bunLock struct {
	Workspaces map[string]struct {
		Name                 string            `json:"name"`
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	} `json:"workspaces"`
	Packages map[string][]json.RawMessage `json:"packages"`
}

type bunPackage struct {
	key, name, version string
	local              bool
	deps               map[string]string
}

// jsonTrailingCommas drops the commas before a closing } or ] that JSON
// does not allow, outside strings.
func jsonTrailingCommas(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString, escaped := false, false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			out = append(out, c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
		}
		if c == ',' {
			j := i + 1
			for j < len(data) && (data[j] == ' ' || data[j] == '\n' || data[j] == '\r' || data[j] == '\t') {
				j++
			}
			if j < len(data) && (data[j] == '}' || data[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func readBunLock(file string) (*bunLock, map[string]bunPackage, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	var lock bunLock
	if err := json.Unmarshal(jsonTrailingCommas(data), &lock); err != nil {
		return nil, nil, err
	}
	pkgs := map[string]bunPackage{}
	for key, entry := range lock.Packages {
		if len(entry) == 0 {
			continue
		}
		var id string
		if json.Unmarshal(entry[0], &id) != nil {
			continue
		}
		i := strings.LastIndex(id, "@")
		if i <= 0 {
			continue
		}
		p := bunPackage{key: key, name: id[:i], version: id[i+1:]}
		for _, prefix := range []string{"workspace:", "link:", "file:"} {
			if strings.HasPrefix(p.version, prefix) {
				p.local = true
			}
		}
		for _, raw := range entry[1:] {
			var meta struct {
				Dependencies         map[string]string `json:"dependencies"`
				OptionalDependencies map[string]string `json:"optionalDependencies"`
			}
			if json.Unmarshal(raw, &meta) == nil && (meta.Dependencies != nil || meta.OptionalDependencies != nil) {
				p.deps = map[string]string{}
				for n, v := range meta.Dependencies {
					p.deps[n] = v
				}
				for n, v := range meta.OptionalDependencies {
					p.deps[n] = v
				}
				break
			}
		}
		pkgs[key] = p
	}
	return &lock, pkgs, nil
}

// bunSegments splits an install key into the package names along it:
// "@a/b/c" is [@a/b c].
func bunSegments(key string) []string {
	parts := strings.Split(key, "/")
	var out []string
	for i := 0; i < len(parts); i++ {
		if strings.HasPrefix(parts[i], "@") && i+1 < len(parts) {
			out = append(out, parts[i]+"/"+parts[i+1])
			i++
			continue
		}
		out = append(out, parts[i])
	}
	return out
}

// bunResolve is the package a dependency name resolves to from the package
// at key: the nearest nested copy, else the top-level one, as Node looks
// up node_modules.
func bunResolve(pkgs map[string]bunPackage, key, name string) (bunPackage, bool) {
	segs := bunSegments(key)
	for n := len(segs); n >= 0; n-- {
		if p, ok := pkgs[strings.Join(append(append([]string{}, segs[:n]...), name), "/")]; ok {
			return p, true
		}
	}
	return bunPackage{}, false
}

// resolvedBun lists, for the unit in dir, the packages of the bun.lock at
// or above it: every package for the lockfile's own directory, a
// workspace's own direct dependencies for a workspace below it.
func resolvedBun(root, dir, scope string) []Resolved {
	lockDir, ok := lockAbove(root, dir, "bun.lock")
	if !ok {
		return nil
	}
	lock, pkgs, err := readBunLock(filepath.Join(lockDir, "bun.lock"))
	if err != nil {
		return nil
	}
	ws := filepath.ToSlash(relOr(lockDir, dir))
	if ws == "." {
		ws = ""
	}
	w, ok := lock.Workspaces[ws]
	if !ok {
		return nil
	}
	source := strings.TrimPrefix(filepath.ToSlash(filepath.Join(relOr(root, lockDir), "bun.lock")), "./")
	devs := map[string]bool{}
	direct := map[string]bool{}
	for n := range w.Dependencies {
		direct[n] = true
	}
	for n := range w.OptionalDependencies {
		direct[n] = true
	}
	for n := range w.DevDependencies {
		direct[n], devs[n] = true, !direct[n]
	}
	var keys []string
	if ws == "" {
		for k := range pkgs {
			keys = append(keys, k)
		}
	} else {
		for n := range direct {
			if p, ok := pkgs[n]; ok {
				keys = append(keys, p.key)
			}
		}
	}
	sort.Strings(keys)
	var out []Resolved
	for _, k := range keys {
		p := pkgs[k]
		if p.local {
			continue // a workspace member or a linked directory: a unit of its own
		}
		segs := bunSegments(k)
		top := len(segs) == 1
		r := Resolved{Scope: scope, Ecosystem: "npm", Name: p.name, Version: p.version, Evidence: EvidenceLocked, Source: source,
			Path: "node_modules/" + strings.Join(segs, "/node_modules/"), Direct: top && direct[p.name], Dev: top && devs[p.name]}
		out = append(out, r)
	}
	return out
}

func (g *graphScan) bunGraph(lockDir, dir, scope string) {
	lock, pkgs, err := readBunLock(filepath.Join(lockDir, "bun.lock"))
	source := strings.TrimPrefix(filepath.ToSlash(filepath.Join(relOr(g.root, lockDir), "bun.lock")), "./")
	if err != nil {
		g.gap(source, "not readable: "+err.Error())
		return
	}
	ws := filepath.ToSlash(relOr(lockDir, dir))
	if ws == "." {
		ws = ""
	}
	w, ok := lock.Workspaces[ws]
	if !ok {
		return
	}
	nodeOf := func(p bunPackage) GraphNode {
		if p.local {
			rel := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(p.version, "workspace:"), "link:"), "file:")
			return unitNode("npm", path.Clean(path.Join(filepath.ToSlash(relOr(g.root, lockDir)), rel)))
		}
		return GraphNode{Ecosystem: "npm", Name: p.name, Version: p.version}
	}
	var missing missingSet
	for kind, deps := range map[string]map[string]string{"": w.Dependencies, "dev": w.DevDependencies, "optional": w.OptionalDependencies} {
		for n := range deps {
			p, ok := pkgs[n]
			if !ok {
				missing.add(n)
				continue
			}
			g.add(GraphEdge{Scope: scope, From: unitNode("npm", scope), To: nodeOf(p), Kind: kind, Source: source})
		}
	}
	if ws == "" {
		for _, p := range pkgs {
			if p.local {
				continue
			}
			for n := range p.deps {
				d, ok := bunResolve(pkgs, p.key, n)
				if !ok {
					missing.add(n)
					continue
				}
				g.add(GraphEdge{Scope: scope, From: nodeOf(p), To: nodeOf(d), Source: source})
			}
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" dependencies not in the lockfile"+missing.list())
	}
}
