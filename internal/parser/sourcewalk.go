package parser

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/provasign/grove/internal/regular"
)

// TreeFilter says which directories and files of a tree are read. The
// indexer's own (index.DirFilter) is given to the scans a query runs, so
// that an answer shows no file the index leaves out.
type TreeFilter interface {
	Enter(absDir string) bool
	FileIgnored(absPath string) bool
	// LinkRead reports whether the symbolic link absPath leads to a file
	// that is read under its own name.
	LinkRead(absPath string) bool
}

// TreeFilterFunc makes the filter for one walk of root.
type TreeFilterFunc func(root string) TreeFilter

// skipOnly is the filter where none is given: the directory rules, and no
// links.
type skipOnly struct {
	root string
	skip *DirSkipper
}

func (s skipOnly) Enter(dir string) bool     { return !s.skip.Skip(relOf(s.root, dir), filepath.Base(dir)) }
func (skipOnly) FileIgnored(abs string) bool { return false }
func (skipOnly) LinkRead(abs string) bool    { return false }

// maxScanBytes bounds a file a query-time scan reads. It is above what the
// index takes: a bundle of 12 MB declares nothing there and can still name
// what is asked for.
const maxScanBytes = 64 << 20

// walkSource calls visit for each file below root that filter lets through
// and that is a regular file, in the order of the walk; unread for what
// cannot be looked at.
func walkSource(root string, newFilter TreeFilterFunc, unread func(), visit func(abs, rel string)) error {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	var f TreeFilter
	if newFilter != nil {
		f = newFilter(root)
	} else {
		f = skipOnly{root, NewDirSkipper(root)}
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			unread() // count it, never silently absent
			return nil
		}
		if d.IsDir() {
			if p != root && !f.Enter(p) {
				return filepath.SkipDir
			}
			return nil
		}
		link := d.Type()&os.ModeSymlink != 0
		if !link && !d.Type().IsRegular() || f.FileIgnored(p) || link && !f.LinkRead(p) {
			return nil
		}
		visit(p, filepath.ToSlash(relPath(root, p)))
		return nil
	})
}

func readScanned(path string) ([]byte, error) { return regular.ReadFile(path, maxScanBytes) }
