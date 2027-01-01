//go:build unix

package parser

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func scratchDir(t *testing.T) string {
	t.Helper()
	base, err := filepath.Abs("../../zz_scratch")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "t-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// A repository whose .git/config names a program as core.fsmonitor: listing
// the tracked files (which NewDirSkipper does at the start of every index
// and every References / MemberOccurrences / JSExportIndex scan) runs it.
func TestDirSkipperRunsNothingFromGitConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := scratchDir(t)
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.email=a@b", "-c", "user.name=x"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", ".")
	os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644)
	run("add", "a.go")
	run("commit", "-qm", "init")
	marker := filepath.Join(root, "RAN")
	hook := filepath.Join(root, "hook.sh")
	os.WriteFile(hook, []byte("#!/bin/sh\necho ran > '"+marker+"'\n"), 0o755)
	// What an attacker ships inside the repository's own .git/config.
	run("config", "core.fsmonitor", hook)

	NewDirSkipper(root)

	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("NewDirSkipper(%s) executed the program named by the repository's core.fsmonitor", root)
	}
}

// A FIFO with a source extension: the query-time scans read it with
// os.ReadFile and never return.
func TestReferencesSkipsFifo(t *testing.T) {
	root := scratchDir(t)
	os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n\nfunc Target() {}\n"), 0o644)
	fifo := filepath.Join(root, "x.go")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() { NewEngine().References(root, "Target"); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		// unblock the reader so the test process can exit
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Fatal("References blocked on a FIFO named x.go (no regular-file check before os.ReadFile)")
	}
}

func TestMemberOccurrencesSkipsFifo(t *testing.T) {
	root := scratchDir(t)
	fifo := filepath.Join(root, "x.go")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() { NewEngine().MemberOccurrences(root, "Target", []string{"go"}); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Fatal("MemberOccurrences blocked on a FIFO named x.go")
	}
}

// The .h content sniff opens the file before anything checks that it is a
// regular file. The indexer drops FIFO entries itself, but a symlink named
// x.h whose target is a FIFO inside the root passes its checks and reaches
// SupportedFile.
func TestHeaderSniffSkipsFifoBehindLink(t *testing.T) {
	root := scratchDir(t)
	fifo := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	link := filepath.Join(root, "x.h")
	if err := os.Symlink("pipe", link); err != nil {
		t.Skip(err)
	}
	done := make(chan struct{})
	go func() { SupportedFile(link); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Fatal("SupportedFile(x.h -> FIFO) blocked in the .h sniff")
	}
}
