package manifest

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// A build file with no lockfile and nothing installed still names the
// packages the project asks for, each with the versions it accepts. Those
// are listed (EvidenceDeclared, Asks set) so the direct dependencies are
// known; which version a build would pick, and what each brings in, is not.

var (
	reExactVersion = regexp.MustCompile(`^v?\d+(\.\d+){1,3}([-+][0-9A-Za-z.+-]+)?$`)
	reSwiftPackage = regexp.MustCompile(`\.package\s*\(\s*(?:name\s*:\s*"[^"]*"\s*,\s*)?url\s*:\s*"([^"]+)"\s*,?\s*([^)]*)\)`)
	rePodfilePod   = regexp.MustCompile(`(?m)^\s*pod\s+["']([^"']+)["']\s*(?:,\s*["']([^"']+)["'])?`)
	reSwiftExact   = regexp.MustCompile(`exact\s*:\s*"([^"]+)"`)
)

// exactVersion is the one version a requirement accepts, or "".
func exactVersion(ecosystem, spec string) string {
	s := strings.TrimSpace(spec)
	switch ecosystem {
	case "cargo":
		// A bare "1.2.3" is a caret range; "=1.2.3" is exact.
		if !strings.HasPrefix(s, "=") {
			return ""
		}
		s = strings.TrimSpace(strings.TrimPrefix(s, "="))
	case "pypi":
		if !strings.HasPrefix(s, "==") || strings.ContainsAny(s, ",*") {
			return ""
		}
		s = strings.TrimSpace(strings.TrimPrefix(s, "=="))
	case "composer", "npm", "cocoapods", "maven":
		s = strings.TrimPrefix(s, "=")
	}
	if reExactVersion.MatchString(s) {
		return s
	}
	return ""
}

