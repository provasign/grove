package native

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func writeBuildFile(t *testing.T, root, rel, text string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// clearMavenEnv isolates a test from the machine's own Maven setup.
func clearMavenEnv(t *testing.T) (home string) {
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, k := range []string{"MAVEN_ARGS", "MAVEN_CLI_OPTS", "MAVEN_OPTS", "GROVE_MAVEN_ARGS", "GROVE_BUILD_ENV"} {
		t.Setenv(k, "")
	}
	return home
}

func TestSplitArgs(t *testing.T) {
	got := SplitArgs(`-s "ci dir/settings.xml"  -Da='b c' -Dempty="" ''`)
	if want := []string{"-s", "ci dir/settings.xml", "-Da=b c", "-Dempty=", ""}; !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

func TestMavenArgsFromOutside(t *testing.T) {
	clearMavenEnv(t)
	root := t.TempDir()
	t.Setenv("MAVEN_ARGS", "-Dfrom=env -q -T 1C")
	t.Setenv("MAVEN_CLI_OPTS", "--batch-mode -s .mvn/settings.xml -l build.log clean install")
	SetBuildOptions(root, BuildOptions{MavenArgs: []string{"-Drevision=local", "-T4"}, UserMavenArgs: []string{"-Drevision=user"}})
	t.Setenv("GROVE_MAVEN_ARGS", "-P ci")
	run := buildRunOf(withBuildOptions(context.Background(), root))
	want := "-Dfrom=env --batch-mode -s .mvn/settings.xml -Drevision=local -Drevision=user -P ci"
	if got := strings.Join(run.mavenArgs(), " "); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	// A build below the root still finds the root's settings file.
	settings := writeBuildFile(t, root, ".mvn/settings.xml", "<settings/>")
	writeBuildFile(t, root, "svc/pom.xml", "<project/>")
	if got := run.mavenArgsIn(filepath.Join(root, "svc")); !slices.Contains(got, settings) {
		t.Fatalf("nested: %q", got)
	}
	if got := run.mavenArgsIn(root); !slices.Contains(got, ".mvn/settings.xml") {
		t.Fatalf("root: %q", got)
	}
}

// A build gets what the user's own settings file reads and what the user
// allows, not what a settings file in the repository asks for.
func TestBuildEnv(t *testing.T) {
	home := clearMavenEnv(t)
	root := t.TempDir()
	for k, v := range map[string]string{"REPO_USER": "u", "REPO_TOKEN": "tok", "CLOUD_SECRET": "s", "ALLOWED_ONE": "1", "OTHER_SECRET": "o",
		"MAVEN_OPTS": "-Xmx1g", "GRADLE_USER_HOME": "/g", "GRADLE_OPTS": "", "ALLOWED_EMPTY": ""} {
		t.Setenv(k, v)
	}
	writeBuildFile(t, home, ".m2/settings.xml", "<username>${env.REPO_USER}</username><password>${env.REPO_TOKEN}</password>")
	writeBuildFile(t, root, ".mvn/settings.xml", "<a>${env.CLOUD_SECRET}</a><b>${env.ALLOWED_ONE}</b><c>${env.REPO_USER}</c><d>${env.NOT_SET_ANYWHERE}</d>")
	writeBuildFile(t, root, ".mvn/maven.config", "-s .mvn/settings.xml\n")
	SetBuildOptions(root, BuildOptions{PassEnv: []string{"ALLOWED_*"}})
	run := buildRunOf(withBuildOptions(context.Background(), root))
	env := run.buildEnv(&jdk{home: "/jdk"})
	for _, want := range []string{"REPO_USER=u", "REPO_TOKEN=tok", "ALLOWED_ONE=1", "MAVEN_OPTS=-Xmx1g", "GRADLE_USER_HOME=/g"} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "GRADLE_OPTS=") || strings.HasPrefix(kv, "ALLOWED_EMPTY=") {
			t.Errorf("a variable that is set but empty was passed: %q", kv)
		}
		if strings.HasPrefix(kv, "CLOUD_SECRET=") || strings.HasPrefix(kv, "OTHER_SECRET=") {
			t.Errorf("a build must not see %s", kv)
		}
	}
	if note := run.withheldNote(); !strings.Contains(note, "read CLOUD_SECRET from") {
		t.Errorf("note: %q", note)
	}
	// javac itself, and every other analyzer, still gets none of them.
	for _, kv := range (&jdk{home: "/jdk"}).env() {
		if strings.HasPrefix(kv, "REPO_") || strings.HasPrefix(kv, "MAVEN_OPTS") {
			t.Errorf("scrubbed environment holds %s", kv)
		}
	}
}

// The arguments and variables reach mvn, and a changed argument asks again.
func TestMavenRunsWithTheOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in for mvn")
	}
	clearMavenEnv(t)
	root, bin := t.TempDir(), t.TempDir()
	writeBuildFile(t, root, "pom.xml", "<project><artifactId>app</artifactId><version>${revision}</version></project>")
	log := filepath.Join(bin, "log")
	script := "#!/bin/sh\necho \"$* user=$REPO_USER\" >> '" + log + "'\n" +
		"echo '[INFO] --- dependency:3.6.1:build-classpath (default-cli) @ app ---'\necho '[INFO] Dependencies classpath:'\necho '" + root + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "mvn"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REPO_USER", "ci")
	j := &jdk{home: fakeJDK(t, "21")}
	run := func(arg string) string {
		t.Helper()
		_ = os.Remove(log)
		SetBuildOptions(root, BuildOptions{MavenArgs: []string{arg}, PassEnv: []string{"REPO_USER"}})
		if cp, note := javacClasspathCached(context.Background(), j, root, t.TempDir()); cp != root || note != "" {
			t.Fatalf("classpath %q note %q", cp, note)
		}
		b, _ := os.ReadFile(log)
		return string(b)
	}
	if got := run("-Drevision=1"); !strings.HasSuffix(strings.TrimSpace(got), "-Drevision=1 user=ci") {
		t.Fatalf("mvn ran as %q", got)
	}
	if got := run("-Drevision=1"); got != "" {
		t.Fatalf("unchanged, ran again: %q", got)
	}
	if got := run("-Drevision=2"); !strings.Contains(got, "-Drevision=2") {
		t.Fatalf("changed, not run again: %q", got)
	}
	in := ExternalCompilerInputs(root, nil)[javaBuildInput]
	SetBuildOptions(root, BuildOptions{MavenArgs: []string{"-Drevision=2"}, UserMavenArgs: []string{"-Dsha=abc"}})
	if in == "" || ExternalCompilerInputs(root, nil)[javaBuildInput] != in {
		t.Error("only the repository's own arguments may be part of what the index was built from")
	}
}
