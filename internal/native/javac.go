package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/grovedir"
	"github.com/provasign/grove/internal/regular"
)

//go:embed javac_resolver.java.txt
var javacResolverSource string

// jdk is the JDK the resolver runs with: its home (for JAVA_HOME, which
// Maven also reads) and the java launcher.
type jdk struct{ home, java string }

const jdkProbeTimeout = 20 * time.Second

var (
	jdkOnce  sync.Once
	jdkFound *jdk
	jdkAll   []*jdk
)

// findJDK locates a working JDK 11+ (single-file source launch needs 11, and
// the resolver needs the system Java compiler, so a JRE does not count).
// Candidates, first working one wins: $JAVA_HOME (the project's chosen JDK),
// javac on PATH, macOS /usr/libexec/java_home, then Homebrew's keg-only
// openjdk formulae, which brew deliberately leaves off PATH. macOS ships
// /usr/bin/java{,c} stubs that exist but fail with "Unable to locate a Java
// Runtime" -- and can block for minutes on a GUI install prompt -- so
// they are never probed (they only delegate to java_home, which is), and
// every probe runs under a timeout.
func findJDK() *jdk {
	jdkOnce.Do(func() {
		var homes []string
		if h := os.Getenv("JAVA_HOME"); h != "" {
			homes = append(homes, h)
		}
		if p, err := exec.LookPath("javac"); err == nil && !(runtime.GOOS == "darwin" && strings.HasPrefix(p, "/usr/bin/")) {
			if r, err := filepath.EvalSymlinks(p); err == nil {
				p = r
			}
			homes = append(homes, filepath.Dir(filepath.Dir(p)))
		}
		if runtime.GOOS == "darwin" {
			ctx, cancel := context.WithTimeout(context.Background(), jdkProbeTimeout)
			out, err := exec.CommandContext(ctx, "/usr/libexec/java_home").Output()
			cancel()
			if err == nil {
				homes = append(homes, strings.TrimSpace(string(out)))
			}
			for _, pattern := range []string{"/opt/homebrew/opt/openjdk*", "/usr/local/opt/openjdk*"} {
				m, _ := filepath.Glob(pattern)
				sort.Strings(m) // "openjdk" (current) before "openjdk@17"
				homes = append(homes, m...)
			}
		}
		seen := map[string]bool{}
		for _, h := range homes {
			if r, err := filepath.EvalSymlinks(h); err == nil {
				h = r
			}
			if seen[h] {
				continue
			}
			seen[h] = true
			if j := probeJDK(h); j != nil {
				jdkAll = append(jdkAll, j)
			}
		}
		if len(jdkAll) > 0 {
			jdkFound = jdkAll[0]
		}
	})
	return jdkFound
}

// allJDKs returns every usable JDK found, in findJDK's preference order.
// Build tools lag new JDKs (Gradle 9.1 cannot run on JDK 27), so the
// classpath step tries them in turn.
func allJDKs() []*jdk {
	findJDK()
	return jdkAll
}

var jdkRelease = regexp.MustCompile(`(?m)^JAVA_VERSION="(\d[^"]*)"`)

func probeJDK(home string) *jdk {
	exe := func(n string) string {
		if runtime.GOOS == "windows" {
			n += ".exe"
		}
		return filepath.Join(home, "bin", n)
	}
	java, javac := exe("java"), exe("javac")
	if _, err := os.Stat(java); err != nil {
		return nil
	}
	// A JDK says its version in a file. Starting javac for it took longer
	// than the limit on a busy machine, and the answer, no Java, holds for as
	// long as the process lives.
	if _, err := os.Stat(javac); err == nil {
		if b, err := regular.Read(filepath.Join(home, "release")); err == nil {
			if m := jdkRelease.FindSubmatch(b); m != nil {
				if bytes.HasPrefix(m[1], []byte("1.")) {
					return nil
				}
				return &jdk{home: home, java: java}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), jdkProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, javac, "-version")
	cmd.Env = scrubbedEnv("JAVA_HOME=" + home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil
	}
	// "javac 1.8.0_392" is Java 8: no single-file launch.
	if v := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "javac")); strings.HasPrefix(v, "1.") {
		return nil
	}
	return &jdk{home: home, java: java}
}

