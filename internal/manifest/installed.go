package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// What a package manager leaves on disk beside a project it resolved:
// Composer's vendor/composer/installed.json, SwiftPM's
// .build/workspace-state.json, a virtual environment's dist-info
// METADATA. Read when the project has no lockfile; the packages are
// EvidenceObserved with InstalledNote. Also the exact lists some builds
// keep in other files: packages.config, gradle.lockfile, vendor/modules.txt.

// composerLock is the project's composer.lock, or with none Composer's
// record of what it installed, reshaped as a lockfile.
func composerLock(dir string) (data []byte, file, evidence string, ok bool) {
	if data, err := os.ReadFile(filepath.Join(dir, "composer.lock")); err == nil {
		return data, "composer.lock", EvidenceLocked, true
	}
	b, err := os.ReadFile(filepath.Join(dir, "vendor", "composer", "installed.json"))
	if err != nil {
		return nil, "", "", false
	}
	// Composer 2: {"packages": [...], "dev-package-names": [...]};
	// Composer 1: the bare list.
	var doc struct {
		Packages []json.RawMessage `json:"packages"`
		DevNames []string          `json:"dev-package-names"`
	}
	if json.Unmarshal(b, &doc) != nil {
		if json.Unmarshal(b, &doc.Packages) != nil {
			return nil, "", "", false
		}
	}
	dev := map[string]bool{}
	for _, n := range doc.DevNames {
		dev[n] = true
	}
	lock := struct {
		Packages    []json.RawMessage `json:"packages"`
		PackagesDev []json.RawMessage `json:"packages-dev"`
	}{Packages: []json.RawMessage{}, PackagesDev: []json.RawMessage{}}
	for _, raw := range doc.Packages {
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Name == "" {
			continue
		}
		if dev[p.Name] {
			lock.PackagesDev = append(lock.PackagesDev, raw)
		} else {
			lock.Packages = append(lock.Packages, raw)
		}
	}
	if len(lock.Packages)+len(lock.PackagesDev) == 0 {
		return nil, "", "", false
	}
	out, err := json.Marshal(lock)
	if err != nil {
		return nil, "", "", false
	}
	return out, "vendor/composer/installed.json", EvidenceObserved, true
}

// swiftState is SwiftPM's record, under .build, of the packages it
// resolved and checked out.
type swiftState struct {
	Object struct {
		Dependencies []struct {
			PackageRef struct {
				Identity string `json:"identity"`
				Kind     string `json:"kind"`
				Location string `json:"location"`
			} `json:"packageRef"`
			State struct {
				CheckoutState struct {
					Branch   string `json:"branch"`
					Revision string `json:"revision"`
					Version  string `json:"version"`
				} `json:"checkoutState"`
			} `json:"state"`
			Subpath string `json:"subpath"`
		} `json:"dependencies"`
	} `json:"object"`
}

const swiftStateFile = ".build/workspace-state.json"

func readSwiftState(dir string) (swiftState, bool) {
	var st swiftState
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(swiftStateFile)))
	if err != nil || json.Unmarshal(b, &st) != nil || len(st.Object.Dependencies) == 0 {
		return st, false
	}
	return st, true
}

// resolvedSwiftState lists the packages SwiftPM checked out for the
// package in dir, when it has no Package.resolved.
func resolvedSwiftState(dir, scope string) []Resolved {
	st, ok := readSwiftState(dir)
	if !ok {
		return nil
	}
	direct := map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(dir, "Package.swift")); err == nil {
		for _, m := range reSwiftPackageURL.FindAllStringSubmatch(string(data), -1) {
			direct[swiftIdentity(m[1])] = true
		}
	}
	var out []Resolved
	seen := map[string]bool{}
	for _, d := range st.Object.Dependencies {
		name := swiftIdentity(d.PackageRef.Location)
		if name == "" {
			name = strings.ToLower(d.PackageRef.Identity)
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		r := Resolved{Scope: scope, Ecosystem: "swift", Name: name, Version: d.State.CheckoutState.Version, Evidence: EvidenceObserved,
			Source: joinScope(scope, swiftStateFile), Direct: direct[name], Note: InstalledNote}
		switch {
		case d.PackageRef.Kind == "localSourceControl" || d.PackageRef.Kind == "fileSystem":
			r.Local = true
		case r.Version == "" && d.State.CheckoutState.Revision != "":
			r.Version = d.State.CheckoutState.Revision
			r.Note = "a revision, not a version; " + InstalledNote
		}
		out = append(out, r)
	}
	return out
}

