package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// NuGet's restore output, obj/project.assets.json: what a C# project with
// no packages.lock.json resolved, transitive packages and their edges
// included. Any restore or build writes it; it is not committed.

type nugetAssets struct {
	Targets map[string]map[string]struct {
		Type         string            `json:"type"`
		Dependencies map[string]string `json:"dependencies"`
	} `json:"targets"`
	ProjectFileDependencyGroups map[string][]string `json:"projectFileDependencyGroups"`
	Project                     struct {
		Restore struct {
			ProjectPath string `json:"projectPath"`
		} `json:"restore"`
	} `json:"project"`
}

// nugetAssetsFor finds the restore output of the project file proj: obj/
// beside it, or artifacts/obj/<name>/ in a directory above (the .NET 8
// artifacts layout, UseArtifactsOutput). It is taken only when it was
// written for this project and is not older than the project file: one
// from before the project's last edit may list other packages.
func nugetAssetsFor(root, proj string) (*nugetAssets, string, bool) {
	dir := filepath.Dir(proj)
	name := strings.TrimSuffix(filepath.Base(proj), filepath.Ext(proj))
	cands := []string{filepath.Join(dir, "obj", "project.assets.json")}
	for d := dir; strings.HasPrefix(d, root); d = filepath.Dir(d) {
		cands = append(cands, filepath.Join(d, "artifacts", "obj", name, "project.assets.json"))
		if d == root || filepath.Dir(d) == d {
			break
		}
	}
	pst, err := os.Stat(proj)
	if err != nil {
		return nil, "", false
	}
	for _, c := range cands {
		st, err := os.Stat(c)
		if err != nil || st.ModTime().Before(pst.ModTime()) {
			continue
		}
		data, err := os.ReadFile(c)
		if err != nil {
			continue
		}
		var a nugetAssets
		if json.Unmarshal(data, &a) != nil || len(a.Targets) == 0 {
			continue
		}
		// The path is the machine's that restored; the file name is enough.
		pp := strings.ReplaceAll(a.Project.Restore.ProjectPath, `\`, "/")
		if pp != "" && !strings.EqualFold(pp[strings.LastIndex(pp, "/")+1:], filepath.Base(proj)) {
			continue
		}
		return &a, strings.TrimPrefix(filepath.ToSlash(relOr(root, c)), "./"), true
	}
	return nil, "", false
}

// nugetAssetsKey splits a targets key, "Name/1.2.3".
func nugetAssetsKey(k string) (name, version string) {
	i := strings.LastIndex(k, "/")
	if i < 0 {
		return k, ""
	}
	return k[:i], k[i+1:]
}

// directNames: the names the project itself references, packages and
// projects ("Serilog >= 4.0.0"), lower-cased.
func (a *nugetAssets) directNames() map[string]bool {
	out := map[string]bool{}
	for _, deps := range a.ProjectFileDependencyGroups {
		for _, d := range deps {
			if f := strings.Fields(d); len(f) > 0 {
				out[strings.ToLower(f[0])] = true
			}
		}
	}
	return out
}

func (a *nugetAssets) frameworks() []string {
	fws := make([]string, 0, len(a.Targets))
	for fw := range a.Targets {
		fws = append(fws, fw)
	}
	sort.Strings(fws)
	return fws
}

// resolvedNuGetAssets: the packages of every target framework.
func resolvedNuGetAssets(a *nugetAssets, scope, source string, seen map[string]bool) []Resolved {
	direct := a.directNames()
	var out []Resolved
	for _, fw := range a.frameworks() {
		for k, e := range a.Targets[fw] {
			if e.Type != "package" {
				continue
			}
			n, v := nugetAssetsKey(k)
			if seen[strings.ToLower(n)+"@"+v] {
				continue
			}
			seen[strings.ToLower(n)+"@"+v], seen[strings.ToLower(n)] = true, true
			out = append(out, Resolved{Scope: scope, Ecosystem: "nuget", Name: n, Version: v, Evidence: EvidenceLocked,
				Source: source, Direct: direct[strings.ToLower(n)],
				Note: "from the last restore (obj/project.assets.json), not a committed lockfile"})
		}
	}
	return out
}

// nugetAssetsGraph: the project's edges to what it references, and each
// package's to its dependencies, per target framework.
func (g *graphScan) nugetAssetsGraph(a *nugetAssets, scope, source string) {
	unit := unitNode("nuget", scope)
	direct := a.directNames()
	var missing missingSet
	for _, fw := range a.frameworks() {
		entries := a.Targets[fw]
		byLower := map[string]string{}
		for k := range entries {
			n, _ := nugetAssetsKey(k)
			byLower[strings.ToLower(n)] = k
		}
		nodeOf := func(n string) (GraphNode, bool) {
			k, ok := byLower[strings.ToLower(n)]
			if !ok {
				return GraphNode{}, false
			}
			name, v := nugetAssetsKey(k)
			if entries[k].Type == "project" {
				if d, ok := g.csprojDir(name); ok {
					return unitNode("nuget", d), true
				}
				return GraphNode{}, false
			}
			return GraphNode{Ecosystem: "nuget", Name: name, Version: v}, true
		}
		for k, e := range entries {
			name, _ := nugetAssetsKey(k)
			if direct[strings.ToLower(name)] {
				if to, ok := nodeOf(name); ok {
					g.add(GraphEdge{Scope: scope, From: unit, To: to, Source: source})
				} else {
					missing.add(name)
				}
			}
			if e.Type != "package" {
				continue // a referenced project's own restore gives its edges
			}
			from, _ := nodeOf(name)
			for d := range e.Dependencies {
				to, ok := nodeOf(d)
				if !ok {
					missing.add(name + " -> " + d)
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
