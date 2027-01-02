package native

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/provasign/grove/internal/core"
)

// JavaCopies answers which copy of a class code means, where the repository
// declares it several times (guava/ and android/guava/). The compiler pass
// and the links made by name ask the same build files, so the two cannot
// disagree.
type JavaCopies struct{ c *javaCopies }

// NewJavaCopies is nil when no Java class is declared twice.
func NewJavaCopies(root string, symbols []core.SymbolRecord) *JavaCopies {
	// Two copies have the file's and the package's last name in common:
	// without such a pair no file is read.
	seen := map[string]bool{}
	tails := map[string]bool{}
	twice := false
	var files []string
	for i := range symbols {
		f := symbols[i].FilePath
		if symbols[i].Language != "java" || seen[f] {
			continue
		}
		seen[f] = true
		files = append(files, f)
		tail := path.Base(path.Dir(f)) + "/" + path.Base(f)
		if b := path.Base(f); b != "package-info.java" && b != "module-info.java" {
			twice = twice || tails[tail]
			tails[tail] = true
		}
	}
	if !twice {
		return nil
	}
	found := make([]string, len(files))
	var wg sync.WaitGroup
	n := min(runtime.GOMAXPROCS(0), len(files))
	for w := 0; w < n; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := w; i < len(files); i += n {
				found[i] = javaSourceRoot(root, files[i])
			}
		}()
	}
	wg.Wait()
	c := &javaCopies{rootOf: make(map[string]string, len(files)), holders: map[string][]string{}, asked: map[[2]string]javaMeant{}}
	roots := map[string]string{}
	twice = false
	for i, f := range files {
		r := found[i]
		c.rootOf[f], roots[r] = r, r
		rel := javaClassFile(filepath.ToSlash(f), r)
		c.holders[rel] = append(c.holders[rel], r)
		twice = twice || len(c.holders[rel]) > 1
	}
	if !twice {
		return nil
	}
	c.modules = newJavaModules(root, sortedKeys(roots))
	return &JavaCopies{c}
}

// Meant is the file code in from means by the class of file to: to itself,
// or another copy of it. said: a build file says so, it is not only the
// nearest. "" when nothing tells the copies apart.
func (j *JavaCopies) Meant(from, to string) (file string, said bool) { return j.c.meant(from, to) }

// Fingerprint changes when another file is meant somewhere: a copy came or
// went, or a build file names other modules. "" for no copies.
func (j *JavaCopies) Fingerprint() string {
	if j == nil {
		return ""
	}
	h := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(j.c.holders)) {
		if in := j.c.holders[rel]; len(in) > 1 {
			fmt.Fprintln(h, rel, slices.Sorted(slices.Values(in)))
		}
	}
	roots := map[string]bool{}
	for _, r := range j.c.rootOf {
		roots[r] = true
	}
	for _, r := range slices.Sorted(maps.Keys(roots)) {
		fmt.Fprintln(h, r, j.c.modules.seesAs(r, false), j.c.modules.seesAs(r, true))
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// JavaOddPackage is the package of a Java file that is not in the directory
// its package names, and whether it is such a file.
func JavaOddPackage(root, file string) (string, bool) {
	data, err := osReadFile(filepath.Join(root, file))
	if err != nil {
		return "", false
	}
	dir, pkg := filepath.ToSlash(filepath.Dir(file)), javaPackageOf(data)
	return pkg, javaRootOf(dir, pkg) == dir
}
