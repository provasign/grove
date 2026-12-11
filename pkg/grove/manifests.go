package grove

import (
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/provasign/grove/internal/manifest"
	"github.com/provasign/grove/internal/native"
)

type (
	// ManifestPackage is a package a repository declares in its manifests.
	ManifestPackage = manifest.Package
	// ManifestRequire is a dependency a repository declares.
	ManifestRequire = manifest.Require
	// Manifests is what ScanManifests found.
	Manifests = manifest.Result
)

var (
	manifestMu    sync.Mutex
	manifestCache = map[string]manifestEntry{}
)

type manifestEntry struct {
	at     time.Time
	result Manifests
}

// manifestTTL: one answer consults the same repository's manifests several
// times (which version it pins, what it declares, whether to skip it), and
// reading them walks a few directory levels. Long enough to cover one call
// and a burst of calls; short enough that an edited manifest is seen.
const manifestTTL = 10 * time.Second

// ScanManifests reads the build manifests of a repository, at its root and
// in the package directories below it: what the repository declares and
// what it requires. It needs no index and runs no package manager.
func ScanManifests(root string) Manifests {
	root = filepath.Clean(root)
	manifestMu.Lock()
	if e, ok := manifestCache[root]; ok && time.Since(e.at) < manifestTTL {
		manifestMu.Unlock()
		return e.result
	}
	manifestMu.Unlock()
	result := manifest.Scan(root)
	manifestMu.Lock()
	manifestCache[root] = manifestEntry{at: time.Now(), result: result}
	manifestMu.Unlock()
	return result
}

// ResolvedDependency is one dependency at the version a build unit uses,
// and how that version is known (manifest.Evidence*).
type ResolvedDependency = manifest.Resolved

// Evidence values of ResolvedDependency.Evidence.
const (
	EvidenceDeclared = manifest.EvidenceDeclared
	EvidenceLocked   = manifest.EvidenceLocked
	EvidenceObserved = manifest.EvidenceObserved
	EvidenceUnknown  = manifest.EvidenceUnknown
)

var (
	resolvedMu    sync.Mutex
	resolvedCache = map[string]resolvedEntry{}
)

type resolvedEntry struct {
	at     time.Time
	result []ResolvedDependency
}

// ResolvedDependencies reads the versions the repository's build units use:
// Go modules from go.mod and go.work, npm packages from package-lock.json.
// Java versions come from the classpath the Java pass used (JavaClasspath),
// not from here. It runs no package manager.
func ResolvedDependencies(root string) []ResolvedDependency {
	root = filepath.Clean(root)
	resolvedMu.Lock()
	if e, ok := resolvedCache[root]; ok && time.Since(e.at) < manifestTTL {
		resolvedMu.Unlock()
		return e.result
	}
	resolvedMu.Unlock()
	result := manifest.ResolvedAsIndexed(root)
	resolvedMu.Lock()
	resolvedCache[root] = resolvedEntry{at: time.Now(), result: result}
	resolvedMu.Unlock()
	return result
}

// RepositoryDependencies reads the versions the repository's build files
// state now, as ResolvedDependencies does but reading nothing outside root
// (a go.work above the repository is a developer's workspace, not part of
// it) and not the versions the index was built with: what a bill of
// materials for the repository lists. It runs no package manager.
// SkippedDir is a directory a bill of materials leaves out that holds build
// files (test fixtures, a dot-directory).
type SkippedDir = manifest.SkippedDir

// SkippedBuildDirs lists the directories RepositoryDependencies does not
// read that hold build files.
func SkippedBuildDirs(root string) []SkippedDir {
	return manifest.SkippedManifestDirs(filepath.Clean(root))
}

func RepositoryDependencies(root string) []ResolvedDependency {
	return manifest.ScanResolvedRepository(filepath.Clean(root))
}

// ReadFixtureBuilds makes RepositoryDependencies, BuildDirs and the
// repository's dependency graph read the build files below root's
// test-fixture directories (fixtures, __fixtures__) when on; they are
// left out, and listed by SkippedBuildDirs, when off, the default.
func ReadFixtureBuilds(root string, on bool) { manifest.ReadFixtures(root, on) }

