package index

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/provasign/grove/internal/parser"
	"github.com/provasign/grove/internal/regular"
)

type ignoreRule struct {
	// base is the repo-relative directory of the ignore file the rule came
	// from ("" for root). The rule only applies below base, and its pattern
	// is matched against the base-relative remainder of the path —
	// gitignore semantics for nested ignore files.
	base     string
	pattern  string
	negate   bool
	dirOnly  bool
	anchored bool // pattern contains a non-trailing slash or led with "/"
	// Precomputed at parse time: every file was matched against every rule,
	// and splitting the pattern and the path again per rule, plus a
	// path.Match per segment, was 0.73s of grafana's 1.3s refresh walk
	// (2026-11-28). baseDepth is the number of segments in base; literal
	// means the pattern holds no glob metacharacter, so a segment compares
	// by string equality.
	patSegs   []string
	baseDepth int
	literal   bool
	segs      []segPattern // patSegs compiled
}

// segPattern is one pattern segment compiled to a string test where the
// glob allows it. Within one path segment (no "/"), "*x" is HasSuffix, "x*"
// HasPrefix and "*x*" Contains, exactly as path.Match decides them; other
// shapes fall back to path.Match.
type segPattern struct {
	kind byte // '=' literal, 's' suffix, 'p' prefix, 'c' contains, 'a' any ("*"), '*' "**", 'g' glob
	lit  string
	raw  string
}

func compileSeg(seg string) segPattern {
	if seg == "**" {
		return segPattern{kind: '*', raw: seg}
	}
	if seg == "*" {
		return segPattern{kind: 'a', raw: seg}
	}
	inner := func(x string) bool { return !strings.ContainsAny(x, "*?[\\") }
	switch {
	case inner(seg):
		return segPattern{kind: '=', lit: seg, raw: seg}
	case strings.HasPrefix(seg, "*") && strings.HasSuffix(seg, "*") && len(seg) > 2 && inner(seg[1:len(seg)-1]):
		return segPattern{kind: 'c', lit: seg[1 : len(seg)-1], raw: seg}
	case strings.HasPrefix(seg, "*") && inner(seg[1:]):
		return segPattern{kind: 's', lit: seg[1:], raw: seg}
	case strings.HasSuffix(seg, "*") && inner(seg[:len(seg)-1]):
		return segPattern{kind: 'p', lit: seg[:len(seg)-1], raw: seg}
	}
	return segPattern{kind: 'g', raw: seg}
}

func (p segPattern) match(v string) bool {
	switch p.kind {
	case '=':
		return v == p.lit
	case 's':
		return strings.HasSuffix(v, p.lit)
	case 'p':
		return strings.HasPrefix(v, p.lit)
	case 'c':
		return strings.Contains(v, p.lit)
	case 'a':
		return true
	case '*':
		return true // only meaningful inside matchCompiled; "**" as a bare name matches any segment
	}
	return globMatch(p.raw, v)
}

// matchCompiled is matchSegments over compiled segments.
func matchCompiled(pat []segPattern, segs []string) bool {
	// What a later "**" takes up, an earlier one need not try again, so
	// only the last one seen is gone back to. Trying every split for each
	// of them took a minute for one file and a rule with fourteen.
	p, i := 0, 0
	lastStar, from := -1, 0
	for i < len(segs) {
		switch {
		case p < len(pat) && pat[p].kind == '*':
			lastStar, from = p, i
			p++
		case p < len(pat) && pat[p].match(segs[i]):
			p++
			i++
		case lastStar >= 0:
			from++
			p, i = lastStar+1, from
		default:
			return false
		}
	}
	for p < len(pat) && pat[p].kind == '*' {
		p++
	}
	return p == len(pat)
}

func compileRule(rule *ignoreRule) {
	rule.patSegs = strings.Split(rule.pattern, "/")
	if rule.base != "" {
		rule.baseDepth = strings.Count(rule.base, "/") + 1
	}
	rule.literal = !strings.ContainsAny(rule.pattern, "*?[\\")
	rule.segs = make([]segPattern, len(rule.patSegs))
	for i, sg := range rule.patSegs {
		rule.segs[i] = compileSeg(sg)
	}
}

// ignoreMatcher accumulates ignore rules as the walk descends. Nested
// .gitignore/.groveignore files are loaded when their directory is visited;
// because parents are visited before children, deeper rules come later in
// the slice and override shallower ones (last match wins, as in git).
type ignoreMatcher struct {
	rules []ignoreRule
}

func newIgnoreMatcher(root string) *ignoreMatcher {
	m := &ignoreMatcher{}
	m.LoadDir(root, "")
	return m
}

// LoadDir parses ignore files in absDir (repo-relative relDir; "" = root).
func (m *ignoreMatcher) LoadDir(absDir, relDir string) {
	if relDir == "." {
		relDir = ""
	}
	for _, name := range []string{".groveignore", ".gitignore"} {
		data, err := regular.ReadFile(filepath.Join(absDir, name), parser.MaxFileSizeBytes)
		if err != nil {
			continue
		}
		m.rules = append(m.rules, parseIgnoreRulesAt(string(data), relDir)...)
	}
}

func (m *ignoreMatcher) Ignored(rel string, isDir bool) bool {
	return ignoredByRules(rel, isDir, m.rules)
}

func parseIgnoreRules(body string) []ignoreRule {
	return parseIgnoreRulesAt(body, "")
}

