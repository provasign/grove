package index

import "testing"

// The compiled ignore matcher agrees with the reference matcher for any
// ignore-file body, nesting base and path (ENG-07).
func FuzzIgnoreMatcherMatchesReference(f *testing.F) {
	f.Add("build\n*.log\n!keep.log\n/out\n**/vendor\nsrc/**/test\n[ab]*\n", "", "src/a/b/keep.log", false)
	f.Add("*min*\nfoo*\n*.\n.*\n\\#x\n", "pkg", "pkg/foo.min.js", true)
	f.Fuzz(func(t *testing.T, body, base, rel string, isDir bool) {
		if len(rel) == 0 || rel[0] == '/' {
			return
		}
		rules := parseIgnoreRulesAt(body, base)
		if got, want := ignoredByRules(rel, isDir, rules), refIgnoredByRules(rel, isDir, rules); got != want {
			t.Fatalf("body %q base %q rel %q dir=%v: got %v, reference %v", body, base, rel, isDir, got, want)
		}
	})
}
