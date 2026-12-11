package manifest

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// CMake has no lockfile, but a build file can name the projects it
// downloads when it configures: FetchContent_Declare and
// ExternalProject_Add (CMake's own modules) and CPMAddPackage (CPM.cmake).
// Each names a repository or an archive, usually at a tag or a commit.
// They are listed for the repository's own view. What a fetched project
// fetches in turn is in its own build files, which are not on disk.

// Ecosystems of a fetched project: a GitHub repository (purl type github,
// the name is owner/repo), or anything else (purl type generic, with the
// repository or archive address as a qualifier).
const (
	EcosystemGitHub  = "github"
	EcosystemGeneric = "generic"
)

var (
	reCMakeFetchCall = regexp.MustCompile(`(?i)\b(FetchContent_Declare|ExternalProject_Add|CPMAddPackage)\s*\(`)
	reCMakeSet       = regexp.MustCompile(`(?im)^\s*set\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s+"?([^\s")]+)"?\s*\)`)
	reCMakeVar       = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	reGitHubRepo     = regexp.MustCompile(`(?i)^(?:https?://|git://|ssh://git@|git@)github\.com[/:]([^/\s]+)/([^/\s]+?)(?:\.git)?/?$`)
	reGitHubArchive  = regexp.MustCompile(`(?i)^https?://github\.com/([^/\s]+)/([^/\s]+)/(?:archive/(?:refs/tags/)?(.+?)\.(?:tar\.gz|tgz|zip|tar\.bz2|tar\.xz)|releases/download/([^/\s]+)/.+)$`)
	reFullCommit     = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
)

// cmakeBranches are refs that name a moving branch, not a version.
var cmakeBranches = map[string]bool{"main": true, "master": true, "develop": true, "dev": true, "trunk": true, "HEAD": true}

// cmakeFetchFiles lists the CMake files of dir that fetch a project:
// CMakeLists.txt, the .cmake files beside it and those in cmake/, as
// paths relative to dir.
func cmakeFetchFiles(dir string) []string {
	var cands []string
	if _, err := os.Stat(filepath.Join(dir, "CMakeLists.txt")); err != nil {
		return nil // a cmake/ directory belongs to the project above it
	}
	cands = append(cands, "CMakeLists.txt")
	for _, pattern := range []string{"*.cmake", "cmake/*.cmake"} {
		m, _ := filepath.Glob(filepath.Join(dir, filepath.FromSlash(pattern)))
		sort.Strings(m)
		for _, f := range m {
			if rel, err := filepath.Rel(dir, f); err == nil {
				cands = append(cands, filepath.ToSlash(rel))
			}
		}
	}
	var out []string
	for _, f := range cands {
		st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil || st.Size() > 4<<20 {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f))); err == nil && reCMakeFetchCall.Match(data) {
			out = append(out, f)
		}
	}
	return out
}

// cmakeArgs splits the arguments of the call whose "(" is at open: the
// text to the matching ")", without comments, as CMake separates
// arguments (blanks, with quoted arguments kept whole).
func cmakeArgs(text string, open int) []string {
	var args []string
	var cur strings.Builder
	quoted, has := false, false
	flush := func() {
		if has {
			args = append(args, cur.String())
		}
		cur.Reset()
		has = false
	}
	depth := 0
	for i := open; i < len(text); i++ {
		c := text[i]
		switch {
		case quoted:
			if c == '\\' && i+1 < len(text) {
				cur.WriteByte(text[i+1])
				i++
			} else if c == '"' {
				quoted = false
			} else {
				cur.WriteByte(c)
			}
		case c == '"':
			quoted, has = true, true
		case c == '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
			flush()
		case c == '(':
			if depth++; depth > 1 {
				cur.WriteByte(c)
				has = true
			}
		case c == ')':
			if depth--; depth == 0 {
				flush()
				return args
			}
			cur.WriteByte(c)
			has = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ';':
			flush()
		default:
			cur.WriteByte(c)
			has = true
		}
	}
	return nil // no closing parenthesis
}

