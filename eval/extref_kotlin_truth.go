package eval

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/provasign/grove/internal/ktrefs"
	"github.com/provasign/grove/internal/native"
	"github.com/provasign/grove/pkg/grove"
)

// Kotlin library-reference truth from bytecode: kotlinc compiles the
// repository's main sources against the classpath grove recorded for it,
// and every call, constructor call and field access whose owner is a class
// on that classpath is a reference, at the line the LineNumberTable gives.
// Owners are normalized to the declaring class, as javac's keys name it
// (bytecode names the receiver's static type). A member declared on a JDK
// supertype is the platform's, not the library's, and is left out.
//
// Bytecode holds no type mentions (a parameter's type, an annotation), so
// this scores member references only; grove's type keys are left out of
// precision as well. Code a library function inlines carries line numbers
// past the end of the file (kotlinc's SMAP) and is left out.

// KotlinRefScore is the member-reference score of one repository.
type KotlinRefScore struct {
	Repo      string   `json:"repo"`
	Files     int      `json:"files"`
	Truth     int      `json:"truth"`
	Recorded  int      `json:"recorded"`
	Matched   int      `json:"matched"`
	Precision float64  `json:"precision"`
	Recall    float64  `json:"recall"`
	Missing   []string `json:"missing,omitempty"`
	Extra     []string `json:"extra,omitempty"`
}

