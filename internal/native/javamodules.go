package native

import (
	"encoding/xml"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// javaModules says which of the repository's source directories each of them
// is compiled with, read from the build files (Maven's pom.xml, Gradle's
// project dependencies).
//
// Two modules can declare the same class. Which one a third module means is
// written in its build file and nowhere else: by path or by the alphabet, a
// module that depends on beta was linked to alpha's copy.
type javaModules struct {
	root    string
	byDir   map[string]*javaModule // nil value: no build file there
	list    []*javaModule
	named   map[string][]*javaModule // Maven's artifact, or ":" and the last part of a Gradle path
	sources map[*javaModule][]string
	seen    map[string][]string
}

type javaModule struct {
	dir      string // "" is the repository's root
	maven    bool
	artifact string
	parent   string // the parent's artifact
	deps     []javaModuleDep

	needs  []javaModuleNeed // deps and the parents', found in the repository
	looked bool
}

type javaModuleNeed struct {
	javaModuleDep
	mod *javaModule
}

type javaModuleDep struct {
	artifact string // Maven
	project  string // Gradle: ":a:b"
	testOnly bool   // for this module's tests
	ends     bool   // not handed on to modules that depend on this one
	tests    bool   // the module's tests, not (only) its main classes
}

func newJavaModules(root string, roots []string) *javaModules {
	m := &javaModules{root: root, byDir: map[string]*javaModule{}, named: map[string][]*javaModule{}, sources: map[*javaModule][]string{}, seen: map[string][]string{}}
	roots = append([]string(nil), roots...)
	sort.Strings(roots)
	for _, r := range roots {
		// Every build file on the way up: a parent's dependencies are its
		// modules' too.
		for d := r; ; d = path.Dir(d) {
			if d == "." {
				d = ""
			}
			m.read(d)
			if d == "" {
				break
			}
		}
		if mod := m.of(r); mod != nil {
			m.sources[mod] = append(m.sources[mod], r)
		}
	}
	sort.Slice(m.list, func(i, j int) bool { return m.list[i].dir < m.list[j].dir })
	for _, mod := range m.list {
		name := mod.artifact
		if !mod.maven {
			name = ":" + path.Base(gradlePlain(mod.dir))
		}
		m.named[name] = append(m.named[name], mod)
	}
	return m
}

func (m *javaModules) of(root string) *javaModule {
	for d := root; ; d = path.Dir(d) {
		if d == "." {
			d = ""
		}
		if mod := m.byDir[d]; mod != nil {
			return mod
		}
		if d == "" {
			return nil
		}
	}
}

func (m *javaModules) read(dir string) {
	if _, done := m.byDir[dir]; done {
		return
	}
	m.byDir[dir] = nil
	file := func(name string) []byte {
		data, _ := osReadFile(filepath.Join(m.root, filepath.FromSlash(dir), name))
		return data
	}
	var mod *javaModule
	if data := file("pom.xml"); len(data) > 0 {
		var modules []string
		if mod, modules = readMavenModule(data); mod != nil {
			mod.dir = dir
			m.byDir[dir] = mod
			m.list = append(m.list, mod)
			// A module without Java of its own can still hand on others.
			for _, sub := range modules {
				d := path.Join(dir, strings.TrimSuffix(filepath.ToSlash(sub), "/pom.xml"))
				if d != ".." && !strings.HasPrefix(d, "../") && !strings.HasPrefix(d, "/") {
					m.read(d)
				}
			}
			return
		}
	}
	for _, name := range []string{"build.gradle", "build.gradle.kts"} {
		if data := file(name); len(data) > 0 {
			mod = &javaModule{dir: dir, deps: readGradleProjects(string(data))}
			m.byDir[dir] = mod
			m.list = append(m.list, mod)
			return
		}
	}
}

func readMavenModule(data []byte) (*javaModule, []string) {
	type dependency struct {
		Artifact   string `xml:"artifactId"`
		Type       string `xml:"type"`
		Classifier string `xml:"classifier"`
		Scope      string `xml:"scope"`
		Optional   string `xml:"optional"`
	}
	var pom struct {
		XMLName xml.Name `xml:"project"`
		ID      string   `xml:"artifactId"`
		Parent  struct {
			ID string `xml:"artifactId"`
		} `xml:"parent"`
		Modules      []string     `xml:"modules>module"`
		Dependencies []dependency `xml:"dependencies>dependency"`
		Profiles     []struct {
			Modules      []string     `xml:"modules>module"`
			Dependencies []dependency `xml:"dependencies>dependency"`
		} `xml:"profiles>profile"`
	}
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	// Names of modules are ASCII whatever the file's encoding.
	dec.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	if dec.Decode(&pom) != nil {
		return nil, nil
	}
	mod := &javaModule{maven: true, artifact: strings.TrimSpace(pom.ID), parent: strings.TrimSpace(pom.Parent.ID)}
	add := func(list []dependency) {
		for _, d := range list {
			scope := strings.TrimSpace(d.Scope)
			mod.deps = append(mod.deps, javaModuleDep{
				artifact: strings.TrimSpace(d.Artifact),
				testOnly: scope == "test",
				ends:     scope == "test" || scope == "provided" || strings.TrimSpace(d.Optional) == "true",
				tests:    strings.TrimSpace(d.Type) == "test-jar" || strings.TrimSpace(d.Classifier) == "tests",
			})
		}
	}
	add(pom.Dependencies)
	modules := pom.Modules
	for _, p := range pom.Profiles {
		add(p.Dependencies)
		modules = append(modules, p.Modules...)
	}
	for i := range modules {
		modules[i] = strings.TrimSpace(modules[i])
	}
	return mod, modules
}

var (
	// implementation(project(":a:b")), testImplementation project(path: ':a', configuration: 'tests'),
	// compileOnly project(path: xpackModule('core'))
	gradleProjectDep = regexp.MustCompile(`(?m)^[ \t]*["']?(\w+)["']?[ \t(]+(?:[\w.]+\()*project\s*\(\s*(?:path\s*[:=]\s*)?(?:\w+\(\s*)?["']([^"']+)["'](.*)$`)
	// implementation(projects.a.b)
	gradleAccessor = regexp.MustCompile(`(?m)^[ \t]*["']?(\w+)["']?[ \t(]+(?:[\w.]+\()*projects\.([\w.]+)(.*)$`)
	gradleComment  = regexp.MustCompile(`(?s:/\*.*?\*/)|(?m:^[ \t]*//.*$)`)
)

func readGradleProjects(text string) []javaModuleDep {
	text = gradleComment.ReplaceAllString(text, "")
	type found struct {
		at  int
		dep javaModuleDep
	}
	var all []found
	add := func(at int, conf, project, rest string) {
		lower := strings.ToLower(conf)
		all = append(all, found{at, javaModuleDep{
			project:  project,
			testOnly: strings.HasPrefix(lower, "test") || strings.Contains(lower, "testimplementation"),
			ends:     strings.HasPrefix(lower, "test") || strings.HasPrefix(lower, "compileonly"),
			tests:    strings.Contains(strings.ToLower(rest), "test"),
		}})
	}
	for _, i := range gradleProjectDep.FindAllStringSubmatchIndex(text, -1) {
		add(i[0], text[i[2]:i[3]], text[i[4]:i[5]], text[i[6]:i[7]])
	}
	for _, i := range gradleAccessor.FindAllStringSubmatchIndex(text, -1) {
		add(i[0], text[i[2]:i[3]], ":"+strings.ReplaceAll(text[i[4]:i[5]], ".", ":"), text[i[6]:i[7]])
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at < all[j].at })
	var out []javaModuleDep
	for _, f := range all {
		out = append(out, f.dep)
	}
	return out
}

