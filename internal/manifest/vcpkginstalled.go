package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// vcpkg in manifest mode installs into vcpkg_installed beside vcpkg.json
// and keeps a database of what is there: vcpkg/status, paragraphs of
// "Key: value" lines in dpkg's style, one per installed package and one per
// installed feature, plus vcpkg/updates/*, the same paragraphs for changes
// not merged into status yet. It names every installed package, its
// version and what it depends on. Read when vcpkg.json is there: what is
// installed on this machine, not what the repository pins.

const vcpkgStatusFile = "vcpkg_installed/vcpkg/status"

type vcpkgInstalledPkg struct {
	version string
	depends map[string]bool
}

// vcpkgInstalled reads the installed packages of the project in dir, by
// name; nil when there is no database.
func vcpkgInstalled(dir string) map[string]*vcpkgInstalledPkg {
	base := filepath.Join(dir, "vcpkg_installed", "vcpkg")
	files := []string{filepath.Join(base, "status")}
	updates, _ := filepath.Glob(filepath.Join(base, "updates", "*"))
	sort.Strings(updates)
	files = append(files, updates...)
	type para struct {
		fields    map[string]string
		installed bool
	}
	// A later paragraph for the same package, feature and triplet replaces
	// an earlier one (an update after the status file was written).
	last := map[string]para{}
	var order []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, block := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n\n") {
			fields := map[string]string{}
			for _, line := range strings.Split(block, "\n") {
				if line == "" || line[0] == ' ' || line[0] == '\t' {
					continue // a continuation line (a long description)
				}
				if k, v, ok := strings.Cut(line, ":"); ok {
					fields[k] = strings.TrimSpace(v)
				}
			}
			if fields["Package"] == "" {
				continue
			}
			key := fields["Package"] + "\x00" + fields["Feature"] + "\x00" + fields["Architecture"]
			if _, seen := last[key]; !seen {
				order = append(order, key)
			}
			last[key] = para{fields, fields["Status"] == "install ok installed"}
		}
	}
	out := map[string]*vcpkgInstalledPkg{}
	get := func(name string) *vcpkgInstalledPkg {
		if out[name] == nil {
			out[name] = &vcpkgInstalledPkg{depends: map[string]bool{}}
		}
		return out[name]
	}
	for _, key := range order {
		p := last[key]
		if !p.installed {
			continue
		}
		pkg := get(p.fields["Package"])
		if p.fields["Feature"] == "" && p.fields["Version"] != "" {
			pkg.version = p.fields["Version"]
			if pv := p.fields["Port-Version"]; pv != "" && pv != "0" {
				pkg.version += "#" + pv
			}
		}
		for _, d := range strings.Split(p.fields["Depends"], ",") {
			// "name", "name:triplet" or "name[feature]".
			d = strings.TrimSpace(d)
			if i := strings.IndexAny(d, ":["); i >= 0 {
				d = d[:i]
			}
			if d != "" && d != p.fields["Package"] {
				pkg.depends[d] = true
			}
		}
	}
	for name, p := range out {
		if p.version == "" {
			delete(out, name) // a feature of a package that is not installed
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// vcpkgManifestNames is the packages vcpkg.json names, the features' too,
// with whether each is a host (build-time) dependency.
func vcpkgManifestNames(dir string) (direct, host map[string]bool) {
	direct, host = map[string]bool{}, map[string]bool{}
	data, err := os.ReadFile(filepath.Join(dir, "vcpkg.json"))
	if err != nil {
		return direct, host
	}
	var manifest struct {
		Name         string            `json:"name"`
		Dependencies []json.RawMessage `json:"dependencies"`
		Features     json.RawMessage   `json:"features"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return direct, host
	}
	add := func(raw json.RawMessage) {
		var name string
		var obj struct {
			Name string `json:"name"`
			Host bool   `json:"host"`
		}
		if json.Unmarshal(raw, &name) != nil {
			if json.Unmarshal(raw, &obj) != nil {
				return
			}
			name = obj.Name
		}
		if name != "" && name != manifest.Name {
			direct[name] = true
			host[name] = host[name] || obj.Host
		}
	}
	for _, raw := range manifest.Dependencies {
		add(raw)
	}
	for _, f := range vcpkgFeatures(manifest.Features) {
		for _, raw := range f.deps {
			add(raw)
		}
	}
	return direct, host
}

// resolvedVcpkgInstalled lists the installed packages of a vcpkg project.
func resolvedVcpkgInstalled(dir, scope string) []Resolved {
	inst := vcpkgInstalled(dir)
	if inst == nil {
		return nil
	}
	direct, host := vcpkgManifestNames(dir)
	names := make([]string, 0, len(inst))
	for n := range inst {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Resolved, 0, len(names))
	for _, n := range names {
		out = append(out, Resolved{Scope: scope, Ecosystem: "vcpkg", Name: n, Version: inst[n].version, Evidence: EvidenceObserved,
			Source: joinScope(scope, vcpkgStatusFile), Direct: direct[n], Dev: host[n], Note: InstalledNote})
	}
	return out
}

// vcpkgGraph adds the installed packages' edges: the project to what
// vcpkg.json names, each package to what its paragraphs say it depends on.
func (g *graphScan) vcpkgGraph(dir, scope string) {
	inst := vcpkgInstalled(dir)
	if inst == nil {
		return
	}
	direct, _ := vcpkgManifestNames(dir)
	source := joinScope(scope, vcpkgStatusFile)
	node := func(n string) GraphNode { return GraphNode{Ecosystem: "vcpkg", Name: n, Version: inst[n].version} }
	names := make([]string, 0, len(inst))
	for n := range inst {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if direct[n] {
			g.add(GraphEdge{Scope: scope, From: unitNode("vcpkg", scope), To: node(n), Source: source})
		}
		deps := make([]string, 0, len(inst[n].depends))
		for d := range inst[n].depends {
			if inst[d] != nil {
				deps = append(deps, d)
			}
		}
		sort.Strings(deps)
		for _, d := range deps {
			g.add(GraphEdge{Scope: scope, From: node(n), To: node(d), Source: source})
		}
	}
}