// ScoreKotlinRefs indexes root and scores its Kotlin library references.
func ScoreKotlinRefs(ctx context.Context, root string) (KotlinRefScore, error) {
	score := KotlinRefScore{Repo: filepath.Base(root)}
	eng, err := grove.Open(ctx, grove.Config{RepoRoot: root, OneShot: true})
	if err != nil {
		return score, err
	}
	if _, err := eng.Index(ctx, root); err != nil {
		eng.Close()
		return score, err
	}
	if err := eng.Close(); err != nil {
		return score, err
	}
	var used native.JavaClasspathUsed
	b, err := os.ReadFile(filepath.Join(root, ".grove", native.JavaClasspathUsedFile))
	if err != nil {
		return score, fmt.Errorf("no recorded classpath: %w", err)
	}
	if err := json.Unmarshal(b, &used); err != nil {
		return score, err
	}
	if len(used.Classpath) == 0 {
		return score, fmt.Errorf("the recorded classpath is empty: %s", used.Note)
	}
	finder := native.NewJVMClassFinder(used.Classpath)
	defer finder.Close()

	var sources []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() && (d.Name() == ".grove" || d.Name() == "build" || d.Name() == "target" || strings.HasPrefix(d.Name(), ".") && rel != ".") {
			return filepath.SkipDir
		}
		r := filepath.ToSlash(rel)
		if !d.IsDir() && strings.HasSuffix(p, ".kt") && (strings.HasPrefix(r, "src/main/") || strings.Contains(r, "/src/main/")) {
			sources = append(sources, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(sources)
	score.Files = len(sources)
	truth, err := kotlinBytecodeRefs(ctx, root, sources, used.Classpath, finder)
	if err != nil {
		return score, err
	}
	r, err := grove.OpenReader(root)
	if err != nil {
		return score, err
	}
	refs, err := r.AllExternalRefs(ctx)
	r.Close()
	if err != nil {
		return score, err
	}
	inScope := map[string]bool{}
	for _, s := range sources {
		inScope[s] = true
	}
	got := map[string]bool{}
	for _, ref := range refs {
		if !inScope[ref.File] || !strings.HasPrefix(ref.Key, "jvm:") || kotlinTypeKey(ref.Key, finder) {
			continue
		}
		got[fmt.Sprintf("%s %s:%d", ref.Key, ref.File, ref.Line)] = true
	}
	score.Truth, score.Recorded = len(truth), len(got)
	for t := range truth {
		if got[t] {
			score.Matched++
		} else {
			score.Missing = append(score.Missing, t)
		}
	}
	for g := range got {
		if !truth[g] {
			score.Extra = append(score.Extra, g)
		}
	}
	sort.Strings(score.Missing)
	sort.Strings(score.Extra)
	score.Precision = share(score.Matched, score.Recorded)
	score.Recall = share(score.Matched, score.Truth)
	return score, nil
}

// kotlinTypeKey: the key names a class (jvm:a.b#Outer.Inner), not a member.
func kotlinTypeKey(key string, finder *native.JVMClassFinder) bool {
	pkg, name, _ := strings.Cut(strings.TrimPrefix(key, "jvm:"), "#")
	return finder.Has(strings.ReplaceAll(pkg, ".", "/") + "/" + strings.ReplaceAll(name, ".", "$"))
}

var (
	javapCompiledRe = regexp.MustCompile(`^Compiled from "([^"]+)"`)
	javapClassRe    = regexp.MustCompile(`^(?:\S.*\s)?(?:class|interface|enum) ([\w.$]+)`)
	javapInsnRe     = regexp.MustCompile(`^\s+(\d+): (invoke\w+|(?:get|put)(?:field|static))\s+#\d+.*// (Method|InterfaceMethod|Field) (.+?):`)
	javapLineNumRe  = regexp.MustCompile(`^\s+line (\d+): (\d+)`)
	ktPackageRe     = regexp.MustCompile(`(?m)^\s*package\s+([\w.]+)`)
)

// kotlinBytecodeRefs compiles the sources and lists "key file:line" for
// every library member reference.
func kotlinBytecodeRefs(ctx context.Context, root string, sources, classpath []string, finder *native.JVMClassFinder) (map[string]bool, error) {
	kotlinc, err := exec.LookPath("kotlinc")
	if err != nil {
		return nil, err
	}
	javap := "javap"
	if h := native.JDKHome(); h != "" {
		javap = filepath.Join(h, "bin", "javap")
	}
	out, err := os.MkdirTemp("", "grove-kt-truth-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(out)
	args := []string{"-nowarn", "-cp", strings.Join(classpath, string(os.PathListSeparator)), "-d", out}
	byPkgFile := map[string]string{} // "pkg/File.kt" -> repo-relative path
	lines := map[string]int{}
	for _, s := range sources {
		args = append(args, filepath.Join(root, filepath.FromSlash(s)))
		b, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(s)))
		pkg := ""
		if m := ktPackageRe.FindSubmatch(b); m != nil {
			pkg = string(m[1])
		}
		byPkgFile[pkg+"/"+filepath.Base(s)] = s
		lines[s] = strings.Count(string(b), "\n") + 1
	}
	// kotlinx.serialization generates serializer() at compile time: the
	// plugin kotlinc ships.
	if real, err := filepath.EvalSymlinks(kotlinc); err == nil {
		plugin := filepath.Join(filepath.Dir(real), "..", "libexec", "lib", "kotlinx-serialization-compiler-plugin.jar")
		if _, err := os.Stat(plugin); err == nil {
			args = append([]string{"-Xplugin=" + plugin}, args...)
		}
	}
	cmd := exec.CommandContext(ctx, kotlinc, args...)
	cmd.Env = append(os.Environ(), "JAVA_OPTS=-Xmx6g")
	if msg, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("kotlinc: %v\n%s", err, firstN(string(msg), 40))
	}
	var classes []string
	_ = filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".class") {
			classes = append(classes, p)
		}
		return nil
	})
	sort.Strings(classes)
	truth := map[string]bool{}
	for start := 0; start < len(classes); start += 200 {
		batch := classes[start:min(start+200, len(classes))]
		dump, err := exec.CommandContext(ctx, javap, append([]string{"-c", "-l", "-p"}, batch...)...).Output()
		if err != nil {
			return nil, fmt.Errorf("javap: %w", err)
		}
		readJavapRefs(string(dump), byPkgFile, lines, finder, truth)
	}
	return truth, nil
}

type javapRef struct {
	pc           int
	owner, name  string
	method, ctor bool
}