// cmakeFetch is one project a CMake file fetches.
type cmakeFetch struct {
	name, repo, ref, url, hash string
}

// cmakeFetches reads the fetch calls of one CMake file. A ${VAR} set to a
// plain value in the same file is replaced by it.
func cmakeFetches(text string) []cmakeFetch {
	vars := map[string]string{}
	for _, m := range reCMakeSet.FindAllStringSubmatch(text, -1) {
		if _, dup := vars[m[1]]; !dup && !strings.Contains(m[2], "$") {
			vars[m[1]] = m[2]
		}
	}
	expand := func(s string) string {
		return reCMakeVar.ReplaceAllStringFunc(s, func(v string) string {
			if val, ok := vars[v[2:len(v)-1]]; ok {
				return val
			}
			return v
		})
	}
	var out []cmakeFetch
	for _, loc := range reCMakeFetchCall.FindAllStringSubmatchIndex(text, -1) {
		// A call inside a comment is not a call.
		line := text[strings.LastIndexByte(text[:loc[0]], '\n')+1 : loc[0]]
		if strings.Contains(line, "#") {
			continue
		}
		args := cmakeArgs(text, loc[1]-1)
		if len(args) == 0 {
			continue
		}
		for i := range args {
			args[i] = expand(args[i])
		}
		cpm := strings.EqualFold(text[loc[2]:loc[3]], "CPMAddPackage")
		var f cmakeFetch
		if cpm && len(args) == 1 {
			f = cpmShorthand(args[0])
		} else {
			f = cmakeKeywords(args, cpm)
		}
		if f.repo != "" || f.url != "" {
			out = append(out, f)
		}
	}
	return out
}

// cpmShorthand reads CPM's one-argument form: "gh:owner/repo#ref" or
// "gh:owner/repo@1.2.3" (gl: GitLab, bb: Bitbucket, or a full address).
func cpmShorthand(s string) cmakeFetch {
	var f cmakeFetch
	spec := s
	if !strings.HasPrefix(s, "git@") {
		// "spec#tag@version": the tag is the ref; a version alone is the
		// tag v<version>, CPM's default.
		version := ""
		if i := strings.LastIndexByte(spec, '@'); i >= 0 {
			spec, version = spec[:i], spec[i+1:]
		}
		if i := strings.IndexByte(spec, '#'); i >= 0 {
			spec, f.ref = spec[:i], spec[i+1:]
		} else if version != "" {
			f.ref = "v" + strings.TrimPrefix(version, "v")
		}
	}
	switch {
	case strings.HasPrefix(spec, "gh:"):
		f.repo = "https://github.com/" + strings.TrimPrefix(spec, "gh:")
	case strings.HasPrefix(spec, "gl:"):
		f.repo = "https://gitlab.com/" + strings.TrimPrefix(spec, "gl:")
	case strings.HasPrefix(spec, "bb:"):
		f.repo = "https://bitbucket.org/" + strings.TrimPrefix(spec, "bb:")
	case strings.Contains(spec, "://"):
		f.repo = spec
	}
	f.name = strings.TrimSuffix(spec[strings.LastIndexAny(spec, "/:")+1:], ".git")
	return f
}