// BuildDirs lists the directories below root that hold a build file, as
// RepositoryDependencies reads them (absolute paths; root is not listed).
func BuildDirs(root string) []string {
	return manifest.RepositoryManifestDirs(filepath.Clean(root))
}

// GoModuleUsed is one module of a Go build list; GoModules is the record
// of the list the go command gave for a module whose go.mod does not hold
// it (written for Go below 1.17, or not tidy).
type (
	GoModuleUsed = manifest.GoModuleUsed
	GoModules    = manifest.GoModules
)

// RecordGoModules records, under root's index directory, the build list
// of the root module; RepositoryDependencies reads it.
func RecordGoModules(root string, rec GoModules) { manifest.WriteGoModules(filepath.Clean(root), rec) }

// InstalledNote is the note of a package read from an installed tree.
const InstalledNote = manifest.InstalledNote

// UnlockedManifest is a build file whose dependencies no lockfile pins.
type UnlockedManifest = manifest.Unlocked

// UnlockedManifests lists the build files RepositoryDependencies cannot
// list every package for: what the package manager would install for them
// is not recorded in the repository.
func UnlockedManifests(root string) []UnlockedManifest {
	return manifest.UnlockedManifests(filepath.Clean(root))
}

// DependencyOf names the dependency, and its version, that the reference at
// file (repo-relative) to key builds against. deps is
// ResolvedDependencies(root). ok is false when nothing in the repository's
// lockfiles or recorded classpath provides the key's package.
//   - go: the file's Go module (the deepest scope above it), then the
//     longest required module path that prefixes the key's package;
//   - npm: the copy Node's resolution loads from the file's directory;
//   - jvm: the classpath entry or linked source javac took the key's
//     top-level type from.
func DependencyOf(root string, deps []ResolvedDependency, file, key string) (ResolvedDependency, bool) {
	eco, rest, ok := strings.Cut(key, ":")
	if !ok {
		return ResolvedDependency{}, false
	}
	pkg, _, _ := strings.Cut(rest, "#")
	switch eco {
	case "go":
		scope, found := deepestScope(deps, "go", file)
		if !found {
			return ResolvedDependency{}, false
		}
		var best ResolvedDependency
		for _, d := range deps {
			if d.Ecosystem != "go" || d.Scope != scope {
				continue
			}
			if (pkg == d.Name || strings.HasPrefix(pkg, d.Name+"/")) && len(d.Name) > len(best.Name) {
				best = d
			}
		}
		return best, best.Name != ""
	case "npm":
		scope, found := deepestScope(deps, "npm", file)
		if !found {
			return ResolvedDependency{}, false
		}
		return manifest.NPMCopyFor(deps, scope, file, pkg)
	case "rs", "php", "cs":
		eco := map[string]string{"rs": "cargo", "php": "composer", "cs": "nuget"}[eco]
		scope, found := deepestScope(deps, eco, file)
		if !found {
			return ResolvedDependency{}, false
		}
		switch eco {
		case "cargo":
			return manifest.CargoCrateFor(deps, scope, pkg)
		case "composer":
			return manifest.ComposerPackageFor(deps, scope, pkg)
		}
		return manifest.NuGetPackageFor(deps, scope, pkg)
	case "py":
		scope, found := deepestScope(deps, "pypi", file)
		if !found {
			return ResolvedDependency{}, false
		}
		top, _, _ := strings.Cut(pkg, ".")
		return manifest.PythonDistFor(deps, scope, top)
	case "jvm":
		o, ok := JavaOriginOf(root, file, key)
		if !ok {
			return ResolvedDependency{}, false
		}
		source := filepath.ToSlash(filepath.Join(".grove", native.JavaClasspathUsedFile))
		if o.Unresolved != "" {
			return ResolvedDependency{Scope: o.Context, Ecosystem: "maven", Name: pkg, Evidence: EvidenceUnknown, Source: source,
				Note: "the classpath of " + o.Context + " did not resolve: " + o.Unresolved}, true
		}
		if o.Kind == "source" {
			return ResolvedDependency{Ecosystem: "maven", Name: pkg, Evidence: EvidenceObserved, Source: source, Local: true,
				Note: "read from a linked repository's source"}, true
		}
		a := o.Artifact
		d := ResolvedDependency{Scope: o.Context, Ecosystem: "maven", Version: a.Version, Evidence: a.Evidence, Source: source, Note: a.Note}
		if o.TestOnly {
			// Production code gains nothing from the test classpath.
			name := pkg
			if a.Coordinates() != "" {
				name = a.Group + ":" + a.Artifact
			}
			return ResolvedDependency{Scope: o.Context, Ecosystem: "maven", Name: name, Evidence: EvidenceUnknown, Source: source,
				Note: "only on the test classpath of this project; production code does not build against it"}, true
		}
		if o.OtherContext {
			d.Evidence = EvidenceUnknown
			why := "not on the classpath of " + o.Context + ", only on another module's"
			if o.Context == "." {
				why = "the file is in no module the build listed; version from another module's classpath"
			}
			d.Note = why
			if a.Note != "" {
				d.Note += "; " + a.Note
			}
		}
		switch {
		case a.Directory:
			d.Name, d.Local = pkg, true
		case a.Coordinates() != "":
			d.Name = a.Group + ":" + a.Artifact
		default:
			d.Name = filepath.Base(a.Entry)
		}
		return d, true
	}
	return ResolvedDependency{}, false
}