// target is the module a dependency of from names, nil for a library's.
func (m *javaModules) target(from *javaModule, dep javaModuleDep) *javaModule {
	var best *javaModule
	near := 0
	name, project := dep.artifact, ""
	if name == "" {
		// The project ":a:b" is the directory a/b below its build.
		project = gradlePlain(strings.ReplaceAll(strings.Trim(dep.project, ":"), ":", "/"))
		name = ":" + path.Base(project)
	}
	for _, mod := range m.named[name] {
		if mod == from || mod.maven != from.maven {
			continue
		}
		if project != "" {
			if dir := gradlePlain(mod.dir); dir != project && !strings.HasSuffix(dir, "/"+project) {
				continue
			}
		}
		// guava and android/guava are one artifact in two builds: the one
		// fewest steps from the module that asks.
		if n := dirSteps(mod.dir, from.dir); best == nil || n < near {
			best, near = mod, n
		}
	}
	return best
}

// dirSteps is the way between two directories, up and down.
func dirSteps(a, b string) int {
	x, y := strings.Split(a, "/"), strings.Split(b, "/")
	if a == "" {
		x = nil
	}
	if b == "" {
		y = nil
	}
	n := 0
	for n < len(x) && n < len(y) && x[n] == y[n] {
		n++
	}
	return len(x) + len(y) - 2*n
}

