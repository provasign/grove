package index

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/provasign/grove/internal/grovedir"
	"github.com/provasign/grove/internal/parser"
)

// DirFilter is the indexer's rule for which directories and files a walk of
// the repository covers: the built-in skip list, .gitignore and .groveignore
// files at every level, and Python environments. A watcher that uses it
// reacts to exactly the files the index reads.
type DirFilter struct {
	root   string
	ignore *ignoreMatcher
	skip   *parser.DirSkipper
}

// NewDirFilter loads the root's ignore files and its tracked-directory list.
func NewDirFilter(root string) *DirFilter {
	return &DirFilter{root: root, ignore: newIgnoreMatcher(root), skip: parser.NewDirSkipper(root)}
}

// Enter reports whether a walk descends into the directory absDir. When it
// does, the directory's own ignore files are loaded, so a walk must call
// Enter on a parent before its children.
func (f *DirFilter) Enter(absDir string) bool {
	rel, ok := f.rel(absDir)
	if !ok {
		return false
	}
	if rel == "" {
		return true
	}
	if f.skip.Skip(rel, filepath.Base(absDir)) || f.ignore.Ignored(rel, true) || isPythonEnvDir(absDir, filepath.Base(absDir)) {
		return false
	}
	f.ignore.LoadDir(absDir, rel)
	return true
}

// FileIgnored reports whether the file absPath is excluded by the ignore
// rules loaded so far or is a sensitive path the index never reads.
func (f *DirFilter) FileIgnored(absPath string) bool {
	rel, ok := f.rel(absPath)
	if !ok || rel == "" {
		return true
	}
	return isSensitivePath(rel) || f.ignore.Ignored(rel, false)
}

// LinkRead reports whether the symbolic link absPath leads to a file below
// the root that is read under its own name as well. A link gives a file a
// second name, and the rules go by names: settings.py -> .env had the
// secrets in it indexed. A directory the walk skips as no source of the
// project (vendor) does not count: who links to a file there means it.
func (f *DirFilter) LinkRead(absPath string) bool {
	target, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return false
	}
	root, err := filepath.EvalSymlinks(f.root)
	if err != nil {
		return false
	}
	if fi, err := os.Stat(target); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	at := &DirFilter{root: root, ignore: newIgnoreMatcher(root)}
	rel, ok := at.rel(target)
	if !ok || rel == "" {
		return false
	}
	dir := ""
	for parts := strings.Split(rel, "/"); len(parts) > 1; parts = parts[1:] {
		if name := strings.ToLower(parts[0]); name == ".git" || name == grovedir.Name {
			return false
		}
		dir = path.Join(dir, parts[0])
		if at.ignore.Ignored(dir, true) {
			return false
		}
		at.ignore.LoadDir(filepath.Join(root, filepath.FromSlash(dir)), dir)
	}
	return !at.FileIgnored(target)
}

func (f *DirFilter) rel(abs string) (string, bool) {
	rel, err := filepath.Rel(f.root, abs)
	if err != nil || rel == ".." || len(rel) > 2 && rel[:3] == ".."+string(filepath.Separator) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}
