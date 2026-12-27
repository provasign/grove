package manifest

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// pip's requirements files. A line names a package and versions, or a place
// to install from: a URL, a git address, a directory, another requirements
// file. Reading only the "name==version" lines made a bill of materials that
// left the others out and called itself complete, and reading every line as
// a name made packages called "git" and "https".

// requirement is one entry of a requirements file.
type requirement struct {
	File string // relative to the directory read; an included file's own name
	Line int
	Text string
	// Name is the package, "" when the entry does not say (a bare URL).
	Name string
	Spec string // what follows the name: extras, versions, marker
	// From is the URL or path it is installed from, "" for the index. Path
	// is that place on this disk.
	From, Path string
	Data       []byte // the file it is in
}

var (
	pyArchive = regexp.MustCompile(`(?i)\.(?:whl|zip|tar\.gz|tgz|tar\.bz2|tar\.xz|egg)$`)
	pyEgg     = regexp.MustCompile(`[#&]egg=([A-Za-z0-9][A-Za-z0-9._-]*)`)
	pyComment = regexp.MustCompile(`(?:^|\s+)#.*$`)
	pyDirect  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)\s*(?:\[[^\]]*\])?\s*@\s*(\S+)`)
	pyWindows = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// readRequirements reads the entries of a requirements file in dir and of
// the files it includes with -r. unread names an included file that is not
// in dir or not there.
func readRequirements(dir, file string) (reqs []requirement, unread []string) {
	seen := map[string]bool{}
	var read func(file string, depth int)
	read = func(file string, depth int) {
		if strings.Contains(file, "://") {
			unread = append(unread, file) // as written: Clean would break the URL up
			return
		}
		file = path.Clean(filepath.ToSlash(file))
		if seen[file] {
			return
		}
		seen[file] = true
		if path.IsAbs(file) || pyWindows.MatchString(file) || file == ".." || strings.HasPrefix(file, "../") || depth > 10 {
			unread = append(unread, file)
			return
		}
		data, err := readBuildFile(dir, file)
		if err != nil {
			if depth > 0 || errors.Is(err, errOutside) {
				unread = append(unread, file)
			}
			return
		}
		for _, l := range requirementLines(data) {
			if inc, ok := pipOption(l.text, "-r", "--requirement"); ok {
				if !strings.Contains(inc, "://") {
					inc = path.Join(path.Dir(file), filepath.ToSlash(inc))
				}
				read(inc, depth+1)
				continue
			}
			if r, ok := parseRequirement(dir, l.text); ok {
				r.File, r.Line, r.Data = file, l.n, data
				reqs = append(reqs, r)
			}
		}
	}
	read(file, 0)
	return reqs, unread
}

var errOutside = errors.New("outside the repository")

// readBuildFile reads a file of dir. One that is a link to a place outside
// the repository is not read: what it says is not the repository's, and could
// be anything on this machine.
func readBuildFile(dir, file string) ([]byte, error) {
	full := filepath.Join(dir, filepath.FromSlash(file))
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		return nil, err
	}
	top := dir
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			top = d
			break
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	if top, err = filepath.EvalSymlinks(top); err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(top, real); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errOutside
	}
	return os.ReadFile(real)
}

type requirementLine struct {
	n    int
	text string
}

// requirementLines joins continued lines and drops comments, as pip does.
func requirementLines(data []byte) []requirementLine {
	var out []requirementLine
	cur, at := "", 0
	for i, raw := range strings.Split(strings.TrimPrefix(string(data), "\xef\xbb\xbf"), "\n") {
		line := strings.TrimRight(raw, "\r")
		if at == 0 {
			at = i + 1
		}
		if body, ok := strings.CutSuffix(line, `\`); ok && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			cur += body + " "
			continue
		}
		cur = strings.TrimSpace(pyComment.ReplaceAllString(cur+line, ""))
		if cur != "" {
			out = append(out, requirementLine{at, cur})
		}
		cur, at = "", 0
	}
	if cur = strings.TrimSpace(cur); cur != "" {
		out = append(out, requirementLine{at, cur})
	}
	return out
}

// pipOption is the value of a pip option at the start of a line, written
// "-r x", "-rx", "--requirement x" or "--requirement=x".
func pipOption(line, short, long string) (string, bool) {
	if rest, ok := strings.CutPrefix(line, long); ok && (strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, " ")) {
		return strings.TrimSpace(rest[1:]), true
	}
	if rest, ok := strings.CutPrefix(line, short); ok && !strings.HasPrefix(line, "--") {
		return strings.TrimSpace(rest), true
	}
	return "", false
}

// parseRequirement reads one entry; false for an option, which names none.
func parseRequirement(dir, line string) (requirement, bool) {
	r := requirement{Text: line}
	place, editable := pipOption(line, "-e", "--editable")
	if !editable && strings.HasPrefix(line, "-") {
		return r, false
	}
	if !editable {
		// Per-requirement options (--hash=...) are not part of it.
		if i := strings.Index(line, " --"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if m := pyDirect.FindStringSubmatch(line); m != nil {
			r.Name, r.From = normalizePyName(m[1]), m[2]
			r.Path = requirementPath(dir, r.From)
			return r, true
		}
		dist := pyDistName.FindString(line)
		rest := strings.TrimSpace(strings.TrimPrefix(line, dist))
		if dist != "" && (rest == "" || strings.IndexByte("=<>!~;[(", rest[0]) >= 0) && !pyArchive.MatchString(line) {
			r.Name, r.Spec = normalizePyName(dist), rest
			return r, true
		}
		place = line
	}
	if i := strings.Index(place, " ;"); i >= 0 {
		place = strings.TrimSpace(place[:i])
	}
	r.From = place
	r.Path = requirementPath(dir, place)
	if m := pyEgg.FindStringSubmatch(place); m != nil {
		r.Name = normalizePyName(m[1])
		return r, true
	}
	if r.Path != "" {
		var other Result
		scanPyproject(r.Path, &other)
		switch {
		case len(other.Packages) > 0:
			r.Name = other.Packages[0].Name
		case editable:
			r.Name = normalizePyName(filepath.Base(r.Path))
		}
	}
	return r, true
}

// requirementPath is the place on this disk an entry is installed from, ""
// for one that is fetched.
func requirementPath(dir, from string) string {
	p, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(from, "file://"), "file:"), "#")
	if strings.Contains(p, "://") || strings.HasPrefix(p, "git+") || strings.HasPrefix(p, "git@") {
		return ""
	}
	if i := strings.IndexByte(p, '['); i > 0 {
		p = p[:i] // extras: ./lib[dev]
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, filepath.FromSlash(p))
	}
	return filepath.Clean(p)
}

// otherPythonFiles are requirements files in dir besides requirements.txt
// (requirements-dev.txt, dev-requirements.txt, requirements/test.txt).
func otherPythonFiles(dir string) []string {
	var out []string
	for _, pattern := range []string{"*requirements*.txt", "requirements/*.txt"} {
		m, _ := filepath.Glob(filepath.Join(dir, filepath.FromSlash(pattern)))
		for _, f := range m {
			if rel := filepath.ToSlash(relOr(dir, f)); rel != "requirements.txt" {
				out = append(out, rel)
			}
		}
	}
	sort.Strings(out)
	return out
}

// hasUnreadPython reports a directory whose only Python build files are ones
// no package list is made from; pythonUnread says so.
func hasUnreadPython(dir string) bool {
	return len(pythonUnread(dir, func(string) bool { return false }, false)) > 0
}

var (
	setupRequires  = regexp.MustCompile(`\b(?:install_requires|extras_require|setup_requires|tests_require)\b`)
	setupList      = regexp.MustCompile(`(?s)\b(?:install_requires|setup_requires|tests_require)\s*=\s*\[([^\]]*)\]`)
	setupStrings   = regexp.MustCompile(`"([^"\n]*)"|'([^'\n]*)'`)
	setupCfgOption = regexp.MustCompile(`^([a-z_-]+)\s*=\s*(.*)$`)
)

