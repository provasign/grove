package grove

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/provasign/grove/internal/native"

	"github.com/provasign/grove/internal/grovedir"
)

// JavaArtifact is one classpath entry the Java pass gave javac, with what
// can be told about it.
type JavaArtifact struct {
	// Entry is the jar or directory, absolute. Machine-local: never upload.
	Entry      string `json:"entry"`
	Group      string `json:"group,omitempty"`
	Artifact   string `json:"artifact,omitempty"`
	Version    string `json:"version,omitempty"`
	Classifier string `json:"classifier,omitempty"`
	// Evidence: "locked" when the coordinates come from the jar's own Maven
	// metadata or its place in the Maven or Gradle cache; "unknown" when
	// neither names them.
	Evidence string `json:"evidence"`
	// Directory: a class directory (a module's build output), not a jar.
	Directory bool `json:"directory,omitempty"`
	// Note: a shaded jar, unknown coordinates, and the like.
	Note string `json:"note,omitempty"`
}

// Coordinates is group:artifact:version, or "" when unknown.
func (a JavaArtifact) Coordinates() string {
	if a.Group == "" || a.Artifact == "" {
		return ""
	}
	c := a.Group + ":" + a.Artifact
	if a.Version != "" {
		c += ":" + a.Version
	}
	return c
}

// JavaOrigin is where javac found a type the index references.
type JavaOrigin struct {
	// Kind: "classpath" (an entry of the classpath javac was given),
	// "source" (a linked repository's source root), or "" when neither holds
	// the type (the JDK, or a type javac could not resolve).
	Kind     string       `json:"kind"`
	Artifact JavaArtifact `json:"artifact,omitempty"`
	// SourceRoot: the linked source root holding it, for Kind "source".
	SourceRoot string `json:"sourceRoot,omitempty"`
	// Context: the module (Maven) or project and source set (Gradle) whose
	// classpath decided: "dir" or "dir (test)"; "" when the record has no
	// per-context classpaths and the merged one was used.
	Context string `json:"context,omitempty"`
	// Unresolved: the build tool could not resolve the classpath of the
	// referencing file's context; the reason.
	Unresolved string `json:"unresolved,omitempty"`
	// OtherContext: the type is on no classpath of the file's own context,
	// only on another's; the artifact is a guess.
	OtherContext bool `json:"otherContext,omitempty"`
	// TestOnly: a production file names a type that only its own
	// project's test classpath holds; production code does not build
	// against it.
	TestOnly bool `json:"testOnly,omitempty"`
}

// JavaClasspath reads the classpath the last Java pass gave javac, in its
// search order, with each entry's coordinates. ok is false when no Java pass
// has recorded one (no Java, an older index).
func JavaClasspath(root string) (entries []JavaArtifact, used native.JavaClasspathUsed, ok bool) {
	b, err := grovedir.Read(root, native.JavaClasspathUsedFile)
	if err != nil || json.Unmarshal(b, &used) != nil {
		return nil, used, false
	}
	seen := map[string]bool{}
	for _, e := range used.Classpath {
		seen[e] = true
		entries = append(entries, javaArtifactOf(e))
	}
	// A module's own classpath can name a jar that is not on disk: Maven
	// collected the module's dependencies (POMs only) after its build
	// failed. The merged classpath, which javac reads, leaves such a jar
	// out; the build still declares it.
	for _, c := range used.Contexts {
		for _, e := range c.Classpath {
			if seen[e] || !strings.HasSuffix(e, ".jar") {
				continue
			}
			seen[e] = true
			if _, err := os.Stat(e); err == nil {
				continue
			}
			if a := javaArtifactOf(e); a.Artifact != "" {
				a.Note = "declared by the build; the jar is not downloaded"
				entries = append(entries, a)
			}
		}
	}
	return entries, used, true
}