func readJavapRefs(dump string, byPkgFile map[string]string, lines map[string]int, finder *native.JVMClassFinder, truth map[string]bool) {
	var compiled, file string
	generatedClass, generatedMethod := false, false
	var insns []javapRef
	var table [][2]int // (pc, line)
	flush := func() {
		if file != "" && !generatedClass && !generatedMethod {
			sort.Slice(table, func(i, j int) bool { return table[i][0] < table[j][0] })
			for _, in := range insns {
				line := 0
				for _, t := range table {
					if t[0] <= in.pc {
						line = t[1]
					}
				}
				if line <= 0 || line > lines[file] {
					continue // inlined from a library
				}
				if key, ok := kotlinRefKey(in, finder); ok {
					truth[fmt.Sprintf("%s %s:%d", key, file, line)] = true
				}
			}
		}
		insns, table = nil, nil
	}
	sc := bufio.NewScanner(strings.NewReader(dump))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		if m := javapCompiledRe.FindStringSubmatch(line); m != nil {
			flush()
			compiled = m[1]
			continue
		}
		if m := javapClassRe.FindStringSubmatch(line); m != nil && !strings.HasPrefix(line, " ") {
			flush()
			cls := m[1]
			pkg := ""
			if i := strings.LastIndexByte(cls, '.'); i >= 0 {
				pkg = cls[:i]
			}
			file = byPkgFile[pkg+"/"+compiled]
			// Code a compiler plugin writes (kotlinx.serialization's
			// serializers) names nothing the source does.
			generatedClass = strings.Contains(cls, "$$serializer")
			generatedMethod = false
			continue
		}
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.TrimSpace(line) != "" {
			flush() // a member's header
			generatedMethod = strings.Contains(line, "write$Self") || strings.Contains(line, "childSerializers") ||
				strings.Contains(line, " serializer(") || strings.Contains(line, "SerializationConstructorMarker")
			continue
		}
		if m := javapLineNumRe.FindStringSubmatch(line); m != nil {
			var pc, ln int
			fmt.Sscanf(m[1], "%d", &ln)
			fmt.Sscanf(m[2], "%d", &pc)
			table = append(table, [2]int{pc, ln})
			continue
		}
		if m := javapInsnRe.FindStringSubmatch(line); m != nil {
			ref := m[4]
			i := strings.LastIndexByte(ref, '.')
			if i < 0 {
				continue // the class's own member
			}
			var pc int
			fmt.Sscanf(m[1], "%d", &pc)
			name := strings.Trim(ref[i+1:], `"`)
			insns = append(insns, javapRef{pc: pc, owner: ref[:i], name: name, method: m[3] != "Field", ctor: name == "<init>"})
		}
	}
	flush()
}

// kotlinRefKey: javac's key for a library member reference, or false when
// the owner is not on the classpath (the project's own, or the JDK's).
func kotlinRefKey(in javapRef, finder *native.JVMClassFinder) (string, bool) {
	if strings.HasPrefix(in.owner, "[") || !finder.Has(in.owner) || strings.HasPrefix(in.name, "access$") ||
		strings.Contains(in.name, "-") || !in.method && (in.name == "INSTANCE" || in.name == "Companion") {
		// An array, the project's or the JDK's class, a synthetic accessor,
		// a value class's mangled member, or the field behind an object or
		// a companion, which the source names as the object.
		return "", false
	}
	if !in.method && finder.Has(in.owner+"$"+in.name) {
		return "", false // a named companion object's field (Json.Default)
	}
	if strings.HasPrefix(in.owner, "kotlinx/serialization/internal/") {
		return "", false // called only by the serialization plugin's generated code
	}
	owner, name := in.owner, strings.TrimSuffix(in.name, "$default")
	if in.ctor {
		s := owner[strings.LastIndexByte(owner, '/')+1:]
		name = s[strings.LastIndexByte(s, '$')+1:]
	} else {
		decl, ok := finder.DeclaringClass(owner, name, in.method)
		if !ok {
			return "", false // declared on a JDK supertype
		}
		owner = decl
	}
	i := strings.LastIndexByte(owner, '/')
	if i < 0 || ktrefs.Platform(strings.ReplaceAll(owner[:i], "/", ".")) {
		return "", false // Kotlin's standard library is the platform, as the JDK is
	}
	if strings.HasSuffix(owner[i+1:], "Kt") && !strings.Contains(owner[i+1:], "$") {
		// A file facade: a top-level function or extension is keyed as
		// its declaration is, pkg#name (a property by its own name).
		if p, ok := strings.CutPrefix(name, "get"); ok && p != "" && in.method && p[0] >= 'A' && p[0] <= 'Z' {
			name = strings.ToLower(p[:1]) + p[1:]
		}
		return "jvm:" + strings.ReplaceAll(owner[:i], "/", ".") + "#" + name, true
	}
	return "jvm:" + strings.ReplaceAll(owner[:i], "/", ".") + "#" + strings.ReplaceAll(owner[i+1:], "$", ".") + "." + name, true
}

func firstN(s string, n int) string {
	ls := strings.SplitN(s, "\n", n+1)
	if len(ls) > n {
		ls = ls[:n]
	}
	return strings.Join(ls, "\n")
}
