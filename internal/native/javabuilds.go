package native

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/manifest"
)

// NoJDKNote is the classpath record's note when no JDK is installed:
// neither javac nor Maven or Gradle can run.
const NoJDKNote = "no JDK 11 or later found (JAVA_HOME, PATH, /usr/libexec/java_home, Homebrew openjdk), so neither javac nor the build tool ran: install a JDK and index again"

// maxNestedBuilds bounds the builds below the root that are run when the
// root's own build does not include them.
const maxNestedBuilds = 6

// withNestedBuilds adds the classpath of each build below root that the
// root's build does not include: a pom.xml that is no module of the root
// pom (a service with its own build beside others), a Gradle build with
// its own settings file, or any Maven or Gradle build when the root has
// none. Each is asked as the root's is; its contexts are recorded under
// its directory. Test fixtures and build output are not builds.
func withNestedBuilds(ctx context.Context, j *jdk, root, tmp, cp, note string, contexts []JavaClasspathContext) (string, string, []JavaClasspathContext) {
	rootBuild := anyFile(root, "pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts")
	covered := map[string]bool{}
	var gradleRoots []string // a Gradle build includes the build files below it
	if rootBuild {
		covered[""] = true
		if anyFile(root, "pom.xml") {
			for _, d := range mavenModuleDirs(root) {
				covered[d] = true
			}
		} else {
			gradleRoots = append(gradleRoots, "")
		}
	}
	for _, c := range contexts {
		covered[c.Dir] = true
	}
	under := func(d string, roots []string) bool {
		for _, r := range roots {
			if r == "" || d == r || strings.HasPrefix(d, r+"/") {
				return true
			}
		}
		return false
	}
	var dirs []string
	for _, abs := range manifest.RepositoryManifestDirs(root) {
		if rel, err := filepath.Rel(root, abs); err == nil && rel != "." {
			dirs = append(dirs, filepath.ToSlash(rel))
		}
	}
	sort.Slice(dirs, func(a, b int) bool {
		if da, db := strings.Count(dirs[a], "/"), strings.Count(dirs[b], "/"); da != db {
			return da < db
		}
		return dirs[a] < dirs[b]
	})
	var notes, skipped []string
	ran := 0
	for _, d := range dirs {
		abs := filepath.Join(root, filepath.FromSlash(d))
		maven := anyFile(abs, "pom.xml")
		gradle := !maven && anyFile(abs, "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts")
		switch {
		case covered[d] || (!maven && !gradle):
			continue
		case gradle && under(d, gradleRoots) && !anyFile(abs, "settings.gradle", "settings.gradle.kts"):
			continue // a project of the Gradle build above it
		case buildIsTestData(d) || !holdsJVMSource(abs):
			continue
		}
		if ran == maxNestedBuilds {
			skipped = append(skipped, d)
			continue
		}
		ran++
		sub := filepath.Join(tmp, "nested-"+strconv.Itoa(ran))
		if err := os.MkdirAll(sub, 0o700); err != nil {
			continue
		}
		subCP, subNote, subContexts := buildClasspathAt(ctx, j, abs, sub)
		covered[d] = true
		if maven {
			for _, m := range mavenModuleDirs(abs) {
				covered[path.Join(d, m)] = true
			}
		} else {
			gradleRoots = append(gradleRoots, d)
		}
		for _, c := range subContexts {
			c.Dir = path.Join(d, c.Dir)
			covered[c.Dir] = true
			for i, r := range c.Roots {
				c.Roots[i] = path.Join(d, r)
			}
			for i, e := range c.Edges {
				c.Edges[i].From, c.Edges[i].To = nestedNode(d, e.From), nestedNode(d, e.To)
			}
			contexts = append(contexts, c)
		}
		if subCP != "" {
			cp = strings.TrimPrefix(cp+string(os.PathListSeparator)+subCP, string(os.PathListSeparator))
		}
		if subNote == "" {
			subNote = failedContextsNote(subContexts)
		}
		if subNote != "" {
			notes = append(notes, d+": "+subNote)
		}
	}
	if ran == 0 && len(skipped) == 0 {
		return cp, note, contexts
	}
	if !rootBuild {
		note = "" // "no Maven or Gradle build found": the builds are below the root
	}
	if len(skipped) > 0 {
		notes = append(notes, strconv.Itoa(len(skipped))+" more build(s) below the root were not asked for a classpath ("+strings.Join(skipped, ", ")+")")
	}
	if len(notes) > 0 {
		note = strings.TrimPrefix(note+"; "+strings.Join(notes, "; "), "; ")
	}
	return normalizeClasspath(cp), note, contexts
}

// nestedNode moves a Gradle project node ("p:<dir>") under the nested
// build's directory.
func nestedNode(dir, node string) string {
	if p, ok := strings.CutPrefix(node, "p:"); ok && !strings.HasPrefix(p, ":") && !filepath.IsAbs(p) {
		return "p:" + path.Join(dir, p)
	}
	return node
}

// failedContextsNote says which build contexts the build tool could not
// resolve: their packages are not on the classpath.
func failedContextsNote(contexts []JavaClasspathContext) string {
	var failed []string
	first := ""
	seen := map[string]bool{}
	for _, c := range contexts {
		if c.Failed == "" || seen[c.Dir] {
			continue
		}
		seen[c.Dir] = true
		name := c.Dir
		if name == "" {
			name = "the root build"
		}
		failed = append(failed, name)
		if first == "" {
			first = strings.Join(strings.Fields(c.Failed), " ")
		}
	}
	if len(failed) == 0 {
		return ""
	}
	sort.Strings(failed)
	if len(failed) > 5 {
		failed = append(failed[:5], "and "+strconv.Itoa(len(failed)-5)+" more")
	}
	if len(first) > 200 {
		first = first[:200]
	}
	return "the build tool could not resolve the classpath of " + strings.Join(failed, ", ") + " (" + first + ")"
}

// holdsJVMSource: a Java, Kotlin, Scala or Groovy source file is under dir.
func holdsJVMSource(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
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
		switch filepath.Ext(d.Name()) {
		case ".java", ".kt", ".scala", ".groovy":
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// buildIsTestData: a build file under a test source tree or a resources
// directory is data a test or a plugin reads, not a build of the project.
func buildIsTestData(rel string) bool {
	segs := strings.Split(rel, "/")
	for i, s := range segs {
		switch s {
		case "resources", "testdata":
			return true
		case "test", "it", "tests":
			if i > 0 && segs[i-1] == "src" {
				return true
			}
		}
	}
	return false
}

// RecordNoJDK records, for a repository with Java source and no JDK, why
// there is no classpath. The Java pass does not run at all when neither a
// JDK nor a build tool is found, and it is what writes the record.
func RecordNoJDK(root string) {
	if findJDK() == nil {
		recordNoJDK(root)
	}
}

func recordNoJDK(root string) { writeJavaClasspathUsed(root, "", NoJDKNote, "", nil) }
