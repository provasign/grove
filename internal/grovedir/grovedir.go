// Package grovedir is how Grove reaches its own folder in a repository,
// .grove. The folder lies in a tree that someone else may have written: git
// stores symbolic links, so a clone can bring .grove, or a file in it, as a
// link to any place of the user's. Everything read from or written to the
// folder goes through here.
package grovedir

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Name is the folder's name below a repository's root.
const Name = ".grove"

// ErrLinked is wrapped by the error for a folder or a file in it that is a
// symbolic link.
var ErrLinked = errors.New("is a symbolic link, which Grove does not follow")

// Path is the place of a file in root's folder. Use Read and Write for its
// content; Path is for messages and for tools that need a name.
func Path(root, name string) string { return filepath.Join(root, Name, name) }

// Check reports an error when root's folder, or something directly in it, is
// a symbolic link, or the folder is no folder. One that does not exist is
// fine.
func Check(root string) error {
	dir := filepath.Join(root, Name)
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if isLink(fi) {
		return fmt.Errorf("%s %w; remove the link, and Grove keeps its index in a folder there", dir, ErrLinked)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder; Grove keeps its index there", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // whoever opens it says why it cannot be read
	}
	for _, e := range entries {
		if e.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return fmt.Errorf("%s %w; remove it", filepath.Join(dir, e.Name()), ErrLinked)
		}
	}
	return nil
}

// isLink: on Windows a junction is not a symbolic link by its mode, and
// leads elsewhere all the same.
func isLink(fi fs.FileInfo) bool { return fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

// maxRead bounds a file of the folder. The largest, a listing of the Go
// packages of a large repository, is some tens of megabytes.
const maxRead = 1 << 30

// Read is the content of a file in root's folder: a regular file only, and
// not through a link.
func Read(root, name string) ([]byte, error) {
	if err := folderIsOwn(root); err != nil {
		return nil, err
	}
	p := Path(root, name)
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxRead))
}

// Write puts data into a file of root's folder, making the folder when there
// is none. The file is replaced, not written through: a link of its name is
// gone afterwards and what it led to is untouched. A reader sees the old
// content or the new.
func Write(root, name string, data []byte, perm fs.FileMode) error {
	if err := folderIsOwn(root); err != nil {
		return err
	}
	dir := filepath.Join(root, Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), perm)
	}
	if err == nil {
		err = os.Rename(f.Name(), Path(root, name))
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// folderIsOwn is Check without the files in the folder.
func folderIsOwn(root string) error {
	dir := filepath.Join(root, Name)
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if isLink(fi) {
		return fmt.Errorf("%s %w", dir, ErrLinked)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	return nil
}
