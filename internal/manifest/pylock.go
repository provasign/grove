package manifest

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// ---- PEP 751 (pylock.toml, pylock.<name>.toml) ----

// pylockFiles are the PEP 751 lockfiles in dir: pylock.toml first, then
// the named ones (pylock.dev.toml) in order.
func pylockFiles(dir string) []string {
	var out []string
	if _, err := os.Stat(filepath.Join(dir, "pylock.toml")); err == nil {
		out = append(out, "pylock.toml")
	}
	named, _ := filepath.Glob(filepath.Join(dir, "pylock.*.toml"))
	sort.Strings(named)
	for _, f := range named {
		out = append(out, filepath.Base(f))
	}
	return out
}

type pylockPackage struct {
	Name         string  `toml:"name"`
	Version      string  `toml:"version"`
	Directory    *any    `toml:"directory"`
	Dependencies []uvDep `toml:"dependencies"`
}

func readPylock(dir, file string) ([]pylockPackage, error) {
	var lock struct {
		Packages []pylockPackage `toml:"packages"`
	}
	_, err := toml.DecodeFile(filepath.Join(dir, file), &lock)
	return lock.Packages, err
}

// resolvedPylock lists the packages of dir's PEP 751 lockfiles. A package
// installed from a directory is the project or a local one, not a
// dependency. A named lockfile (pylock.dev.toml) is not the default one:
// its packages only there are development ones.
func resolvedPylock(dir, scope string, direct map[string]bool) []Resolved {
	var out []Resolved
	seen := map[string]bool{}
	files := pylockFiles(dir)
	for _, file := range files {
		// Beside the default pylock.toml, a named one (pylock.dev.toml)
		// adds what only it lists: development packages.
		dev := file != "pylock.toml" && files[0] == "pylock.toml"
		pkgs, err := readPylock(dir, file)
		if err != nil {
			continue
		}
		for _, p := range pkgs {
			n := normalizePyName(p.Name)
			if p.Directory != nil || n == "" || seen[n+"@"+p.Version] {
				continue
			}
			seen[n+"@"+p.Version] = true
			out = append(out, Resolved{Scope: scope, Ecosystem: "pypi", Name: n, Version: p.Version, Evidence: EvidenceLocked,
				Source: joinScope(scope, file), Direct: direct[n], Dev: dev})
		}
	}
	return out
}

// supersededPylocks names the PEP 751 lockfiles in dir that are not read
// because another lockfile there is (resolvedPython's order), when they
// pin something that lockfile does not: a bill of materials says so.
func supersededPylocks(dir, scope string) []SkippedDir {
	files := pylockFiles(dir)
	if len(files) == 0 {
		return nil
	}
	primary := ""
	for _, f := range []string{"poetry.lock", "uv.lock", "Pipfile.lock"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			primary = f
			break
		}
	}
	if primary == "" {
		return nil
	}
	have := map[string]bool{}
	for _, r := range resolvedPython(dir, scope, true) {
		if r.Evidence == EvidenceLocked {
			have[r.Name+"@"+r.Version] = true
		}
	}
	if len(have) == 0 {
		return nil // the other lockfile lists nothing: pylock.toml is what is read
	}
	var out []SkippedDir
	for _, f := range files {
		pkgs, err := readPylock(dir, f)
		if err != nil {
			continue
		}
		var differ []string
		for _, p := range pkgs {
			n := normalizePyName(p.Name)
			if p.Directory == nil && n != "" && !have[n+"@"+p.Version] {
				differ = append(differ, n+" "+p.Version)
			}
		}
		if len(differ) == 0 {
			continue
		}
		sort.Strings(differ)
		more := ""
		if len(differ) > 3 {
			more = " and " + itoa(len(differ)-3) + " more"
			differ = differ[:3]
		}
		out = append(out, SkippedDir{Dir: joinScope(scope, f),
			Reason: primary + " is read in its place; it alone pins " + strings.Join(differ, ", ") + more})
	}
	return out
}

