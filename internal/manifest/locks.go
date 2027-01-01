package manifest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Lockfiles beyond go.mod and package-lock.json: pnpm, yarn, Cargo,
// Composer and Python. Each gives the versions the build unit resolves;
// Direct is taken from the unit's own manifest.

// directNames: the dependency names the manifests in dir declare, per
// ecosystem (npm, cargo, pypi, composer).
func directNames(dir string) map[string]map[string]bool {
	var r Result
	scanDir(dir, &r)
	out := map[string]map[string]bool{}
	for _, q := range r.Requires {
		if out[q.Ecosystem] == nil {
			out[q.Ecosystem] = map[string]bool{}
		}
		name := q.Name
		if q.Ecosystem == "pypi" {
			name = normalizePyName(name)
		}
		out[q.Ecosystem][name] = true
	}
	return out
}

// lockAbove finds name in dir or a directory above it, not above root.
// It returns the lockfile's directory.
func lockAbove(root, dir, name string) (string, bool) {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, name)); err == nil {
			return d, true
		}
		if d == root || !strings.HasPrefix(d, root) || filepath.Dir(d) == d {
			return "", false
		}
	}
}

// npmRanges: the version range package.json in dir gives each dependency,
// with whether it is a dev dependency.
func npmRanges(dir string) (map[string]string, map[string]bool) {
	data, err := readFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil, nil
	}
	var pkg struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return nil, nil
	}
	ranges, dev := map[string]string{}, map[string]bool{}
	for n, v := range pkg.DevDependencies {
		ranges[n], dev[n] = v, true
	}
	for _, m := range []map[string]string{pkg.OptionalDependencies, pkg.Dependencies} {
		for n, v := range m {
			ranges[n] = v
			delete(dev, n)
		}
	}
	return ranges, dev
}

// yamlLine is one line of a block-style YAML file: its indent, key and
// scalar value (quotes removed).
type yamlLine struct {
	indent     int
	key, value string
}

// yamlLines reads the block mappings pnpm writes. Sequences, flow
// collections spanning lines and multi-line scalars are not needed for the
// keys read here, and are skipped or kept as text.
func yamlLines(data []byte) []yamlLine {
	var out []yamlLine
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		raw := strings.TrimRight(sc.Text(), "\r")
		trimmed := strings.TrimLeft(raw, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "- ") {
			continue
		}
		key, value := trimmed, ""
		if strings.HasPrefix(trimmed, "'") || strings.HasPrefix(trimmed, `"`) {
			q := trimmed[:1]
			if end := strings.Index(trimmed[1:], q); end >= 0 {
				key = trimmed[1 : end+1]
				value = strings.TrimSpace(strings.TrimPrefix(trimmed[end+2:], ":"))
			}
		} else if k, v, ok := strings.Cut(trimmed, ": "); ok {
			key, value = k, strings.TrimSpace(v)
		} else {
			key = strings.TrimSuffix(trimmed, ":")
		}
		out = append(out, yamlLine{indent: len(raw) - len(trimmed), key: key, value: strings.Trim(value, `'"`)})
	}
	return out
}

// readPNPMLock reads the project's document of pnpm-lock.yaml. pnpm 10.21+
// writes a second YAML document first, the "env lockfile": the package
// manager itself (packageManagerDependencies: pnpm and its sixteen platform
// binaries) and config dependencies. Those install the tool, they are not
// packages of the project, and a bill of materials listed them.
func readPNPMLock(path string) ([]byte, error) {
	data, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var docs [][]byte
	start := 0
	for i := 0; i < len(data); {
		end := bytes.IndexByte(data[i:], '\n')
		line := data[i:]
		next := len(data)
		if end >= 0 {
			line, next = data[i:i+end], i+end+1
		}
		if s := strings.TrimRight(string(line), " \r"); s == "---" {
			docs = append(docs, data[start:i])
			start = next
		}
		i = next
	}
	docs = append(docs, data[start:])
	var out []byte
	for _, d := range docs {
		if bytes.Contains(d, []byte("\n    packageManagerDependencies:")) {
			continue
		}
		out = append(out, d...)
	}
	return out, nil
}

// pnpmVersion strips the peer-dependency suffix pnpm appends to a version
// ("1.0.0(react@18.2.0)" in v6+, "1.0.0_react@18.2.0" in v5).
func pnpmVersion(v string) string {
	if i := strings.IndexByte(v, '('); i > 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '_'); i > 0 && !strings.Contains(v[:i], "/") {
		v = v[:i]
	}
	return v
}

// pnpmLocalRef splits a reference to a directory: "file:dir" (relative to
// the lockfile) or "link:dir" (relative to the importer), bare or after
// the package's own name ("real@file:dir": a key of the packages section,
// or what an alias locks to). name is "" for a bare reference.
func pnpmLocalRef(v string) (name, kind, dir string, ok bool) {
	v = strings.TrimPrefix(v, "/")
	if i := strings.IndexByte(v, '('); i > 0 {
		v = v[:i] // a peer suffix
	}
	for _, k := range []string{"file:", "link:"} {
		if d, found := strings.CutPrefix(v, k); found {
			return "", k, d, true
		}
		if i := strings.Index(v, "@"+k); i > 0 {
			return v[:i], k, v[i+1+len(k):], true
		}
	}
	return "", "", "", false
}