// setupPackages are the packages setup.py or setup.cfg in dir asks for.
// computed is true when the file asks for some in a way that is not a plain
// list: setup.py is a program.
func setupPackages(dir, file string) (names []string, computed bool) {
	data, err := readBuildFile(dir, file)
	if err != nil {
		return nil, false
	}
	add := func(spec string) {
		if n := pyDistName.FindString(strings.TrimSpace(spec)); n != "" {
			names = append(names, normalizePyName(n))
		}
	}
	if file == "setup.cfg" {
		in, option := "", ""
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(pyComment.ReplaceAllString(raw, ""))
			switch {
			case line == "":
			case strings.HasPrefix(line, "["):
				in, option = strings.Trim(line, "[] "), ""
			case raw[0] != ' ' && raw[0] != '\t':
				option = ""
				if m := setupCfgOption.FindStringSubmatch(line); m != nil {
					option = m[1]
					if in == "options" && option == "install_requires" || in == "options.extras_require" {
						add(m[2])
					}
				}
			case in == "options" && option == "install_requires" || in == "options.extras_require":
				add(line)
			}
		}
		return names, false
	}
	text := pyCommentLines.ReplaceAllString(string(data), "")
	lists := setupList.FindAllStringSubmatch(text, -1)
	for _, m := range lists {
		for _, s := range setupStrings.FindAllStringSubmatch(m[1], -1) {
			add(s[1] + s[2])
		}
	}
	return names, len(setupRequires.FindAllString(text, -1)) > len(lists)
}

