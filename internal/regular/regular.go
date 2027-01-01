// Package regular reads files of a tree that someone else may have written.
// Opening a named pipe blocks until somebody writes to it, and a device
// never ends: both can lie in an unpacked archive under any name.
package regular

import (
	"fmt"
	"io"
	"os"
)

// ReadFile is os.ReadFile for a regular file of at most max bytes; a link to
// one counts. Anything else is an error, and is not opened.
func ReadFile(path string, max int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("%s has %d bytes, more than the %d read", path, fi.Size(), max)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// Read is ReadFile with a limit no file that is meant to be read comes near.
func Read(path string) ([]byte, error) { return ReadFile(path, 1<<30) }