// JavaOriginOf finds where the type of a "jvm:" key referenced from file
// (repo-relative) comes from, by javac's own search: a linked source root
// first (the Java pass prefers source), then the classpath of the file's
// build context in order (its Maven module, or its Gradle project's main or
// test compile classpath). The top-level type decides: javac resolves
// "jvm:p#A.B.m" through A, the first A.class it finds, and B and m are
// members of that A.
func JavaOriginOf(root, file, key string) (JavaOrigin, bool) {
	rest, ok := strings.CutPrefix(key, "jvm:")
	if !ok {
		return JavaOrigin{}, false
	}
	pkg, typ, ok := strings.Cut(rest, "#")
	if !ok || typ == "" {
		return JavaOrigin{}, false
	}
	_, used, ok := JavaClasspath(root)
	if !ok {
		return JavaOrigin{}, false
	}
	dir := strings.ReplaceAll(pkg, ".", "/")
	top, _, _ := strings.Cut(typ, ".")
	source, class := joinPkgPath(dir, top+".java"), joinPkgPath(dir, top+".class")
	for _, sr := range used.SourceRoot {
		if _, err := os.Stat(filepath.Join(sr, filepath.FromSlash(source))); err == nil {
			return JavaOrigin{Kind: "source", SourceRoot: sr}, true
		}
	}
	c, found := javaContextFor(used.Contexts, file)
	if !found {
		// No context: compiled against the merged classpath. With
		// contexts recorded, the file is in no module the build listed.
		for _, e := range used.Classpath {
			if javaEntryHas(e, class) {
				if len(used.Contexts) > 0 {
					return JavaOrigin{Kind: "classpath", Artifact: javaArtifactOf(e), Context: ".", OtherContext: true}, true
				}
				return JavaOrigin{Kind: "classpath", Artifact: javaArtifactOf(e)}, true
			}
		}
		return JavaOrigin{}, false
	}
	label := c.Dir
	if label == "" {
		label = "."
	}
	if c.Scope == "main" || c.Scope == "test" {
		label += " (" + c.Scope + ")"
	}
	if c.Failed != "" {
		return JavaOrigin{Context: label, Unresolved: c.Failed}, true
	}
	for _, e := range c.Classpath {
		if javaEntryHas(e, class) {
			return JavaOrigin{Kind: "classpath", Artifact: javaArtifactOf(e), Context: label}, true
		}
	}
	if c.Scope == "main" {
		for _, t := range used.Contexts {
			if t.Dir != c.Dir || t.Scope != "test" {
				continue
			}
			for _, e := range t.Classpath {
				if javaEntryHas(e, class) {
					return JavaOrigin{Kind: "classpath", Artifact: javaArtifactOf(e), Context: label, OtherContext: true, TestOnly: true}, true
				}
			}
		}
	}
	for _, e := range used.Classpath {
		if javaEntryHas(e, class) {
			return JavaOrigin{Kind: "classpath", Artifact: javaArtifactOf(e), Context: label, OtherContext: true}, true
		}
	}
	return JavaOrigin{}, false
}

// javaContextFor picks the build context of file, as the Java pass does
// when it chooses the classpath javac compiles the file with.
func javaContextFor(contexts []native.JavaClasspathContext, file string) (native.JavaClasspathContext, bool) {
	return native.JavaContextOf(contexts, file)
}

func joinPkgPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// jarInfo caches one jar's file list and Maven metadata, keyed by path and
// modification time so a jar replaced in place is read again.
type jarInfo struct {
	mod     time.Time
	size    int64
	entries map[string]bool
	poms    []JavaArtifact
}

var (
	jarMu    sync.Mutex
	jarCache = map[string]*jarInfo{}
)