// gradlePlain is a path as an accessor names it (projects.fooBar for foo-bar).
func gradlePlain(s string) string { return gradleSigns.Replace(strings.ToLower(s)) }

var gradleSigns = strings.NewReplacer("-", "", "_", "", ".", "")

// needs are the modules a module depends on by its own build file and its
// parents'.
func (m *javaModules) needs(mod *javaModule) []javaModuleNeed {
	if mod.looked {
		return mod.needs
	}
	mod.looked = true
	out := mod.deps
	met := map[*javaModule]bool{mod: true}
	for at := mod; at.maven && at.parent != ""; {
		up := m.target(at, javaModuleDep{artifact: at.parent})
		if up == nil || met[up] {
			break
		}
		met[up] = true
		out = append(out[:len(out):len(out)], up.deps...)
		at = up
	}
	for _, dep := range out {
		if to := m.target(mod, dep); to != nil {
			mod.needs = append(mod.needs, javaModuleNeed{dep, to})
		}
	}
	return mod.needs
}

func (m *javaModules) testRoot(mod *javaModule, root string) bool {
	rel := strings.TrimPrefix(root, mod.dir+"/")
	return JavaTestSource(rel + "/")
}

// sees lists the source directories root is compiled with by the build files:
// itself, its module's others and those of the modules it depends on, the
// nearest first.
func (m *javaModules) sees(root string) []string {
	mod := m.of(root)
	return m.seesAs(root, mod != nil && m.testRoot(mod, root))
}

// seesAs is sees for a directory that is, or is not, its module's tests.
func (m *javaModules) seesAs(root string, test bool) []string {
	key := root
	if test {
		key += "\x00test"
	}
	if s, ok := m.seen[key]; ok {
		return s
	}
	out := []string{root}
	defer func() { m.seen[key] = out }()
	mod := m.of(root)
	if mod == nil {
		return out
	}
	add := func(of *javaModule, tests bool) {
		for _, r := range m.sources[of] {
			if r != root && m.testRoot(of, r) == tests {
				out = append(out, r)
			}
		}
	}
	if test {
		add(mod, true)
	}
	add(mod, false)
	type step struct {
		mod   *javaModule
		first bool
	}
	met := map[*javaModule]bool{mod: true}
	testsOf := map[*javaModule]bool{}
	for work := []step{{mod, true}}; len(work) > 0; work = work[1:] {
		at := work[0]
		for _, dep := range m.needs(at.mod) {
			to := dep.mod
			if at.first && dep.testOnly && !test || !at.first && dep.ends {
				continue
			}
			if dep.tests && !testsOf[to] {
				testsOf[to] = true
				add(to, true)
			}
			if !met[to] {
				met[to] = true
				add(to, false)
				work = append(work, step{to, false})
			}
		}
	}
	return out
}

// choose picks the copy of a class that code in root from means, given the
// roots that declare it: the first one it is compiled with by the build
// files, else the nearest. "" when two are equally near: nothing says which.
func (m *javaModules) choose(from string, holders []string) string {
	r, _ := m.chooseSaid(from, holders)
	return r
}

// chooseSaid is choose, and whether the build files say so.
func (m *javaModules) chooseSaid(from string, holders []string) (string, bool) {
	for _, r := range m.sees(from) {
		if slices.Contains(holders, r) {
			return r, true
		}
	}
	// A directory of its own for benchmarks or examples is compiled with what
	// the module's tests are.
	if mod := m.of(from); mod != nil && !m.testRoot(mod, from) {
		for _, r := range m.seesAs(from, true) {
			if slices.Contains(holders, r) {
				return r, true
			}
		}
	}
	best := ""
	near, tests, tie := -1, true, false
	for _, h := range holders {
		// Another module's tests come after any main source.
		n, test := sharedDirs(h+"/", from+"/"), JavaTestSource(h+"/")
		switch {
		case h == best:
		case tests && !test, tests == test && n > near:
			best, near, tests, tie = h, n, test, false
		case tests == test && n == near:
			tie = true
		}
	}
	if tie {
		return "", false
	}
	return best, false
}