// pnpmV5Key is a key of lockfile version 5: a name, a slash and a version.
var pnpmV5Key = regexp.MustCompile(`^((?:@[^/@]+/)?[^/@]+)/(\d+\.\d+\.\d+[^/]*)$`)

// nameEnd is the place of the @ that ends the package name in "name@version",
// "@scope/name@version" or "name@https://git@host/...", 0 where there is none.
func nameEnd(s string) int {
	if len(s) < 2 {
		return 0
	}
	at := strings.IndexByte(s[1:], '@') + 1
	if at > 0 && strings.Contains(s[:at], "://") {
		return 0 // a URL without a name before it
	}
	return at
}

// pnpmPackageKey splits a key of the packages section: "name@1.0.0",
// "/name@1.0.0" (v6), "/name/1.0.0" (v5), scoped names included.
func pnpmPackageKey(k string) (name, version string) {
	if n, kind, dir, ok := pnpmLocalRef(k); ok && n != "" {
		return n, kind + dir // a directory of the repository, not a version
	}
	// Before the key is cut: a token before the @ of a URL would be in the
	// name, and the rest of the URL in the version, where neither is seen
	// as one any more.
	k = strings.TrimPrefix(redactURLs(k), "/")
	if m := pnpmV5Key.FindStringSubmatch(k); m != nil {
		return m[1], pnpmVersion(m[2]) // before the peers: "a/1.0.0_@s+p@2.0.0"
	}
	if i := strings.IndexByte(k, '('); i > 0 {
		k = k[:i] // a peer suffix: "a@1.0.0(p@2.0.0)"
	}
	if at := nameEnd(k); at > 0 {
		return k[:at], pnpmVersion(k[at+1:])
	}
	if i := strings.LastIndex(k, "/"); i > 0 {
		return k[:i], pnpmVersion(k[i+1:])
	}
	return "", ""
}

// resolvedPNPM reads pnpm-lock.yaml (v5 to v9) for the build unit in dir:
// the importer for dir gives the version each direct dependency links to
// (node_modules/<name> under dir), and every package in the lockfile is
// listed for the inventory, without a path, since pnpm's store layout
// does not tell which copy a transitive import loads.
func resolvedPNPM(root, dir, scope string) []Resolved {
	lockDir, ok := lockAbove(root, dir, "pnpm-lock.yaml")
	if !ok {
		return nil
	}
	data, err := readPNPMLock(filepath.Join(lockDir, "pnpm-lock.yaml"))
	if err != nil {
		return nil
	}
	source := filepath.ToSlash(filepath.Join(relOr(root, lockDir), "pnpm-lock.yaml"))
	return resolvedPNPMLock(data, root, lockDir, dir, scope, strings.TrimPrefix(source, "./"), EvidenceLocked)
}

// resolvedPNPMLock lists the packages of a pnpm lockfile's content: the
// committed pnpm-lock.yaml, or the copy pnpm keeps of what it installed
// (node_modules/.pnpm/lock.yaml).
func resolvedPNPMLock(data []byte, root, lockDir, dir, scope, source, evidence string) []Resolved {
	importer := filepath.ToSlash(relOr(lockDir, dir))
	lines := yamlLines(data)
	hasImporters := false
	for _, l := range lines {
		if l.indent == 0 && l.key == "importers" {
			hasImporters = true
		}
	}
	type dep struct {
		version string
		dev     bool
	}
	direct := map[string]dep{}
	isGroup := func(g string) bool {
		return g == "dependencies" || g == "devDependencies" || g == "optionalDependencies"
	}
	set := func(group, name, version string) {
		direct[name] = dep{pnpmVersion(version), group == "devDependencies"}
	}
	section, imp, group, name := "", "", "", ""
	for _, l := range lines {
		if l.indent == 0 {
			section, imp, group, name = l.key, "", "", ""
			if !hasImporters && isGroup(section) {
				group = section
			}
			continue
		}
		if hasImporters {
			// importers: <dir>: <group>: <name>: {specifier, version}
			// (v6, v9), or <name>: <version> (v5).
			if section != "importers" {
				continue
			}
			mine := imp == importer && isGroup(group)
			switch l.indent {
			case 2:
				imp, group, name = l.key, "", ""
			case 4:
				group, name = l.key, ""
			case 6:
				name = l.key
				if mine && l.value != "" {
					set(group, name, l.value)
				}
			case 8:
				if mine && l.key == "version" && name != "" {
					set(group, name, l.value)
				}
			}
			continue
		}
		// A single project: <group>: <name>: <version> (v5) or
		// <name>: {specifier, version} (v6).
		if group == "" || importer != "." {
			continue
		}
		switch l.indent {
		case 2:
			name = l.key
			if l.value != "" {
				set(group, name, l.value)
			}
		case 4:
			if l.key == "version" && name != "" {
				set(group, name, l.value)
			}
		}
	}
	var out []Resolved
	seen := map[string]bool{}
	for n, d := range direct {
		r := Resolved{Scope: scope, Ecosystem: "npm", Name: n, Version: d.version, Evidence: evidence,
			Source: source, Path: "node_modules/" + n, Direct: true, Dev: d.dev}
		// An alias ("x": "npm:real@1.0.0") locks as version "real@1.0.0".
		if at := strings.LastIndexByte(strings.TrimPrefix(d.version, "/"), '@'); at > 0 && !strings.Contains(d.version, ":") {
			v := strings.TrimPrefix(d.version, "/")
			r.Name, r.Version = v[:at], v[at+1:]
		}
		// A directory of the repository: "link:dir", "file:dir", or an
		// alias to one ("real@file:dir"). It has no version.
		if real, kind, p, ok := pnpmLocalRef(d.version); ok {
			if real != "" {
				r.Name = real
			}
			r.Version, r.Local = "", true
			if kind == "link:" {
				r.Note = "linked to " + p
			} else {
				r.Note = localDirNote(root, lockDir, p)
			}
		}
		seen[r.Name+"@"+r.Version] = true
		out = append(out, r)
	}
	if lockDir != dir {
		return out // the lockfile's own unit lists the rest once
	}
	section = ""
	for _, l := range lines {
		if l.indent == 0 {
			section = l.key
			continue
		}
		if section != "packages" || l.indent != 2 {
			continue
		}
		n, v := pnpmPackageKey(l.key)
		if p, local := strings.CutPrefix(v, "file:"); local {
			// A package installed from a directory of the repository:
			// first-party code, listed once, without a version.
			if n == "" || seen[n+"@"] {
				continue
			}
			seen[n+"@"] = true
			out = append(out, Resolved{Scope: scope, Ecosystem: "npm", Name: n, Evidence: evidence, Source: source,
				Local: true, Note: localDirNote(root, lockDir, p)})
			continue
		}
		if n == "" || seen[n+"@"+v] {
			continue
		}
		seen[n+"@"+v] = true
		out = append(out, Resolved{Scope: scope, Ecosystem: "npm", Name: n, Version: v, Evidence: evidence, Source: source,
			Note: "in the lockfile; which copy a transitive import loads is not recorded"})
	}
	return out
}