func readJar(path string) *jarInfo {
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	jarMu.Lock()
	if ji, ok := jarCache[path]; ok && ji.mod.Equal(st.ModTime()) && ji.size == st.Size() {
		jarMu.Unlock()
		return ji
	}
	jarMu.Unlock()
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil
	}
	defer zr.Close()
	ji := &jarInfo{mod: st.ModTime(), size: st.Size(), entries: make(map[string]bool, len(zr.File))}
	for _, f := range zr.File {
		ji.entries[f.Name] = true
		if strings.HasPrefix(f.Name, "META-INF/maven/") && strings.HasSuffix(f.Name, "/pom.properties") {
			if rc, err := f.Open(); err == nil {
				props := map[string]string{}
				sc := bufio.NewScanner(rc)
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					if line == "" || strings.HasPrefix(line, "#") {
						continue
					}
					if k, v, ok := strings.Cut(line, "="); ok {
						props[strings.TrimSpace(k)] = strings.TrimSpace(v)
					}
				}
				rc.Close()
				if props["groupId"] != "" && props["artifactId"] != "" {
					ji.poms = append(ji.poms, JavaArtifact{Group: props["groupId"], Artifact: props["artifactId"], Version: props["version"]})
				}
			}
		}
	}
	jarMu.Lock()
	jarCache[path] = ji
	jarMu.Unlock()
	return ji
}

func javaEntryHas(entry, classFile string) bool {
	if st, err := os.Stat(entry); err == nil && st.IsDir() {
		_, err := os.Stat(filepath.Join(entry, filepath.FromSlash(classFile)))
		return err == nil
	}
	ji := readJar(entry)
	return ji != nil && ji.entries[classFile]
}

// javaArtifactOf names a classpath entry: from the jar's own Maven
// metadata when it carries exactly one pom.properties, else from its place
// in the Maven (repository/g/r/o/u/p/artifact/version/) or Gradle
// (files-2.1/group/artifact/version/hash/) cache.
func javaArtifactOf(entry string) JavaArtifact {
	a := JavaArtifact{Entry: entry, Evidence: "unknown"}
	if st, err := os.Stat(entry); err == nil && st.IsDir() {
		a.Directory = true
		a.Note = "a class directory (build output), not a published artifact"
		return a
	}
	fromPath := javaCoordinatesFromPath(entry)
	ji := readJar(entry)
	switch {
	case ji != nil && len(ji.poms) == 1:
		p := ji.poms[0]
		a.Group, a.Artifact, a.Version, a.Evidence = p.Group, p.Artifact, p.Version, "locked"
		if fromPath.Artifact == p.Artifact && fromPath.Version == p.Version {
			a.Classifier = fromPath.Classifier
		}
	case ji != nil && len(ji.poms) > 1:
		// A shaded or uber jar bundles other artifacts. The containing
		// artifact is named by its cache location, if any; the bundled
		// versions are not those of the containing jar.
		a.Group, a.Artifact, a.Version, a.Classifier = fromPath.Group, fromPath.Artifact, fromPath.Version, fromPath.Classifier
		if a.Artifact != "" {
			a.Evidence = "locked"
		}
		a.Note = "bundles " + strconv.Itoa(len(ji.poms)) + " Maven artifacts (shaded or uber jar)"
	case fromPath.Artifact != "":
		a.Group, a.Artifact, a.Version, a.Classifier, a.Evidence = fromPath.Group, fromPath.Artifact, fromPath.Version, fromPath.Classifier, "locked"
	default:
		a.Note = "no Maven metadata in the jar and not in a Maven or Gradle cache"
	}
	return a
}

func javaCoordinatesFromPath(entry string) JavaArtifact {
	p := filepath.ToSlash(entry)
	file := filepath.Base(p)
	parts := strings.Split(p, "/")
	// Gradle: .../files-2.1/<group>/<artifact>/<version>/<sha1>/<file>
	for i := range parts {
		if parts[i] == "files-2.1" && i+5 == len(parts)-1 {
			g, art, v := parts[i+1], parts[i+2], parts[i+3]
			return JavaArtifact{Group: g, Artifact: art, Version: v, Classifier: classifierOf(file, art, v)}
		}
	}
	// Maven: .../repository/<group path>/<artifact>/<version>/<artifact>-<version>[-classifier].jar
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "repository" {
			continue
		}
		rest := parts[i+1:]
		if len(rest) < 4 {
			break
		}
		art, v := rest[len(rest)-3], rest[len(rest)-2]
		if !strings.HasPrefix(file, art+"-"+v) {
			break
		}
		return JavaArtifact{Group: strings.Join(rest[:len(rest)-3], "."), Artifact: art, Version: v, Classifier: classifierOf(file, art, v)}
	}
	return JavaArtifact{}
}

