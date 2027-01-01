package index

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/regular"
	"github.com/provasign/grove/internal/store"
)

// indexProgress persists an index run's phase, progress counter and native
// verdicts to the store's meta table so `grove status` can report them while
// the run is in flight and after it finishes. Writes are best-effort (a
// failed meta write never fails the index) and throttled to one per second
// per key, since the call resolver reports every few hundred symbols.
type indexProgress struct {
	store  *store.Store
	root   string   // repository root, for the git state stamped at finish
	linked []string // linked repositories this run was given

	mu        sync.Mutex
	lastWrite time.Time
	pending   string // latest progress text not yet written
	phaseName string
	started   bool // start ran (the index lock was held); finish is a no-op otherwise

	// notify, when set, is told every phase and progress text as it
	// happens, unthrottled and in process: a caller showing progress to a
	// person does not poll the store for it.
	notify func(phase, text string)
}

// tell passes a phase and its progress text to notify.
func (p *indexProgress) tell(phase, text string) {
	if p != nil && p.notify != nil {
		p.notify(phase, text)
	}
}

func newIndexProgress(st *store.Store) *indexProgress {
	return &indexProgress{store: st}
}

// What gitHead takes from .git: the tree may not be the user's own, and
// these files can name any other file of theirs, whose content would be kept
// in the index as the commit.
const maxGitFile = 64 << 10

var (
	gitRefName = regexp.MustCompile(`^refs/[^\x00-\x20\x7f\\~^:?*\[]+$`)
	gitCommit  = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// commitID is s when it is the name of a commit, else "".
func commitID(s string) string {
	if gitCommit.MatchString(s) {
		return s
	}
	return ""
}

// gitHead reads the checked-out commit and branch from .git directly: no
// subprocess on every index run. It follows a worktree's "gitdir:" file and
// resolves a branch through loose refs, then packed-refs. Anything it cannot
// read gives "" (not a git work tree, or an unusual layout), which a reader
// treats as "unknown", never as "unchanged".
func gitHead(root string) (head, ref string) {
	if root == "" {
		return "", ""
	}
	gitDir := filepath.Join(root, ".git")
	if data, err := regular.ReadFile(gitDir, maxGitFile); err == nil { // worktree or submodule
		line := strings.TrimSpace(string(data))
		p, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return "", ""
		}
		gitDir = strings.TrimSpace(p)
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(root, gitDir)
		}
	}
	data, err := regular.ReadFile(filepath.Join(gitDir, "HEAD"), maxGitFile)
	if err != nil {
		return "", ""
	}
	line := strings.TrimSpace(string(data))
	name, symbolic := strings.CutPrefix(line, "ref:")
	if !symbolic {
		return commitID(line), "" // detached
	}
	name = strings.TrimSpace(name)
	if !gitRefName.MatchString(name) || strings.Contains(name, "..") {
		return "", ""
	}
	ref = strings.TrimPrefix(name, "refs/heads/")
	// A worktree keeps HEAD in its own directory and refs in the common one.
	common := gitDir
	if data, err := regular.ReadFile(filepath.Join(gitDir, "commondir"), maxGitFile); err == nil {
		c := strings.TrimSpace(string(data))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitDir, c)
		}
		common = c
	}
	for _, dir := range []string{gitDir, common} {
		if data, err := regular.ReadFile(filepath.Join(dir, filepath.FromSlash(name)), maxGitFile); err == nil {
			return commitID(strings.TrimSpace(string(data))), ref
		}
	}
	if data, err := regular.Read(filepath.Join(common, "packed-refs")); err == nil {
		for _, l := range strings.Split(string(data), "\n") {
			if sha, n, ok := strings.Cut(strings.TrimSpace(l), " "); ok && n == name {
				return commitID(sha), ref
			}
		}
	}
	return "", ref // a branch with no commit yet
}

// start stamps the run's start time and clears the previous run's end.
func (p *indexProgress) start(ctx context.Context) {
	if p == nil || p.store == nil {
		return
	}
	p.mu.Lock()
	p.started = true
	p.mu.Unlock()
	_ = p.store.SetMeta(ctx, core.MetaIndexStarted, time.Now().UTC().Format(time.RFC3339))
	_ = p.store.SetMeta(ctx, core.MetaIndexFinished, "")
	_ = p.store.SetMeta(ctx, core.MetaIndexProgress, "")
}

// phase records a new phase and its opening progress text immediately.
func (p *indexProgress) phase(name, progress string) {
	if p == nil || p.store == nil {
		return
	}
	p.mu.Lock()
	p.phaseName = name
	p.pending = progress
	p.lastWrite = time.Now()
	p.mu.Unlock()
	ctx := context.Background()
	_ = p.store.SetMeta(ctx, core.MetaIndexPhase, name)
	_ = p.store.SetMeta(ctx, core.MetaIndexProgress, progress)
	p.tell(name, progress)
}

// progress records a progress text from the indexing goroutine, writing it
// through when at least a second has passed since the last write.
func (p *indexProgress) progress(text string) {
	if p == nil || p.store == nil {
		return
	}
	p.mu.Lock()
	p.pending = text
	phase := p.phaseName
	due := time.Since(p.lastWrite) >= time.Second
	if due {
		p.lastWrite = time.Now()
	}
	p.mu.Unlock()
	if due {
		_ = p.store.SetMeta(context.Background(), core.MetaIndexProgress, text)
	}
	p.tell(phase, text)
}

// progressAsync records a progress text from a worker goroutine without
// touching the store (SQLite has one writer, and the indexing goroutine
// owns it); flush writes the latest value.
func (p *indexProgress) progressAsync(text string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.pending = text
	phase := p.phaseName
	p.mu.Unlock()
	p.tell(phase, text)
}

// flush writes the latest pending progress text.
func (p *indexProgress) flush(ctx context.Context) {
	if p == nil || p.store == nil {
		return
	}
	p.mu.Lock()
	text := p.pending
	p.lastWrite = time.Now()
	p.mu.Unlock()
	if text != "" {
		_ = p.store.SetMeta(ctx, core.MetaIndexProgress, text)
	}
}

// finish stamps the run's end and final phase.
func (p *indexProgress) finish(runErr error) {
	if p == nil || p.store == nil {
		return
	}
	p.mu.Lock()
	started := p.started
	p.mu.Unlock()
	if !started {
		return // never held the lock (e.g. lock acquisition failed): not our run
	}
	ctx := context.Background()
	phase := "complete"
	if runErr != nil {
		phase = "failed: " + runErr.Error()
	}
	_ = p.store.SetMeta(ctx, core.MetaIndexPhase, phase)
	_ = p.store.SetMeta(ctx, core.MetaIndexProgress, "")
	_ = p.store.SetMeta(ctx, core.MetaIndexFinished, time.Now().UTC().Format(time.RFC3339))
	p.tell(phase, "")
	if runErr != nil {
		// The index is not of this tree: whoever asks which commit it
		// describes gets the last one it did.
		return
	}
	head, ref := gitHead(p.root)
	_ = p.store.SetMeta(ctx, core.MetaIndexHead, head)
	_ = p.store.SetMeta(ctx, core.MetaIndexRef, ref)
	_ = p.store.SetMeta(ctx, core.MetaIndexLinked, LinkedDigest(p.linked))
}

// LinkedDigest identifies a set of linked repositories, whatever their
// order. The empty set is "".
func LinkedDigest(roots []string) string {
	if len(roots) == 0 {
		return ""
	}
	sorted := append([]string(nil), roots...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:8])
}