// yarnSpec splits one yarn.lock descriptor at the "@" ending the name:
// "name@range", "@scope/name@range", "name@npm:range" (berry), an alias
// "name@npm:real@range", a patch "name@patch:name@npm%3Arange#...".
func yarnSpec(s string) (name, rng string) {
	s = strings.Trim(strings.TrimSpace(s), `"`)
	at := strings.IndexByte(s[min(1, len(s)):], '@') + 1
	if at <= 0 {
		return "", ""
	}
	return s[:at], s[at+1:]
}

// yarnAliasOf is the package an alias range installs: "npm:real@range"
// gives "real"; "" when the range is not an alias.
func yarnAliasOf(rng string) string {
	rest, ok := strings.CutPrefix(rng, "npm:")
	if !ok {
		return ""
	}
	if at := strings.IndexByte(rest[min(1, len(rest)):], '@') + 1; at > 0 {
		return rest[:at]
	}
	return ""
}

// resolvedYarn reads yarn.lock, classic (v1) or berry, for the build unit
// in dir. A direct dependency's version is the entry for the exact range
// the unit's package.json gives; every entry is listed for the inventory
// without a path (hoisting is not recorded in the lockfile).
func resolvedYarn(root, dir, scope string) []Resolved {
	lockDir, ok := lockAbove(root, dir, "yarn.lock")
	if !ok {
		return nil
	}
	data, err := readFile(filepath.Join(lockDir, "yarn.lock"))
	if err != nil {
		return nil
	}
	source := strings.TrimPrefix(filepath.ToSlash(filepath.Join(relOr(root, lockDir), "yarn.lock")), "./")
	type entry struct{ name, version, note string }
	bySpec := map[string]*entry{}
	var all []*entry
	var cur []*entry
	for _, raw := range strings.Split(string(data), "\n") {
		raw = strings.TrimRight(raw, "\r")
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		if !strings.HasPrefix(raw, " ") {
			cur = nil
			head := strings.TrimSuffix(raw, ":")
			if head == "__metadata" {
				continue
			}
			var e *entry
			for _, spec := range strings.Split(head, ",") {
				n, r := yarnSpec(spec)
				if n == "" {
					continue
				}
				if e == nil {
					e = &entry{name: n}
					if real := yarnAliasOf(r); real != "" {
						e.name = real
					}
					if strings.HasPrefix(r, "patch:") {
						e.note = "patched by the project (yarn patch:)"
					}
					all = append(all, e)
				}
				bySpec[n+"@"+r] = e
				// berry: "foo@portal:./lib::locator=..." is found by its range.
				if bare, _, ok := strings.Cut(r, "::"); ok {
					bySpec[n+"@"+bare] = e
				}
			}
			if e != nil {
				cur = []*entry{e}
			}
			continue
		}
		if len(cur) == 0 || strings.HasPrefix(raw, "    ") {
			continue
		}
		line := strings.TrimSpace(raw)
		if v, ok := strings.CutPrefix(line, "version "); ok {
			cur[0].version = strings.Trim(v, `"`)
		} else if v, ok := strings.CutPrefix(line, "version: "); ok {
			cur[0].version = strings.Trim(v, `"`)
		}
	}
	ranges, dev := npmRanges(dir)
	forced := yarnResolutions(lockDir)
	var out []Resolved
	directSeen := map[*entry]bool{}
	for n, rng := range ranges {
		e := bySpec[n+"@"+rng]
		if e == nil {
			e = bySpec[n+"@npm:"+rng]
		}
		if e == nil {
			// The root package.json's "resolutions" forces another range.
			if f, ok := forced[n]; ok && f != rng {
				if e = bySpec[n+"@"+f]; e == nil {
					e = bySpec[n+"@npm:"+f]
				}
			}
		}
		if e == nil {
			continue
		}
		directSeen[e] = true
		r := Resolved{Scope: scope, Ecosystem: "npm", Name: e.name, Version: e.version, Evidence: EvidenceLocked,
			Source: source, Path: "node_modules/" + n, Direct: true, Dev: dev[n], Note: e.note}
		if strings.HasPrefix(rng, "workspace:") || strings.HasPrefix(rng, "file:") || strings.HasPrefix(rng, "link:") || strings.HasPrefix(rng, "portal:") {
			r.Version, r.Local, r.Note = "", true, "a workspace or local package"
			// A directory, relative to this unit: the graph names it so.
			for _, k := range []string{"portal:", "link:"} {
				if d, ok := strings.CutPrefix(rng, k); ok {
					r.Note = "linked to " + d
				}
			}
		}
		out = append(out, r)
	}
	if _, err := os.Stat(filepath.Join(lockDir, ".pnp.cjs")); err == nil {
		for i := range out {
			out[i].Note = strings.TrimPrefix(out[i].Note+"; Plug'n'Play install: no node_modules", "; ")
		}
	}
	if lockDir != dir {
		return out
	}
	for _, e := range all {
		if directSeen[e] || strings.HasSuffix(e.version, "-use.local") {
			continue
		}
		note := "in the lockfile; which copy a transitive import loads is not recorded"
		if e.note != "" {
			note = e.note + "; " + note
		}
		out = append(out, Resolved{Scope: scope, Ecosystem: "npm", Name: e.name, Version: e.version, Evidence: EvidenceLocked, Source: source,
			Note: note})
	}
	return out
}