// cmakeKeywords reads the keyword form the three commands share. The
// first argument of FetchContent_Declare and ExternalProject_Add is the
// project's name; CPM gives it after NAME.
func cmakeKeywords(args []string, cpm bool) cmakeFetch {
	var f cmakeFetch
	start := 0
	if !cpm {
		f.name, start = args[0], 1
	}
	version := ""
	for i := start; i+1 < len(args); i++ {
		val := args[i+1]
		switch strings.ToUpper(args[i]) {
		case "NAME":
			f.name = val
		case "GIT_REPOSITORY":
			f.repo = val
		case "GITHUB_REPOSITORY":
			f.repo = "https://github.com/" + val
		case "GITLAB_REPOSITORY":
			f.repo = "https://gitlab.com/" + val
		case "BITBUCKET_REPOSITORY":
			f.repo = "https://bitbucket.org/" + val
		case "GIT_TAG":
			f.ref = val
		case "VERSION":
			version = val
		case "URL":
			f.url = val
		case "URL_HASH":
			f.hash = val
		default:
			continue
		}
		i++
	}
	if f.ref == "" && version != "" && cpm {
		f.ref = "v" + strings.TrimPrefix(version, "v") // CPM's default tag
	}
	return f
}

// resolved is the fetch as a dependency entry: the version is the tag or
// commit the build file names. A commit is pinned; a tag is what the
// build file states; a branch, a variable the file does not set, or no
// ref at all is not a version.
func (f cmakeFetch) resolved(scope, source string) (Resolved, bool) {
	r := Resolved{Scope: scope, Source: source, Direct: true, Evidence: EvidenceDeclared}
	ref := f.ref
	switch {
	case f.repo != "":
		if m := reGitHubRepo.FindStringSubmatch(f.repo); m != nil {
			r.Ecosystem, r.Name = EcosystemGitHub, strings.ToLower(m[1]+"/"+m[2])
		} else {
			r.Ecosystem, r.Name = EcosystemGeneric, f.name
			r.Qualifiers = map[string]string{"vcs_url": "git+" + strings.TrimPrefix(f.repo, "git+")}
		}
	case f.url != "":
		if m := reGitHubArchive.FindStringSubmatch(f.url); m != nil {
			r.Ecosystem, r.Name = EcosystemGitHub, strings.ToLower(m[1]+"/"+m[2])
			ref = m[3] + m[4]
		} else {
			r.Ecosystem, r.Name = EcosystemGeneric, f.name
			r.Qualifiers = map[string]string{"download_url": f.url}
		}
		if alg, sum, ok := strings.Cut(f.hash, "="); ok && sum != "" {
			r.Note = "the archive is checked against " + strings.ToLower(alg) + " " + strings.ToLower(sum)
		}
	}
	if r.Name == "" || strings.Contains(r.Name, "$") || strings.Contains(f.repo+f.url, "${") {
		return r, false // the name or address is a variable the file does not set
	}
	switch {
	case ref == "" && f.url != "":
		r.Asks = "the archive " + f.url
	case ref == "":
		r.Asks = "the default branch"
	case strings.Contains(ref, "$"):
		r.Asks = ref
	case cmakeBranches[ref] || strings.HasPrefix(ref, "origin/"):
		r.Asks = "the branch " + strings.TrimPrefix(ref, "origin/")
	case reFullCommit.MatchString(ref):
		r.Version, r.Evidence = strings.ToLower(ref), EvidenceLocked
		r.Note = strings.TrimPrefix(r.Note+"; pinned to this commit by "+source, "; ")
	default:
		r.Version, r.Asks = ref, ref
	}
	return r, true
}

// resolvedCMakeFetch lists the projects the CMake files of dir fetch.
func resolvedCMakeFetch(dir, scope string) []Resolved {
	var out []Resolved
	seen := map[string]bool{}
	for _, file := range cmakeFetchFiles(dir) {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil {
			continue
		}
		for _, f := range cmakeFetches(string(data)) {
			r, ok := f.resolved(scope, joinScope(scope, file))
			if !ok || seen[r.Ecosystem+"\x00"+r.Name+"\x00"+r.Version] {
				continue
			}
			seen[r.Ecosystem+"\x00"+r.Name+"\x00"+r.Version] = true
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Ecosystem != out[j].Ecosystem {
			return out[i].Ecosystem < out[j].Ecosystem
		}
		return out[i].Name < out[j].Name
	})
	return out
}