// swiftCheckoutGraph reads which Swift package requires which from the
// Package.swift of each checkout under .build: the lockfile and the
// workspace state list packages only.
func (g *graphScan) swiftCheckoutGraph(dir, scope string) {
	st, ok := readSwiftState(dir)
	if !ok {
		return
	}
	version := map[string]string{}
	for _, r := range resolvedSwift(dir, scope) {
		version[r.Name] = r.Version
	}
	if len(version) == 0 {
		return
	}
	source := joinScope(scope, swiftStateFile)
	node := func(name string) GraphNode { return GraphNode{Ecosystem: "swift", Name: name, Version: version[name]} }
	requires := func(manifest string) []string {
		data, err := os.ReadFile(manifest)
		if err != nil {
			return nil
		}
		var out []string
		for _, m := range reSwiftPackageURL.FindAllStringSubmatch(string(data), -1) {
			if n := swiftIdentity(m[1]); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	for _, n := range requires(filepath.Join(dir, "Package.swift")) {
		if _, ok := version[n]; ok {
			g.add(GraphEdge{Scope: scope, From: unitNode("swift", scope), To: node(n), Source: source})
		}
	}
	for _, d := range st.Object.Dependencies {
		from := swiftIdentity(d.PackageRef.Location)
		if _, ok := version[from]; !ok || d.Subpath == "" {
			continue
		}
		for _, n := range requires(filepath.Join(dir, ".build", "checkouts", filepath.FromSlash(d.Subpath), "Package.swift")) {
			if _, ok := version[n]; ok {
				g.add(GraphEdge{Scope: scope, From: node(from), To: node(n), Source: source})
			}
		}
	}
}

// pipCompiled: a requirements.txt written by pip-compile or uv, which
// pin every package the inputs bring in: it says so in its header, or
// names under each pin what requires it and pins every line.
func pipCompiled(data []byte) bool {
	s := string(data)
	head := s
	if len(head) > 400 {
		head = head[:400]
	}
	if strings.Contains(head, "autogenerated by pip-compile") || strings.Contains(head, "autogenerated by uv") {
		return true
	}
	if !strings.Contains(s, "# via") {
		return false
	}
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") || strings.HasPrefix(line, "\\") {
			continue
		}
		if !rePipPin.MatchString(line) {
			return false
		}
	}
	return true
}

var rePyRequires = regexp.MustCompile(`(?m)^Requires-Dist:\s*([A-Za-z0-9][A-Za-z0-9._-]*)([^\r\n]*)`)

// venvGraph reads which installed distribution requires which, from the
// Requires-Dist lines of each METADATA in the unit's virtual environment.
// A requirement behind an extra is followed only when it is installed
// (the extra was asked for); one not installed is not an edge.
func (g *graphScan) venvGraph(dir, scope string) {
	version := map[string]string{}
	source := map[string]string{}
	direct := map[string]bool{}
	for _, r := range resolvedPython(dir, scope, false) {
		if r.Evidence != EvidenceObserved {
			continue
		}
		version[r.Name], source[r.Name], direct[r.Name] = r.Version, r.Source, r.Direct
	}
	if len(version) == 0 {
		return
	}
	node := func(n string) GraphNode { return GraphNode{Ecosystem: "pypi", Name: n, Version: version[n]} }
	names := make([]string, 0, len(version))
	for n := range version {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if direct[n] {
			g.add(GraphEdge{Scope: scope, From: unitNode("pypi", scope), To: node(n), Source: source[n]})
		}
		info := filepath.Join(g.root, filepath.FromSlash(source[n]))
		data, err := os.ReadFile(filepath.Join(info, "METADATA"))
		if err != nil {
			continue
		}
		head := string(data)
		if i := strings.Index(head, "\n\n"); i >= 0 {
			head = head[:i]
		}
		for _, m := range rePyRequires.FindAllStringSubmatch(head, -1) {
			to := normalizePyName(m[1])
			if _, ok := version[to]; ok && to != n {
				g.add(GraphEdge{Scope: scope, From: node(n), To: node(to), Source: source[n]})
			}
		}
	}
}