// tomlPackage is one [[package]] table of Cargo.lock, poetry.lock or
// uv.lock: its string fields and string arrays.
type tomlPackage struct {
	fields map[string]string
	arrays map[string][]string
}

// tomlPackages reads the [[package]] tables of a lockfile. Nested tables
// ([package.extras], [[package.wheels]]) are skipped; inline tables are
// kept as text.
func tomlPackages(data []byte) []tomlPackage {
	var out []tomlPackage
	var cur *tomlPackage
	inPackage, inSource := false, false
	arrayKey := ""
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if arrayKey != "" {
			if strings.HasPrefix(line, "]") {
				arrayKey = ""
				continue
			}
			item := strings.TrimSuffix(strings.TrimSpace(line), ",")
			if strings.HasPrefix(item, "{") {
				if n := tomlField(item, "name"); n != "" {
					item = n
				}
			}
			if item = strings.Trim(item, `"'`); item != "" && cur != nil {
				cur.arrays[arrayKey] = append(cur.arrays[arrayKey], item)
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inPackage = line == "[[package]]"
			// poetry.lock states where a package comes from in a table
			// of its own.
			inSource = line == "[package.source]" && cur != nil
			if inPackage {
				out = append(out, tomlPackage{fields: map[string]string{}, arrays: map[string][]string{}})
				cur = &out[len(out)-1]
			}
			continue
		}
		if inSource {
			if key, value, ok := strings.Cut(line, "="); ok {
				cur.fields["source."+strings.TrimSpace(key)] = strings.TrimSpace(value)
			}
			continue
		}
		if !inPackage || cur == nil {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch {
		case value == "[":
			arrayKey = key
		case strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]"):
			for _, item := range strings.Split(strings.Trim(value, "[]"), ",") {
				if item = strings.Trim(strings.TrimSpace(item), `"'`); item != "" {
					cur.arrays[key] = append(cur.arrays[key], item)
				}
			}
		default:
			cur.fields[key] = strings.TrimSpace(value)
		}
	}
	return out
}

// resolvedCargo reads Cargo.lock. A workspace member (a package without a
// source) is the repository's own; the member whose manifest is in dir
// gives the direct dependencies.
func resolvedCargo(root, dir, scope string) []Resolved {
	lockDir, ok := lockAbove(root, dir, "Cargo.lock")
	if !ok {
		return nil
	}
	data, err := readFile(filepath.Join(lockDir, "Cargo.lock"))
	if err != nil {
		return nil
	}
	source := strings.TrimPrefix(filepath.ToSlash(filepath.Join(relOr(root, lockDir), "Cargo.lock")), "./")
	pkgs := tomlPackages(data)
	var r Result
	scanCargo(dir, &r)
	self := ""
	for _, p := range r.Packages {
		self = p.Name
	}
	versions := map[string][]string{}
	for _, p := range pkgs {
		n := tomlString(p.fields["name"])
		versions[n] = append(versions[n], tomlString(p.fields["version"]))
	}
	direct := map[string]bool{} // "name version"
	for _, p := range pkgs {
		if tomlString(p.fields["name"]) != self || p.fields["source"] != "" {
			continue
		}
		for _, d := range p.arrays["dependencies"] {
			parts := strings.Fields(d)
			switch {
			case len(parts) == 0:
			case len(parts) >= 2:
				direct[parts[0]+" "+parts[1]] = true
			case len(versions[parts[0]]) == 1:
				direct[parts[0]+" "+versions[parts[0]][0]] = true
			}
		}
	}
	var out []Resolved
	for _, p := range pkgs {
		n, v := tomlString(p.fields["name"]), tomlString(p.fields["version"])
		src := tomlString(p.fields["source"])
		isDirect := direct[n+" "+v]
		if lockDir != dir && !isDirect {
			continue
		}
		if src == "" {
			continue // a workspace member or path dependency: the repository's own
		}
		rr := Resolved{Scope: scope, Ecosystem: "cargo", Name: n, Version: v, Evidence: EvidenceLocked, Source: source, Direct: isDirect}
		if strings.HasPrefix(src, "git+") {
			rr.Note = "from git: " + src
		}
		out = append(out, rr)
	}
	return out
}

