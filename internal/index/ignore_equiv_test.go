package index

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
)

// refIgnoredByRules is the matcher before the 2026-11-28 speed-up, kept
// verbatim as the reference: the precomputed form must agree on every path.
func refIgnoredByRules(rel string, isDir bool, rules []ignoreRule) bool {
	rel = filepath.ToSlash(rel)
	ignored := false
	for _, rule := range rules {
		if rule.dirOnly && !isDir {
			continue
		}
		if refRuleMatches(rule, rel) {
			ignored = !rule.negate
		}
	}
	return ignored
}

func refRuleMatches(rule ignoreRule, rel string) bool {
	if rule.pattern == "" {
		return false
	}
	if rule.base != "" {
		prefix := rule.base + "/"
		if !strings.HasPrefix(rel, prefix) {
			return false
		}
		rel = rel[len(prefix):]
	}
	if !rule.anchored {
		for _, segment := range strings.Split(rel, "/") {
			if globMatch(rule.pattern, segment) {
				return true
			}
		}
		return false
	}
	patSegs := strings.Split(rule.pattern, "/")
	relSegs := strings.Split(rel, "/")
	if matchSegments(patSegs, relSegs) {
		return true
	}
	for i := 1; i < len(relSegs); i++ {
		if matchSegments(patSegs, relSegs[:i]) {
			return true
		}
	}
	return false
}

func TestIgnoreMatcherMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	names := []string{"src", "build", "dist", "node_modules", "a", "b", "test", "vendor", "x.go", "y.ts", "z.log", "data", "pkg", "lib", "foo.min.js", ".cache", "out", "foobar", "minimal", "build2", "keep.log", "tst", "dna", "."}
	pats := []string{"build", "dist/", "*.log", "/out", "node_modules", "**/vendor", "src/**/test", "a/b", "*.min.js", "!keep.log", "[ab]", "pkg/*", "data/", "lib?", "\\#x", "**", "x.go", "/src/a/", "**/data/**",
		"*min*", "foo*", "*.min.*", "[!a]*", "*", "te*t", "build*/", "/*.go", "src/*.ts", "**/*.log", "*.", ".*", "!*.go", "*cache", "d*a"}
	var bodies []string
	for i := 0; i < 40; i++ {
		var lines []string
		for j := 0; j < 1+rng.Intn(8); j++ {
			lines = append(lines, pats[rng.Intn(len(pats))])
		}
		bodies = append(bodies, strings.Join(lines, "\n"))
	}
	for trial := 0; trial < 3000; trial++ {
		var rules []ignoreRule
		rules = append(rules, parseIgnoreRules(bodies[rng.Intn(len(bodies))])...)
		for k := 0; k < rng.Intn(3); k++ { // nested ignore files
			base := names[rng.Intn(4)] + "/" + names[rng.Intn(len(names))]
			if rng.Intn(2) == 0 {
				base = names[rng.Intn(4)]
			}
			rules = append(rules, parseIgnoreRulesAt(bodies[rng.Intn(len(bodies))], base)...)
		}
		for p := 0; p < 35; p++ {
			depth := 1 + rng.Intn(5)
			var segs []string
			for d := 0; d < depth; d++ {
				segs = append(segs, names[rng.Intn(len(names))])
			}
			rel := strings.Join(segs, "/")
			for _, isDir := range []bool{false, true} {
				if got, want := ignoredByRules(rel, isDir, rules), refIgnoredByRules(rel, isDir, rules); got != want {
					t.Fatalf("%q dir=%v: got %v, reference %v; rules %s", rel, isDir, got, want, fmt.Sprint(rules))
				}
			}
		}
	}
}

func BenchmarkIgnoredByRules(b *testing.B) {
	var lines []string
	for i := 0; i < 250; i++ {
		lines = append(lines, fmt.Sprintf("generated%d", i), fmt.Sprintf("*.tmp%d", i))
	}
	rules := parseIgnoreRules(strings.Join(lines, "\n"))
	rel := "public/app/features/alerting/unified/components/rules/RuleDetails.tsx"
	b.Run("new", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			ignoredByRules(rel, false, rules)
		}
	})
	b.Run("reference", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			refIgnoredByRules(rel, false, rules)
		}
	})
}
