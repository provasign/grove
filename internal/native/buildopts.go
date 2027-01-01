package native

import (
	"context"
	"fmt"
	"github.com/provasign/grove/internal/regular"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

// BuildOptions is what a Maven or Gradle run is given beyond grove's own
// command line. A build that works in CI often needs both: a property its
// pom.xml does not set (<version>${revision}</version>), a settings file
// named on the command line, credentials its settings.xml reads from the
// environment. Neither applies in untrusted mode, where no build runs.
type BuildOptions struct {
	// MavenArgs come from the repository's own configuration (they give it
	// nothing .mvn/maven.config does not), so they are part of what an
	// index was built from: a change runs the Java pass again.
	MavenArgs []string
	// UserMavenArgs come from the person or the CI job running grove. They
	// are placed last, so they win over MavenArgs.
	UserMavenArgs []string
	// PassEnv names environment variables a build may read: a name, or a
	// pattern such as "REPO_*". It must come from the person running
	// grove and never from the repository: it says which secrets a build
	// the repository defines can see.
	PassEnv []string
}

var buildOptionsByRoot sync.Map

// SetBuildOptions records the options for the builds of root.
func SetBuildOptions(root string, o BuildOptions) {
	buildOptionsByRoot.Store(rootKey(root), o)
}

type buildOptionsKey struct{}

// withBuildOptions carries root's options to the builds run for it, those
// below the root included. GROVE_MAVEN_ARGS and GROVE_BUILD_ENV add to
// what the caller set.
func withBuildOptions(ctx context.Context, root string) context.Context {
	var o BuildOptions
	if v, ok := buildOptionsByRoot.Load(rootKey(root)); ok {
		o = v.(BuildOptions)
	}
	o.UserMavenArgs = append(slices.Clone(o.UserMavenArgs), SplitArgs(os.Getenv("GROVE_MAVEN_ARGS"))...)
	o.PassEnv = append(slices.Clone(o.PassEnv), SplitNames(os.Getenv("GROVE_BUILD_ENV"))...)
	return context.WithValue(ctx, buildOptionsKey{}, buildRun{o, filepath.Clean(root)})
}

type buildRun struct {
	BuildOptions
	root string
}

func buildRunOf(ctx context.Context) buildRun {
	r, _ := ctx.Value(buildOptionsKey{}).(buildRun)
	return r
}

// SplitArgs splits a command line at spaces outside quotes.
func SplitArgs(s string) []string {
	var out []string
	var b strings.Builder
	quote, open := rune(0), false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				b.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, open = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if b.Len() > 0 || open {
				out = append(out, b.String())
				b.Reset()
			}
			open = false
		default:
			b.WriteRune(r)
		}
	}
	if b.Len() > 0 || open {
		out = append(out, b.String())
	}
	return out
}

// SplitNames splits a list at commas and spaces.
func SplitNames(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' })
}

// userMavenArgs are the arguments every mvn run gets from outside grove,
// weakest first: MAVEN_ARGS (which Maven reads itself only from 3.9) and
// MAVEN_CLI_OPTS (the name GitLab's Maven template gives the arguments a
// pipeline puts on each mvn command), the repository's, the user's.
//
// An option that hides or reorders the log is dropped, because the
// classpath is read from it: quiet, a log file, parallel modules. So is a
// goal, which only a command line of its own can mean.
func (r buildRun) mavenArgs() []string {
	var in []string
	in = append(in, SplitArgs(os.Getenv("MAVEN_ARGS"))...)
	in = append(in, SplitArgs(os.Getenv("MAVEN_CLI_OPTS"))...)
	in = append(in, r.MavenArgs...)
	in = append(in, r.UserMavenArgs...)
	var out []string
	for i := 0; i < len(in); i++ {
		a := in[i]
		switch {
		case a == "-q" || a == "--quiet":
		case a == "-T" || a == "--threads" || a == "-l" || a == "--log-file":
			i++
		case strings.HasPrefix(a, "-T") || strings.HasPrefix(a, "--threads=") || strings.HasPrefix(a, "--log-file="):
		case mavenTakesValue[a]:
			out = append(out, a)
			if i+1 < len(in) {
				i++
				out = append(out, in[i])
			}
		case strings.HasPrefix(a, "-"):
			out = append(out, a)
		}
	}
	return out
}

// mavenArgsIn is mavenArgs for a build run in dir. A settings file named
// relative to the repository is named in full for a build below its root.
func (r buildRun) mavenArgsIn(dir string) []string {
	args := r.mavenArgs()
	for i := 1; i < len(args); i++ {
		switch args[i-1] {
		case "-s", "--settings", "-gs", "--global-settings", "-t", "--toolchains":
			if filepath.IsAbs(args[i]) || anyFile(dir, args[i]) || !anyFile(r.root, args[i]) {
				continue
			}
			args[i] = filepath.Join(r.root, args[i])
		}
	}
	return args
}

// mavenTakesValue are Maven's options whose value is the next argument.
var mavenTakesValue = map[string]bool{
	"-s": true, "--settings": true, "-gs": true, "--global-settings": true, "-t": true, "--toolchains": true, "-gt": true, "--global-toolchains": true,
	"-P": true, "--activate-profiles": true, "-D": true, "--define": true, "-pl": true, "--projects": true, "-rf": true, "--resume-from": true,
	"-b": true, "--builder": true, "-f": true, "--file": true, "-emp": true, "--encrypt-master-password": true, "-ep": true, "--encrypt-password": true,
	"-is": true, "--install-settings": true, "-ps": true, "--project-settings": true,
}