func classifierOf(file, artifact, version string) string {
	base := strings.TrimSuffix(file, filepath.Ext(file))
	c, ok := strings.CutPrefix(base, artifact+"-"+version+"-")
	if !ok {
		return ""
	}
	return c
}

// JavaDependencyEdge is one dependency as Gradle resolved it; see
// native.JavaDependencyEdge for the node forms.
type JavaDependencyEdge = native.JavaDependencyEdge

// JavaComponentArtifact is a file Gradle resolved for a module component.
type JavaComponentArtifact = native.JavaComponentArtifact

// JavaModuleResolution is what the last Java pass recorded for one Maven
// module or Gradle project: the artifacts its main and test classpaths
// hold, with coordinates, and for Gradle the build tool's own edges and
// the files of every component its compile and runtime classpaths hold.
type JavaModuleResolution struct {
	Dir       string // repo-relative; "" the root
	Tool      string // "maven" or "gradle"
	Artifacts []JavaArtifact
	Edges     []JavaDependencyEdge
	Files     []JavaComponentArtifact
	Failed    []string // a classpath the build tool could not resolve
}

// JavaModuleResolutions reads the per-module resolution the last Java pass
// under root recorded; false when none was (no Java build, or the pass ran
// before contexts were recorded).
func JavaModuleResolutions(root string) ([]JavaModuleResolution, bool) {
	_, used, ok := JavaClasspath(root)
	if !ok || len(used.Contexts) == 0 {
		return nil, false
	}
	return moduleResolutions(used.Contexts, func(dir string) string {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), "pom.xml")); err == nil {
			return "maven"
		}
		return "gradle"
	}), true
}

// GradleBuildResolution asks the Gradle build at root now, as an index
// pass asks one, for each project's resolution, and records nothing. It
// runs the repository's build logic (its wrapper when present), with
// Gradle's project cache outside the repository. It is for the Gradle
// build beside a pom.xml, which the index does not ask. note says why
// there is no or a partial answer.
func GradleBuildResolution(ctx context.Context, root string) (mods []JavaModuleResolution, note string) {
	contexts, note := native.GradleBuildContexts(ctx, filepath.Clean(root))
	return moduleResolutions(contexts, func(string) string { return "gradle" }), note
}

// moduleResolutions groups the build contexts by module or project.
func moduleResolutions(contexts []native.JavaClasspathContext, tool func(dir string) string) []JavaModuleResolution {
	byDir := map[string]*JavaModuleResolution{}
	var order []string
	seen := map[string]map[string]bool{}
	for _, c := range contexts {
		m := byDir[c.Dir]
		if m == nil {
			m = &JavaModuleResolution{Dir: c.Dir, Tool: tool(c.Dir)}
			byDir[c.Dir] = m
			order = append(order, c.Dir)
			seen[c.Dir] = map[string]bool{}
		}
		if c.Failed != "" {
			m.Failed = append(m.Failed, c.Scope+": "+c.Failed)
		}
		for _, e := range c.Classpath {
			if !seen[c.Dir][e] {
				seen[c.Dir][e] = true
				m.Artifacts = append(m.Artifacts, javaArtifactOf(e))
			}
		}
		m.Edges = append(m.Edges, c.Edges...)
		m.Files = append(m.Files, c.Artifacts...)
	}
	out := make([]JavaModuleResolution, 0, len(order))
	for _, d := range order {
		out = append(out, *byDir[d])
	}
	return out
}

// JavaArtifactOf reads what can be told about one jar: its coordinates
// from the jar's own Maven metadata or its place in a Maven or Gradle cache.
func JavaArtifactOf(entry string) JavaArtifact { return javaArtifactOf(entry) }
