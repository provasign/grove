package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Lockfiles of Swift and Objective-C (Package.resolved, Cartfile.resolved,
// Podfile.lock) and C/C++ (conan.lock, conanfile.txt, vcpkg.json, and the
// projects a CMake file fetches, cmakefetch.go). They
// are read for the repository's own view (a bill of materials); the index
// records no references for these ecosystems.

// moreManifestNames are the build files of these ecosystems: a directory
// holding one is a build unit of the repository's view.
var moreManifestNames = []string{"Package.swift", "Package.resolved", "Podfile", "Podfile.lock", "Cartfile", "Cartfile.resolved",
	"conan.lock", "conanfile.txt", "conanfile.py", "vcpkg.json"}

func hasMoreManifest(dir string) bool {
	for _, name := range moreManifestNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return len(xcodeResolved(dir)) > 0 || len(cmakeFetchFiles(dir)) > 0
}

func resolvedMore(dir, scope string) []Resolved {
	var out []Resolved
	out = append(out, resolvedSwift(dir, scope)...)
	out = append(out, resolvedPods(dir, scope)...)
	out = append(out, resolvedConan(dir, scope)...)
	out = append(out, resolvedVcpkg(dir, scope)...)
	out = append(out, resolvedCMakeFetch(dir, scope)...)
	out = append(out, resolvedGradleLock(dir, scope)...)
	return out
}

// ---- Swift (Package.resolved) ----

// xcodeResolved lists the Package.resolved files Xcode keeps inside the
// projects and workspaces of dir.
func xcodeResolved(dir string) []string {
	var out []string
	for _, pattern := range []string{"*.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved",
		"*.xcworkspace/xcshareddata/swiftpm/Package.resolved"} {
		m, _ := filepath.Glob(filepath.Join(dir, pattern))
		out = append(out, m...)
	}
	sort.Strings(out)
	return out
}

var (
	reSwiftPackageURL = regexp.MustCompile(`\.package\s*\(\s*(?:name\s*:\s*"[^"]*"\s*,\s*)?url\s*:\s*"([^"]+)"`)
	reXcodePackageURL = regexp.MustCompile(`repositoryURL\s*=\s*"?([^";\s]+)"?\s*;`)
)

// swiftIdentity is a package's location as its identity: host and path,
// lower-cased, without a scheme, a user, or ".git".
func swiftIdentity(location string) string {
	s := strings.TrimSpace(location)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	} else if at, colon := strings.Index(s, "@"), strings.Index(s, ":"); at >= 0 && colon > at {
		s = s[at+1:colon] + "/" + s[colon+1:] // git@github.com:owner/repo.git
	}
	if at := strings.Index(s, "@"); at >= 0 && at < strings.Index(s+"/", "/") {
		s = s[at+1:]
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git"))
}

func resolvedSwift(dir, scope string) []Resolved {
	files := xcodeResolved(dir)
	if _, err := os.Stat(filepath.Join(dir, "Package.resolved")); err == nil {
		files = append([]string{filepath.Join(dir, "Package.resolved")}, files...)
	}
	if len(files) == 0 {
		return resolvedSwiftState(dir, scope)
	}
	direct := map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(dir, "Package.swift")); err == nil {
		for _, m := range reSwiftPackageURL.FindAllStringSubmatch(string(data), -1) {
			direct[swiftIdentity(m[1])] = true
		}
	}
	projects, _ := filepath.Glob(filepath.Join(dir, "*.xcodeproj", "project.pbxproj"))
	for _, p := range projects {
		if data, err := os.ReadFile(p); err == nil {
			for _, m := range reXcodePackageURL.FindAllStringSubmatch(string(data), -1) {
				direct[swiftIdentity(m[1])] = true
			}
		}
	}
	type state struct {
		Branch   string `json:"branch"`
		Revision string `json:"revision"`
		Version  string `json:"version"`
	}
	type pin struct {
		Identity      string `json:"identity"`
		Kind          string `json:"kind"`
		Location      string `json:"location"`
		Package       string `json:"package"`
		RepositoryURL string `json:"repositoryURL"`
		State         state  `json:"state"`
	}
	var out []Resolved
	seen := map[string]bool{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var doc struct {
			Pins   []pin `json:"pins"`
			Object struct {
				Pins []pin `json:"pins"`
			} `json:"object"`
		}
		if json.Unmarshal(data, &doc) != nil {
			continue
		}
		source := joinScope(scope, filepath.ToSlash(relOr(dir, f)))
		for _, p := range append(doc.Pins, doc.Object.Pins...) {
			location := p.Location
			if location == "" {
				location = p.RepositoryURL
			}
			name := swiftIdentity(location)
			if name == "" {
				name = strings.ToLower(p.Identity + p.Package)
			}
			if name == "" {
				continue
			}
			r := Resolved{Scope: scope, Ecosystem: "swift", Name: name, Version: p.State.Version, Evidence: EvidenceLocked,
				Source: source, Direct: direct[name]}
			switch {
			case p.Kind == "localSourceControl" || p.Kind == "fileSystem":
				r.Local = true
			case r.Version == "" && p.State.Revision != "":
				// Pinned to a commit, not a release.
				r.Version = p.State.Revision
				r.Note = "a revision, not a version"
				if p.State.Branch != "" {
					r.Note += " (branch " + p.State.Branch + ")"
				}
			}
			if key := name + "@" + r.Version; !seen[key] {
				seen[key] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// ---- Carthage (Cartfile.resolved) and CocoaPods (Podfile.lock) ----

var reCartfile = regexp.MustCompile(`^(github|git|binary)\s+"([^"]+)"\s+"([^"]+)"`)

// resolvedCarthage reads Cartfile.resolved: a repository and the tag or
// commit Carthage checked out. A package is named as SwiftPM names the
// same repository.
func resolvedCarthage(dir, scope string) []Resolved {
	data, err := os.ReadFile(filepath.Join(dir, "Cartfile.resolved"))
	if err != nil {
		return nil
	}
	direct := map[string]bool{}
	for _, file := range []string{"Cartfile", "Cartfile.private"} {
		if d, err := os.ReadFile(filepath.Join(dir, file)); err == nil {
			for _, l := range strings.Split(string(d), "\n") {
				if m := regexp.MustCompile(`^(github|git|binary)\s+"([^"]+)"`).FindStringSubmatch(strings.TrimSpace(l)); m != nil {
					direct[cartIdentity(m[1], m[2])] = true
				}
			}
		}
	}
	var out []Resolved
	for _, l := range strings.Split(string(data), "\n") {
		m := reCartfile.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		name := cartIdentity(m[1], m[2])
		r := Resolved{Scope: scope, Ecosystem: "swift", Name: name, Version: strings.TrimPrefix(m[3], "v"), Evidence: EvidenceLocked,
			Source: joinScope(scope, "Cartfile.resolved"), Direct: direct[name], Note: "from Carthage"}
		if m[1] == "binary" {
			r.Note = "a prebuilt framework, from Carthage"
		}
		out = append(out, r)
	}
	return out
}

func cartIdentity(kind, origin string) string {
	if kind == "github" && !strings.Contains(origin, "://") {
		return "github.com/" + strings.ToLower(origin)
	}
	return swiftIdentity(origin)
}

// podLock is a Podfile.lock: its pods (a subspec belongs to its pod),
// what each requires, what the Podfile names, and the pods built from a
// directory.
type podLock struct {
	version  map[string]string
	order    []string
	requires map[string][]string
	direct   map[string]bool
	local    map[string]bool
}

var rePod = regexp.MustCompile(`^(\s*)- "?([^\s"(]+)(?:\s+\(([^)]*)\))?"?:?\s*$`)

func readPodLock(path string) (*podLock, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	lock := &podLock{version: map[string]string{}, requires: map[string][]string{}, direct: map[string]bool{}, local: map[string]bool{}}
	root := func(name string) string {
		n, _, _ := strings.Cut(name, "/")
		return n
	}
	section, cur, external := "", "", ""
	for _, raw := range strings.Split(string(data), "\n") {
		l := strings.TrimRight(raw, "\r")
		if l == "" {
			continue
		}
		if !strings.HasPrefix(l, " ") {
			section, cur = strings.TrimSuffix(strings.TrimSpace(l), ":"), ""
			continue
		}
		switch section {
		case "PODS":
			m := rePod.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			name := root(m[2])
			if len(m[1]) <= 2 {
				cur = name
				if _, seen := lock.version[name]; !seen {
					lock.version[name] = m[3]
					lock.order = append(lock.order, name)
				}
			} else if cur != "" && name != cur && !containsString(lock.requires[cur], name) {
				lock.requires[cur] = append(lock.requires[cur], name)
			}
		case "DEPENDENCIES":
			if m := rePod.FindStringSubmatch(l); m != nil {
				lock.direct[root(m[2])] = true
			}
		case "EXTERNAL SOURCES":
			t := strings.TrimSpace(l)
			if len(l)-len(strings.TrimLeft(l, " ")) == 2 {
				external = root(strings.Trim(strings.TrimSuffix(t, ":"), `"`))
			} else if strings.HasPrefix(t, ":path:") && external != "" {
				lock.local[external] = true
			}
		}
	}
	return lock, len(lock.order) > 0
}

func resolvedPods(dir, scope string) []Resolved {
	out := resolvedCarthage(dir, scope)
	lock, file, evidence, ok := podLockOf(dir)
	if !ok {
		return out
	}
	note := ""
	if evidence == EvidenceObserved {
		note = InstalledNote
	}
	for _, name := range lock.order {
		out = append(out, Resolved{Scope: scope, Ecosystem: "cocoapods", Name: name, Version: lock.version[name], Evidence: evidence,
			Source: joinScope(scope, file), Direct: lock.direct[name], Local: lock.local[name], Note: note})
	}
	return out
}

// podLockOf is the project's Podfile.lock, or with none the copy
// CocoaPods keeps of what it installed (Pods/Manifest.lock).
func podLockOf(dir string) (lock *podLock, file, evidence string, ok bool) {
	if lock, ok = readPodLock(filepath.Join(dir, "Podfile.lock")); ok {
		return lock, "Podfile.lock", EvidenceLocked, true
	}
	if lock, ok = readPodLock(filepath.Join(dir, "Pods", "Manifest.lock")); ok {
		return lock, "Pods/Manifest.lock", EvidenceObserved, true
	}
	return lock, "", "", false
}

// podGraph reads Podfile.lock's edges.
func (g *graphScan) podGraph(dir, scope string) {
	lock, file, _, ok := podLockOf(dir)
	if !ok {
		return
	}
	source := joinScope(scope, file)
	node := func(name string) GraphNode {
		return GraphNode{Ecosystem: "cocoapods", Name: name, Version: lock.version[name]}
	}
	for _, name := range lock.order {
		if lock.direct[name] {
			g.add(GraphEdge{Scope: scope, From: unitNode("cocoapods", scope), To: node(name), Source: source})
		}
		for _, r := range lock.requires[name] {
			if _, known := lock.version[r]; known {
				g.add(GraphEdge{Scope: scope, From: node(name), To: node(r), Source: source})
			}
		}
	}
}

// ---- Conan (conan.lock, conanfile.txt) ----

// conanRef reads "name/version[@user/channel][#revision][%time]".
func conanRef(ref string) (name, version, userChannel string, ok bool) {
	ref = strings.TrimSpace(ref)
	for _, cut := range []string{"%", "#"} {
		if i := strings.Index(ref, cut); i >= 0 {
			ref = ref[:i]
		}
	}
	ref, userChannel, _ = strings.Cut(ref, "@")
	name, version, ok = strings.Cut(ref, "/")
	return name, version, userChannel, ok && name != "" && version != ""
}

// conanRevision is the recipe revision of "name/version#rrev%time".
func conanRevision(ref string) string {
	_, rev, ok := strings.Cut(strings.TrimSpace(ref), "#")
	if !ok {
		return ""
	}
	rev, _, _ = strings.Cut(rev, "%")
	return rev
}

var reConanRequire = regexp.MustCompile(`(?:requires\s*\(|requires\s*=|tool_requires\s*\(|build_requires\s*\(|test_requires\s*\()\s*\(?\s*["']([^"']+)["']`)

// conanDeclared reads what a conanfile requires: name -> the reference as
// written, and which of them are build or test requirements.
func conanDeclared(dir string) (refs map[string]string, build map[string]bool) {
	refs, build = map[string]string{}, map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(dir, "conanfile.txt")); err == nil {
		section := ""
		for _, raw := range strings.Split(string(data), "\n") {
			l := strings.TrimSpace(raw)
			if i := strings.Index(l, "#"); i == 0 {
				continue
			}
			if strings.HasPrefix(l, "[") {
				section = l
				continue
			}
			if section != "[requires]" && section != "[tool_requires]" && section != "[build_requires]" && section != "[test_requires]" {
				continue
			}
			if name, _, ok := strings.Cut(l, "/"); ok && name != "" {
				refs[name] = l
				build[name] = section != "[requires]"
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "conanfile.py")); err == nil {
		for _, m := range reConanRequire.FindAllStringSubmatch(string(data), -1) {
			if name, _, ok := strings.Cut(m[1], "/"); ok && name != "" {
				if _, dup := refs[name]; !dup {
					refs[name] = m[1]
					build[name] = strings.Contains(m[0], "tool_requires") || strings.Contains(m[0], "build_requires") || strings.Contains(m[0], "test_requires")
				}
			}
		}
	}
	return refs, build
}

func resolvedConan(dir, scope string) []Resolved {
	declared, buildOnly := conanDeclared(dir)
	data, err := os.ReadFile(filepath.Join(dir, "conan.lock"))
	if err != nil {
		// No lockfile: the conanfile's own references. One that names a
		// version is that version; a range is not a version.
		var out []Resolved
		names := make([]string, 0, len(declared))
		for n := range declared {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			file := "conanfile.txt"
			if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
				file = "conanfile.py"
			}
			r := Resolved{Scope: scope, Ecosystem: "conan", Name: n, Evidence: EvidenceDeclared, Source: joinScope(scope, file),
				Direct: true, Dev: buildOnly[n]}
			if _, version, uc, ok := conanRef(declared[n]); ok && !strings.ContainsAny(version, "[<>~^*") {
				r.Version = version
				if uc != "" {
					r.Note = "conan user/channel " + uc
				}
			} else {
				r.Note = "a version range: " + declared[n]
			}
			out = append(out, r)
		}
		return out
	}
	source := joinScope(scope, "conan.lock")
	var lock struct {
		Requires       []string `json:"requires"`
		BuildRequires  []string `json:"build_requires"`
		PythonRequires []string `json:"python_requires"`
		GraphLock      struct {
			Nodes map[string]struct {
				Ref  string `json:"ref"`
				Path string `json:"path"`
			} `json:"nodes"`
		} `json:"graph_lock"`
	}
	if json.Unmarshal(data, &lock) != nil {
		return nil
	}
	var out []Resolved
	seen := map[string]bool{}
	add := func(ref string, dev bool) {
		name, version, uc, ok := conanRef(ref)
		if !ok || seen[name+"@"+version] {
			return
		}
		seen[name+"@"+version] = true
		_, direct := declared[name]
		r := Resolved{Scope: scope, Ecosystem: "conan", Name: name, Version: version, Evidence: EvidenceLocked,
			Source: source, Direct: direct, Dev: dev}
		if rrev := conanRevision(ref); rrev != "" {
			r.Qualifiers = map[string]string{"rrev": rrev}
		}
		if uc != "" {
			r.Note = "conan user/channel " + uc
		}
		out = append(out, r)
	}
	for _, r := range lock.Requires {
		add(r, false)
	}
	for _, r := range append(lock.BuildRequires, lock.PythonRequires...) {
		add(r, true)
	}
	// Conan 1's lockfile: a graph of nodes; the node without a version is
	// the project itself.
	ids := make([]string, 0, len(lock.GraphLock.Nodes))
	for id := range lock.GraphLock.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if n := lock.GraphLock.Nodes[id]; n.Path == "" { // a node with a path is the project's own conanfile
			add(n.Ref, false)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// conanGraph reads the edges of a Conan 1 lockfile, whose nodes name the
// nodes they require. Conan 2's lockfile is a flat list.
func (g *graphScan) conanGraph(dir, scope string) {
	data, err := os.ReadFile(filepath.Join(dir, "conan.lock"))
	if err != nil {
		return
	}
	var lock struct {
		GraphLock struct {
			Nodes map[string]struct {
				Ref           string   `json:"ref"`
				Path          string   `json:"path"`
				Requires      []string `json:"requires"`
				BuildRequires []string `json:"build_requires"`
			} `json:"nodes"`
		} `json:"graph_lock"`
	}
	if json.Unmarshal(data, &lock) != nil || len(lock.GraphLock.Nodes) == 0 {
		return
	}
	source := joinScope(scope, "conan.lock")
	nodeOf := func(id string) (GraphNode, bool) {
		n, ok := lock.GraphLock.Nodes[id]
		if !ok {
			return GraphNode{}, false
		}
		if n.Path != "" {
			return unitNode("conan", scope), true
		}
		name, version, _, ok := conanRef(n.Ref)
		return GraphNode{Ecosystem: "conan", Name: name, Version: version}, ok
	}
	ids := make([]string, 0, len(lock.GraphLock.Nodes))
	for id := range lock.GraphLock.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		from, ok := nodeOf(id)
		if !ok {
			continue
		}
		n := lock.GraphLock.Nodes[id]
		for kind, list := range map[string][]string{"": n.Requires, "dev": n.BuildRequires} {
			for _, rid := range list {
				if to, ok := nodeOf(rid); ok {
					g.add(GraphEdge{Scope: scope, From: from, To: to, Kind: kind, Source: source})
				}
			}
		}
	}
}

// ---- vcpkg (vcpkg.json) ----

func resolvedVcpkg(dir, scope string) []Resolved {
	data, err := os.ReadFile(filepath.Join(dir, "vcpkg.json"))
	if err != nil {
		return nil
	}
	var manifest struct {
		Name         string            `json:"name"`
		Dependencies []json.RawMessage `json:"dependencies"`
		Features     json.RawMessage   `json:"features"`
		Overrides    []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"overrides"`
		Baseline string `json:"builtin-baseline"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return nil
	}
	// What vcpkg installed for this project names every package.
	if inst := resolvedVcpkgInstalled(dir, scope); len(inst) > 0 {
		return inst
	}
	pinned := map[string]string{}
	for _, o := range manifest.Overrides {
		pinned[o.Name] = o.Version
	}
	source := joinScope(scope, "vcpkg.json")
	atBaseline := vcpkgBaselineVersions(dir, scope, manifest.Baseline)
	var out []Resolved
	seen := map[string]bool{}
	// add lists one entry of a "dependencies" array; feature is the
	// feature that needs it ("" for the project's own dependencies).
	add := func(raw json.RawMessage, feature string) {
		var name string
		var obj struct {
			Name    string `json:"name"`
			Minimum string `json:"version>="`
			Host    bool   `json:"host"`
		}
		if json.Unmarshal(raw, &name) != nil {
			if json.Unmarshal(raw, &obj) != nil {
				return
			}
			name = obj.Name
		}
		// The project naming itself turns its own features on.
		if name == "" || name == manifest.Name || seen[name] {
			return
		}
		seen[name] = true
		r := Resolved{Scope: scope, Ecosystem: "vcpkg", Name: name, Source: source, Direct: true, Dev: obj.Host}
		switch {
		case pinned[name] != "":
			// An override is the exact version vcpkg builds.
			r.Version, r.Evidence = pinned[name], EvidenceLocked
		case manifest.Baseline != "" && atBaseline[name] != "" && obj.Minimum == "":
			// The registry at the baseline commit, read from a vcpkg
			// checkout at that commit: the version vcpkg builds.
			r.Version, r.Evidence = atBaseline[name], EvidenceLocked
			r.Qualifiers = map[string]string{"repository_revision": manifest.Baseline}
			r.Note = "the version vcpkg's registry has at baseline " + manifest.Baseline
		case manifest.Baseline != "":
			r.Evidence = EvidenceDeclared
			// The registry commit fixes the version; the purl names it.
			r.Qualifiers = map[string]string{"repository_revision": manifest.Baseline}
			r.Note = "the version is the one vcpkg's registry had at baseline " + manifest.Baseline
			if obj.Minimum != "" {
				r.Note += ", at least " + obj.Minimum
			}
		default:
			r.Evidence = EvidenceDeclared
			r.Note = "no version stated: the vcpkg checkout decides it"
		}
		if feature != "" {
			r.Note = "needed by the feature " + feature + " (built when the feature is on); " + r.Note
		}
		out = append(out, r)
	}
	for _, raw := range manifest.Dependencies {
		add(raw, "")
	}
	// A feature's dependencies are built when the feature is on (a
	// default feature, or one the build asks for): the manifest declares
	// them all the same.
	for _, f := range vcpkgFeatures(manifest.Features) {
		for _, raw := range f.deps {
			add(raw, f.name)
		}
	}
	return out
}

type vcpkgFeature struct {
	name string
	deps []json.RawMessage
}

// vcpkgFeatures reads "features" in either form vcpkg takes: an object
// keyed by feature name, or an array of objects with a "name".
func vcpkgFeatures(raw json.RawMessage) []vcpkgFeature {
	type body struct {
		Name         string            `json:"name"`
		Dependencies []json.RawMessage `json:"dependencies"`
	}
	var out []vcpkgFeature
	var byName map[string]body
	if json.Unmarshal(raw, &byName) == nil {
		for n, b := range byName {
			out = append(out, vcpkgFeature{n, b.Dependencies})
		}
	} else {
		var list []body
		if json.Unmarshal(raw, &list) != nil {
			return nil
		}
		for _, b := range list {
			out = append(out, vcpkgFeature{b.Name, b.Dependencies})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// vcpkgBaselineVersions is each port's version in the vcpkg registry at
// commit baseline, from a vcpkg checkout at exactly that commit
// ($VCPKG_ROOT, or a vcpkg directory beside the manifest or at the
// repository root); nil when there is none.
func vcpkgBaselineVersions(dir, scope, baseline string) map[string]string {
	if baseline == "" {
		return nil
	}
	root := dir
	for range strings.Split(filepath.ToSlash(scope), "/") {
		if scope != "" {
			root = filepath.Dir(root)
		}
	}
	for _, vr := range []string{os.Getenv("VCPKG_ROOT"), filepath.Join(dir, "vcpkg"), filepath.Join(root, "vcpkg")} {
		if vr == "" || gitHead(vr) != baseline {
			continue
		}
		data, err := os.ReadFile(filepath.Join(vr, "versions", "baseline.json"))
		if err != nil {
			continue
		}
		var b struct {
			Default map[string]struct {
				Baseline    string `json:"baseline"`
				PortVersion int    `json:"port-version"`
			} `json:"default"`
		}
		if json.Unmarshal(data, &b) != nil {
			continue
		}
		out := map[string]string{}
		for name, v := range b.Default {
			out[name] = v.Baseline
			if v.PortVersion > 0 {
				out[name] += "#" + strconv.Itoa(v.PortVersion)
			}
		}
		return out
	}
	return nil
}

// gitHead is the commit a checkout's HEAD names, read from its files (a
// submodule's .git file points at its git directory); "" when unknown.
func gitHead(dir string) string {
	gitDir := filepath.Join(dir, ".git")
	if data, err := os.ReadFile(gitDir); err == nil {
		if p, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: "); ok {
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			gitDir = p
		}
	}
	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(data))
	ref, ok := strings.CutPrefix(head, "ref: ")
	if !ok {
		return head
	}
	if data, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(ref))); err == nil {
		return strings.TrimSpace(string(data))
	}
	if data, err := os.ReadFile(filepath.Join(gitDir, "packed-refs")); err == nil {
		for _, l := range strings.Split(string(data), "\n") {
			if sha, name, ok := strings.Cut(strings.TrimSpace(l), " "); ok && name == ref {
				return sha
			}
		}
	}
	return ""
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
