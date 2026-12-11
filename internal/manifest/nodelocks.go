package manifest

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// nodeLocks are a directory's JavaScript lockfiles in the order the
// repository's view reads them (scanResolved): the first that lists
// packages is the one read.
var nodeLocks = []struct {
	file string
	read func(root, dir, scope string) []Resolved
}{
	{"npm-shrinkwrap.json", func(_, dir, scope string) []Resolved { return resolvedNPM(dir, scope) }},
	{"package-lock.json", func(_, dir, scope string) []Resolved { return resolvedNPM(dir, scope) }},
	{"pnpm-lock.yaml", resolvedPNPM},
	{"bun.lock", resolvedBun},
	{"yarn.lock", resolvedYarn},
}

// supersededNodeLocks names the JavaScript lockfiles in dir that are not
// read because another lockfile there is, when they pin something that
// lockfile does not: a directory with package-lock.json and yarn.lock is
// installed by one package manager or the other, and a bill of materials
// says which lockfile it lists and what the other alone pins.
func supersededNodeLocks(root, dir, scope string) []SkippedDir {
	var present []int
	for i, l := range nodeLocks {
		if st, err := os.Stat(filepath.Join(dir, l.file)); err == nil && !st.IsDir() {
			present = append(present, i)
		}
	}
	if len(present) < 2 {
		return nil
	}
	primary := -1
	have := map[string]bool{}
	var out []SkippedDir
	for _, i := range present {
		l := nodeLocks[i]
		pkgs := l.read(root, dir, scope)
		if primary < 0 {
			for _, r := range pkgs {
				if !r.Local {
					have[r.Name+"@"+r.Version] = true
				}
			}
			if len(have) > 0 {
				primary = i
			}
			continue
		}
		if l.file == "package-lock.json" && nodeLocks[primary].file == "npm-shrinkwrap.json" {
			continue // npm itself reads the shrinkwrap in its place
		}
		seen := map[string]bool{}
		var differ []string
		for _, r := range pkgs {
			k := r.Name + "@" + r.Version
			if r.Local || r.Version == "" || have[k] || seen[k] {
				continue
			}
			seen[k] = true
			differ = append(differ, r.Name+" "+r.Version)
		}
		if len(differ) == 0 {
			continue
		}
		sort.Strings(differ)
		n := len(differ)
		more := ""
		if n > 3 {
			more = " and " + itoa(n-3) + " more"
			differ = differ[:3]
		}
		out = append(out, SkippedDir{Dir: joinScope(scope, l.file),
			Reason: nodeLocks[primary].file + " is read in its place; it alone pins " + strings.Join(differ, ", ") + more})
	}
	return out
}
