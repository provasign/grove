package index

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/native"
)

// Changes the index has taken in but not worked through.
//
// A run replaces the changed files first and writes the edges last, minutes
// later when a compiler pass is in between. A run that stopped in the
// middle (Ctrl-C, a caller's timeout, a full disk) left files whose edges
// were deleted and whose content no longer counted as changed, and the next
// run accepted the index as finished: their callers were missing until
// --force. So what a run is about to replace is written down first
// (metaUnfinished) and struck out with the edge write; a run that finds the
// note works through those changes again before anything else.
//
// The same note exists per compiler pass (metaNativeOwed): an analyzer that
// failed or timed out on a changed file owes that file, and its next pass
// covers it.

const (
	// metaUnfinished: JSON changes, "" when the last run that wrote anything
	// finished.
	metaUnfinished = "index-unfinished"
	// metaNativeOwed: JSON object analyzer -> changes.
	metaNativeOwed = "native-owed"
	// metaGeneration counts the writes to the index (see
	// Indexer.Generation).
	metaGeneration = "index-generation"
)

// maxUnfinishedBytes and maxOwedBytes bound the notes. Past them the note
// says "all of it", which costs a full pass and no memory. Every run reads
// what is owed, so that one is smaller.
const maxUnfinishedBytes = 8 << 20

var maxOwedBytes = 2 << 20 // a variable for its test

// changes is a set of changed files and what the index held for them before.
type changes struct {
	// All: not listed; everything has to be worked through again.
	All bool `json:"all,omitempty"`
	// FileSet: files were added or removed among them.
	FileSet bool     `json:"fileSet,omitempty"`
	Files   []string `json:"files,omitempty"`
	// Symbols are the files' symbols before the first of the changes: ID,
	// file, kind, qualified name and signature.
	Symbols []symbolKey `json:"symbols,omitempty"`
	// Incoming are the compiler's edges from other files into them, which
	// replacing a file deletes.
	Incoming []core.Edge `json:"incoming,omitempty"`
	// Timeouts counts the passes that ran out of time on them. It is kept
	// here and not only in the retry schedule, which belongs to one machine:
	// a saved index that forgot it gave every later run the budget that had
	// just been too small.
	Timeouts int `json:"timeouts,omitempty"`
}

type symbolKey struct {
	ID        string `json:"id"`
	File      string `json:"f"`
	Kind      string `json:"k"`
	Name      string `json:"n"`
	Signature string `json:"s,omitempty"`
}

func (c *changes) symbols() []core.SymbolRecord {
	if c == nil {
		return nil
	}
	out := make([]core.SymbolRecord, len(c.Symbols))
	for i, k := range c.Symbols {
		out[i] = core.SymbolRecord{ID: k.ID, FilePath: k.File, Kind: core.SymbolKind(k.Kind), QualifiedName: k.Name, Signature: k.Signature}
	}
	return out
}

// add merges later changes into c. A file in both keeps what the index held
// before the earlier change: no edges were written for the state between.
func (c *changes) add(later changes) {
	c.All = c.All || later.All
	c.FileSet = c.FileSet || later.FileSet
	c.Timeouts += later.Timeouts
	have := map[string]bool{}
	for _, f := range c.Files {
		have[f] = true
	}
	for _, k := range later.Symbols {
		if !have[k.File] {
			c.Symbols = append(c.Symbols, k)
		}
	}
	for _, f := range later.Files {
		if !have[f] {
			have[f] = true
			c.Files = append(c.Files, f)
		}
	}
	sort.Strings(c.Files)
	type key struct {
		from, to string
		typ      core.EdgeType
	}
	seen := map[key]bool{}
	kept := c.Incoming[:0]
	for _, list := range [][]core.Edge{c.Incoming, later.Incoming} {
		for _, e := range list {
			k := key{e.From, e.To, e.Type}
			// An edge from a changed file is that file's own fact, old now.
			if seen[k] || have[nodeFile(e.From)] {
				continue
			}
			seen[k] = true
			kept = append(kept, e)
		}
	}
	c.Incoming = kept
}

// nodeFile is the file an edge endpoint belongs to.
func nodeFile(node string) string {
	if f, ok := strings.CutPrefix(node, "file:"); ok {
		return f
	}
	f, _, _ := strings.Cut(node, "::")
	return f
}

// in keeps the changes to files of the given languages.
func (c *changes) in(languages []string, languageOf func(string) string) changes {
	want := map[string]bool{}
	for _, l := range languages {
		want[l] = true
	}
	out := changes{All: c.All, FileSet: c.FileSet}
	keep := map[string]bool{}
	for _, f := range c.Files {
		if want[languageOf(f)] {
			keep[f] = true
			out.Files = append(out.Files, f)
		}
	}
	for _, k := range c.Symbols {
		if keep[k.File] {
			out.Symbols = append(out.Symbols, k)
		}
	}
	for _, e := range c.Incoming {
		if keep[nodeFile(e.To)] {
			out.Incoming = append(out.Incoming, e)
		}
	}
	return out
}

