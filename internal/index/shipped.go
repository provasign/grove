package index

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/provasign/grove/internal/gitcmd"
	"github.com/provasign/grove/internal/grovedir"
)

// DropShipped removes an index that came with the repository: one that git
// tracks and that is as it was committed. Whoever wrote it decides what it
// says, down to which passes are complete, and an index run takes what is
// unchanged from it. It is for untrusted mode; a team that commits its index
// on purpose keeps it otherwise. An index made here differs from the
// committed file and stays. Without git there is nothing to tell them apart
// by (THREAT_MODEL.md).
func DropShipped(ctx context.Context, root string) error {
	if _, err := os.Lstat(filepath.Join(root, grovedir.Name)); err != nil {
		return nil
	}
	if err := grovedir.Check(root); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := gitcmd.Output(ctx, root, "ls-files", "-s", "-z", "--", grovedir.Name)
	if err != nil {
		return nil // no git, or no repository of its
	}
	var shipped []string
	for _, entry := range bytes.Split(out, []byte{0}) {
		// "100644 <blob> 0\t.grove/grove.db"
		meta, file, ok := strings.Cut(string(entry), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || path.Base(file) == ".gitignore" || path.Base(file) == "config.yaml" {
			continue
		}
		abs := filepath.Join(root, filepath.FromSlash(file))
		if sameBlob(abs, fields[1]) {
			shipped = append(shipped, abs)
		}
	}
	if len(shipped) == 0 {
		return nil
	}
	if _, err := RemoveIndex(ctx, root); err != nil {
		return err
	}
	for _, abs := range shipped {
		if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove what came with the repository: %w", err)
		}
	}
	return nil
}

// sameBlob reports whether the regular file abs has the content of the git
// object id.
func sameBlob(abs, id string) bool {
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer f.Close()
	var h hash.Hash = sha1.New()
	if len(id) == 2*sha256.Size {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", fi.Size())
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == id
}