// resolvedDeclared lists what the build files in dir name, for each
// ecosystem nothing in dir resolves (have). Maven and Gradle requirements
// are always listed: the Java classpath is recorded elsewhere, and its
// reader drops the ones it resolves.
func resolvedDeclared(root, dir, scope string, have map[string]bool) (out []Resolved, own []Package) {
	var r Result
	scanDir(dir, &r)
	own = r.Packages
	seen := map[string]bool{}
	add := func(eco, name, spec, file string, dev bool) bool {
		if name == "" || seen[eco+"\x00"+name] {
			return false
		}
		seen[eco+"\x00"+name] = true
		asks := strings.TrimSpace(spec)
		if asks == "" {
			asks = "any version"
		}
		out = append(out, Resolved{Scope: scope, Ecosystem: eco, Name: name, Version: exactVersion(eco, spec), Evidence: EvidenceDeclared,
			Source: joinScope(scope, file), Direct: true, Dev: dev, Asks: asks})
		return true
	}
	want := map[string]bool{
		"npm":      !have["npm"] && !npmWorkspaceLocked(root, dir) && !npmInstalledCovers(root, dir),
		"composer": !have["composer"],
		"pypi":     !have["pypi"],
		"maven":    true,
	}
	if _, ok := lockAbove(root, dir, "Cargo.lock"); !ok {
		want["cargo"] = !have["cargo"]
	}
	var testOnly map[string]bool // group:artifact a pom or Gradle file needs for tests only
	for _, q := range r.Requires {
		if !want[q.Ecosystem] || q.LocalPath != "" {
			continue
		}
		name, spec := q.Name, q.Version
		dev := false
		switch q.Ecosystem {
		case "npm":
			if strings.Contains(q.Evidence, "peerDependencies") || strings.HasPrefix(spec, "workspace:") {
				continue
			}
			dev = strings.Contains(q.Evidence, "devDependencies")
		case "composer":
			if composerPlatform(name) {
				continue
			}
			dev = strings.Contains(q.Evidence, "require-dev")
		case "pypi":
			name = normalizePyName(name)
			if i := strings.Index(spec, ";"); i >= 0 {
				spec = spec[:i] // an environment marker
			}
			if j := strings.Index(spec, "]"); strings.HasPrefix(strings.TrimSpace(spec), "[") && j >= 0 {
				spec = spec[j+1:] // extras
			}
			dev = strings.Contains(q.Evidence, ".dev.") || strings.Contains(q.Evidence, "dev-dependencies")
		case "cargo":
			dev = strings.Contains(q.Evidence, "[dev-dependencies]") || strings.Contains(q.Evidence, "[build-dependencies]")
		case "maven":
			if strings.Contains(name, "$") {
				continue // a property names it: which package is the build's to say
			}
			if testOnly == nil {
				testOnly = mavenTestOnly(dir)
			}
			dev = testOnly[name]
			if strings.Contains(spec, "$") {
				spec = "" // a property: its value is the build's to say
			}
		}
		add(q.Ecosystem, name, spec, q.Manifest, dev)
	}
	// Where a lockfile answers for the ecosystem: what the build file names
	// that the lockfile does not hold. The lockfile is older than the build
	// file, and the package is listed as the build file asks for it.
	for _, m := range lockMisses(root, dir) {
		if want[m.Ecosystem] || m.Was != "" {
			continue
		}
		if add(m.Ecosystem, m.Name, m.Spec, m.File, m.Dev) {
			out[len(out)-1].Note = StaleNote + m.Lock
		}
	}
	if !have["swift"] {
		if data, err := os.ReadFile(filepath.Join(dir, "Package.swift")); err == nil {
			for _, m := range reSwiftPackage.FindAllStringSubmatch(string(data), -1) {
				spec := strings.Join(strings.Fields(m[2]), " ")
				name := swiftIdentity(m[1])
				add("swift", name, spec, "Package.swift", false)
				if e := reSwiftExact.FindStringSubmatch(m[2]); e != nil && len(out) > 0 && out[len(out)-1].Name == name {
					out[len(out)-1].Version = e[1]
				}
			}
		}
	}
	if !have["cocoapods"] {
		if data, err := os.ReadFile(filepath.Join(dir, "Podfile")); err == nil {
			for _, m := range rePodfilePod.FindAllStringSubmatch(string(data), -1) {
				add("cocoapods", m[1], m[2], "Podfile", false)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Ecosystem != out[j].Ecosystem {
			return out[i].Ecosystem < out[j].Ecosystem
		}
		return out[i].Name < out[j].Name
	})
	return out, own
}

// dropNamedOwn drops what a build file only names when the repository
// answers for it another way: the package is one the repository itself
// builds (a module naming its sibling, an example naming the project), or,
// for Python, a lockfile in a directory above pins a package of that name.
func dropNamedOwn(all []Resolved, own []Package) []Resolved {
	key := func(eco, name string) string {
		if eco == "pypi" {
			name = normalizePyName(name)
		}
		return eco + "\x00" + name
	}
	mine := map[string]bool{}
	for _, p := range own {
		mine[key(p.Ecosystem, p.Name)] = true
	}
	locked := map[string][]string{} // pypi name -> the scopes a lockfile pins it in
	for _, r := range all {
		switch {
		case r.Local:
			mine[key(r.Ecosystem, r.Name)] = true
		case r.Ecosystem == "pypi" && r.Evidence == EvidenceLocked:
			locked[normalizePyName(r.Name)] = append(locked[normalizePyName(r.Name)], r.Scope)
		}
	}
	above := func(r Resolved) bool {
		for _, s := range locked[normalizePyName(r.Name)] {
			if s != r.Scope && (s == "" || strings.HasPrefix(r.Scope, s+"/")) {
				return true
			}
		}
		return false
	}
	out := all[:0]
	for _, r := range all {
		if r.Asks != "" && !r.Local && (mine[key(r.Ecosystem, r.Name)] || (r.Ecosystem == "pypi" && above(r))) {
			continue
		}
		out = append(out, r)
	}
	return out
}

var reGradleConfigDep = regexp.MustCompile(`(?m)(?:^|[;{])\s*(api|implementation|compileOnly|runtimeOnly|testImplementation|compile|testCompile)\s*\(?\s*["']([\w.-]+):([\w.-]+)`)

// mavenTestOnly is the packages the pom.xml or Gradle build file of dir
// needs for tests only: scope test in a pom, a test configuration in
// Gradle, and no other use in the same file.
func mavenTestOnly(dir string) map[string]bool {
	test, other := map[string]bool{}, map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(dir, "pom.xml")); err == nil {
		var pom struct {
			Deps []struct {
				GroupID    string `xml:"groupId"`
				ArtifactID string `xml:"artifactId"`
				Scope      string `xml:"scope"`
			} `xml:"dependencies>dependency"`
		}
		if xml.Unmarshal(data, &pom) == nil {
			for _, d := range pom.Deps {
				if strings.TrimSpace(d.Scope) == "test" {
					test[d.GroupID+":"+d.ArtifactID] = true
				} else {
					other[d.GroupID+":"+d.ArtifactID] = true
				}
			}
		}
	}
	for _, f := range []string{"build.gradle", "build.gradle.kts"} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue
		}
		for _, m := range reGradleConfigDep.FindAllStringSubmatch(string(data), -1) {
			if strings.HasPrefix(m[1], "test") {
				test[m[2]+":"+m[3]] = true
			} else {
				other[m[2]+":"+m[3]] = true
			}
		}
	}
	for n := range other {
		delete(test, n)
	}
	return test
}