// buildToolEnv are the variables Maven and Gradle themselves read for how
// to run: JVM options (a proxy, a trust store), their home and caches.
// MAVEN_ARGS is not among them: its arguments are on the command line.
var buildToolEnv = map[string]bool{
	"MAVEN_OPTS": true, "MAVEN_HOME": true, "M2_HOME": true, "MAVEN_USER_HOME": true,
	"GRADLE_OPTS": true, "GRADLE_USER_HOME": true, "JAVA_OPTS": true, "JAVA_TOOL_OPTIONS": true,
}

// buildEnv is the environment of a Maven or Gradle run: the scrubbed one,
// the build tools' own variables, those the user's settings file names,
// and those the user allows (PassEnv).
func (r buildRun) buildEnv(j *jdk) []string {
	settings, _ := r.settingsEnv()
	out := j.env()
	for _, kv := range os.Environ() {
		name, value, ok := strings.Cut(kv, "=")
		// Set but empty is not set: Gradle takes an empty GRADLE_USER_HOME
		// for the project's own directory and writes its caches there.
		if !ok || name == "" || value == "" || envAllowlist[name] {
			continue
		}
		if buildToolEnv[name] || slices.Contains(settings, name) || r.passes(name) {
			out = append(out, kv)
		}
	}
	return out
}

func (r buildRun) passes(name string) bool {
	for _, p := range r.PassEnv {
		if ok, err := path.Match(p, name); err == nil && ok {
			return true
		}
	}
	return false
}

// passed lists the variables that are set and that PassEnv lets through.
func (r buildRun) passed() []string {
	var out []string
	for _, kv := range os.Environ() {
		if name, value, ok := strings.Cut(kv, "="); ok && value != "" && !envAllowlist[name] && r.passes(name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

var settingsEnvVar = regexp.MustCompile(`\$\{env\.([A-Za-z_][A-Za-z0-9_]*)\}`)

// settingsEnv lists the variables the Maven settings files of this run
// read (${env.NAME}). passed are those of a file outside the repository:
// the user wrote it to hand Maven exactly these. withheld are those only a
// settings file inside the repository names and PassEnv does not: the
// repository could name any secret there.
func (r buildRun) settingsEnv() (passed, withheld []string) {
	home, _ := os.UserHomeDir()
	files := []string{filepath.Join(home, ".m2", "settings.xml")}
	args := r.mavenArgs()
	if b, err := regular.Read(filepath.Join(r.root, ".mvn", "maven.config")); err == nil && r.root != "" {
		args = append(SplitArgs(string(b)), args...)
	}
	for i, a := range args {
		file := ""
		switch {
		case (a == "-s" || a == "--settings" || a == "-gs" || a == "--global-settings") && i+1 < len(args):
			file = args[i+1]
		case strings.HasPrefix(a, "--settings=") || strings.HasPrefix(a, "--global-settings="):
			_, file, _ = strings.Cut(a, "=")
		case strings.HasPrefix(a, "-s") && len(a) > 2 && !strings.HasPrefix(a, "-s="):
			file = a[2:]
		}
		if file == "" {
			continue
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(r.root, file)
		}
		files = append(files, file)
	}
	for _, f := range files {
		b, err := regular.Read(f)
		if err != nil {
			continue
		}
		inside := insideRoot(r.root, f)
		for _, m := range settingsEnvVar.FindAllStringSubmatch(string(b), -1) {
			name := m[1]
			switch {
			case !inside:
				passed = append(passed, name)
			case !r.passes(name) && !envAllowlist[name] && !buildToolEnv[name] && os.Getenv(name) != "":
				withheld = append(withheld, name)
			}
		}
	}
	withheld = slices.DeleteFunc(withheld, func(n string) bool { return slices.Contains(passed, n) })
	sort.Strings(withheld)
	return passed, slices.Compact(withheld)
}

// insideRoot reports whether file, links followed, is in the repository.
func insideRoot(root, file string) bool {
	if root == "" {
		return false
	}
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	within := func(r, f string) bool {
		rel, err := filepath.Rel(r, f)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	// Named inside or lying inside: a link in the repository to a file
	// outside is still the repository's choice.
	return within(filepath.Clean(root), filepath.Clean(file)) || within(real(root), real(file))
}

// withheldNote says which variables a build asked for and did not get.
func (r buildRun) withheldNote() string {
	_, names := r.settingsEnv()
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("the repository's Maven settings read %s from the environment, which grove passes to a build only when GROVE_BUILD_ENV names it", strings.Join(names, ", "))
}

// projectBuildConfig is the text of what the repository itself puts on
// every Maven run: its configured arguments and .mvn.
func projectBuildConfig(root string) string {
	var b strings.Builder
	if v, ok := buildOptionsByRoot.Load(rootKey(root)); ok {
		b.WriteString(strings.Join(v.(BuildOptions).MavenArgs, "\x00"))
	}
	for _, f := range []string{"maven.config", "jvm.config", "extensions.xml", "settings.xml"} {
		if c, err := regular.Read(filepath.Join(root, ".mvn", f)); err == nil {
			b.WriteString("\x01" + f + "\x00" + string(c))
		}
	}
	return b.String()
}