// env runs a JDK tool (the resolver, Maven) against this JDK.
func (j *jdk) env() []string {
	return scrubbedEnv("JAVA_HOME="+j.home, "PATH="+filepath.Join(j.home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// javacClasspath asks Maven for the project's test-scope classpath, offline
// first, then online. Best-effort: without it javac still resolves every
// call whose types live in the project's own sources. -fae with appended
// output keeps every module that resolves: one unresolvable module (guava's
// gwt module needs a test jar the reactor has not built) used to fail the
// whole command and leave every module without library types.
func javacClasspath(ctx context.Context, j *jdk, root, tmp string) (string, string) {
	cp, note, _ := javacClasspathContexts(ctx, j, root, tmp)
	return cp, note
}

// JavaClasspathContext is the classpath of one build context: a Maven
// module (Scope "all": Maven selects one version of each dependency per
// module, for every scope), or a Gradle project's main or test compile
// classpath (Gradle can select different versions for each).
type JavaClasspathContext struct {
	Dir       string   `json:"dir"`   // repo-relative directory of the module or project; "" is the root
	Scope     string   `json:"scope"` // all | main | test
	Classpath []string `json:"classpath,omitempty"`
	// Failed: the build tool could not resolve this context's classpath.
	Failed string `json:"failed,omitempty"`
	// Roots: the source directories (repo-relative) this context compiles,
	// when the build declares them (Maven's sourceDirectory,
	// testSourceDirectory and build-helper roots). Without them a file under
	// a test directory is a test source.
	Roots []string `json:"roots,omitempty"`
	// Edges: Gradle's resolution of this source set's compile and runtime
	// classpaths, each dependency to the version Gradle selected. Maven
	// records none (its edges are read from the selected artifacts' POMs).
	Edges []JavaDependencyEdge `json:"edges,omitempty"`
	// Artifacts: the files of the module components those classpaths hold
	// (a runtime-only dependency included); absolute, machine-local.
	Artifacts []JavaComponentArtifact `json:"artifacts,omitempty"`
}

// JavaComponentArtifact is a file Gradle resolved for a module component.
type JavaComponentArtifact struct {
	Config string `json:"config"`
	Node   string `json:"node"` // "m:group:module:version"
	File   string `json:"file"`
}

// JavaDependencyEdge is one dependency as Gradle resolved it. A node is
// "m:group:module:version", "p:<repo-relative project dir>" or
// "o:<display name>" (another kind of component).
type JavaDependencyEdge struct {
	Config string `json:"config"`
	From   string `json:"from"`
	To     string `json:"to,omitempty"`
	// Failed: the requested dependency Gradle could not resolve.
	Failed string `json:"failed,omitempty"`
}

// javacClasspathContexts is javacClasspath with each build context's own
// classpath. javac is given the merged one (every context's entries, in
// the build tool's order); the contexts say which versions each module
// builds against.
func javacClasspathContexts(ctx context.Context, j *jdk, root, tmp string) (string, string, []JavaClasspathContext) {
	if untrustedMode(root) {
		// Maven and Gradle both execute repository-defined build logic.
		return "", untrustedClasspathNote, nil
	}
	ctx = withBuildOptions(ctx, root)
	cp, note, contexts := buildClasspathAt(ctx, j, root, tmp)
	cp, note, contexts = withNestedBuilds(ctx, j, root, tmp, cp, note, contexts)
	if note == "" {
		note = failedContextsNote(contexts)
	}
	if jars := notDownloaded(root, contexts); note == "" && len(jars) > 0 {
		n := len(jars)
		if n > 5 {
			jars = append(jars[:5:5], "and "+itoa(n-5)+" more")
		}
		note = itoa(n) + " library jar(s) not downloaded; their types are unresolved: " + strings.Join(jars, ", ")
	}
	if note != "" {
		if why := buildRunOf(ctx).withheldNote(); why != "" {
			note += "; " + why
		}
	}
	return cp, note, contexts
}

// notDownloaded names the library jars that a build lists and the disk does not
// have. Listing a module's dependencies downloads none (mavenCollectFailed), so
// the list alone is no classpath. What the build itself makes is left out: its
// sources stand in for it.
func notDownloaded(root string, contexts []JavaClasspathContext) []string {
	gone := map[string]bool{}
	for _, c := range contexts {
		for _, e := range c.Classpath {
			if !strings.HasSuffix(e, ".jar") {
				continue
			}
			if rel, err := filepath.Rel(root, e); err == nil && filepath.IsLocal(rel) {
				continue
			}
			if _, err := os.Stat(e); errors.Is(err, fs.ErrNotExist) {
				gone[filepath.Base(e)] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(gone))
}

// buildClasspathAt asks the build at dir (Maven's pom.xml, else Gradle)
// for its classpath; context directories are relative to dir.
func buildClasspathAt(ctx context.Context, j *jdk, root, tmp string) (string, string, []JavaClasspathContext) {
	if !anyFile(root, "pom.xml") {
		if anyFile(root, "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts") {
			return gradleClasspath(ctx, j, root, tmp)
		}
		return "", "no Maven or Gradle build found; external types unresolved", nil
	}
	if !commandExists("mvn") {
		return "", "mvn not found, so the Maven classpath is unavailable; external types unresolved", nil
	}
	modules := mavenModuleDirs(root)
	out := filepath.Join(tmp, "cp.txt")
	partial := func() (string, string, []JavaClasspathContext) {
		return "", "Maven classpath not resolvable; external types unresolved", nil
	}
	for _, offline := range []bool{true, false} {
		// Each module's classpath is printed under the header that names
		// the module (no -q). A build whose log is silenced (-q in
		// .mvn/maven.config) prints none: run again writing one merged
		// file, which carries no per-module classpaths.
		log, runErr := runMavenBuildClasspath(ctx, j, root, offline, "")
		contexts, printed := parseMavenClasspathLog(log, modules)
		if runErr != nil && printed {
			contexts = withSkippedModules(root, log, contexts, modules)
		}
		collected := false
		if anyFailedContext(contexts) {
			contexts, collected = mavenCollectFailed(ctx, j, root, offline, log, modules, contexts)
		}
		contexts = withMavenSourceRoots(root, contexts)
		var merged []string
		for _, c := range contexts {
			merged = append(merged, c.Classpath...)
		}
		raw := strings.Join(merged, string(os.PathListSeparator))
		if !printed && strings.Contains(log, "No plugin found for prefix 'dependency'") {
			// Without the plugin a second run fails the same way, after
			// waiting on the same repository again.
			continue
		}
		if !printed {
			_ = os.Remove(out)
			_, runErr = runMavenBuildClasspath(ctx, j, root, offline, out)
			b, err := regular.Read(out)
			if err != nil {
				continue
			}
			raw, printed = string(b), true
		}
		if cp := normalizeClasspath(raw); cp != "" {
			unresolved := anyFailedContext(contexts) || !collected
			if runErr != nil && (unresolved || len(notDownloaded(root, contexts)) > 0) {
				note := "" // the caller names the jars
				if unresolved {
					note = "Maven classpath resolved for some modules only; types from the rest are unresolved"
				}
				if offline {
					// The local repository lacks some: ask once online too.
					partial = func() (string, string, []JavaClasspathContext) { return cp, note, contexts }
					continue
				}
				if oldCP, oldNote, old := partial(); oldCP != "" && !betterClasspath(cp, contexts, oldCP, old) {
					return oldCP, oldNote, old
				}
				return cp, note, contexts
			}
			return cp, "", contexts
		}
		if runErr == nil && printed && strings.TrimSpace(raw) == "" {
			// Maven succeeded and listed nothing: the project has no
			// dependencies, so there is nothing to resolve. Reporting it as
			// "not resolvable" degraded a dependency-free library's index.
			return "", "", contexts
		}
	}
	return partial()
}

var (
	mavenClasspathHeader = regexp.MustCompile(`^\[INFO\] --- (?:maven-)?dependency(?:-plugin)?:[^:]+:build-classpath \([^)]*\) @ (\S+) ---`)
	mavenListHeader      = regexp.MustCompile(`^\[INFO\] --- (?:maven-)?dependency(?:-plugin)?:[^:]+:list \([^)]*\) @ (\S+) ---`)
	// group:artifact:type[:classifier]:version:scope:/absolute/file [-- module ...]
	mavenListEntry    = regexp.MustCompile(`^\[INFO\]\s+[^\s:]+:[^\s:]+:[^\s:]+(?::[^\s:]+)?:[^\s:]+:(compile|provided|runtime|test|system):(.+?)(?:\s+\(optional\))?(?:\s+--\s+module\s.*)?$`)
	mavenFailedModule = regexp.MustCompile(`^\[ERROR\] Failed to execute goal(?: .*?)? on project (\S+?): (.*)$`)
	pomArtifactID     = regexp.MustCompile(`(?s)<artifactId>\s*([^<\s]+)\s*</artifactId>`)
	pomParentBlock    = regexp.MustCompile(`(?s)<parent>.*?</parent>`)
	pomModule         = regexp.MustCompile(`<module>\s*([^<]+?)\s*</module>`)
)

// mavenSkippedLine is a Reactor Summary line of a module Maven skipped:
// "[INFO] Display Name ..... SKIPPED".
var mavenSkippedLine = regexp.MustCompile(`^\[INFO\] (.+?) \.{2,}\s*SKIPPED\s*$`)

var pomName = regexp.MustCompile(`(?s)<name>\s*([^<]*?)\s*</name>`)

// withSkippedModules records, after a failed build, each reactor module
// Maven skipped once an earlier module failed: the Reactor Summary lists it
// as SKIPPED by its <name>. Recorded as failed, it is collected like one,
// or stays a named failure; before, it was simply missing. A module the
// log says nothing of and the summary does not name (one only an inactive
// profile declares) is left alone.
func withSkippedModules(root, log string, contexts []JavaClasspathContext, modules map[string]string) []JavaClasspathContext {
	skipped := map[string]bool{}
	for _, l := range strings.Split(log, "\n") {
		if m := mavenSkippedLine.FindStringSubmatch(strings.TrimRight(l, "\r")); m != nil {
			skipped[strings.TrimSpace(m[1])] = true
		}
	}
	if len(skipped) == 0 {
		return contexts
	}
	seen := map[string]bool{}
	for _, c := range contexts {
		seen[c.Dir] = true
	}
	var silent []string // artifactIds of modules the log printed nothing for
	for a, d := range modules {
		if !seen[d] {
			silent = append(silent, a)
		}
	}
	sort.Strings(silent)
	var dirs []string
	for _, a := range silent {
		d := modules[a]
		name := a
		if b, err := regular.Read(filepath.Join(root, filepath.FromSlash(d), "pom.xml")); err == nil {
			if m := pomName.FindStringSubmatch(pomParentBlock.ReplaceAllString(string(b), "")); m != nil {
				name = strings.ReplaceAll(m[1], "${project.artifactId}", a)
			}
		}
		// By name; or every silent module, when the summary skipped as
		// many as there are.
		if skipped[name] || skipped[a] || len(silent) == len(skipped) {
			dirs = append(dirs, d)
		}
	}
	for _, d := range dirs {
		contexts = append(contexts, JavaClasspathContext{Dir: d, Scope: "all", Failed: "skipped: Maven stopped after an earlier module failed"})
	}
	return contexts
}

func anyFailedContext(contexts []JavaClasspathContext) bool {
	for _, c := range contexts {
		if c.Failed != "" {
			return true
		}
	}
	return false
}

var (
	mavenReactorHeader = regexp.MustCompile(`^\[INFO\] -+< ([^:\s]+):([^:\s>]+) >-+$`)
	mavenCollectHeader = regexp.MustCompile(`^\[INFO\] --- (?:maven-)?dependency(?:-plugin)?:[^:]+:collect \([^)]*\) @ (\S+) ---`)
	// group:artifact:type[:classifier]:version:scope, no file (nothing is resolved)
	mavenCollectEntry = regexp.MustCompile(`^\[INFO\]\s+([^\s:]+):([^\s:]+):([^\s:]+)(?::([^\s:]+))?:([^\s:]+):(compile|provided|runtime|test|system)(?:\s.*)?$`)
	// the same line of dependency:list, which ends in the artifact's file
	mavenListCoords   = regexp.MustCompile(`^\[INFO\]\s+([^\s:]+):([^\s:]+):[^\s:]+(?::[^\s:]+)?:([^\s:]+):(?:compile|provided|runtime|test|system):(.+?)(?:\s+\(optional\))?(?:\s+--\s+module\s.*)?$`)
	settingsLocalRepo = regexp.MustCompile(`<localRepository>\s*([^<\s][^<]*?)\s*</localRepository>`)
)

// mavenCollectFailed gives the modules whose classpath Maven could not
// resolve a classpath from dependency:collect, which reads POMs only. The
// usual failure is a module that depends on a sibling module nobody has
// installed: resolving needs the sibling's jar, collecting needs only its
// pom.xml, which the reactor has. The versions are Maven's own selection,
// in classpath order; each file is where the local repository keeps that
// artifact (it is not checked: a jar not downloaded is still a dependency).
// A sibling module is its output directory when that exists; its sources
// are on the source path either way.
func mavenCollectFailed(ctx context.Context, j *jdk, root string, offline bool, firstLog string, modules map[string]string, contexts []JavaClasspathContext) ([]JavaClasspathContext, bool) {
	args := []string{"-B", "-fae", "dependency:collect", "-DoutputScope=true"}
	cmd := oneShot(ctx, "mvn", mavenArgs(ctx, root, offline, args...)...)
	cmd.Dir = root
	cmd.Env = buildRunOf(ctx).buildEnv(j)
	var log bytes.Buffer
	cmd.Stdout = &log
	_ = cmd.Run() // -fae: the modules that collected are in the log either way
	got := parseMavenCollectLog(log.String(), root, modules, mavenLocalRepository(ctx, root, firstLog))
	if len(got) == 0 {
		return contexts, false
	}
	var out []JavaClasspathContext
	done := map[string]bool{}
	for _, c := range contexts {
		g, ok := got[c.Dir]
		if c.Failed == "" || !ok {
			out = append(out, c)
			continue
		}
		if !done[c.Dir] {
			done[c.Dir] = true
			out = append(out, splitMavenScopes([]JavaClasspathContext{{Dir: c.Dir, Scope: "all", Classpath: g.entries}},
				map[string]map[string]string{c.Dir: g.scopes})...)
		}
	}
	return out, len(done) > 0
}

type mavenCollected struct {
	entries []string
	scopes  map[string]string // entry -> scope
}

// parseMavenCollectLog reads `mvn -B dependency:collect -DoutputScope=true`:
// per module, its dependencies as coordinates with scope. modules maps an
// artifactId to its repo-relative directory; repo is the local repository.
// A module has an entry when its goal ran and did not fail, with no
// dependencies too.
func parseMavenCollectLog(log, root string, modules map[string]string, repo string) map[string]mavenCollected {
	lines := strings.Split(log, "\n")
	reactor := map[string]bool{} // group:artifact of every reactor module
	for _, l := range lines {
		if m := mavenReactorHeader.FindStringSubmatch(strings.TrimRight(l, "\r")); m != nil {
			reactor[m[1]+":"+m[2]] = true
		}
	}
	out := map[string]mavenCollected{}
	current, ok := "", false
	for _, l := range lines {
		line := strings.TrimRight(l, "\r")
		if m := mavenFailedModule.FindStringSubmatch(line); m != nil {
			// The goal began (its header printed) and then failed: the
			// plugin itself could not resolve, say. Nothing was collected.
			dir, known := modules[m[1]]
			if !known {
				dir = m[1]
			}
			delete(out, dir)
			ok = false
			continue
		}
		if m := mavenCollectHeader.FindStringSubmatch(line); m != nil {
			current, ok = modules[m[1]]
			if !ok {
				current, ok = m[1], true
			}
			out[current] = mavenCollected{scopes: map[string]string{}}
			continue
		}
		if !ok {
			continue
		}
		m := mavenCollectEntry.FindStringSubmatch(line)
		if m == nil {
			if strings.HasPrefix(line, "[INFO] ---") || strings.HasPrefix(line, "[INFO] ===") || strings.HasPrefix(line, "[ERROR]") {
				ok = false
			}
			continue
		}
		group, artifact, typ, classifier, version, scope := m[1], m[2], m[3], m[4], m[5], m[6]
		var entry string
		if dir, sib := modules[artifact]; sib && reactor[group+":"+artifact] {
			sub := "classes"
			if typ == "test-jar" || classifier == "tests" {
				sub = "test-classes"
			}
			entry = filepath.Join(root, filepath.FromSlash(dir), "target", sub)
			if st, err := os.Stat(entry); err != nil || !st.IsDir() {
				continue // not built: its sources are on the source path
			}
		} else {
			ext := typ
			switch typ {
			case "pom":
				continue // no artifact on a classpath
			case "jar", "bundle", "maven-plugin", "ejb", "eclipse-plugin", "hk2-jar", "orbit", "takari-jar":
				ext = "jar"
			case "test-jar":
				ext = "jar"
				if classifier == "" {
					classifier = "tests"
				}
			}
			name := artifact + "-" + version
			if classifier != "" {
				name += "-" + classifier
			}
			entry = filepath.Join(repo, filepath.FromSlash(strings.ReplaceAll(group, ".", "/")), artifact, version, name+"."+ext)
		}
		c := out[current]
		if _, dup := c.scopes[entry]; !dup {
			c.entries = append(c.entries, entry)
			c.scopes[entry] = scope
			out[current] = c
		}
	}
	return out
}

// mavenLocalRepository is where Maven keeps downloaded artifacts: read off
// an artifact file the first run listed (its path ends in the repository
// layout of its coordinates), else -Dmaven.repo.local as the run is given it,
// else settings.xml's localRepository, else ~/.m2/repository.
func mavenLocalRepository(ctx context.Context, root, listLog string) string {
	for _, l := range strings.Split(listLog, "\n") {
		m := mavenListCoords.FindStringSubmatch(strings.TrimRight(l, "\r"))
		if m == nil {
			continue
		}
		layout := filepath.Join(filepath.FromSlash(strings.ReplaceAll(m[1], ".", "/")), m[2], m[3])
		if dir := filepath.Dir(strings.TrimSpace(m[4])); strings.HasSuffix(dir, string(filepath.Separator)+layout) {
			return strings.TrimSuffix(dir, string(filepath.Separator)+layout)
		}
	}
	args := buildRunOf(ctx).mavenArgs()
	if b, err := regular.Read(filepath.Join(root, ".mvn", "maven.config")); err == nil {
		args = append(args, strings.Fields(string(b))...)
	}
	for _, f := range args {
		if v, ok := strings.CutPrefix(f, "-Dmaven.repo.local="); ok && v != "" {
			if !filepath.IsAbs(v) {
				v = filepath.Join(root, v)
			}
			return v
		}
	}
	home, _ := os.UserHomeDir()
	if b, err := regular.Read(filepath.Join(home, ".m2", "settings.xml")); err == nil {
		if m := settingsLocalRepo.FindStringSubmatch(string(b)); m != nil {
			return strings.ReplaceAll(m[1], "${user.home}", home)
		}
	}
	return filepath.Join(home, ".m2", "repository")
}

// mavenRequestTimeout is how long Maven waits for a repository that has
// stopped answering, per request.
const mavenRequestTimeout = 30 * time.Second

// mavenArgs is a Maven command line for the project at root: offline, or
// online with a limit on a request that gets no data. Maven's own limit is
// 30 minutes, so a repository that accepts a connection and goes silent
// held an index for as long as the whole Java pass may take. The limit is
// on silence, not on the length of a download. A limit the project or the
// user sets is left alone.
//
// What the project and the user add (buildRun.mavenArgs) goes last.
func mavenArgs(ctx context.Context, root string, offline bool, args ...string) []string {
	extra := buildRunOf(ctx).mavenArgsIn(root)
	args = append(args, extra...)
	if offline {
		return append([]string{"-o"}, args...)
	}
	const timeout = "aether.connector.requestTimeout"
	set := strings.Join(extra, " ") + " " + os.Getenv("MAVEN_OPTS")
	for _, f := range []string{"maven.config", "jvm.config"} {
		b, _ := regular.Read(filepath.Join(root, ".mvn", f))
		set += " " + string(b)
	}
	if strings.Contains(set, timeout) {
		return args
	}
	return append([]string{fmt.Sprintf("-D%s=%d", timeout, mavenRequestTimeout.Milliseconds())}, args...)
}

// runMavenBuildClasspath runs dependency:build-classpath over the reactor,
// -fae so one unresolvable module does not hide the rest. With outFile set
// every module's classpath is appended to it instead of printed.
func runMavenBuildClasspath(ctx context.Context, j *jdk, root string, offline bool, outFile string) (string, error) {
	args := []string{"-B", "-fae", "dependency:build-classpath", "-Dmdep.includeScope=test"}
	if outFile == "" {
		// Each artifact's scope, so a module's production sources get a
		// classpath without its test-only dependencies.
		args = append(args, "dependency:list", "-DoutputAbsoluteArtifactFilename=true", "-DoutputScope=true")
	}
	if outFile != "" {
		args = append([]string{"-q"}, args...)
		args = append(args, "-Dmdep.outputFile="+outFile, "-Dmdep.appendOutput=true")
	}
	cmd := oneShot(ctx, "mvn", mavenArgs(ctx, root, offline, args...)...)
	cmd.Dir = root
	cmd.Env = buildRunOf(ctx).buildEnv(j)
	var log bytes.Buffer
	cmd.Stdout = &log
	err := buildRunError(cmd.Run())
	return log.String(), err
}

// parseMavenClasspathLog reads `mvn -B dependency:build-classpath` output:
// each module's header, "Dependencies classpath:", then the classpath on
// the next line. A module whose dependencies did not resolve appears in a
// "Failed to execute goal ... on project <artifactId>" line instead.
// modules maps an artifactId to its repo-relative directory.
func parseMavenClasspathLog(log string, modules map[string]string) (contexts []JavaClasspathContext, printed bool) {
	lines := strings.Split(log, "\n")
	current, listing := "", ""
	scopes := map[string]map[string]string{} // module dir -> file -> scope
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		if m := mavenClasspathHeader.FindStringSubmatch(line); m != nil {
			current, listing = m[1], ""
			continue
		}
		if m := mavenListHeader.FindStringSubmatch(line); m != nil {
			current, listing = "", m[1]
			continue
		}
		if listing != "" {
			if m := mavenListEntry.FindStringSubmatch(line); m != nil {
				dir, ok := modules[listing]
				if !ok {
					dir = listing
				}
				if scopes[dir] == nil {
					scopes[dir] = map[string]string{}
				}
				scopes[dir][strings.TrimSpace(m[2])] = m[1]
				continue
			}
			if strings.HasPrefix(line, "[INFO] ---") || strings.HasPrefix(line, "[INFO] ===") {
				listing = ""
			}
		}
		if current != "" && strings.HasSuffix(line, "Dependencies classpath:") && i+1 < len(lines) {
			cp := strings.TrimSpace(lines[i+1])
			i++
			printed = true
			dir, ok := modules[current]
			if !ok {
				dir = current
			}
			var entries []string
			for _, e := range strings.Split(cp, string(os.PathListSeparator)) {
				if e != "" {
					entries = append(entries, e)
				}
			}
			contexts = append(contexts, JavaClasspathContext{Dir: dir, Scope: "all", Classpath: entries})
			current = ""
			continue
		}
		if m := mavenFailedModule.FindStringSubmatch(line); m != nil {
			dir, ok := modules[m[1]]
			if !ok {
				dir = m[1]
			}
			contexts = append(contexts, JavaClasspathContext{Dir: dir, Scope: "all", Failed: m[2]})
		}
	}
	return splitMavenScopes(contexts, scopes), printed
}

// splitMavenScopes gives each module whose artifacts' scopes were listed a
// main context (compile, provided and system scope: what production
// sources compile against) and a test context (everything), both in
// Maven's classpath order. A module listed without scopes stays "all".
func splitMavenScopes(contexts []JavaClasspathContext, scopes map[string]map[string]string) []JavaClasspathContext {
	var out []JavaClasspathContext
	for _, c := range contexts {
		sc := scopes[c.Dir]
		if c.Failed != "" || c.Scope != "all" || len(sc) == 0 {
			out = append(out, c)
			continue
		}
		main := JavaClasspathContext{Dir: c.Dir, Scope: "main"}
		for _, e := range c.Classpath {
			switch sc[e] {
			case "compile", "provided", "system":
				main.Classpath = append(main.Classpath, e)
			case "":
				// Not listed (a reactor module's output directory): kept,
				// since it is a project dependency, not a test library.
				if !strings.HasSuffix(e, ".jar") {
					main.Classpath = append(main.Classpath, e)
				}
			}
		}
		out = append(out, main, JavaClasspathContext{Dir: c.Dir, Scope: "test", Classpath: c.Classpath})
	}
	return out
}

// mavenModuleDirs maps each reactor module's own artifactId (not its
// parent's) to its repo-relative directory. It follows <module> entries
// from the root pom, as Maven's reactor does (profiles' modules included),
// rather than every pom.xml in the tree: a repository can hold a second
// build that reuses the same artifactIds (guava's android flavor).
func mavenModuleDirs(root string) map[string]string {
	out := map[string]string{}
	seen := map[string]bool{}
	var visit func(rel string, depth int)
	visit = func(rel string, depth int) {
		if depth > 8 || seen[rel] {
			return
		}
		seen[rel] = true
		b, err := regular.Read(filepath.Join(root, filepath.FromSlash(rel), "pom.xml"))
		if err != nil {
			return
		}
		text := pomParentBlock.ReplaceAllString(string(b), "")
		if m := pomArtifactID.FindStringSubmatch(text); m != nil {
			if _, dup := out[m[1]]; !dup {
				out[m[1]] = rel
			}
		}
		for _, m := range pomModule.FindAllStringSubmatch(text, -1) {
			child := path.Clean(path.Join(rel, strings.TrimSuffix(strings.TrimSpace(m[1]), "/pom.xml")))
			if child == "." {
				child = ""
			}
			if strings.HasPrefix(child, "..") {
				continue
			}
			visit(child, depth+1)
		}
	}
	visit("", 0)
	return out
}

// gradleInitScript adds a task to every project that writes its resolved
// test and main classpaths, one entry per line, to a file of its own
// (grove.cp.out + "~" + its path, ":" as "~"): a build that runs projects
// in parallel (org.gradle.parallel) would otherwise interleave their lines
// in one file, and entries would land under another project's marker.
// Before each configuration's entries it writes a marker line naming the
// project directory and the configuration; a configuration that fails to
// resolve gets a failure marker with the reason.
const gradleInitScript = `allprojects {
    tasks.register("groveClasspath") {
        def names = ["testCompileClasspath", "testRuntimeClasspath", "compileClasspath", "runtimeClasspath"]
        // Every other source set (jmh, integrationTest, testFixtures):
        // its code is built against these, and they are not shipped.
        def sets = project.extensions.findByName("sourceSets")
        if (sets instanceof org.gradle.api.tasks.SourceSetContainer) {
            sets.findAll { it.name != "main" && it.name != "test" }.sort { it.name }.each {
                names << it.compileClasspathConfigurationName
                names << it.runtimeClasspathConfigurationName
            }
        }
        def configs = names.unique()
            .collect { project.configurations.findByName(it) }
            .findAll { it != null && it.canBeResolved }
        def out = new File(System.getProperty("grove.cp.out") + project.path.replace(":", "~"))
        def dir = project.projectDir.absolutePath
        def projectDirs = [:]
        project.rootProject.allprojects.each { projectDirs[it.path] = it.projectDir.absolutePath }
        doLast {
            configs.each { c ->
                try {
                    def files = c.resolve()
                    out << "#grove-context\t" + dir + "\t" + c.name + "\n"
                    files.each { out << it.absolutePath + "\n" }
                } catch (Exception e) {
                    out << "#grove-failed\t" + dir + "\t" + c.name + "\t" + (e.message ?: e.class.name).replace("\n", " ") + "\n"
                    return
                }
                // Gradle's own resolution: each edge to the version it selected.
                try {
                    def node = { id ->
                        if (id instanceof org.gradle.api.artifacts.component.ModuleComponentIdentifier) {
                            return "m:" + id.group + ":" + id.module + ":" + id.version
                        }
                        if (id instanceof org.gradle.api.artifacts.component.ProjectComponentIdentifier) {
                            return "p:" + (projectDirs[id.projectPath] ?: id.projectPath)
                        }
                        return "o:" + id.displayName
                    }
                    c.incoming.artifacts.artifacts.each { a ->
                        out << "#grove-artifact\t" + dir + "\t" + c.name + "\t" + node(a.id.componentIdentifier) + "\t" + a.file.absolutePath + "\n"
                    }
                    c.incoming.resolutionResult.allDependencies.each { d ->
                        if (d.constraint) {
                            return
                        }
                        if (d instanceof org.gradle.api.artifacts.result.ResolvedDependencyResult) {
                            out << "#grove-edge\t" + dir + "\t" + c.name + "\t" + node(d.from.id) + "\t" + node(d.selected.id) + "\n"
                        } else {
                            out << "#grove-edge-failed\t" + dir + "\t" + c.name + "\t" + node(d.from.id) + "\t" + d.requested.displayName + "\n"
                        }
                    }
                } catch (Exception e) {
                    out << "#grove-edge-failed\t" + dir + "\t" + c.name + "\t\t" + (e.message ?: e.class.name).replace("\n", " ") + "\n"
                }
            }
        }
    }
}
`

// stripGradleMarkers drops the init script's context and failure lines.
func stripGradleMarkers(raw string) string {
	var kept []string
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "#grove-") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// parseGradleClasspath reads the init script's output into the main and
// test compile classpath of each project. Runtime configurations are part
// of the merged classpath javac gets but not of a context: compile
// classpaths say which version the code compiles against.
func parseGradleClasspath(raw, root string) []JavaClasspathContext {
	var out []JavaClasspathContext
	idx := map[string]int{}
	cur := -1
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if rest, ok := strings.CutPrefix(line, "#grove-context\t"); ok {
			cur = -1
			dir, conf, _ := strings.Cut(rest, "\t")
			scope := gradleCompileScope(conf)
			if scope == "" {
				continue
			}
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				continue
			}
			rel = filepath.ToSlash(rel)
			if rel == "." {
				rel = ""
			}
			k := rel + "\x00" + scope
			if i, ok := idx[k]; ok {
				cur = i
			} else {
				idx[k] = len(out)
				cur = len(out)
				out = append(out, JavaClasspathContext{Dir: rel, Scope: scope})
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "#grove-failed\t"); ok {
			cur = -1
			parts := strings.SplitN(rest, "\t", 3)
			if len(parts) == 3 {
				scope := gradleCompileScope(parts[1])
				if scope == "" {
					continue
				}
				rel, err := filepath.Rel(root, parts[0])
				if err != nil {
					continue
				}
				rel = filepath.ToSlash(rel)
				if rel == "." {
					rel = ""
				}
				out = append(out, JavaClasspathContext{Dir: rel, Scope: scope, Failed: parts[2]})
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "#grove-edge\t"); ok {
			addGradleEdge(&out, idx, root, rest, false)
			continue
		}
		if rest, ok := strings.CutPrefix(line, "#grove-edge-failed\t"); ok {
			addGradleEdge(&out, idx, root, rest, true)
			continue
		}
		if rest, ok := strings.CutPrefix(line, "#grove-artifact\t"); ok {
			addGradleArtifact(&out, idx, root, rest)
			continue
		}
		if cur >= 0 && line != "" {
			out[cur].Classpath = append(out[cur].Classpath, line)
		}
	}
	return out
}

// gradleEdgeScope: the context a configuration's edges are kept with
// (a runtime classpath's with the compile classpath of the same source
// set). Main's are "main"; every other source set's (test, jmh,
// integrationTest) are "test": code the project does not ship.
func gradleEdgeScope(config string) string {
	switch {
	case config == "compileClasspath" || config == "runtimeClasspath":
		return "main"
	case strings.HasSuffix(config, "CompileClasspath") || strings.HasSuffix(config, "RuntimeClasspath"):
		return "test"
	}
	return ""
}

// gradleCompileScope is gradleEdgeScope for a compile classpath, whose
// entries make a context's classpath; "" for a runtime classpath.
func gradleCompileScope(config string) string {
	if config == "compileClasspath" || strings.HasSuffix(config, "CompileClasspath") {
		return gradleEdgeScope(config)
	}
	return ""
}

// gradleContext is the context index a "#grove-*" line's directory and
// configuration belong to.
func gradleContext(idx map[string]int, root, dir, config string) (int, bool) {
	scope := gradleEdgeScope(config)
	rel, err := filepath.Rel(root, dir)
	if scope == "" || err != nil {
		return 0, false
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		rel = ""
	}
	i, ok := idx[rel+"\x00"+scope]
	return i, ok
}

// addGradleArtifact keeps one "#grove-artifact" line (dir, configuration,
// component, file): a component of that classpath that has a file, which
// a platform or BOM component does not.
func addGradleArtifact(out *[]JavaClasspathContext, idx map[string]int, root, rest string) {
	parts := strings.SplitN(rest, "\t", 4)
	if len(parts) != 4 || !strings.HasPrefix(parts[2], "m:") {
		return
	}
	if i, ok := gradleContext(idx, root, parts[0], parts[1]); ok {
		(*out)[i].Artifacts = append((*out)[i].Artifacts, JavaComponentArtifact{Config: parts[1], Node: parts[2], File: parts[3]})
	}
}

// addGradleEdge keeps one "#grove-edge" line (dir, configuration, from,
// to) with its project's context. A project node ("p:<dir>") is made
// repo-relative; a failed edge's to is what was requested.
func addGradleEdge(out *[]JavaClasspathContext, idx map[string]int, root, rest string, failed bool) {
	parts := strings.SplitN(rest, "\t", 4)
	if len(parts) != 4 {
		return
	}
	i, ok := gradleContext(idx, root, parts[0], parts[1])
	if !ok {
		return
	}
	node := func(n string) string {
		// Rooted without a volume ("/r/app") counts too: filepath.IsAbs
		// is false for it on Windows.
		if d, ok := strings.CutPrefix(n, "p:"); ok && (filepath.IsAbs(d) || strings.HasPrefix(d, "/")) {
			if r, err := filepath.Rel(root, d); err == nil {
				if r = filepath.ToSlash(r); r == "." {
					r = ""
				}
				return "p:" + r
			}
		}
		return n
	}
	e := JavaDependencyEdge{Config: parts[1], From: node(parts[2]), To: node(parts[3])}
	if failed {
		e.Failed, e.To = parts[3], ""
	}
	(*out)[i].Edges = append((*out)[i].Edges, e)
}

// gradleClasspath asks Gradle (the project's wrapper when present) for every
// project's resolved classpath, offline first, then online.
func gradleClasspath(ctx context.Context, j *jdk, root, tmp string) (string, string, []JavaClasspathContext) {
	runner := gradleWrapper(root)
	if runner == "" {
		if !commandExists("gradle") {
			return "", "no Gradle wrapper or gradle executable, so the Gradle classpath is unavailable; external types unresolved", nil
		}
		runner = "gradle"
	}
	script := filepath.Join(tmp, "grove-classpath.gradle")
	if err := os.WriteFile(script, []byte(gradleInitScript), 0o600); err != nil {
		return "", "Gradle classpath skipped: " + err.Error(), nil
	}
	out := filepath.Join(tmp, "gradle-cp.txt")
	jdks := allJDKs()
	if len(jdks) > 3 {
		jdks = jdks[:3]
	}
	why := ""
	for _, jj := range jdks {
		a, note, ok := gradleClasspathWith(ctx, jj, runner, root, script, out)
		if ok {
			return a.cp, a.note, a.contexts
		}
		if note != "" {
			why = note
		}
	}
	if why != "" {
		// Gradle's own last error line: what to fix.
		return "", "Gradle classpath not resolvable (" + why + "); external types unresolved", nil
	}
	return "", "Gradle classpath not resolvable; external types unresolved", nil
}

// gradleOutFiles: the init script's per-project files, sorted by project
// path, so the merged classpath has the same order on every run.
func gradleOutFiles(out string) []string {
	files, _ := filepath.Glob(out + "~*")
	sort.Strings(files)
	return files
}

func removeGradleOut(out string) {
	for _, f := range gradleOutFiles(out) {
		_ = os.Remove(f)
	}
}

// readGradleOut joins the per-project files; fs.ErrNotExist when there are
// none (the init script creates a project's file on its first entry).
func readGradleOut(out string) ([]byte, error) {
	files := gradleOutFiles(out)
	if len(files) == 0 {
		return nil, fs.ErrNotExist
	}
	var b []byte
	for _, f := range files {
		d, err := regular.Read(f)
		if err != nil {
			return nil, err
		}
		if len(d) > 0 && d[len(d)-1] != '\n' {
			d = append(d, '\n')
		}
		b = append(b, d...)
	}
	return b, nil
}

func gradleClasspathWith(ctx context.Context, j *jdk, runner, root, script, out string) (gradleAnswer, string, bool) {
	why := ""
	var local *gradleAnswer // an incomplete answer of the offline run
	for _, offline := range []bool{true, false} {
		removeGradleOut(out)
		args := []string{"-q", "--continue", "--no-configuration-cache", gradleNoReport, "-I", script, "-Dgrove.cp.out=" + out, "groveClasspath"}
		if cache := gradleProjectCacheDir(filepath.Dir(script)); cache != "" {
			args = append([]string{"--project-cache-dir", cache}, args...)
		}
		if offline {
			args = append([]string{"--offline"}, args...)
		}
		cmd := oneShot(ctx, runner, args...)
		cmd.Dir = root
		cmd.Env = buildRunOf(ctx).buildEnv(j)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		runErr := buildRunError(cmd.Run())
		if runErr != nil {
			why = gradleErrorLine(stderr.String(), runErr)
		}
		b, err := readGradleOut(out)
		if err != nil {
			if runErr == nil && errors.Is(err, fs.ErrNotExist) {
				// The task ran and wrote no entry (the init script creates
				// the file on the first one): no dependencies.
				return gradleAnswer{}, "", true
			}
			continue
		}
		raw := string(b)
		entries := stripGradleMarkers(raw)
		a := gradleAnswer{cp: normalizeClasspath(entries), contexts: parseGradleClasspath(raw, root)}
		if a.cp == "" && (runErr != nil || strings.TrimSpace(entries) != "") {
			continue
		}
		if runErr != nil {
			a.note = "Gradle classpath resolved for some projects only; types from the rest are unresolved"
		}
		// The script reports a configuration it cannot resolve and goes on,
		// so Gradle exits 0 with nothing in its cache as well.
		if runErr == nil && !strings.Contains("\n"+raw, "\n#grove-failed\t") {
			return a, "", true
		}
		if offline {
			local = &a
			continue
		}
		if local != nil && local.cp != "" && !betterClasspath(a.cp, a.contexts, local.cp, local.contexts) {
			a = *local
		}
		return a, "", true
	}
	if local != nil {
		return *local, "", true
	}
	return gradleAnswer{}, why, false
}

// gradleNoReport: Gradle 8.13 and later write build/reports/problems into the
// checkout after any run with a warning. Older versions ignore the property.
const gradleNoReport = "-Dorg.gradle.problems.report=false"

// gradleAnswer is the classpath one run of Gradle gave.
type gradleAnswer struct {
	cp, note string
	contexts []JavaClasspathContext
}

// gradleWrapper is the project's own Gradle start script, "" without one.
// Windows runs gradlew.bat, and files there have no execute permission.
func gradleWrapper(root string) string {
	name := "gradlew"
	if runtime.GOOS == "windows" {
		name = "gradlew.bat"
	}
	p := filepath.Join(root, name)
	if st, err := os.Stat(p); err != nil || st.IsDir() || runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
		return ""
	}
	return p
}

// gradleProjectCacheDir is where this run's Gradle project cache goes.
// Gradle keeps one (.gradle) in the project it runs; beside the init
// script instead, asking for the classpath writes nothing into the
// repository. "" keeps Gradle's default: on Windows Gradle did not start
// with its project cache in the temporary directory ("Cannot delete file:
// ...\buildOutputCleanup.lock", GitHub's windows-latest, 2026-12-11).
func gradleProjectCacheDir(tmp string) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return filepath.Join(tmp, "gradle-project-cache")
}

// gradleErrorLine is the first line of Gradle's failure report ("* What
// went wrong:" is followed by it) with the last cause listed under it,
// else the last non-empty stderr line, else the process error; at most
// 300 bytes.
func gradleErrorLine(stderr string, runErr error) string {
	lines := strings.Split(strings.ReplaceAll(stderr, "\r\n", "\n"), "\n")
	pick := ""
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "* What went wrong:") {
			cause := ""
			for _, n := range lines[i+1:] {
				n = strings.TrimSpace(n)
				if pick == "" {
					pick = n // "" until the first line with text
					continue
				}
				if !strings.HasPrefix(n, ">") {
					break
				}
				// The causes follow, each under the one it explains: the
				// last is the reason.
				cause = strings.TrimSpace(strings.TrimPrefix(n, ">"))
			}
			if cause != "" && !strings.Contains(pick, cause) {
				pick = strings.TrimRight(pick, ".") + ": " + cause
			}
			break
		}
	}
	if pick == "" {
		for i := len(lines) - 1; i >= 0; i-- {
			if l := strings.TrimSpace(lines[i]); l != "" {
				pick = l
				break
			}
		}
	}
	if pick == "" {
		pick = runErr.Error()
	}
	if len(pick) > 300 {
		pick = pick[:300]
	}
	return pick
}