func (g *graphScan) pylockGraph(dir, scope string) {
	for _, file := range pylockFiles(dir) {
		source := joinScope(scope, file)
		pkgs, err := readPylock(dir, file)
		if err != nil {
			g.gap(source, "not readable: "+err.Error())
			continue
		}
		nodes := map[string][]GraphNode{}
		nodeOf := make([]GraphNode, len(pkgs))
		for i, p := range pkgs {
			n := normalizePyName(p.Name)
			node := GraphNode{Ecosystem: "pypi", Name: n, Version: p.Version}
			if p.Directory != nil {
				node = unitNode("pypi", scope)
			}
			nodeOf[i] = node
			nodes[n] = append(nodes[n], node)
		}
		var missing missingSet
		for i, p := range pkgs {
			for _, d := range p.Dependencies {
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
					continue
				}
				for _, c := range cands {
					g.add(GraphEdge{Scope: scope, From: nodeOf[i], To: c, Source: source})
				}
			}
		}
		if missing.n() > 0 {
			g.gap(source, itoa(missing.n())+" dependencies not in the lockfile"+missing.list())
		}
	}
}

// ---- pip-compile (requirements.txt with "# via" comments) ----

var rePipPin = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)(?:\[[^\]]*\])?\s*==\s*([^\s;\\#]+)`)

// requirementsViaGraph reads the edges pip-compile writes under each pin:
// "# via X" (X requires it) and "# via -r requirements.in" (the project
// does). False when the file has no such comments.
func (g *graphScan) requirementsViaGraph(dir, scope string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "requirements.txt"))
	if err != nil || !strings.Contains(string(data), "# via") {
		return false
	}
	source := joinScope(scope, "requirements.txt")
	pins := map[string]GraphNode{}
	type via struct {
		to   GraphNode
		from []string // names; "" is the project
	}
	var vias []via
	var cur *via
	inVia := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if m := rePipPin.FindStringSubmatch(line); m != nil && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "\t") {
			n := normalizePyName(m[1])
			pins[n] = GraphNode{Ecosystem: "pypi", Name: n, Version: m[2]}
			vias = append(vias, via{to: pins[n]})
			cur, inVia = &vias[len(vias)-1], false
			continue
		}
		c, ok := strings.CutPrefix(line, "#")
		if !ok || cur == nil {
			if line != "" && !strings.HasPrefix(line, "--hash") && !strings.HasPrefix(line, "\\") {
				cur, inVia = nil, false
			}
			continue
		}
		c = strings.TrimSpace(c)
		switch {
		case c == "via":
			inVia = true
		case strings.HasPrefix(c, "via "):
			inVia = false
			cur.from = append(cur.from, viaName(strings.TrimPrefix(c, "via ")))
		case inVia && c != "":
			cur.from = append(cur.from, viaName(c))
		default:
			inVia = false
		}
	}
	var missing missingSet
	for _, v := range vias {
		for _, f := range v.from {
			from := unitNode("pypi", scope)
			if f != "" {
				p, ok := pins[f]
				if !ok {
					missing.add(f)
					continue
				}
				from = p
			}
			g.add(GraphEdge{Scope: scope, From: from, To: v.to, Source: source})
		}
	}
	if missing.n() > 0 {
		g.gap(source, itoa(missing.n())+" packages named in \"# via\" are not pinned"+missing.list())
	}
	return true
}

// viaName is the package a "# via" entry names; "" for the project's own
// input files (-r requirements.in, -c constraints.txt, pyproject.toml).
func viaName(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "-r ") || strings.HasPrefix(s, "-c ") || strings.HasSuffix(s, ".toml") ||
		strings.HasSuffix(s, ".in") || strings.HasSuffix(s, ".txt") || strings.HasSuffix(s, ".cfg") || strings.HasSuffix(s, ".py") {
		return ""
	}
	if i := strings.IndexAny(s, " ["); i >= 0 {
		s = s[:i]
	}
	return normalizePyName(s)
}