// resolvedComposer reads composer.lock next to composer.json.
func resolvedComposer(dir, scope string) []Resolved {
	data, file, evidence, ok := composerLock(dir)
	if !ok {
		return nil
	}
	type composerPkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Dist    struct {
			Type string `json:"type"`
		} `json:"dist"`
		Autoload struct {
			PSR4 map[string]json.RawMessage `json:"psr-4"`
			PSR0 map[string]json.RawMessage `json:"psr-0"`
		} `json:"autoload"`
	}
	var lock struct {
		Packages    []composerPkg `json:"packages"`
		PackagesDev []composerPkg `json:"packages-dev"`
	}
	if json.Unmarshal(data, &lock) != nil {
		return nil
	}
	direct := directNames(dir)["composer"]
	source := joinScope(scope, file)
	note := ""
	if evidence == EvidenceObserved {
		note = InstalledNote
	}
	var out []Resolved
	for i, list := range [][]composerPkg{lock.Packages, lock.PackagesDev} {
		for _, p := range list {
			// The namespaces the package autoloads: how a PHP namespace
			// is traced to the package that provides it.
			var provides []string
			for _, m := range []map[string]json.RawMessage{p.Autoload.PSR4, p.Autoload.PSR0} {
				for ns := range m {
					if ns = strings.TrimSuffix(ns, `\`); ns != "" {
						provides = append(provides, ns)
					}
				}
			}
			sort.Strings(provides)
			r := Resolved{Scope: scope, Ecosystem: "composer", Name: p.Name, Version: strings.TrimPrefix(p.Version, "v"),
				Evidence: evidence, Source: source, Direct: direct[p.Name], Dev: i == 1, Provides: provides, Note: note}
			if p.Dist.Type == "path" {
				r.Local, r.Note = true, "built from a local directory"
			}
			out = append(out, r)
		}
	}
	return out
}

// resolvedPython reads, in order, poetry.lock, uv.lock, Pipfile.lock,
// pylock.toml; with
// none of them, requirements.txt pins ("name==1.2", declared, not locked).
// An installed virtual environment in dir (.venv, venv) adds the import
// names each distribution provides, and its own versions (observed) for
// distributions no lockfile lists.
//
// asIndexed false is the repository's own view (a bill of materials): where
// a lockfile lists the unit's distributions, one that is installed but not
// locked (pip itself, which every virtual environment is seeded with) is
// not a dependency of the project and is left out.
func resolvedPython(dir, scope string, asIndexed bool) []Resolved {
	direct := directNames(dir)["pypi"]
	var out []Resolved
	add := func(name, version, file string, ev string, dev bool) *Resolved {
		n := normalizePyName(name)
		out = append(out, Resolved{Scope: scope, Ecosystem: "pypi", Name: n, Version: version, Evidence: ev,
			Source: joinScope(scope, file), Direct: direct[n], Dev: dev})
		return &out[len(out)-1]
	}
	// local marks a package built from a directory or a file: its name is
	// the project's own, and no registry or advisory service has it.
	local := func(r *Resolved) { r.Local, r.Note = true, "built from a local directory or file" }
	for _, file := range []string{"poetry.lock", "uv.lock"} {
		data, err := readFile(filepath.Join(dir, file))
		if err != nil {
			continue
		}
		for _, p := range tomlPackages(data) {
			src := p.fields["source"]
			if strings.Contains(src, "editable") || strings.Contains(src, "virtual") {
				continue // the project itself, or a workspace member
			}
			r := add(tomlString(p.fields["name"]), tomlString(p.fields["version"]), file, EvidenceLocked,
				tomlString(p.fields["category"]) == "dev")
			kind := tomlString(p.fields["source.type"])
			if kind == "directory" || kind == "file" || tomlField(src, "directory") != "" || tomlField(src, "path") != "" {
				local(r)
			}
		}
		break
	}
	if len(out) == 0 {
		if data, err := readFile(filepath.Join(dir, "Pipfile.lock")); err == nil {
			var lock map[string]json.RawMessage
			if json.Unmarshal(data, &lock) == nil {
				for _, sec := range []string{"default", "develop"} {
					var pk map[string]struct {
						Version string `json:"version"`
						Path    string `json:"path"`
						File    string `json:"file"`
					}
					if json.Unmarshal(lock[sec], &pk) != nil {
						continue
					}
					for n, p := range pk {
						r := add(n, strings.TrimPrefix(p.Version, "=="), "Pipfile.lock", EvidenceLocked, sec == "develop")
						if p.Path != "" || p.File != "" && !strings.Contains(p.File, "://") || strings.HasPrefix(p.File, "file:") {
							local(r)
						}
					}
				}
			}
		}
	}
	// pylock.toml after Pipfile.lock: pipenv writes both, and keeps the
	// Pipfile.lock current; an older pylock.toml beside it is stale.
	if len(out) == 0 {
		out = append(out, resolvedPylock(dir, scope, direct)...)
	}
	if len(out) == 0 {
		// pip-compile and uv write every package the inputs bring in,
		// each at one version: that file is a lockfile.
		reqs, _ := readRequirements(dir, "requirements.txt")
		for _, q := range reqs {
			ev := EvidenceDeclared
			compiled := pipCompiled(q.Data)
			if compiled {
				ev = EvidenceLocked
				if d := pipCompiledDirect(q.Data); d != nil {
					direct = d // the file lists every package; its inputs name the direct ones
				}
			}
			if m := pyPin.FindStringSubmatch(q.Spec); m != nil && q.Name != "" {
				add(q.Name, m[1], q.File, ev, false)
				continue
			}
			if !compiled || q.Name == "" {
				continue // resolvedDeclared lists it, or UnlockedManifests names it
			}
			if q.Path == filepath.Clean(dir) {
				continue // "-e .": the project itself
			}
			// In a compiled file: installed from a URL or a directory, so
			// no index version is stated.
			r := add(q.Name, "", q.File, EvidenceDeclared, false)
			if q.Path != "" {
				local(r)
			} else {
				r.Asks = strings.TrimSpace(q.Spec)
				if q.From != "" {
					r.Asks = "@ " + q.From
				}
			}
		}
	}
	locked := false
	for _, r := range out {
		locked = locked || r.Evidence == EvidenceLocked
	}
	return mergeInstalledPython(dir, scope, out, asIndexed || !locked)
}

// pyPin is a requirement held to one version: "==1.2", "===1.2", after any
// extras.
var pyPin = regexp.MustCompile(`^(?:\[[^\]]*\]\s*)?={2,3}\s*([^\s;,*]+)\s*(?:;.*)?$`)

// mergeInstalledPython adds what a virtual environment in dir installed:
// each distribution's import names (top_level.txt, else RECORD), on the
// lockfile's entry when there is one, else (unlisted) as an observed entry.
func mergeInstalledPython(dir, scope string, out []Resolved, unlisted bool) []Resolved {
	var infos []string
	for _, venv := range []string{".venv", "venv"} {
		m, _ := filepath.Glob(filepath.Join(dir, venv, "lib", "python*", "site-packages", "*.dist-info"))
		infos = append(infos, m...)
		m, _ = filepath.Glob(filepath.Join(dir, venv, "Lib", "site-packages", "*.dist-info"))
		infos = append(infos, m...)
	}
	if len(infos) == 0 {
		return out
	}
	sort.Strings(infos)
	byName := map[string]int{}
	for i, r := range out {
		byName[r.Name] = i
	}
	direct := directNames(dir)["pypi"]
	for _, info := range infos {
		name, version := pyMetadata(filepath.Join(info, "METADATA"))
		if name == "" {
			continue
		}
		n := normalizePyName(name)
		provides := pyTopLevel(info)
		rel := filepath.ToSlash(relOr(dir, info))
		if i, ok := byName[n]; ok {
			out[i].Provides = provides
			if out[i].Version != version && out[i].Version != "" {
				out[i].Note = strings.TrimPrefix(out[i].Note+"; installed "+version+" in "+path.Dir(path.Dir(rel)), "; ")
			}
			continue
		}
		if !unlisted {
			continue
		}
		byName[n] = len(out)
		out = append(out, Resolved{Scope: scope, Ecosystem: "pypi", Name: n, Version: version, Evidence: EvidenceObserved,
			Source: joinScope(scope, rel), Direct: direct[n], Provides: provides})
	}
	return out
}

func pyMetadata(file string) (name, version string) {
	data, err := readFile(file)
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			break // end of headers
		}
		if v, ok := strings.CutPrefix(line, "Name: "); ok {
			name = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "Version: "); ok {
			version = strings.TrimSpace(v)
		}
	}
	return name, version
}

// pyTopLevel: the top-level import names a distribution installs.
func pyTopLevel(info string) []string {
	seen := map[string]bool{}
	var out []string
	addName := func(n string) {
		n = strings.TrimSpace(n)
		if n != "" && !seen[n] && !strings.HasPrefix(n, "_") && !strings.Contains(n, ".") {
			seen[n] = true
			out = append(out, n)
		}
	}
	if data, err := readFile(filepath.Join(info, "top_level.txt")); err == nil {
		for _, l := range strings.Split(string(data), "\n") {
			addName(strings.TrimRight(l, "\r"))
		}
		sort.Strings(out)
		return out
	}
	data, err := readFile(filepath.Join(info, "RECORD"))
	if err != nil {
		return nil
	}
	for _, l := range strings.Split(string(data), "\n") {
		p, _, _ := strings.Cut(l, ",")
		if p == "" || strings.HasPrefix(p, "..") || strings.Contains(strings.SplitN(p, "/", 2)[0], ".dist-info") {
			continue
		}
		first, rest, nested := strings.Cut(p, "/")
		if nested && strings.HasSuffix(rest, ".py") {
			addName(first)
		} else if !nested && strings.HasSuffix(first, ".py") {
			addName(strings.TrimSuffix(first, ".py"))
		}
	}
	sort.Strings(out)
	return out
}

// pyImportAliases: import names that differ from the distribution's name,
// for widely used distributions, used when no virtual environment says
// what each distribution provides.
var pyImportAliases = map[string][]string{
	"yaml": {"pyyaml"}, "PIL": {"pillow"}, "cv2": {"opencv-python", "opencv-python-headless", "opencv-contrib-python"},
	"sklearn": {"scikit-learn"}, "skimage": {"scikit-image"}, "bs4": {"beautifulsoup4"}, "dateutil": {"python-dateutil"},
	"jwt": {"pyjwt"}, "dotenv": {"python-dotenv"}, "magic": {"python-magic"}, "attr": {"attrs"}, "OpenSSL": {"pyopenssl"},
	"Crypto": {"pycryptodome", "pycrypto"}, "Cryptodome": {"pycryptodomex"}, "serial": {"pyserial"}, "usb": {"pyusb"},
	"docx": {"python-docx"}, "pptx": {"python-pptx"}, "git": {"gitpython"}, "jose": {"python-jose"},
	"multipart": {"python-multipart"}, "zmq": {"pyzmq"}, "MySQLdb": {"mysqlclient"}, "psycopg2": {"psycopg2", "psycopg2-binary"},
	"google": {"protobuf"}, "fitz": {"pymupdf"}, "Levenshtein": {"python-levenshtein", "levenshtein"}, "slugify": {"python-slugify"},
	"socks": {"pysocks"}, "nacl": {"pynacl"}, "win32api": {"pywin32"}, "github": {"pygithub"}, "telegram": {"python-telegram-bot"},
	"ldap": {"python-ldap"}, "snappy": {"python-snappy"}, "dns": {"dnspython"}, "pkg_resources": {"setuptools"},
}

// PythonDistFor finds the distribution in the build unit at scope that
// provides the top-level import name module: by the import names an
// installed environment lists, else by name (PEP 503 normalized, with "_"
// for "-"), else by a known alias. A match not from the installed
// environment says so in its note.
func PythonDistFor(deps []Resolved, scope, module string) (Resolved, bool) {
	var unit []Resolved
	for _, d := range deps {
		if d.Ecosystem == "pypi" && d.Scope == scope {
			unit = append(unit, d)
		}
	}
	for _, d := range unit {
		for _, p := range d.Provides {
			if p == module {
				return d, true
			}
		}
	}
	byName := func(n string) (Resolved, bool) {
		n = normalizePyName(n)
		for _, d := range unit {
			if d.Name == n {
				return d, true
			}
		}
		return Resolved{}, false
	}
	note := func(d Resolved, how string) Resolved {
		d.Note = strings.TrimPrefix(d.Note+"; "+how, "; ")
		return d
	}
	if d, ok := byName(module); ok {
		if len(d.Provides) > 0 {
			return Resolved{}, false // installed, and it does not provide module
		}
		return note(d, "import name matched to the distribution by name"), true
	}
	for _, a := range pyImportAliases[module] {
		if d, ok := byName(a); ok && len(d.Provides) == 0 {
			return note(d, "import name matched to the distribution by a known alias"), true
		}
	}
	return Resolved{}, false
}

// resolvedNuGet reads, for the C# projects in dir, packages.lock.json
// (locked; every target framework, transitive included), else each
// project's last restore (obj/project.assets.json, the same), else each
// *.csproj's PackageReference items (declared), with versions from a
// Directory.Packages.props above when the project uses central versions.
func resolvedNuGet(root, dir, scope string) []Resolved {
	out := resolvedNuGetVersions(root, dir, scope)
	for i := range out {
		// The namespaces the restored assemblies declare public types in:
		// Microsoft.CodeAnalysis.Common provides Microsoft.CodeAnalysis.
		for ns := range NuGetTypes(out[i].Name, out[i].Version) {
			out[i].Provides = append(out[i].Provides, ns)
		}
		sort.Strings(out[i].Provides)
	}
	return out
}

var nugetNSCache sync.Map // name@version -> map[string]map[string]bool

// NuGetTypes is NuGetNamespaces, read once per process.
func NuGetTypes(name, version string) map[string]map[string]bool {
	k := NuGetPackagesDir() + "|" + strings.ToLower(name) + "@" + version
	if v, ok := nugetNSCache.Load(k); ok {
		return v.(map[string]map[string]bool)
	}
	m := NuGetNamespaces(name, version)
	if len(m) > 0 { // a package not restored yet may be restored later
		nugetNSCache.Store(k, m)
	}
	return m
}

func resolvedNuGetVersions(root, dir, scope string) []Resolved {
	projects, _ := filepath.Glob(filepath.Join(dir, "*.csproj"))
	if len(projects) == 0 {
		return nil
	}
	var out []Resolved
	seen := map[string]bool{}
	if data, err := readFile(filepath.Join(dir, "packages.lock.json")); err == nil {
		var lock struct {
			Dependencies map[string]map[string]struct {
				Type     string `json:"type"`
				Resolved string `json:"resolved"`
			} `json:"dependencies"`
		}
		if json.Unmarshal(data, &lock) == nil {
			frameworks := make([]string, 0, len(lock.Dependencies))
			for fw := range lock.Dependencies {
				frameworks = append(frameworks, fw)
			}
			sort.Strings(frameworks)
			for _, fw := range frameworks {
				for name, d := range lock.Dependencies[fw] {
					if d.Type == "Project" || seen[name+"@"+d.Resolved] {
						continue
					}
					seen[name+"@"+d.Resolved] = true
					out = append(out, Resolved{Scope: scope, Ecosystem: "nuget", Name: name, Version: d.Resolved, Evidence: EvidenceLocked,
						Source: joinScope(scope, "packages.lock.json"), Direct: d.Type == "Direct"})
				}
			}
			return out
		}
	}
	if pc := resolvedPackagesConfig(dir, scope); len(pc) > 0 {
		return pc
	}
	central := map[string]string{}
	centralSource := ""
	if propsDir, ok := lockAbove(root, dir, "Directory.Packages.props"); ok {
		if data, err := readFile(filepath.Join(propsDir, "Directory.Packages.props")); err == nil {
			for _, m := range msbuildItem.FindAllStringSubmatch(string(data), -1) {
				if m[1] == "PackageVersion" {
					central[strings.ToLower(m[2])] = msbuildVersion(m[3] + m[4])
				}
			}
			centralSource = strings.TrimPrefix(filepath.ToSlash(filepath.Join(relOr(root, propsDir), "Directory.Packages.props")), "./")
		}
	}
	for _, proj := range projects {
		if a, source, ok := nugetAssetsFor(root, proj); ok {
			out = append(out, resolvedNuGetAssets(a, scope, source, seen)...)
			continue
		}
		data, err := readFile(proj)
		if err != nil {
			continue
		}
		src := joinScope(scope, filepath.Base(proj))
		for _, m := range msbuildItem.FindAllStringSubmatch(string(data), -1) {
			if m[1] != "PackageReference" || seen[strings.ToLower(m[2])] {
				continue
			}
			seen[strings.ToLower(m[2])] = true
			r := Resolved{Scope: scope, Ecosystem: "nuget", Name: m[2], Version: msbuildVersion(m[3] + m[4]), Evidence: EvidenceDeclared, Source: src, Direct: true}
			if r.Version == "" {
				if v, ok := central[strings.ToLower(m[2])]; ok {
					r.Version, r.Source = v, centralSource
				}
			}
			if strings.ContainsAny(r.Version, "[]()*,") {
				r.Note = "a version range; the restored version is in obj/project.assets.json"
			}
			out = append(out, r)
		}
	}
	return out
}

// msbuildItem: <PackageReference Include="X" Version="1.2" /> or with a
// nested <Version>1.2</Version>; also PackageVersion (central versions).
var msbuildItem = regexp.MustCompile(`(?s)<(PackageReference|PackageVersion)\s+Include="([^"]+)"([^>]*?)(?:/>|>(.*?)</(?:PackageReference|PackageVersion)>)`)

func msbuildVersion(attrs string) string {
	if m := msbuildVersionAttr.FindStringSubmatch(attrs); m != nil {
		// "[1.2.3]" is NuGet's exact version.
		if v, ok := strings.CutPrefix(strings.TrimSpace(m[1]), "["); ok && strings.HasSuffix(v, "]") && !strings.Contains(v, ",") {
			return strings.TrimSpace(strings.TrimSuffix(v, "]"))
		}
		return m[1]
	}
	return ""
}

var msbuildVersionAttr = regexp.MustCompile(`(?:Version="|<Version>)([^"<]+)`)

// NuGetPackageFor: the package in the build unit at scope whose id is the
// longest dotted prefix of a C# namespace (Newtonsoft.Json provides
// Newtonsoft.Json.Linq). Package ids and namespaces agree by convention,
// not by rule: the note says so.
func NuGetPackageFor(deps []Resolved, scope, namespace string) (Resolved, bool) {
	// A restored package's assemblies say which namespaces it declares.
	for _, d := range deps {
		if d.Ecosystem != "nuget" || d.Scope != scope {
			continue
		}
		for _, p := range d.Provides {
			if p == namespace {
				return d, true
			}
		}
	}
	ns := strings.ToLower(namespace)
	var best Resolved
	for _, d := range deps {
		if d.Ecosystem != "nuget" || d.Scope != scope {
			continue
		}
		id := strings.ToLower(d.Name)
		if (ns == id || strings.HasPrefix(ns, id+".")) && len(d.Name) > len(best.Name) {
			best = d
		}
	}
	if best.Name == "" {
		return Resolved{}, false
	}
	best.Note = strings.TrimPrefix(best.Note+"; namespace matched to the package id by prefix", "; ")
	return best, true
}

// ComposerPackageFor: the package in the build unit at scope whose
// autoload namespace is the longest prefix of a PHP namespace.
func ComposerPackageFor(deps []Resolved, scope, namespace string) (Resolved, bool) {
	var best Resolved
	bestLen := -1
	for _, d := range deps {
		if d.Ecosystem != "composer" || d.Scope != scope {
			continue
		}
		for _, p := range d.Provides {
			if (namespace == p || strings.HasPrefix(namespace, p+`\`)) && len(p) > bestLen {
				best, bestLen = d, len(p)
			}
		}
	}
	return best, bestLen >= 0
}

// CargoCrateFor: the crate a Rust path's first segment names ("-" in a
// package name is "_" in code). With two locked versions, the direct one.
func CargoCrateFor(deps []Resolved, scope, crate string) (Resolved, bool) {
	var found []Resolved
	for _, d := range deps {
		if d.Ecosystem == "cargo" && d.Scope == scope && strings.ReplaceAll(d.Name, "-", "_") == crate {
			found = append(found, d)
		}
	}
	switch {
	case len(found) == 1:
		return found[0], true
	case len(found) > 1:
		for _, d := range found {
			if d.Direct {
				return d, true
			}
		}
		d := found[0]
		d.Evidence, d.Note = EvidenceUnknown, "several versions locked and none is a direct dependency"
		return d, true
	}
	return Resolved{}, false
}