func parseIgnoreRulesAt(body, base string) []ignoreRule {
	var rules []ignoreRule
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := ignoreRule{base: base}
		if strings.HasPrefix(line, "!") {
			rule.negate = true
			line = strings.TrimSpace(strings.TrimPrefix(line, "!"))
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			rule.anchored = true
			line = strings.TrimPrefix(line, "/")
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		line = filepath.ToSlash(line)
		if line == "" {
			continue
		}
		// A slash anywhere (after trimming the trailing one) anchors the
		// pattern to the ignore file's directory, per gitignore.
		if strings.Contains(line, "/") {
			rule.anchored = true
		}
		rule.pattern = line
		compileRule(&rule)
		rules = append(rules, rule)
	}
	return rules
}

func ignoredByRules(rel string, isDir bool, rules []ignoreRule) bool {
	rel = filepath.ToSlash(rel)
	segs := strings.Split(rel, "/") // once per path, not once per rule
	ignored := false
	for i := range rules {
		rule := &rules[i]
		if rule.dirOnly && !isDir {
			continue
		}
		if rule.matches(rel, segs) {
			ignored = !rule.negate
		}
	}
	return ignored
}

// ignoreRuleMatches reports whether rule matches rel (tests and callers
// holding a single rule).
func ignoreRuleMatches(rule ignoreRule, rel string) bool {
	if rule.segs == nil && rule.pattern != "" {
		compileRule(&rule)
	}
	return rule.matches(rel, strings.Split(rel, "/"))
}

// matches is ignoreRuleMatches with rel already split into segs.
func (rule *ignoreRule) matches(rel string, segs []string) bool {
	if rule.pattern == "" {
		return false
	}
	// Scope to the rule's own directory and match against the remainder.
	if rule.base != "" {
		if len(rel) <= len(rule.base) || rel[len(rule.base)] != '/' || !strings.HasPrefix(rel, rule.base) {
			return false
		}
		segs = segs[rule.baseDepth:]
	}

	if !rule.anchored {
		// Bare name: matches any path component at any depth. A bare
		// pattern has no "/", so it is one compiled segment; "**" here is
		// path.Match's "*"-run, which matches any segment.
		p := rule.segs[0]
		if p.kind == '*' {
			p = segPattern{kind: 'a'}
		}
		for _, segment := range segs {
			if p.match(segment) {
				return true
			}
		}
		return false
	}

	relSegs := segs
	if matchCompiled(rule.segs, relSegs) {
		return true
	}
	// An anchored pattern naming a directory also ignores everything under
	// it ("build/sub" matches "build/sub/x/y.go").
	for i := 1; i < len(relSegs); i++ {
		if matchCompiled(rule.segs, relSegs[:i]) {
			return true
		}
	}
	return false
}

// matchSegments matches gitignore pattern segments against path segments.
// "**" crosses any number of segments (including zero); other segments use
// shell glob matching within the segment only.
func matchSegments(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegments(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if !globMatch(pat[0], segs[0]) {
			return false
		}
		pat = pat[1:]
		segs = segs[1:]
	}
	return len(segs) == 0
}

func globMatch(pattern, value string) bool {
	ok, err := path.Match(pattern, value)
	return err == nil && ok
}

// isPythonEnvDir reports whether dir is an installed Python environment: a
// venv/virtualenv (pyvenv.cfg at its root), a conda env (conda-meta/), or a
// site-packages tree. These hold third-party code under any name ("venv",
// "env", ".env-py311") and are often not gitignored; indexing one roughly
// doubled a Python project's database (2026-10-13 report: 1GB index).
func isPythonEnvDir(dir, name string) bool {
	if name == "site-packages" {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "pyvenv.cfg")); err == nil {
		return true
	}
	if fi, err := os.Stat(filepath.Join(dir, "conda-meta")); err == nil && fi.IsDir() {
		return true
	}
	return false
}

func isSensitivePath(rel string) bool {
	base := strings.ToLower(path.Base(filepath.ToSlash(rel)))
	ext := strings.ToLower(path.Ext(base))
	switch base {
	case ".gitignore", ".groveignore", ".env", ".envrc", ".npmrc", ".pypirc", ".netrc", "credentials",
		"credentials.json", "secrets.json", "secrets.yaml", "secrets.yml",
		// Private keys and credential stores that carry NO tell-tale extension
		// and no "secret"/"credential" in the name — these would otherwise be
		// indexed and their contents surfaced through grove's search/read.
		"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "id_ed25519_sk", "id_ecdsa_sk",
		".git-credentials", ".pgpass", ".htpasswd", ".dockercfg", "kubeconfig",
		".s3cfg", ".pypirc.txt":
		return true
	}
	// SSH-style private keys are sometimes suffixed (id_rsa_work, id_ed25519.bak).
	if strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") ||
		strings.HasPrefix(base, "id_ecdsa") || strings.HasPrefix(base, "id_dsa") {
		return true
	}
	if strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return true
	}
	// "secret"/"credential" in the name flags config/data files likely to
	// hold real secret values (secrets.yaml, local-credentials.json).
	// Exempt recognized source code: "secrets.go", "SecretManager.java",
	// "PostgresConnectionCredentialsOptions.ts" are code that MANAGES
	// secrets, not secret material itself. Without this, the check drops
	// the entire file — every symbol it declares — from the index; on a
	// real corpus (grafana) it silently excluded an interface declaration
	// from an in-progress change-impact query with no error surfaced.
	if lang := parser.DetectLanguage(rel); lang == "" || parser.IsPlaintext(lang) {
		if strings.Contains(base, "secret") || strings.Contains(base, "credential") {
			return true
		}
	}
	switch ext {
	case ".key", ".pem", ".crt", ".cer", ".p12", ".pfx", ".jks", ".keystore", ".pkcs12", ".ppk", ".kdbx", ".asc":
		return true
	default:
		return false
	}
}