// DependencyOfRef is DependencyOf for one recorded reference: an npm
// reference whose declaring copy was recorded (ExternalRef.Declared) is
// attributed to that copy, not to the one Node loads from the file.
func DependencyOfRef(root string, deps []ResolvedDependency, ref ExternalRef) (ResolvedDependency, bool) {
	if ref.Declared != "" && strings.HasPrefix(ref.Key, "npm:") {
		for _, d := range deps {
			if d.Ecosystem == "npm" && d.Path != "" && path.Join(d.Scope, d.Path) == ref.Declared {
				d.Note = strings.TrimPrefix(d.Note+"; the copy that declares it, reached through another package", "; ")
				return d, true
			}
		}
		pkg := strings.TrimPrefix(ref.Key, "npm:")
		pkg, _, _ = strings.Cut(pkg, "#")
		return ResolvedDependency{Ecosystem: "npm", Name: pkg, Evidence: EvidenceUnknown, Path: ref.Declared,
			Note: "declared in " + ref.Declared + ", which no lockfile lists"}, true
	}
	return DependencyOf(root, deps, ref.File, ref.Key)
}

// deepestScope is the deepest build-unit directory of ecosystem eco that
// holds file.
func deepestScope(deps []ResolvedDependency, eco, file string) (string, bool) {
	best, found := "", false
	for _, d := range deps {
		if d.Ecosystem != eco {
			continue
		}
		if d.Scope == "" || file == d.Scope || strings.HasPrefix(file, d.Scope+"/") {
			if !found || len(d.Scope) > len(best) {
				best, found = d.Scope, true
			}
		}
	}
	return best, found
}

// DependencyGraphNode is a package at one version, or a build unit of the
// repository (Unit set).
type DependencyGraphNode = manifest.GraphNode

// DependencyGraphEdge is one "depends on" a lockfile or the Go module
// cache records.
type DependencyGraphEdge = manifest.GraphEdge

// DependencyGraphGap is a file whose edges are not all read.
type DependencyGraphGap = manifest.GraphGap

// RepositoryDependencyGraph reads which package depends on which, for the
// build units RepositoryDependencies lists, from the same files. It runs
// no build tool. Java and Kotlin edges come from the index's recorded
// build-tool resolution instead.
func RepositoryDependencyGraph(root string) ([]DependencyGraphEdge, []DependencyGraphGap) {
	return manifest.ScanGraphRepository(filepath.Clean(root))
}