var rePackagesConfig = regexp.MustCompile(`(?i)<package\s+[^>]*?\bid\s*=\s*"([^"]+)"[^>]*?\bversion\s*=\s*"([^"]+)"[^>]*>`)
var rePackagesConfigDev = regexp.MustCompile(`(?i)developmentDependency\s*=\s*"true"`)

// resolvedPackagesConfig reads packages.config, the list an older C#
// project keeps of every NuGet package it restores, each at one version.
// The format does not say which package brought which in.
func resolvedPackagesConfig(dir, scope string) []Resolved {
	data, err := os.ReadFile(filepath.Join(dir, "packages.config"))
	if err != nil {
		return nil
	}
	var out []Resolved
	seen := map[string]bool{}
	for _, m := range rePackagesConfig.FindAllStringSubmatch(string(data), -1) {
		k := strings.ToLower(m[1]) + "@" + m[2]
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, Resolved{Scope: scope, Ecosystem: "nuget", Name: m[1], Version: m[2], Evidence: EvidenceLocked,
			Source: joinScope(scope, "packages.config"), Direct: true, Dev: rePackagesConfigDev.MatchString(m[0])})
	}
	return out
}

// resolvedGradleLock reads gradle.lockfile, which Gradle writes when
// dependency locking is on: every module of each locked configuration at
// one version ("group:artifact:version=configurations").
func resolvedGradleLock(dir, scope string) []Resolved {
	var out []Resolved
	seen := map[string]bool{}
	for _, file := range []string{"gradle.lockfile", "buildscript-gradle.lockfile"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			continue
		}
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "empty=") {
				continue
			}
			coord, confs, _ := strings.Cut(line, "=")
			parts := strings.Split(coord, ":")
			if len(parts) != 3 || seen[coord] {
				continue
			}
			seen[coord] = true
			r := Resolved{Scope: scope, Ecosystem: "maven", Name: parts[0] + ":" + parts[1], Version: parts[2],
				Evidence: EvidenceLocked, Source: joinScope(scope, file)}
			// Locked only for test configurations, or for the build script.
			r.Dev = file != "gradle.lockfile"
			if !r.Dev && confs != "" {
				r.Dev = true
				for _, c := range strings.Split(confs, ",") {
					if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(c)), "test") {
						r.Dev = false
					}
				}
			}
			out = append(out, r)
		}
	}
	return out
}

var reVendorModule = regexp.MustCompile(`^# (\S+) (v\S+)(?: => (\S+)(?: (v\S+))?)?$`)

// goVendored reads vendor/modules.txt: every module the main module's
// packages and tests build against, at the version vendored, with the
// replacement applied. The go command checks it against go.mod.
func goVendored(dir string) map[string]string {
	data, err := os.ReadFile(filepath.Join(dir, "vendor", "modules.txt"))
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		m := reVendorModule.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		out[m[1]] = m[2]
		if m[4] != "" {
			out[m[1]] = m[4]
		}
	}
	return out
}

// pipCompiledDirect names the pins of a compiled requirements.txt that the
// project's own input files ask for ("# via -r requirements.in"); nil
// when the file carries no "# via" comments.
func pipCompiledDirect(data []byte) map[string]bool {
	if !strings.Contains(string(data), "# via") {
		return nil
	}
	out := map[string]bool{}
	cur, inVia := "", false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if m := rePipPin.FindStringSubmatch(line); m != nil && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "\t") {
			cur, inVia = normalizePyName(m[1]), false
			continue
		}
		c, ok := strings.CutPrefix(line, "#")
		if !ok || cur == "" {
			continue
		}
		c = strings.TrimSpace(c)
		switch {
		case c == "via":
			inVia = true
		case strings.HasPrefix(c, "via "):
			inVia = false
			if viaName(strings.TrimPrefix(c, "via ")) == "" {
				out[cur] = true
			}
		case inVia && c != "":
			if viaName(c) == "" {
				out[cur] = true
			}
		default:
			inVia = false
		}
	}
	return out
}