// javacClasspathCached reuses the last resolved classpath while the build
// files are unchanged: an incremental index then pays no Maven/Gradle start
// (seconds per edit), and a transient build-tool failure cannot silently
// strip library types from an index that had them. Any pom.xml or Gradle
// file change re-resolves.
func javacClasspathCached(ctx context.Context, j *jdk, root, tmp string) (string, string) {
	cp, note, _ := javacClasspathCachedContexts(ctx, j, root, tmp, false)
	return cp, note
}

// classpathMemo is one index run's classpath: the Java pass and the Kotlin
// pass of a run that asks again ask once.
type classpathMemo struct {
	asked    bool
	cp, note string
	contexts []JavaClasspathContext
}

type classpathMemoKey struct{}

// betterClasspath reports whether a new answer of the build is at least as
// good as the old one: no more modules failed, and with as many, no fewer
// entries.
func betterClasspath(cp string, contexts []JavaClasspathContext, oldCP string, old []JavaClasspathContext) bool {
	failed := func(list []JavaClasspathContext) int {
		dirs := map[string]bool{}
		for _, c := range list {
			if c.Failed != "" {
				dirs[c.Dir] = true
			}
		}
		return len(dirs)
	}
	entries := func(s string) int {
		return len(strings.FieldsFunc(s, func(r rune) bool { return r == os.PathListSeparator }))
	}
	if a, b := failed(contexts), failed(old); a != b && cp != "" {
		return a < b
	}
	return cp != "" && entries(cp) >= entries(oldCP)
}

func withClasspathMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, classpathMemoKey{}, &classpathMemo{})
}

// again is a full pass: a cached answer that says some of it could not be
// resolved is asked for again then, build files changed or not. What was
// missing (a login, a network, a module nobody had installed) is not in them,
// and the partial classpath stayed for good.
func javacClasspathCachedContexts(ctx context.Context, j *jdk, root, tmp string, again bool) (string, string, []JavaClasspathContext) {
	if untrustedMode(root) {
		// The record lies in the repository, and what it names is the
		// repository's too: its build output. javac loads classes from
		// there, and a branch that is not trusted can put any in it. What
		// an earlier, trusted run found is not used.
		return "", untrustedClasspathNote, nil
	}
	memo, _ := ctx.Value(classpathMemoKey{}).(*classpathMemo)
	if memo != nil && memo.asked {
		return memo.cp, memo.note, memo.contexts
	}
	key := buildFilesKey(root, j.home)
	const cacheName = "java-classpath.json"
	// Format 2 adds per-context classpaths, 3 Maven's main and test
	// contexts with their source roots, 4 Gradle's dependency edges, 5
	// Maven optional dependencies in the main context, 6 Maven modules
	// collected when they do not resolve, 7 Maven modules skipped after a
	// failure recorded and collected, 8 a module whose collect goal failed
	// stays failed, 9 Gradle projects' entries no longer interleaved (one
	// output file per project), 10 builds below the root that the root's
	// build does not include, 11 Gradle source sets other than main and
	// test, 12 jars that were listed and never downloaded are asked for; an
	// older entry is gathered again.
	const format = 12
	usable := false
	var cached struct {
		Key, Classpath, Note string
		Format               int
		Contexts             []JavaClasspathContext `json:",omitempty"`
	}
	if b, err := grovedir.Read(root, cacheName); err == nil && json.Unmarshal(b, &cached) == nil &&
		key != "" && cached.Key == key && cached.Format == format && classpathEntriesExist(cached.Classpath) {
		// The merged list keeps only the entries that existed when it was
		// made; a module's own list keeps them all. A jar downloaded since
		// (a later build, another module's resolution) joins it now.
		if merged, grew := withContextEntries(cached.Classpath, cached.Contexts); grew {
			cached.Classpath = merged
			if b, err := json.Marshal(cached); err == nil {
				_ = grovedir.Write(root, cacheName, b, 0o644)
			}
		}
		usable = true
		if !again || cached.Note == "" && !anyFailedContext(cached.Contexts) && len(notDownloaded(root, cached.Contexts)) == 0 {
			return cached.Classpath, cached.Note, cached.Contexts
		}
	}
	cp, note, contexts := javacClasspathContexts(ctx, j, root, tmp)
	if usable && !betterClasspath(cp, contexts, cached.Classpath, cached.Contexts) {
		// No better this time (no network, a repository that is down).
		cp, note, contexts = cached.Classpath, cached.Note, cached.Contexts
	}
	if memo != nil {
		*memo = classpathMemo{asked: true, cp: cp, note: note, contexts: contexts}
	}
	if key != "" && cp != "" {
		cached.Key, cached.Classpath, cached.Note, cached.Format, cached.Contexts = key, cp, note, format, contexts
		if b, err := json.Marshal(cached); err == nil {
			_ = grovedir.Write(root, cacheName, b, 0o644)
		}
	}
	return cp, note, contexts
}