var pyCommentLines = regexp.MustCompile(`(?m)^\s*#.*$`)

// pythonUnread says, for a directory, which of its Python build files name
// packages the list does not hold. held reports whether it does.
func pythonUnread(dir string, held func(name string) bool, locked bool) []Unlocked {
	var out []Unlocked
	report := func(file string, names []string) {
		m := missingSet{}
		for _, n := range names {
			if n != "" && !held(n) {
				m.add(n)
			}
		}
		switch n := m.n(); {
		case n == 1:
			out = append(out, Unlocked{File: file, Reason: "names 1 package that is not listed" + m.list()})
		case n > 1:
			out = append(out, Unlocked{File: file, Reason: "names " + itoa(n) + " packages that are not listed" + m.list()})
		}
	}
	covered := map[string]bool{}
	for _, file := range append([]string{"requirements.txt"}, otherPythonFiles(dir)...) {
		if covered[file] {
			continue
		}
		reqs, unread := readRequirements(dir, file)
		names := map[string][]string{}
		places := map[string]missingSet{}
		for _, r := range reqs {
			covered[r.File] = true
			if r.Name != "" && r.Path != "" {
				continue // a project on this disk: its own build file speaks for it
			}
			if r.Name == "" {
				if places[r.File] == nil {
					places[r.File] = missingSet{}
				}
				places[r.File][placeName(r)] = true
				continue
			}
			names[r.File] = append(names[r.File], r.Name)
		}
		for _, f := range sortedKeys(names) {
			report(f, names[f])
		}
		for _, f := range sortedKeys(places) {
			m := places[f]
			out = append(out, Unlocked{File: f, Reason: "installs " + itoa(m.n()) + " package(s) from a place that does not say which package it is" + m.list() + ": not listed"})
		}
		for _, f := range unread {
			out = append(out, Unlocked{File: file, Reason: "includes " + redactURLs(f) + ", which is not read: the packages it names are not listed"})
		}
	}
	if !locked {
		for _, file := range []string{"setup.py", "setup.cfg"} {
			names, computed := setupPackages(dir, file)
			report(file, names)
			if computed {
				out = append(out, Unlocked{File: file, Reason: "works out packages it asks for as it runs, and it is not run: they may not be listed"})
			}
		}
	}
	return out
}

var pyPlace = regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9+.-]*://\S+|git\+\S+|\.{0,2}[\\/]\S*|[\w.-]+(?:[\\/][\w.@+-]+)+|\S+\.(?:whl|zip|tar\.gz|tgz))$`)

// placeName is how an entry without a package name is shown: its address or
// path, and its line for a text that is neither, which is not repeated.
func placeName(r requirement) string {
	if pyPlace.MatchString(r.From) {
		return redactURLs(r.From)
	}
	return "line " + itoa(r.Line)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