// javaCopies knows the classes several source roots declare.
type javaCopies struct {
	rootOf  map[string]string // file -> source root
	holders map[string][]string
	modules *javaModules // nil: every class is declared once
	asked   map[[2]string]javaMeant
}

func javaClassFile(file, root string) string {
	if root == "." {
		return file
	}
	return strings.TrimPrefix(file, root+"/")
}

// foreign: the compiler linked code in from to a copy of a class that it does
// not mean, or that nothing says it means. Such a link is no better than a
// guess by name.
func (c *javaCopies) foreign(from, to string) bool {
	if from == to || to == "" {
		return false
	}
	meant, _ := c.meant(from, to)
	return meant != to
}

// meant is the file code in from means by the class of file to: to itself or
// another copy of it. said: a build file says so, it is not only the nearest.
// "" when nothing tells the copies apart.
func (c *javaCopies) meant(from, to string) (file string, said bool) {
	if c.modules == nil || from == to {
		return to, true
	}
	at, ok := c.rootOf[to]
	of, known := c.rootOf[from]
	if !ok || !known || at == of {
		return to, true
	}
	rel := javaClassFile(filepath.ToSlash(to), at)
	in := c.holders[rel]
	if len(in) < 2 {
		return to, true
	}
	a := c.ask(of, rel)
	if !a.said {
		// A call goes down to the classes that override what it names: the
		// module of those knows this one, not the other way round.
		own := javaClassFile(filepath.ToSlash(from), of)
		if len(c.holders[own]) > 1 {
			var up []string
			for _, h := range in {
				if b := c.ask(h, own); b.said && b.root == of {
					up = append(up, h)
				}
			}
			if len(up) > 1 {
				up = []string{c.modules.choose(of, up)}
			}
			if len(up) == 1 && up[0] != "" {
				a = javaMeant{up[0], true}
			}
		}
	}
	if a.root == "" {
		return "", false
	}
	return path.Join(a.root, rel), a.said
}

type javaMeant struct {
	root string
	said bool
}

func (c *javaCopies) ask(from, rel string) javaMeant {
	key := [2]string{from, rel}
	a, done := c.asked[key]
	if !done {
		a.root, a.said = c.modules.chooseSaid(from, c.holders[rel])
		c.asked[key] = a
	}
	return a
}

// outside lists the source roots, absolute, that a batch's roots are compiled
// with and that are not in it. Of several copies of a class the one the batch
// means comes first.
func (g *javaRootGroup) outside(root string, roots []string, holders map[string][]string, modules *javaModules) []string {
	in := map[string]bool{}
	for _, r := range g.roots {
		in[r] = true
	}
	var list []string
	have := map[string]bool{}
	add := func(r string) {
		if !in[r] && !have[r] {
			have[r] = true
			list = append(list, r)
		}
	}
	for _, r := range g.roots {
		for _, seen := range modules.sees(r) {
			add(seen)
		}
	}
	// A build can have dependencies no build file shows (a Gradle plugin adds
	// them), and there may be no build file: the rest comes last, the nearest
	// first. Another module's tests are seen by who names them only.
	for _, r := range g.roots {
		near := map[string]int{}
		for _, o := range roots {
			near[o] = sharedDirs(o+"/", r+"/")
		}
		rest := append([]string(nil), roots...)
		sort.SliceStable(rest, func(i, j int) bool { return near[rest[i]] > near[rest[j]] })
		for _, o := range rest {
			if !JavaTestSource(o + "/") {
				add(o)
			}
		}
	}
	at := map[string]int{}
	for moved := len(list); moved > 0; moved-- {
		for i, r := range list {
			at[r] = i
		}
		change := false
		for _, rel := range sortedKeys(g.means) {
			first := g.means[rel]
			to, ok := at[first]
			if !ok {
				continue
			}
			for _, r := range holders[rel] {
				if i, ok := at[r]; ok && i < to {
					to = i
				}
			}
			if from := at[first]; to < from {
				copy(list[to+1:from+1], list[to:from])
				list[to] = first
				change = true
				break
			}
		}
		if !change {
			break
		}
	}
	out := make([]string, 0, len(list))
	for _, r := range list {
		out = append(out, filepath.Join(root, filepath.FromSlash(r)))
	}
	return out
}

// javaRootGroup is a set of source roots that can be compiled together.
type javaRootGroup struct {
	roots []string
	means map[string]string // class file -> the root whose copy is meant
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
