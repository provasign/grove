package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// ResolvedAtIndexFile records, under .grove, the versions the build files
// gave when the index was last built, and the go.work the Go pass used.
const ResolvedAtIndexFile = "resolved-at-index.json"

type resolvedSnapshot struct {
	At     string     `json:"at"`
	GoWork string     `json:"goWork,omitempty"`
	Deps   []Resolved `json:"deps"`
}

// WriteResolvedAtIndex records ScanResolved(root) as the index's own.
func WriteResolvedAtIndex(root string) {
	goWork, _ := goWorkFor(root)
	b, err := json.Marshal(resolvedSnapshot{At: time.Now().UTC().Format(time.RFC3339), GoWork: goWork, Deps: ScanResolved(root)})
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Join(root, ".grove"), 0o755)
	_ = os.WriteFile(filepath.Join(root, ".grove", ResolvedAtIndexFile), b, 0o644)
}

// ResolvedAsIndexed gives the versions the index was built against, so
// each site keeps the selection the index made; where the build files say
// otherwise now, Current holds what they say and the note says so. A
// dependency added since is listed as unknown until the next index; one
// removed since is kept with a note. With no record (an index built before
// versions were recorded) it is ScanResolved(root).
func ResolvedAsIndexed(root string) []Resolved {
	current := ScanResolved(root)
	b, err := os.ReadFile(filepath.Join(root, ".grove", ResolvedAtIndexFile))
	var snap resolvedSnapshot
	if err != nil || json.Unmarshal(b, &snap) != nil {
		return current
	}
	type key struct{ scope, eco, name, path string }
	keyOf := func(r Resolved) key { return key{r.Scope, r.Ecosystem, r.Name, r.Path} }
	now := map[key]Resolved{}
	for _, r := range current {
		now[keyOf(r)] = r
	}
	nowWork, _ := goWorkDiscovered(root)
	var out []Resolved
	seen := map[key]bool{}
	for _, r := range snap.Deps {
		k := keyOf(r)
		seen[k] = true
		c, ok := now[k]
		switch {
		case !ok:
			r.Note = joinNote(r.Note, "no longer in the build files; the index was built with it")
		case c.Version != r.Version:
			r.Current = c.Version
			r.Note = joinNote(r.Note, c.Source+" now says "+orNone(c.Version)+"; the index was built when it said "+orNone(r.Version))
		}
		if r.Ecosystem == "go" && snap.GoWork != nowWork {
			r.Note = joinNote(r.Note, goWorkChange(snap.GoWork, nowWork))
		}
		out = append(out, r)
	}
	for _, c := range current {
		if seen[keyOf(c)] {
			continue
		}
		c.Current, c.Version, c.Evidence = c.Version, "", EvidenceUnknown
		c.Note = joinNote(c.Note, "added to "+c.Source+" after the index was built")
		out = append(out, c)
	}
	return out
}

func goWorkChange(indexed, now string) string {
	indexed, now = workName(indexed), workName(now)
	switch {
	case indexed == "":
		return "the index was built without a go.work; " + now + " now uses this module"
	case now == "":
		return "the index was built with " + indexed + ", which no longer uses this module"
	}
	return "the index was built with " + indexed + "; " + now + " now uses this module"
}

func orNone(v string) string {
	if v == "" {
		return "no version"
	}
	return v
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// workName shows a go.work by its place, not its machine path: the
// workspaces compared are above the repository.
func workName(p string) string {
	if p == "" {
		return ""
	}
	return "a go.work above the repository (" + filepath.Base(filepath.Dir(p)) + "/go.work)"
}
