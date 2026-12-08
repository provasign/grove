package grove

import (
	"archive/zip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/native"
)

// mavenArtifact compiles srcs (path -> Java source) and installs the jar
// and a minimal pom into a file-based Maven repository at repo, as
// group:artifact:version. Real class files: javac must resolve them.
func mavenArtifact(t *testing.T, repo, group, artifact, version string, srcs map[string]string) string {
	t.Helper()
	home := native.JDKHome()
	if home == "" {
		t.Skip("no JDK")
	}
	src, classes := t.TempDir(), t.TempDir()
	var files []string
	for p, body := range srcs {
		full := filepath.Join(src, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, full)
	}
	javac := filepath.Join(home, "bin", "javac")
	if runtime.GOOS == "windows" {
		javac += ".exe"
	}
	cmd := exec.Command(javac, append([]string{"--release", "11", "-d", classes}, files...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	dir := filepath.Join(repo, filepath.FromSlash(strings.ReplaceAll(group, ".", "/")), artifact, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	jar := filepath.Join(dir, artifact+"-"+version+".jar")
	f, err := os.Create(jar)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	var entries []string
	filepath.Walk(classes, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			entries = append(entries, p)
		}
		return nil
	})
	sort.Strings(entries)
	for _, p := range entries {
		rel, _ := filepath.Rel(classes, p)
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		w.Write(b)
	}
	w, _ := zw.Create("META-INF/maven/" + group + "/" + artifact + "/pom.properties")
	w.Write([]byte("groupId=" + group + "\nartifactId=" + artifact + "\nversion=" + version + "\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	pom := "<project><modelVersion>4.0.0</modelVersion><groupId>" + group + "</groupId><artifactId>" + artifact +
		"</artifactId><version>" + version + "</version><packaging>jar</packaging></project>\n"
	if err := os.WriteFile(filepath.Join(dir, artifact+"-"+version+".pom"), []byte(pom), 0o644); err != nil {
		t.Fatal(err)
	}
	return jar
}

// findGradle returns a gradle executable: GROVE_TEST_GRADLE, gradle on
// PATH, or the newest distribution in the Gradle wrapper cache.
func findGradle(t *testing.T) string {
	t.Helper()
	if g := os.Getenv("GROVE_TEST_GRADLE"); g != "" {
		return g
	}
	if g, err := exec.LookPath("gradle"); err == nil {
		return g
	}
	home, _ := os.UserHomeDir()
	matches, _ := filepath.Glob(filepath.Join(home, ".gradle", "wrapper", "dists", "gradle-*-bin", "*", "gradle-*", "bin", "gradle"))
	var best string
	bestV := []int{}
	for _, m := range matches {
		v := versionParts(strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(m))), "gradle-"))
		if len(v) > 0 && v[0] >= 8 && lessVersion(bestV, v) {
			best, bestV = m, v
		}
	}
	if best == "" {
		t.Skip("no gradle (set GROVE_TEST_GRADLE)")
	}
	return best
}

func versionParts(s string) []int {
	var out []int
	for _, p := range strings.Split(s, ".") {
		n := 0
		for _, r := range p {
			if r < '0' || r > '9' {
				return nil
			}
			n = n*10 + int(r-'0')
		}
		out = append(out, n)
	}
	return out
}

func lessVersion(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// onPath puts the directory of exe first on PATH for the test.
func onPath(t *testing.T, exe string) {
	t.Setenv("PATH", filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH"))
}