// buildFilesKey hashes every Maven/Gradle build file under root (skipping
// build output and dependency directories) plus the JDK, or "" when there
// are none.
func buildFilesKey(root, jdkHome string) string {
	h := sha256.New()
	// The classpath names this checkout's build output; a cache copied with
	// .grove from another checkout must not be reused.
	h.Write([]byte("root=" + filepath.Clean(root) + "\x00"))
	n := 0
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".grove", "node_modules", "target", "build", ".gradle":
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if jvmBuildFile(filepath.ToSlash(rel)) {
			if b, err := regular.Read(path); err == nil {
				h.Write([]byte(rel + "\x00"))
				h.Write(b)
				n++
			}
		}
		return nil
	})
	if n == 0 {
		return ""
	}
	h.Write([]byte(jdkHome))
	run := buildRunOf(withBuildOptions(context.Background(), root))
	if cfg := projectBuildConfig(root) + strings.Join(run.mavenArgs(), "\x00"); cfg != "" {
		h.Write([]byte("\x00config=" + cfg))
	}
	// Which variables the user lets the build read: the note of a failed
	// login says to name one. The names, not the values.
	if names := run.passed(); len(names) > 0 {
		h.Write([]byte("\x00env=" + strings.Join(names, ",")))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// JavaClasspathUsedFile records, under .grove, the classpath and source
// roots the last Java pass gave javac, written on every pass (an empty
// classpath too, with the reason). java-classpath.json is a cache that can
// outlive a failed resolution; this file is what the index was built from.
const JavaClasspathUsedFile = "java-classpath-used.json"

// JavaClasspathUsed is the content of JavaClasspathUsedFile.
type JavaClasspathUsed struct {
	Classpath  []string `json:"classpath"`            // in javac's search order
	Note       string   `json:"note,omitempty"`       // why it is empty or partial
	SourceRoot []string `json:"sourceRoot,omitempty"` // linked repositories' source roots
	// Contexts: each module's (Maven) or project source set's (Gradle) own
	// classpath; empty when the build tool did not report them.
	Contexts []JavaClasspathContext `json:"contexts,omitempty"`
	At       string                 `json:"at"`
	// AttributedFiles, CompileErrors: what javac attributed with this
	// classpath and the errors it tolerated doing so; many errors per file
	// mean types it could not resolve (missing modules or generated code).
	AttributedFiles int `json:"attributedFiles,omitempty"`
	CompileErrors   int `json:"compileErrors,omitempty"`
}

const untrustedClasspathNote = "build-tool classpath skipped in untrusted mode; external types unresolved"

// JavaClasspathWasUntrusted reports whether the last Java pass of root was
// made without the build's classpath because root was untrusted, and it no
// longer is.
func JavaClasspathWasUntrusted(root string) bool {
	if untrustedMode(root) {
		return false
	}
	b, err := grovedir.Read(root, JavaClasspathUsedFile)
	if err != nil {
		return false
	}
	var rec JavaClasspathUsed
	return json.Unmarshal(b, &rec) == nil && rec.Note == untrustedClasspathNote
}

// recordJavacErrors adds javac's attributed-file and error counts to the
// classpath record of the pass that just ran.
func recordJavacErrors(root string, files, errors int) {
	b, err := grovedir.Read(root, JavaClasspathUsedFile)
	if err != nil {
		return
	}
	var rec JavaClasspathUsed
	if json.Unmarshal(b, &rec) != nil {
		return
	}
	rec.AttributedFiles, rec.CompileErrors = files, errors
	if b, err := json.Marshal(rec); err == nil {
		_ = grovedir.Write(root, JavaClasspathUsedFile, b, 0o644)
	}
}

func writeJavaClasspathUsed(root, cp, note, linkedSourcepath string, contexts []JavaClasspathContext) {
	rec := JavaClasspathUsed{Note: note, At: time.Now().UTC().Format(time.RFC3339), Contexts: contexts}
	for _, e := range strings.Split(cp, string(os.PathListSeparator)) {
		if e != "" {
			rec.Classpath = append(rec.Classpath, e)
		}
	}
	for _, e := range strings.Split(linkedSourcepath, string(os.PathListSeparator)) {
		if e != "" {
			rec.SourceRoot = append(rec.SourceRoot, e)
		}
	}
	if b, err := json.Marshal(rec); err == nil {
		_ = grovedir.Write(root, JavaClasspathUsedFile, b, 0o644)
	}
}

// withContextEntries adds to the merged classpath cp, in order, the
// entries of the contexts' own classpaths that exist now and it lacks.
func withContextEntries(cp string, contexts []JavaClasspathContext) (string, bool) {
	sep := string(os.PathListSeparator)
	seen := map[string]bool{}
	var entries []string
	for _, e := range strings.Split(cp, sep) {
		if e != "" && !seen[e] {
			seen[e] = true
			entries = append(entries, e)
		}
	}
	grew := false
	for _, c := range contexts {
		for _, e := range c.Classpath {
			if e == "" || seen[e] {
				continue
			}
			seen[e] = true
			if _, err := os.Stat(e); err == nil {
				entries, grew = append(entries, e), true
			}
		}
	}
	return strings.Join(entries, sep), grew
}

func classpathEntriesExist(cp string) bool {
	for _, e := range strings.Split(cp, string(os.PathListSeparator)) {
		if e == "" {
			continue
		}
		if _, err := os.Stat(e); err != nil {
			return false
		}
	}
	return true
}

// normalizeClasspath joins Maven's per-module classpath lines into one
// de-duplicated classpath of entries that exist.
func normalizeClasspath(raw string) string {
	seen := map[string]bool{}
	var entries []string
	for _, line := range strings.Split(raw, "\n") {
		for _, e := range strings.Split(strings.TrimSpace(line), string(os.PathListSeparator)) {
			if e == "" || seen[e] {
				continue
			}
			seen[e] = true
			if _, err := os.Stat(e); err == nil {
				entries = append(entries, e)
			}
		}
	}
	return strings.Join(entries, string(os.PathListSeparator))
}

// javaScope picks the files an incremental run re-attributes: every .java
// file in the changed files' package directories, so the indexer carries the
// stored compiler edges of every other directory forward (edges into edited
// files follow their declarations to the new symbol IDs; see the indexer's
// symbolRemap). nil means analyze everything: a cold index, a rebaseline,
// deletions, or a change touching most of the project.
func javaScope(req Request, files []string) (units []string, dirs []string) {
	if req.ChangedFiles == nil {
		return nil, nil
	}
	all := fileSet(files)
	dirSet := map[string]bool{}
	for _, f := range req.ChangedFiles {
		if !strings.HasSuffix(f, ".java") {
			continue
		}
		if !all[f] {
			return nil, nil // a deleted file: callers elsewhere need re-attribution
		}
		dirSet[packageDir(f)] = true
	}
	if len(dirSet) == 0 {
		return nil, nil
	}
	// A declaration change (signature, added/removed/renamed member or type)
	// can change how OTHER packages bind: re-attribute the packages that
	// depend on the changed classes too. Body-only edits keep the scope.
	if javaDeclarationsChanged(req) {
		for d := range javaDependentDirs(req, files) {
			dirSet[d] = true
		}
		// Callers the graph already knows: a garbled declaration (a
		// half-typed line between annotations) can leave their stored edges
		// unable to follow the edit, while a full run re-binds them.
		for _, f := range req.CallerFiles {
			if all[f] {
				dirSet[packageDir(f)] = true
			}
		}
	}
	for _, f := range files {
		if dirSet[packageDir(f)] {
			units = append(units, f)
		}
	}
	if 2*len(units) > len(files) {
		return nil, nil
	}
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return units, dirs
}

// javaDeclarationsChanged reports whether any changed Java file's
// declarations (kind, qualified name, signature) differ from before the
// edit. A file with no previous symbols (new, or no baseline) counts as
// changed.
func javaDeclarationsChanged(req Request) bool {
	key := func(s core.SymbolRecord) string {
		return string(s.Kind) + "\x00" + s.QualifiedName + "\x00" + s.Signature
	}
	for _, f := range req.ChangedFiles {
		if !strings.HasSuffix(f, ".java") {
			continue
		}
		var before, after []string
		for _, s := range req.PrevChanged {
			if s.FilePath == f {
				before = append(before, key(s))
			}
		}
		for _, s := range req.Symbols {
			if s.FilePath == f {
				after = append(after, key(s))
			}
		}
		if len(before) == 0 {
			return true
		}
		sort.Strings(before)
		sort.Strings(after)
		if strings.Join(before, "\x01") != strings.Join(after, "\x01") {
			return true
		}
	}
	return false
}

// javaClassRef is a top-level class other files can name.
type javaClassRef struct{ pkg, class string }

// javaDependentDirs returns the package dirs of files that may bind to a
// changed file's classes: they import the class (single-type, nested or
// static import) or its package, or name it fully qualified in their text.
// Classes that inherit from a changed one pass its members on, so the files
// around those count too, where they mention a name that changed.
func javaDependentDirs(req Request, files []string) map[string]bool {
	var refs []javaClassRef
	for _, f := range req.ChangedFiles {
		if !strings.HasSuffix(f, ".java") {
			continue
		}
		data, err := regular.Read(filepath.Join(req.Root, f))
		pkg := ""
		if err == nil {
			pkg = javaPackageOf(data)
		}
		classes := map[string]bool{strings.TrimSuffix(filepath.Base(f), ".java"): true}
		for _, list := range [][]core.SymbolRecord{req.PrevChanged, req.Symbols} {
			for _, s := range list {
				if s.FilePath == f && !strings.Contains(s.QualifiedName, ".") && s.QualifiedName != "" {
					classes[s.QualifiedName] = true
				}
			}
		}
		for c := range classes {
			refs = append(refs, javaClassRef{pkg, c})
		}
	}
	out := map[string]bool{}
	javaFilesNaming(req, files, refs, out, nil)
	change := javaChangeOf(req)
	if len(change.names) == 0 {
		return out
	}
	types := newJavaTypes(req.Root, req.Symbols, javaPackages(req.Root, files))
	changed := fileSet(req.ChangedFiles)
	heirs := func(from []*javaType) []javaClassRef {
		seen := map[javaClassRef]bool{}
		var list []javaClassRef
		for x := range types.subtypes(from) {
			top, _, _ := strings.Cut(javaQualified(x.SymbolRecord), ".")
			r := javaClassRef{types.pkgs[x.FilePath], top}
			if !changed[x.FilePath] && !seen[r] {
				seen[r] = true
				list = append(list, r)
			}
		}
		return list
	}
	members, clauses := change.seeds(types)
	javaFilesNaming(req, files, heirs(members), out, change.names)
	// A changed extends clause can bring in or take away any name.
	javaFilesNaming(req, files, heirs(clauses), out, nil)
	return out
}

// javaFilesNaming adds to out the package dirs of the files that can name one
// of the classes: by import, from the same package, or written out in full.
// With names, only files that mention one of them count.
func javaFilesNaming(req Request, files []string, refs []javaClassRef, out map[string]bool, names map[string]bool) {
	if len(refs) == 0 {
		return
	}
	// The same package under another source root (src/test/java next to
	// src/main/java) binds without an import: a renamed StopWatch.split left
	// StopWatchTest's call on the removed method (fuzz, 2026-10-15).
	pkgDirs := map[string]bool{}
	for _, r := range refs {
		if r.pkg != "" {
			pkgDirs[strings.ReplaceAll(r.pkg, ".", "/")] = true
		}
	}
	samePackage := map[string]bool{}
	for _, f := range files {
		d := packageDir(f)
		for at := d; ; {
			if pkgDirs[at] {
				samePackage[d] = true
				break
			}
			_, rest, ok := strings.Cut(at, "/")
			if !ok {
				break
			}
			at = rest
		}
	}
	if names == nil {
		for d := range samePackage {
			out[d] = true
		}
	}
	javaFile := fileSet(files)
	whole, wildcard := map[string]bool{}, map[string]bool{}
	for _, r := range refs {
		if r.pkg == "" {
			whole[r.class] = true
			continue
		}
		whole[r.pkg+"."+r.class], wildcard[r.pkg+".*"] = true, true
	}
	for i := range req.Symbols {
		s := &req.Symbols[i]
		if s.ParentSymbol != "" || !javaFile[s.FilePath] || out[packageDir(s.FilePath)] {
			continue
		}
		hit := samePackage[packageDir(s.FilePath)]
		for _, imp := range s.Imports {
			imp = strings.TrimPrefix(imp, "static ")
			if hit = hit || wildcard[imp]; hit {
				break
			}
			for at := imp; at != "" && !hit; at = scopeOf(at) {
				hit = whole[at]
			}
		}
		// Raw text on purpose: a name in a comment only widens the
		// re-attributed set (more javac work), never an edge.
		if !hit {
			for _, r := range refs {
				if hit = r.pkg != "" && strings.Contains(s.RawText, r.pkg+"."+r.class); hit {
					break
				}
			}
		}
		if hit && (names == nil || mentionsAny(s.RawText, names)) {
			out[packageDir(s.FilePath)] = true
		}
	}
}

func mentionsAny(text string, names map[string]bool) bool {
	for _, at := range javaNameRe.FindAllStringIndex(text, -1) {
		for _, part := range strings.Split(text[at[0]:at[1]], ".") {
			if names[strings.TrimSpace(part)] {
				return true
			}
		}
	}
	return false
}

// javaChange is what the changed files declare differently than before.
type javaChange struct {
	names map[string]bool // simple names added, removed or declared differently
	in    map[string]bool // file + "\x00" + qualified name of the types they are in
	// clauses are the types whose own declaration changed: what they inherit
	// may have.
	clauses map[string]bool
	// gone are the simple names of the types that are no longer declared.
	gone map[string]bool
}

func javaChangeOf(req Request) javaChange {
	c := javaChange{names: map[string]bool{}, in: map[string]bool{}, clauses: map[string]bool{}, gone: map[string]bool{}}
	changed := fileSet(req.ChangedFiles)
	type decl struct{ file, kind, name string }
	collect := func(list []core.SymbolRecord) map[decl][]string {
		out := map[decl][]string{}
		for _, s := range list {
			if changed[s.FilePath] && strings.HasSuffix(s.FilePath, ".java") {
				k := decl{s.FilePath, string(s.Kind), javaQualified(s)}
				out[k] = append(out[k], s.Signature)
			}
		}
		for _, sigs := range out {
			sort.Strings(sigs)
		}
		return out
	}
	before, after := collect(req.PrevChanged), collect(req.Symbols)
	note := func(k decl, other map[decl][]string, sigs []string) {
		was, there := other[k]
		if there && slices.Equal(was, sigs) {
			return
		}
		scope := scopeOf(k.name)
		c.names[k.name[strings.LastIndexByte(k.name, '.')+1:]] = true
		if scope != "" {
			c.in[k.file+"\x00"+scope] = true
		}
		if there && javaTypeKind(core.SymbolKind(k.kind)) {
			c.clauses[k.file+"\x00"+k.name] = true
		}
	}
	for k, sigs := range before {
		note(k, after, sigs)
		if _, there := after[k]; !there && javaTypeKind(core.SymbolKind(k.kind)) {
			c.gone[k.name[strings.LastIndexByte(k.name, '.')+1:]] = true
		}
	}
	for k, sigs := range after {
		note(k, before, sigs)
	}
	return c
}

// seeds are the types whose heirs the change can reach: members by a changed
// name, clauses by any.
func (c javaChange) seeds(types *javaTypes) (members, clauses []*javaType) {
	for key := range c.in {
		members = append(members, types.inFile[key]...)
	}
	for key := range c.clauses {
		clauses = append(clauses, types.inFile[key]...)
	}
	if len(c.gone) == 0 {
		return members, clauses
	}
	// Heirs of a type that is gone: only their clauses still name it.
	for _, list := range types.inFile {
		for _, x := range list {
			for _, name := range javaSuperNames(x.SymbolRecord) {
				if c.gone[lastDottedName(name)] {
					clauses = append(clauses, x)
				}
			}
		}
	}
	return members, clauses
}

var javaPackageDecl = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_$][\w$.]*)\s*;`)

// javaPackageOf returns the file's package name ("" for the default
// package), read from masked source so a commented-out or Javadoc
// `package x;` line is not taken for the declaration.
func javaPackageOf(data []byte) string {
	// The declaration is almost always in the first few KB, and the mask is a
	// forward lexer: the mask of a prefix is a prefix of the mask.
	if len(data) > declHeaderProbe {
		if m := javaPackageDecl.FindStringSubmatch(maskCode("java", string(data[:declHeaderProbe]))); m != nil {
			return m[1]
		}
	}
	if m := javaPackageDecl.FindStringSubmatch(maskCode("java", string(data))); m != nil {
		return m[1]
	}
	return ""
}

func javacResolve(ctx context.Context, req Request) ([]core.Edge, []string) {
	edges, diags, _, _, _ := javacResolveScoped(ctx, req)
	return edges, diags
}

// javacResolveScoped also returns the package directories an incremental run
// re-attributed (nil for a full run) and the compiler-declared symbols the
// parser lacked.
func javacResolveScoped(ctx context.Context, req Request) (edges []core.Edge, diags, dirs []string, symbolsDeclared []core.SymbolRecord, failure string) {
	j := findJDK()
	if j == nil {
		for _, f := range req.Files {
			if strings.HasSuffix(f, ".java") {
				// Say so where dependency answers read it: without a JDK
				// neither javac nor the build tool runs.
				writeJavaClasspathUsed(req.Root, "", NoJDKNote, "", nil)
				break
			}
		}
		return nil, []string{"javac resolver skipped: no JDK 11+ found (JAVA_HOME, PATH, java_home, Homebrew openjdk); calls are name-resolved"}, nil, nil, noJDKReason
	}
	var files []string
	for _, f := range req.Files {
		// module-info.java switches javac to module mode, where the
		// classpath's jars sit in the unnamed module and every package they
		// export is "not visible" (939 of guava's 948 errors). Classpath mode
		// resolves the same calls.
		if strings.HasSuffix(f, ".java") && filepath.Base(f) != "module-info.java" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, nil, nil, nil, ""
	}
	units, scopedDirs := javaScope(req, files)
	if units == nil {
		units = files
	}
	tmp, err := os.MkdirTemp("", "grove-javac-")
	if err != nil {
		return nil, []string{"javac resolver skipped: " + err.Error()}, nil, nil, "javac resolver skipped: " + err.Error()
	}
	defer os.RemoveAll(tmp)
	src := filepath.Join(tmp, "GroveJavacResolver.java")
	cpFile := filepath.Join(tmp, "classpath.txt")
	cp, cpNote, cpContexts := javacClasspathCachedContexts(ctx, j, req.Root, tmp, req.ChangedFiles == nil)
	if err := os.WriteFile(src, []byte(javacResolverSource), 0o600); err != nil {
		return nil, []string{"javac resolver skipped: " + err.Error()}, nil, nil, "javac resolver skipped: " + err.Error()
	}
	if err := os.WriteFile(cpFile, []byte(cp), 0o600); err != nil {
		return nil, []string{"javac resolver skipped: " + err.Error()}, nil, nil, "javac resolver skipped: " + err.Error()
	}
	// Linked repositories' sources: a dependency checked out beside this
	// project is read from there when its jar is not on the classpath.
	linkedSourcepath := strings.Join(javaLinkedSourceRoots(req.Root, req.LinkedRoots), string(os.PathListSeparator))
	writeJavaClasspathUsed(req.Root, cp, cpNote, linkedSourcepath, cpContexts)
	var payload javacPayload
	names := javacNames{}
	batches, copies := javaBatches(req.Root, files)
	// Each build context compiles against its own classpath: a module
	// built against codec 2.0 must see 2.0's declarations, and production
	// sources must not see test-only jars. Files whose contexts share a
	// classpath compile together.
	groups := javaClasspathGroups(units, cpContexts, cp)
	run := 0
	for _, b := range batches {
		inBatch := fileSet(b.files)
		for _, g := range groups {
			var batchUnits []string
			for _, u := range g.files {
				if inBatch[u] {
					batchUnits = append(batchUnits, u)
				}
			}
			if len(batchUnits) == 0 {
				continue
			}
			// A partial run reads the rest of its batch from source as
			// needed; a full batch lists every file already.
			var sp []string
			if len(batchUnits) < len(b.files) {
				sp = append(sp, b.roots...)
			}
			for _, r := range g.roots {
				sp = append(sp, filepath.Join(req.Root, filepath.FromSlash(r)))
			}
			sp = append(sp, b.with...)
			sourcepath := strings.Join(sp, string(os.PathListSeparator))
			groupCP := cpFile
			if g.classpath != cp {
				groupCP = filepath.Join(tmp, "classpath-"+itoa(run)+".txt")
				if err := os.WriteFile(groupCP, []byte(g.classpath), 0o600); err != nil {
					return nil, []string{"javac resolver skipped: " + err.Error()}, nil, nil, "javac resolver skipped: " + err.Error()
				}
			}
			err := runJavacResolver(ctx, j, req.Root, tmp, src, groupCP, batchUnits, sourcepath, linkedSourcepath, run, req.Resident, &payload, names)
			run++
			if err != nil {
				return nil, []string{err.Error()}, nil, nil, err.Error()
			}
		}
	}
	// Not a fact of the compiler: it had to take one of several copies.
	foreign := func(c javacRef) bool { return copies.foreign(c.From, c.To) }
	payload.Calls = slices.DeleteFunc(payload.Calls, foreign)
	payload.Members = slices.DeleteFunc(payload.Members, foreign)
	payload.Parents = slices.DeleteFunc(payload.Parents, foreign)
	// The compiler's declarations are the universe. Whatever the parser did
	// not index (gson TypeAdapters: 25 adapters in static field initializers,
	// 2026-10-12) is added as a compiler-declared symbol, so edges land on
	// it and a "closed" family really is closed.
	declared := compilerDeclaredSymbols(req, payload.Decls)
	all := req.Symbols
	if len(declared) > 0 {
		all = append(append(make([]core.SymbolRecord, 0, len(req.Symbols)+len(declared)), req.Symbols...), declared...)
	}
	symbols := newSymbolLocator(all, map[string]bool{"java": true})
	// One call edge per (caller, callee); it is lambda-body only when every
	// call behind it sits in a lambda.
	type pair struct{ from, to string }
	callIdx := map[pair]int{}
	// The parser indexes a lambda as its own symbol (<lambda@line:col>) and
	// guesses edges from its call sites; javac attributes the same calls to
	// the enclosing method. A call in a lambda also gets a native edge from
	// the lambda, so the compiler's resolution supersedes those guesses
	// (gson: () -> jsonWriter.value(true) was listed under all seven
	// value overloads).
	lambdas := map[string]core.SymbolRecord{}
	for _, sym := range all {
		if sym.Language == "java" && strings.HasPrefix(sym.Name, "<lambda@") {
			lambdas[sym.FilePath+"\x00"+sym.Name] = sym
		}
	}
	type callPos struct{ line, col int }
	callLines := map[int]map[callPos]bool{} // edge index -> call positions
	addLine := func(i int, c javacRef) {
		if c.Line <= 0 {
			return
		}
		if callLines[i] == nil {
			callLines[i] = map[callPos]bool{}
		}
		callLines[i][callPos{c.Line, c.Col}] = true
	}
	// A call javac resolved to the JDK or a dependency, or to the caller
	// itself, has no edge to carry that fact; it is recorded so a
	// name-based guess at the same position is dropped (core.EdgeResolvedCalls).
	// A target whose type has a project source file is not trusted as
	// external (javacRef.ExtProject): a stale compiled copy of a project
	// class on the classpath reads as one. By qualified name: the JDK's
	// java.io.ByteArrayOutputStream is external although commons-io
	// declares its own ByteArrayOutputStream.
	marks := resolvedMarks{}
	mark := func(from core.SymbolRecord, name string, c javacRef) {
		marks.add(from.ID, name, c.Line, c.Col)
		if c.Lambda && c.LambdaAt != "" {
			if lam, ok := lambdas[from.FilePath+"\x00<lambda@"+c.LambdaAt+">"]; ok {
				marks.add(lam.ID, name, c.Line, c.Col)
			}
		}
	}
	extRefs := resolvedMarks{} // caller -> "jvm:pkg#Type.member@line:col" (core.EdgeExternalRef)
	capRefs := resolvedMarks{} // caller -> "jvm:javax.crypto#Cipher.getInstance@line:col" (core.EdgeCapabilityRef)
	capArgs := resolvedMarks{} // caller -> "jvm:javax.crypto#Cipher.getInstance=AES@line:col" (core.EdgeCapabilityArg)
	for _, c := range payload.Exts {
		if from, ok := symbols.at(c.From, c.FromName, c.FromLine); ok {
			if key, ok := javaExternalKey(c.ExtPkg, c.ExtType, "", c.ExtPlatform); ok {
				extRefs.add(from.ID, key, c.Line, c.Col)
			}
		}
	}
	for _, c := range payload.Parents {
		from, okFrom := symbols.at(c.From, c.FromName, c.FromLine)
		to, okTo := symbols.at(c.To, c.ToName, c.ToLine)
		if okFrom && okTo && from.ID != to.ID {
			// "extends" for an interface too, as the parser has it.
			edges = append(edges, symbolEdge(from, to, core.EdgeExtends, 0.99))
		}
	}
	// A call the compiler resolved and no declaration in the index takes: it
	// is in no answer, so it has to be seen here.
	unplaced := 0
	for _, c := range payload.Calls {
		from, okFrom := symbols.at(c.From, c.FromName, c.FromLine)
		if c.Ext != "" {
			if okFrom && !c.ExtProject {
				mark(from, c.Ext, c)
				if key, ok := javaExternalKey(c.ExtPkg, c.ExtType, c.Ext, c.ExtPlatform); ok {
					extRefs.add(from.ID, key, c.Line, c.Col)
				} else if c.ExtType != "" && (c.ExtPlatform || javaPlatformPackage(c.ExtPkg)) {
					// A JDK call: kept only when it is a capability.
					if key := "jvm:" + c.ExtPkg + "#" + c.ExtType + "." + c.Ext; core.CapabilityKey(key) {
						capRefs.add(from.ID, key, c.Line, c.Col)
						capArgs.add(from.ID, core.CapabilityArgKey(key, javacArgs(c)), c.Line, c.Col)
					}
				}
			}
			continue
		}
		to, okTo := symbols.at(c.To, c.ToName, c.ToLine)
		if okFrom && okTo && from.ID == to.ID {
			mark(from, to.Name, c)
			continue
		}
		if !okFrom || !okTo {
			if c.ToName != "" { // "": the constructor of an anonymous class
				unplaced++
			}
			continue
		}
		if c.Lambda && c.LambdaAt != "" {
			if lam, ok := lambdas[from.FilePath+"\x00<lambda@"+c.LambdaAt+">"]; ok && lam.ID != to.ID {
				if i, dup := callIdx[pair{lam.ID, to.ID}]; dup {
					addLine(i, c)
				} else {
					le := symbolEdge(lam, to, core.EdgeCalls, 0.99)
					callIdx[pair{lam.ID, to.ID}] = len(edges)
					addLine(len(edges), c)
					edges = append(edges, le)
				}
			}
		}
		k := pair{from.ID, to.ID}
		reason := core.EdgeReason("")
		switch {
		case c.Ref:
			reason = core.ReasonMethodRef
		case c.Lambda:
			reason = core.ReasonLambdaBody
		}
		if i, ok := callIdx[k]; ok {
			if reason == "" {
				edges[i].Reason = "" // a plain call outranks lambda/ref forms
			}
			addLine(i, c)
			continue
		}
		e := symbolEdge(from, to, core.EdgeCalls, 0.99)
		e.Reason = reason
		callIdx[k] = len(edges)
		addLine(len(edges), c)
		edges = append(edges, e)
	}
	for i, set := range callLines {
		pos := make([]callPos, 0, len(set))
		for p := range set {
			pos = append(pos, p)
		}
		sort.Slice(pos, func(a, b int) bool {
			if pos[a].line != pos[b].line {
				return pos[a].line < pos[b].line
			}
			return pos[a].col < pos[b].col
		})
		parts := make([]string, len(pos))
		for j, p := range pos {
			parts[j] = strconv.Itoa(p.line)
			if p.col > 0 {
				parts[j] += ":" + strconv.Itoa(p.col)
			}
		}
		edges[i].Lines = strings.Join(parts, ",")
	}
	// Fields another artifact declares (Codec.LIMIT), read or written.
	for _, m := range payload.Members {
		if m.Ext == "" || m.ExtProject {
			continue
		}
		if from, ok := symbols.at(m.From, m.FromName, m.FromLine); ok {
			if key, ok := javaExternalKey(m.ExtPkg, m.ExtType, m.Ext, m.ExtPlatform); ok {
				extRefs.add(from.ID, key, m.Line, m.Col)
			} else if m.ExtType != "" && m.Ext != "class" && (m.ExtPlatform || javaPlatformPackage(m.ExtPkg)) {
				// A JDK field (Cipher.ENCRYPT_MODE, MGF1ParameterSpec.SHA256):
				// kept, as a call is, when it is a capability.
				if key := "jvm:" + m.ExtPkg + "#" + m.ExtType + "." + m.Ext; core.CapabilityKey(key) {
					capRefs.add(from.ID, key, m.Line, m.Col)
				}
			}
		}
	}
	edges = append(edges, marks.edges()...)
	edges = append(edges, extRefs.edgesOf(core.EdgeExternalRef)...)
	edges = append(edges, capRefs.edgesOf(core.EdgeCapabilityRef)...)
	edges = append(edges, capArgs.edgesOf(core.EdgeCapabilityArg)...)
	edges = append(edges, inheritedMappingEdges(payload.Inherited, symbols)...)
	for _, m := range payload.Members {
		from, okFrom := symbols.at(m.From, m.FromName, m.FromLine)
		to, okTo := symbols.at(m.To, m.ToName, m.ToLine)
		if !okFrom || !okTo {
			if m.ToName != "" { // "": a library's field
				unplaced++
			}
			continue
		}
		if from.ID == to.ID {
			continue
		}
		t := core.EdgeReads
		if m.Write {
			t = core.EdgeWrites
		}
		edges = append(edges, symbolEdge(from, to, t, 0.98))
	}
	batchNote := ""
	if len(batches) > 1 {
		batchNote = " in " + itoa(len(batches)) + " batches (source roots redefining the same classes)"
	}
	recordJavacErrors(req.Root, payload.Files, payload.Errors)
	diags = []string{"javac attributed " + itoa(payload.Files) + " file(s)" + batchNote + " (" + itoa(payload.Errors) + " compile error(s) tolerated); " +
		itoa(len(payload.Calls)) + " call and " + itoa(len(payload.Members)) + " field reference candidate(s)"}
	if cpNote != "" {
		diags = append(diags, missingTypes(ctx, cpNote))
	}
	if payload.Errors > 0 {
		missingTypes(ctx, diags[0])
	}
	if unplaced > 0 {
		diags = append(diags, itoa(unplaced)+" use(s) that javac resolved are at no indexed declaration and in no answer")
	}
	if n := len(payload.Crashed); n > 0 {
		diags = append(diags, missingTypes(ctx, "javac failed on "+itoa(n)+" file(s) that do not compile ("+clip(strings.Join(payload.Crashed, ", "), 300)+"); their calls may be missing, the other files' are resolved"))
	}
	if scopedDirs != nil {
		diags = append(diags, "scoped to "+itoa(len(scopedDirs))+" affected package dir(s); other packages' compiler edges carried forward")
	}
	if len(declared) > 0 {
		files := map[string]bool{}
		for _, d := range declared {
			files[d.FilePath] = true
		}
		diags = append(diags, "javac declared "+itoa(len(declared))+" symbol(s) in "+itoa(len(files))+" file(s) the parser did not index; added as compiler-declared symbols")
	}
	return edges, diags, scopedDirs, declared, ""
}

// compilerDeclaredSymbols returns a SymbolRecord for every javac declaration
// that no parsed symbol covers: same file, same name, span containing the
// declaration's start line (an anonymous class also matches a parsed
// anonymous class starting on the same line, whatever its column). Records
// follow the parser's conventions (ID file::qualified@blob, ParentSymbol the
// parent's last segment, the anonymous class signature carrying its base
// type) so every downstream pass treats them as ordinary symbols.
func compilerDeclaredSymbols(req Request, decls []compilerDecl) []core.SymbolRecord {
	return compilerDeclaredSymbolsFor(req, "java", decls)
}

// compilerDeclaredSymbolsFor is compilerDeclaredSymbols for any language whose
// analyzer reports compilerDecls (Java's javac, Go's go/types).
func compilerDeclaredSymbolsFor(req Request, language string, decls []compilerDecl) []core.SymbolRecord {
	if len(decls) == 0 {
		return nil
	}
	byFile := map[string][]core.SymbolRecord{}
	for _, s := range req.Symbols {
		if s.Language == language {
			byFile[s.FilePath] = append(byFile[s.FilePath], s)
		}
	}
	// A parsed symbol covers a declaration when it has the same name and the
	// spans overlap. Overlap, not containment of javac's start line: javac
	// and tree-sitter can disagree on line numbering (commons-lang
	// ClassUtilsOssFuzzTest: NUL and control bytes in a string literal put
	// javac one line earlier), and a near-miss would declare the method twice.
	// An anonymous class is named by its position, which the two count
	// differently (tabs, wide characters), so any parsed anonymous class
	// starting on the same line covers it.
	covered := func(d compilerDecl) bool {
		anon := strings.HasPrefix(d.Name, "<anonymous@")
		for _, s := range byFile[d.File] {
			end := s.Span.End
			if end <= 0 {
				end = s.Span.Start
			}
			if s.Span.Start > d.End || end < d.Start {
				continue
			}
			if s.Name == d.Name {
				return true
			}
			if anon && s.Span.Start == d.Start && strings.HasPrefix(s.Name, "<anonymous@") {
				return true
			}
		}
		return false
	}
	lines := map[string][]string{}
	fileLines := func(file string) []string {
		if l, ok := lines[file]; ok {
			return l
		}
		data, err := osReadFile(filepath.Join(req.Root, filepath.FromSlash(file)))
		if err != nil {
			lines[file] = nil
			return nil
		}
		lines[file] = strings.Split(string(data), "\n")
		return lines[file]
	}
	var out []core.SymbolRecord
	// A name declared more than once in a file (type Actual in every test
	// of it) is one symbol, the first. On a later pass over the same file
	// that one is already indexed, and declaring the second beside it made
	// the name ambiguous: its uses moved to the file's top level.
	seen := map[string]bool{}
	for _, list := range byFile {
		for _, s := range list {
			seen[s.ID] = true
		}
	}
	for _, d := range decls {
		if d.Start < 1 || d.End < d.Start || covered(d) {
			continue
		}
		parsed := byFile[d.File]
		if len(parsed) == 0 {
			continue // the parser produced nothing for this file; no blob to attach to
		}
		src := fileLines(d.File)
		if src == nil || d.End > len(src) {
			continue
		}
		var kind core.SymbolKind
		switch d.Kind {
		case "class":
			kind = core.KindClass
		case "function":
			kind = core.KindFunction
		case "struct":
			kind = core.KindStruct
		case "type":
			kind = core.KindType
		case "interface":
			kind = core.KindInterface
		case "enum":
			kind = core.KindEnum
		case "annotation":
			kind = core.KindAnnotation
		case "method":
			kind = core.KindMethod
		case "constructor":
			kind = core.KindConstructor
		case "field":
			kind = core.KindField
		case "trait":
			kind = core.KindTrait
		case "const":
			kind = core.KindConst
		case "variable":
			kind = core.KindVariable
		default:
			continue
		}
		id := d.File + "::" + d.Qualified + "@" + parsed[0].BlobSHA
		if seen[id] {
			continue
		}
		seen[id] = true
		// The parser's RawText starts at the node, not at the line start.
		raw := strings.TrimLeft(strings.Join(src[d.Start-1:d.End], "\n"), " \t")
		signature := strings.TrimSpace(src[d.Start-1])
		if d.Signature != "" {
			signature = d.Signature
		}
		modifiers := append([]string{"compiler-declared"}, d.Modifiers...)
		if strings.HasPrefix(d.Name, "<anonymous@") {
			if d.Signature == "" {
				signature = "class " + d.Name
				if d.Base != "" {
					signature += " extends " + d.Base
				}
			}
			if !slices.Contains(modifiers, "anonymous") {
				modifiers = append(modifiers, "anonymous")
			}
		}
		parent := d.Parent
		if i := strings.LastIndex(parent, "."); i >= 0 {
			parent = parent[i+1:]
		}
		out = append(out, core.SymbolRecord{
			ID: id, FilePath: d.File, BlobSHA: parsed[0].BlobSHA, Language: language,
			Kind: kind, Name: d.Name, QualifiedName: d.Qualified, Signature: signature,
			Span: core.LineRange{Start: d.Start, End: d.End}, RawText: raw,
			ParentSymbol: parent, Modifiers: modifiers, Annotations: d.Annotations,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FilePath != out[j].FilePath {
			return out[i].FilePath < out[j].FilePath
		}
		if out[i].Span.Start != out[j].Span.Start {
			return out[i].Span.Start < out[j].Span.Start
		}
		return out[i].QualifiedName < out[j].QualifiedName
	})
	return out
}

// javacArgs is a platform call's recorded arguments, followed by its
// receiver's origin when the resolver found one.
func javacArgs(c javacRef) []string {
	line, col, ok := strings.Cut(c.Recv, ":")
	l, errL := strconv.Atoi(line)
	n, errC := strconv.Atoi(col)
	if !ok || errL != nil || errC != nil || l <= 0 || n <= 0 {
		return c.Args
	}
	return append(append([]string(nil), c.Args...), core.ArgReceiver(l, n))
}

type javacRef struct {
	From     string `json:"from"`
	FromName string `json:"fromName"`
	FromLine int    `json:"fromLine"`
	To       string `json:"to"`
	ToName   string `json:"toName"`
	ToLine   int    `json:"toLine"`
	Write    bool   `json:"write"`
	Lambda   bool   `json:"lambda"`
	// LambdaAt: where the innermost lambda holding the call starts
	// ("line:column"); grove's parser names that lambda <lambda@line:column>.
	LambdaAt string `json:"lambdaAt"`
	// Line, Col: the called method name's position (calls only).
	Line int  `json:"line"`
	Col  int  `json:"col"`
	Ref  bool `json:"ref"`
	// Ext names a call's target declared outside the project (no To), and
	// ExtOwner the type declaring it.
	Ext      string `json:"ext"`
	ExtOwner string `json:"extOwner"`
	// ExtPkg, ExtType: the package and package-relative name ("Outer.Inner")
	// of the type declaring an external call's target, or of an external
	// type that is used (javacPayload.Exts).
	ExtPkg  string `json:"extPkg"`
	ExtType string `json:"extType"`
	// Args: a platform call's arguments, each its compile-time constant or
	// its origin (core.ArgOrigin), "" for one that has neither
	// (javac_resolver's constArgs).
	Args []string `json:"args"`
	// Recv: for a method of the cryptography packages, the "line:col" of
	// the platform call that made its receiver.
	Recv string `json:"recv"`
	// ExtPlatform: the type is declared in a named module of the JDK image,
	// not in the project, a linked source root or a classpath jar.
	ExtPlatform bool `json:"extPlatform"`
	// ExtProject: the external target's type has a source file in the
	// project (a stale compiled copy was loaded): not trusted as external.
	ExtProject bool `json:"extProject"`
}

// compilerDecl is one declaration a compiler attributed: javac's resolver
// "decls", or go/types definitions the Go parser did not index (go.go).
type compilerDecl struct {
	File      string `json:"f"`
	Kind      string `json:"k"`
	Name      string `json:"n"`
	Qualified string `json:"q"`
	Parent    string `json:"p"`
	Start     int    `json:"s"`
	End       int    `json:"e"`
	Base      string `json:"b"`
	// Optional (Go, TypeScript): the parser-convention signature when the
	// declaration's first source line is not one, and modifiers and
	// annotations beyond "compiler-declared".
	Signature   string   `json:"sig,omitempty"`
	Modifiers   []string `json:"mods,omitempty"`
	Annotations []string `json:"ann,omitempty"`
}

type javacPayload struct {
	Files   int            `json:"files"`
	Errors  int            `json:"errors"`
	Calls   []javacRef     `json:"calls"`
	Members []javacRef     `json:"members"`
	Decls   []compilerDecl `json:"decls"`
	// Parents: the project types that anonymous classes extend or implement.
	Parents []javacRef `json:"parents"`
	// Exts: uses of types declared outside the project.
	Exts []javacRef `json:"exts"`
	// Inherited: mapping annotations taken from outside supertypes.
	Inherited []javacInherited `json:"inherited"`
	// Crashed: the files javac failed on with an error of its own.
	Crashed []string `json:"crashed"`
}

type javacInherited struct {
	File        string   `json:"f"`
	Name        string   `json:"n"`
	Line        int      `json:"l"`
	Owner       string   `json:"owner"`
	Member      string   `json:"member"`
	Annotations []string `json:"ann"`
}

// inheritedMappingEdges records the resolver's inherited annotations on
// the symbols they belong to.
func inheritedMappingEdges(list []javacInherited, symbols symbolLocator) []core.Edge {
	bySymbol := map[string][]core.InheritedMapping{}
	var order []string
	for _, x := range list {
		s, ok := symbols.at(x.File, x.Name, x.Line)
		if !ok {
			continue
		}
		if bySymbol[s.ID] == nil {
			order = append(order, s.ID)
		}
		bySymbol[s.ID] = append(bySymbol[s.ID], core.InheritedMapping{Owner: x.Owner, Member: x.Member, Annotations: x.Annotations})
	}
	sort.Strings(order)
	var out []core.Edge
	for _, id := range order {
		b, err := json.Marshal(bySymbol[id])
		if err != nil {
			continue
		}
		out = append(out, core.Edge{From: id, To: id, Type: core.EdgeInheritedMapping, Confidence: 0.99, Source: core.EvidenceSourceNative, Lines: string(b)})
	}
	return out
}

// javaPlatformPackage reports packages only the platform may declare: the
// compiler rejects java.* outside the JDK. Every other package (javax.*,
// com.sun.*, org.w3c.dom) is the platform's only when the resolver says the
// type came from the JDK image (javacRef.ExtPlatform): javax.inject,
// javax.servlet and com.sun.jersey are third-party jars.
func javaPlatformPackage(pkg string) bool {
	return pkg == "" || pkg == "java" || strings.HasPrefix(pkg, "java.")
}

// javaExternalKey names a member or type of another artifact:
// "jvm:<package>#<Outer.Inner>" or "jvm:<package>#<Outer.Inner>.<member>".
// It is the key JavaKey derives for the declaration in that artifact's own
// repository, from its package statement and qualified name. Overloads
// share a key.
func javaExternalKey(pkg, typ, member string, platform bool) (string, bool) {
	if typ == "" || platform || javaPlatformPackage(pkg) {
		return "", false
	}
	if member != "" {
		typ += "." + member
	}
	return "jvm:" + pkg + "#" + typ, true
}

// maxResidentJavaFiles is the largest run given to the resident worker. A
// larger one takes minutes, so a warm JVM saves nothing; the worker would
// answer in one line of hundreds of megabytes and keep the memory after it.
const maxResidentJavaFiles = 4000

// runJavacResolver adds what javac resolves in units to payload.
func runJavacResolver(ctx context.Context, j *jdk, root, tmp, src, cpFile string, units []string, sourcepath, linkedSourcepath string, batch int, resident bool, payload *javacPayload, names javacNames) error {
	list := filepath.Join(tmp, "files-"+itoa(batch)+".txt")
	spFile := filepath.Join(tmp, "sourcepath-"+itoa(batch)+".txt")
	lspFile := filepath.Join(tmp, "linked-sourcepath-"+itoa(batch)+".txt")
	if err := os.WriteFile(lspFile, []byte(linkedSourcepath), 0o600); err != nil {
		return fmt.Errorf("javac resolver skipped: %v", err)
	}
	if err := os.WriteFile(list, []byte(strings.Join(units, "\n")), 0o600); err != nil {
		return fmt.Errorf("javac resolver skipped: %v", err)
	}
	if err := os.WriteFile(spFile, []byte(sourcepath), 0o600); err != nil {
		return fmt.Errorf("javac resolver skipped: %v", err)
	}
	if resident && javaWorkerEnabled() && len(units) <= maxResidentJavaFiles {
		line, err := javaWorkerFor(root, j).call(ctx, []byte(strings.Join([]string{root, list, cpFile, spFile, lspFile}, "\t")))
		if err == nil {
			body := line[bytes.LastIndex(line, []byte(javaPayloadSentinel))+len(javaPayloadSentinel):]
			if payload.readFrom(bytes.NewReader(body), names) == nil {
				return nil
			}
			StopTSWorkers(root) // a bad payload: restart the worker next time
		} else if ctx.Err() != nil {
			return fmt.Errorf("javac worker: %v", err)
		}
		// Any other worker failure: fall back to the one-shot process.
	}
	// -cp: without one the launcher's own class path is the directory it
	// runs in, and the compiler's plugins are looked for there too.
	cmd := oneShot(ctx, j.java, "-Xss8m", "-cp", privateWorkDir(root), src, root, list, cpFile, spFile, lspFile)
	cmd.Dir = tmp
	cmd.Env = j.env()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	// The answer goes through a file: read as it comes, it would fill this
	// process's memory while the compiler still holds its own.
	answer := filepath.Join(tmp, "answer-"+itoa(batch)+".json")
	out, err := os.Create(answer)
	if err != nil {
		return fmt.Errorf("javac resolver skipped: %v", err)
	}
	defer os.Remove(answer)
	defer out.Close()
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("javac resolver failed: %v: %s", err, clip(firstLines(stderr.String(), 3), 400))
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("javac resolver failed: %v", err)
	}
	if err := payload.readFrom(out, names); err != nil {
		return fmt.Errorf("javac resolver JSON decode failed: %v", err)
	}
	return nil
}

type javaBatch struct {
	roots []string // absolute source roots
	files []string // repo-relative .java files under them
	// with are the source roots, absolute, that these are compiled with and
	// that are in another batch.
	with []string
}

// javaBatches groups the project's source roots so no batch holds two
// definitions of the same class. Compiled together, duplicates (guava's
// guava/ and android/guava/ trees define every class twice) fail
// attribution wholesale: 29,660 errors on guava in one batch, 66 when each
// copy is attributed on its own.
//
// Nor does a batch hold a root beside a copy it does not mean: the build
// files say which one that is (javaModules). What a root is compiled with and
// is in no batch of its own is read from source (javaBatch.with).
func javaBatches(root string, files []string) ([]javaBatch, *javaCopies) {
	rootOf := map[string]string{}
	for _, f := range files {
		rootOf[f] = javaSourceRoot(root, f)
	}
	holders := map[string][]string{} // class file below its root -> roots
	filesByRoot := map[string][]string{}
	for _, f := range files {
		r := rootOf[f]
		rel := javaClassFile(filepath.ToSlash(f), r)
		holders[rel] = append(holders[rel], r)
		filesByRoot[r] = append(filesByRoot[r], f)
	}
	roots := make([]string, 0, len(filesByRoot))
	for r := range filesByRoot {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	// Per root, the copy it means of each class that has several.
	means := map[string]map[string]string{}
	var modules *javaModules
	for rel, in := range holders {
		if len(in) < 2 || strings.HasSuffix(rel, "package-info.java") || strings.HasSuffix(rel, "module-info.java") {
			continue
		}
		if modules == nil {
			modules = newJavaModules(root, roots)
		}
		for _, r := range roots {
			if meant := modules.choose(r, in); meant != "" {
				if means[r] == nil {
					means[r] = map[string]string{}
				}
				means[r][rel] = meant
			}
		}
	}
	var groups []*javaRootGroup
	for _, r := range roots {
		var in *javaRootGroup
		for _, g := range groups {
			fits := true
			for rel, copy := range means[r] {
				if other, ok := g.means[rel]; ok && other != copy {
					fits = false
					break
				}
			}
			if fits {
				in = g
				break
			}
		}
		if in == nil {
			in = &javaRootGroup{means: map[string]string{}}
			groups = append(groups, in)
		}
		in.roots = append(in.roots, r)
		for rel, copy := range means[r] {
			in.means[rel] = copy
		}
	}
	batches := make([]javaBatch, 0, len(groups))
	for _, g := range groups {
		var b javaBatch
		for _, r := range g.roots {
			b.roots = append(b.roots, filepath.Join(root, r))
			b.files = append(b.files, filesByRoot[r]...)
		}
		if len(groups) > 1 {
			b.with = g.outside(root, roots, holders, modules)
		}
		batches = append(batches, b)
	}
	return batches, &javaCopies{rootOf: rootOf, holders: holders, modules: modules, asked: map[[2]string]javaMeant{}}
}

// javaSourceRoot is the repo-relative source root of one file, derived from
// its package declaration ("." for the repo root; the file's own directory
// when the package does not match the layout).
func javaSourceRoot(root, file string) string {
	dir := filepath.ToSlash(filepath.Dir(file))
	data, err := osReadFile(filepath.Join(root, file))
	if err != nil {
		return dir
	}
	return javaRootOf(dir, javaPackageOf(data))
}

func javaRootOf(dir, pkg string) string {
	if pkg == "" {
		return dir
	}
	pkgPath := strings.ReplaceAll(pkg, ".", "/")
	switch {
	case dir == pkgPath:
		return "."
	case strings.HasSuffix(dir, "/"+pkgPath):
		return strings.TrimSuffix(dir, "/"+pkgPath)
	}
	return dir
}

// firstLines returns n lines of s starting at the first exception or error
// line (the JDK prints its own warnings first), or at the top.
func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, l := range lines {
		if strings.Contains(l, "Exception") || strings.Contains(l, "Error") {
			lines = lines[i:]
			break
		}
	}
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, " | ")
}

// javaPayloadSentinel precedes each resident javac worker payload.
const javaPayloadSentinel = "@@GROVE_JAVA_PAYLOAD@@"

// javaWorkerEnabled: resident engines keep one JVM running the resolver in
// --serve mode per repository and JDK, so an edit pays neither JVM startup
// nor compiling the resolver, and javac runs warm. GROVE_JAVA_WORKER=0
// turns it off; one-shot CLI runs never use it.
func javaWorkerEnabled() bool { return os.Getenv("GROVE_JAVA_WORKER") != "0" }

func javaWorkerFor(root string, j *jdk) *residentWorker {
	return residentWorkerFor("java\x00"+root+"\x00"+j.java, root, javaPayloadSentinel, func() *exec.Cmd {
		// The single-file launcher compiles the resolver once at startup,
		// so the source can live in a stable path for the worker.
		src, err := privateScript("grove-javac-resolver", ".java", javacResolverSource)
		if err != nil {
			src = filepath.Join(os.DevNull, "no-place-for-the-resolver") // the launch fails and is reported
		}
		work := privateWorkDir(root) // java looks for classes where it runs
		cmd := exec.Command(j.java, "-Xss8m", "-cp", work, src, "--serve")
		cmd.Dir = work
		cmd.Env = j.env()
		return cmd
	})
}

func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:6])
}

// WarmJavaWorker starts a resident engine's javac worker in the background
// (JVM startup and compiling the resolver, ~0.3-1s), so the session's first
// Java edit does not pay it. No-op when workers are off, no JDK is found, or
// the repo has no Java files.
func WarmJavaWorker(ctx context.Context, root string, files []string) {
	root = rootKey(root) // as the index run names it
	if !javaWorkerEnabled() {
		return
	}
	hasJava := false
	for _, f := range files {
		if strings.HasSuffix(f, ".java") {
			hasJava = true
			break
		}
	}
	if !hasJava {
		return
	}
	j := findJDK()
	if j == nil {
		return
	}
	tmp, err := os.MkdirTemp("", "grove-javac-warm-")
	if err != nil {
		return
	}
	defer os.RemoveAll(tmp)
	var paths []string
	for _, name := range []string{"files.txt", "classpath.txt", "sourcepath.txt", "linked-sourcepath.txt"} {
		p := filepath.Join(tmp, name)
		if os.WriteFile(p, nil, 0o600) != nil {
			return
		}
		paths = append(paths, p)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, _ = javaWorkerFor(root, j).call(ctx, []byte(strings.Join(append([]string{root}, paths...), "\t")))
}

// javaLinkedSourceRoots finds the Java source roots of linked repositories:
// directories that hold the top of a package tree. The conventional
// src/main/java layout is found by name; otherwise the first .java file of
// a directory tree gives its root through its package statement. Roots
// under the project itself are left out, and the walk is bounded: this runs
// on every Java pass.
func javaLinkedSourceRoots(root string, linked []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		dir = filepath.Clean(dir)
		if !seen[dir] && !isUnder(cleanResolved(root), cleanResolved(dir)) {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	for _, repo := range linked {
		found, budget := 0, 20000
		_ = filepath.WalkDir(repo, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if budget--; budget < 0 {
				return filepath.SkipAll
			}
			if d.IsDir() {
				switch d.Name() {
				case ".git", ".grove", "node_modules", "target", "build", "out", ".gradle", ".idea":
					return filepath.SkipDir
				}
				if d.Name() == "java" && strings.HasSuffix(filepath.ToSlash(filepath.Dir(p)), "src/main") {
					add(p)
					found++
					return filepath.SkipDir
				}
				return nil
			}
			return nil
		})
		if found > 0 {
			continue
		}
		// No conventional layout: derive a root from one source file.
		budget = 20000
		_ = filepath.WalkDir(repo, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if budget--; budget < 0 {
				return filepath.SkipAll
			}
			if d.IsDir() {
				switch d.Name() {
				case ".git", ".grove", "node_modules", "target", "build", "out", ".gradle", ".idea", "test", "tests":
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".java") {
				return nil
			}
			data, err := regular.Read(p)
			if err != nil {
				return nil
			}
			dir := filepath.Dir(p)
			if pkg := javaPackageOf(data); pkg != "" {
				suffix := filepath.FromSlash(strings.ReplaceAll(pkg, ".", "/"))
				if !strings.HasSuffix(dir, suffix) {
					return nil
				}
				dir = strings.TrimSuffix(strings.TrimSuffix(dir, suffix), string(filepath.Separator))
			}
			add(dir)
			return filepath.SkipDir // one file per directory is enough
		})
	}
	sort.Strings(out)
	return out
}

// HasJDK reports whether a working JDK was found for the Java pass.
func HasJDK() bool { return findJDK() != nil }

// JDKHome is the home of the JDK the resolver runs with, or "" when none
// was found.
func JDKHome() string {
	if j := findJDK(); j != nil {
		return j.home
	}
	return ""
}

// RecordJVMClasspath gathers the build's JVM classpath per context (Maven
// module, Gradle project and source set) and records it as the Java pass
// does, for a build the Java pass does not run on: Kotlin with no Java
// source. Cached on the build files, as the Java pass's is; untrusted mode
// runs no build tool and records why.
func RecordJVMClasspath(ctx context.Context, root string, linked []string) {
	if !anyFile(root, "pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts") {
		return
	}
	j := findJDK()
	if j == nil {
		writeJavaClasspathUsed(root, "", NoJDKNote, "", nil)
		return
	}
	tmp, err := os.MkdirTemp("", "grove-jvmcp-")
	if err != nil {
		return
	}
	defer os.RemoveAll(tmp)
	cp, note, contexts := javacClasspathCachedContexts(ctx, j, root, tmp, false)
	writeJavaClasspathUsed(root, cp, note, strings.Join(javaLinkedSourceRoots(root, linked), string(os.PathListSeparator)), contexts)
}

type javaCPGroup struct {
	classpath string
	files     []string
	// roots: source roots read first from source: a test context's own
	// module's main sources, which Maven and Gradle put on the test
	// classpath as compiled classes.
	roots []string
}

// javaClasspathGroups groups files by the classpath of their build context
// (javaContextOf); a file in no context, or in one that failed to resolve,
// gets the merged classpath. Groups are ordered by first file.
func javaClasspathGroups(files []string, contexts []JavaClasspathContext, merged string) []javaCPGroup {
	idx := map[string]int{}
	var out []javaCPGroup
	for _, f := range files {
		cp := merged
		var own []string
		if c, ok := javaContextOf(contexts, filepath.ToSlash(f)); ok && c.Failed == "" {
			cp = strings.Join(c.Classpath, string(os.PathListSeparator))
			if c.Scope == "test" {
				for _, m := range contexts {
					if m.Dir == c.Dir && m.Scope == "main" {
						own = m.Roots
					}
				}
			}
		}
		k := cp + "\x00" + strings.Join(own, "\x00")
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, javaCPGroup{classpath: cp, roots: own})
		}
		out[i].files = append(out[i].files, f)
	}
	return out
}

// javaContextOf picks the build context of a repo-relative file: the
// deepest module or project directory holding it; within it, a context for
// every scope ("all"), else the test classpath for a file under a test
// source directory, else main. The root context holds only the root's own
// sources (under src/): in a multi-module build the root is usually an
// aggregator, and a file outside every listed module (guava's android/,
// a second build) is in no context.
func javaContextOf(contexts []JavaClasspathContext, file string) (JavaClasspathContext, bool) {
	bestDir, found := "", false
	for _, c := range contexts {
		if c.Dir == "" && strings.HasPrefix(file, "src/") || c.Dir != "" && (file == c.Dir || strings.HasPrefix(file, c.Dir+"/")) {
			if !found || len(c.Dir) > len(bestDir) {
				bestDir, found = c.Dir, true
			}
		}
	}
	if !found {
		return JavaClasspathContext{}, false
	}
	rel := strings.TrimPrefix(file, bestDir+"/")
	test := JavaTestSource(rel)
	for _, c := range contexts {
		if c.Dir != bestDir {
			continue
		}
		for _, r := range c.Roots {
			if strings.HasPrefix(file, r+"/") {
				return c, true
			}
		}
	}
	var main, tst, all *JavaClasspathContext
	for i := range contexts {
		c := &contexts[i]
		if c.Dir != bestDir {
			continue
		}
		switch c.Scope {
		case "test":
			tst = c
		case "main":
			main = c
		default:
			all = c
		}
	}
	switch {
	case all != nil:
		return *all, true
	case test && tst != nil:
		return *tst, true
	case main != nil:
		return *main, true
	case tst != nil:
		return *tst, true
	}
	return JavaClasspathContext{}, false
}

// JavaTestSource: a path, relative to its module or project, under a test
// source directory.
func JavaTestSource(rel string) bool {
	return strings.HasPrefix(rel, "src/test/") || strings.Contains(rel, "/src/test/") || strings.HasPrefix(rel, "test/")
}

// JavaContextOf is javaContextOf for readers of the recorded contexts.
func JavaContextOf(contexts []JavaClasspathContext, file string) (JavaClasspathContext, bool) {
	return javaContextOf(contexts, file)
}

var (
	pomSourceDirectory     = regexp.MustCompile(`<sourceDirectory>\s*([^<]+?)\s*</sourceDirectory>`)
	pomTestSourceDirectory = regexp.MustCompile(`<testSourceDirectory>\s*([^<]+?)\s*</testSourceDirectory>`)
	pomExecution           = regexp.MustCompile(`(?s)<execution>.*?</execution>`)
	pomSourcesBlock        = regexp.MustCompile(`(?s)<sources>(.*?)</sources>`)
	pomSourceEntry         = regexp.MustCompile(`<source>\s*([^<]+?)\s*</source>`)
)

// withMavenSourceRoots sets each main and test context's source roots from
// the module's pom: sourceDirectory and testSourceDirectory (inherited from
// the poms above it in the repository; Maven's defaults otherwise), and
// build-helper-maven-plugin's add-source and add-test-source roots.
func withMavenSourceRoots(root string, contexts []JavaClasspathContext) []JavaClasspathContext {
	for i := range contexts {
		c := &contexts[i]
		if c.Scope != "main" && c.Scope != "test" {
			continue
		}
		mainRoots, testRoots := mavenSourceRoots(root, c.Dir)
		roots := mainRoots
		if c.Scope == "test" {
			roots = testRoots
		}
		for _, r := range roots {
			c.Roots = append(c.Roots, path.Clean(path.Join(c.Dir, r)))
		}
	}
	return contexts
}

func mavenSourceRoots(root, dir string) (mainRoots, testRoots []string) {
	main, test := "", ""
	for d := dir; ; d = path.Dir(d) {
		if d == "." {
			d = ""
		}
		if b, err := regular.Read(filepath.Join(root, filepath.FromSlash(d), "pom.xml")); err == nil {
			text := string(b)
			if m := pomSourceDirectory.FindStringSubmatch(text); m != nil && main == "" {
				main = m[1]
			}
			if m := pomTestSourceDirectory.FindStringSubmatch(text); m != nil && test == "" {
				test = m[1]
			}
			if d == dir {
				for _, ex := range pomExecution.FindAllString(text, -1) {
					sources := pomSourcesBlock.FindStringSubmatch(ex)
					if sources == nil {
						continue
					}
					for _, m := range pomSourceEntry.FindAllStringSubmatch(sources[1], -1) {
						r := strings.TrimPrefix(strings.ReplaceAll(m[1], "${project.basedir}/", ""), "./")
						if strings.Contains(r, "${") {
							continue
						}
						switch {
						case strings.Contains(ex, "add-test-source"):
							testRoots = append(testRoots, r)
						case strings.Contains(ex, "add-source"):
							mainRoots = append(mainRoots, r)
						}
					}
				}
			}
		}
		if d == "" {
			break
		}
	}
	if main == "" {
		main = "src/main/java"
	}
	if test == "" {
		test = "src/test/java"
	}
	clean := func(r string) string {
		return strings.TrimSuffix(strings.TrimPrefix(strings.ReplaceAll(r, "${project.basedir}/", ""), "./"), "/")
	}
	mainRoots = append([]string{clean(main)}, mainRoots...)
	testRoots = append([]string{clean(test)}, testRoots...)
	if main == "src/main/java" {
		mainRoots = append(mainRoots, "src/main/kotlin")
	}
	if test == "src/test/java" {
		testRoots = append(testRoots, "src/test/kotlin")
	}
	return mainRoots, testRoots
}