func (i *Indexer) loadUnfinished(ctx context.Context) (*changes, error) {
	raw, ok, err := i.store.GetMeta(ctx, metaUnfinished)
	if err != nil || !ok || raw == "" {
		return nil, err
	}
	var c changes
	if json.Unmarshal([]byte(raw), &c) != nil {
		return &changes{All: true}, nil
	}
	return &c, nil
}

func (i *Indexer) loadNativeOwed(ctx context.Context) map[string]*changes {
	return nativeOwed(ctx, i.store)
}

// pendingAnalysis lists what is left to analyze after a run: the changed files
// an analyzer owes, and the full passes that did not get to their end.
// was holds the analyzers that had completed a pass before the run, earlier
// what the index said was pending.
//
// An analyzer whose tool was never there is not in it: nothing in the index
// comes from it. One whose tool went missing is, once files changed.
func pendingAnalysis(completed, was map[string]bool, owed map[string]*changes, res native.Result, earlier []core.PendingAnalysis) []core.PendingAnalysis {
	before := map[string]core.PendingAnalysis{}
	for _, p := range earlier {
		before[p.Analyzer] = p
	}
	out := []core.PendingAnalysis{}
	for _, a := range native.PriorityAnalyzers() {
		name := a.Name()
		if slices.Contains(res.NoFiles, name) || slices.Contains(res.Disabled, name) {
			continue
		}
		why, tried := res.Incomplete[name]
		last, known := before[name]
		p := core.PendingAnalysis{Analyzer: name, Languages: a.Languages(), Reason: last.Reason, TimedOut: last.TimedOut, Stale: was[name] || last.Stale}
		if tried {
			p.Reason, p.TimedOut = why.Reason, why.TimedOut
		}
		switch {
		case owed[name] != nil:
			p.Files = len(owed[name].Files)
		case completed[name], !tried && !known:
			continue
		case tried && why.Unavailable && !was[name] && !known, tried && why.Reason == native.PartialResult:
			continue
		}
		out = append(out, p)
	}
	return out
}

// NativeOwing names the analyzers that have changed files left to analyze.
func NativeOwing(ctx context.Context, st metaReader) map[string]bool {
	out := map[string]bool{}
	for name := range nativeOwed(ctx, st) {
		out[name] = true
	}
	return out
}

type metaReader interface {
	GetMeta(context.Context, string) (string, bool, error)
}

func nativeOwed(ctx context.Context, st metaReader) map[string]*changes {
	out := map[string]*changes{}
	if raw, ok, err := st.GetMeta(ctx, metaNativeOwed); err == nil && ok && raw != "" {
		if json.Unmarshal([]byte(raw), &out) != nil || out == nil {
			out = map[string]*changes{}
		}
	}
	for name, c := range out {
		if c == nil {
			delete(out, name)
		}
	}
	return out
}

// Generation names the state of the store this indexer last read or wrote.
// Every run that changes the index gives it a new one, so a long-lived
// process can tell whether what it holds in memory is still what is stored:
// another process may have indexed in between.
func (i *Indexer) Generation() string { return i.generation }

func (i *Indexer) loadGeneration(ctx context.Context) error {
	gen, _, err := i.store.GetMeta(ctx, metaGeneration)
	if err == nil {
		if gen == "" {
			gen = "0"
		}
		i.generation = gen
	}
	return err
}

// nextGeneration counts on, with a random part: an index that was deleted
// and built again starts counting anew and must not look like the old one.
func (i *Indexer) nextGeneration() string {
	count, _, _ := strings.Cut(i.generation, "-")
	n, _ := strconv.ParseInt(count, 10, 64)
	var b [4]byte
	_, _ = rand.Read(b[:])
	return strconv.FormatInt(n+1, 10) + "-" + hex.EncodeToString(b[:])
}

// StoredGeneration reads the generation of an index (see Generation).
func StoredGeneration(ctx context.Context, st metaReader) (string, error) {
	gen, _, err := st.GetMeta(ctx, metaGeneration)
	if err == nil && gen == "" {
		gen = "0"
	}
	return gen, err
}

// Unfinished reports whether the last run that changed the index stopped
// before it was done.
func Unfinished(ctx context.Context, st metaReader) (bool, error) {
	raw, _, err := st.GetMeta(ctx, metaUnfinished)
	return raw != "", err
}

// beginWrites notes what this run is about to replace, before it replaces
// any of it.
func (i *Indexer) beginWrites(ctx context.Context, c changes) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if len(raw) > maxUnfinishedBytes {
		if raw, err = json.Marshal(changes{All: true}); err != nil {
			return err
		}
	}
	gen := i.nextGeneration()
	if err := i.store.SetMetas(ctx, map[string]string{metaUnfinished: string(raw), metaGeneration: gen}); err != nil {
		return err
	}
	i.generation = gen
	return nil
}

// endWrites strikes the note out: the index holds everything the run took
// in. values are what the run learned besides, true only from now on.
func (i *Indexer) endWrites(ctx context.Context, values map[string]string) error {
	gen := i.nextGeneration()
	values[metaUnfinished], values[metaGeneration] = "", gen
	if err := i.store.SetMetas(ctx, values); err != nil {
		return err
	}
	i.generation = gen
	return nil
}
