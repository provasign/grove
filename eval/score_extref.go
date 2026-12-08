package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/provasign/grove/pkg/grove"
)

// External-reference accuracy (design section 7): per language, a small
// fixture repository and expectations written by hand from its source,
// not from grove's output. Each expected site names the key a consumer
// records, where, and the dependency and version the build uses there
// ("" for both when the origin cannot be known from the repository, as a
// Python import whose distribution is not installed).

// ExtRefFixture is a fixture's expect.json.
type ExtRefFixture struct {
	Language string `json:"language"`
	// Requires: programs that must be on PATH ("go", "mvn", "node"), and
	// "typescript" for a TypeScript package given by GROVE_TEST_TYPESCRIPT.
	// A fixture whose requirements are missing is reported as skipped.
	Requires []string       `json:"requires,omitempty"`
	Sites    []ExtRefExpect `json:"sites"`
}

// ExtRefExpect is one expected reference site.
type ExtRefExpect struct {
	Key        string `json:"key"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Dependency string `json:"dependency"`
	Version    string `json:"version"`
}

// ExtRefScore is one fixture's result.
type ExtRefScore struct {
	Fixture  string `json:"fixture"`
	Language string `json:"language"`
	Skipped  string `json:"skipped,omitempty"`
	Expected int    `json:"expected"`
	Recorded int    `json:"recorded"`
	Matched  int    `json:"matched"`
	// Precision and Recall of reference sites, on (key, file, line).
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	// VersionAccuracy: of the matched sites, the share attributed to the
	// expected dependency and version (or left unattributed when the
	// expectation is unknown).
	VersionAccuracy float64 `json:"versionAccuracy"`
	// UnknownShare: of the matched sites, the share with no attribution.
	UnknownShare float64  `json:"unknownShare"`
	Missing      []string `json:"missing,omitempty"`
	Extra        []string `json:"extra,omitempty"`
	WrongVersion []string `json:"wrongVersion,omitempty"`
}

// ScoreExtRefFixtures scores every fixture directory under dir (each holds
// expect.json and tree/), in name order.
func ScoreExtRefFixtures(ctx context.Context, dir string) ([]ExtRefScore, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []ExtRefScore
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s, err := ScoreExtRefFixture(ctx, filepath.Join(dir, e.Name()))
		if err != nil {
			return out, fmt.Errorf("%s: %w", e.Name(), err)
		}
		out = append(out, s)
	}
	return out, nil
}

// ScoreExtRefFixture indexes a copy of the fixture's tree and scores it.
func ScoreExtRefFixture(ctx context.Context, dir string) (ExtRefScore, error) {
	var fx ExtRefFixture
	raw, err := os.ReadFile(filepath.Join(dir, "expect.json"))
	if err != nil {
		return ExtRefScore{}, err
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		return ExtRefScore{}, fmt.Errorf("expect.json: %w", err)
	}
	score := ExtRefScore{Fixture: filepath.Base(dir), Language: fx.Language, Expected: len(fx.Sites)}
	if missing := missingRequirements(fx.Requires); missing != "" {
		score.Skipped = "missing " + missing
		return score, nil
	}
	tmp, err := os.MkdirTemp("", "grove-extref-")
	if err != nil {
		return score, err
	}
	defer os.RemoveAll(tmp)
	root, _ := filepath.EvalSymlinks(tmp)
	if err := copyTree(filepath.Join(dir, "tree"), root); err != nil {
		return score, err
	}
	if contains(fx.Requires, "typescript") {
		ts := os.Getenv("GROVE_TEST_TYPESCRIPT")
		if err := os.MkdirAll(filepath.Join(root, "node_modules"), 0o755); err != nil {
			return score, err
		}
		if err := os.Symlink(ts, filepath.Join(root, "node_modules", "typescript")); err != nil {
			return score, err
		}
	}
	eng, err := grove.Open(ctx, grove.Config{RepoRoot: root, OneShot: true})
	if err != nil {
		return score, err
	}
	if _, err := eng.Index(ctx, root); err != nil {
		eng.Close()
		return score, err
	}
	if err := eng.Close(); err != nil {
		return score, err
	}
	r, err := grove.OpenReader(root)
	if err != nil {
		return score, err
	}
	refs, err := r.AllExternalRefs(ctx)
	r.Close()
	if err != nil {
		return score, err
	}
	scoreExtRefs(&score, fx.Sites, refs, root)
	return score, nil
}

func scoreExtRefs(score *ExtRefScore, want []ExtRefExpect, refs []grove.ExternalRef, root string) {
	type site struct {
		key, file string
		line      int
	}
	id := func(s site) string { return fmt.Sprintf("%s %s:%d", s.key, s.file, s.line) }
	got := map[site]grove.ExternalRef{}
	for _, r := range refs {
		got[site{r.Key, r.File, r.Line}] = r
	}
	score.Recorded = len(got)
	deps := grove.ResolvedDependencies(root)
	expected := map[site]bool{}
	unknown, right := 0, 0
	for _, w := range want {
		s := site{w.Key, w.File, w.Line}
		expected[s] = true
		ref, ok := got[s]
		if !ok {
			score.Missing = append(score.Missing, id(s))
			continue
		}
		score.Matched++
		d, ok := grove.DependencyOfRef(root, deps, ref)
		name, version := "", ""
		if ok {
			name, version = d.Name, d.Version
		} else {
			unknown++
		}
		if name == w.Dependency && version == w.Version {
			right++
		} else {
			score.WrongVersion = append(score.WrongVersion, fmt.Sprintf("%s: %q %q, want %q %q", id(s), name, version, w.Dependency, w.Version))
		}
	}
	for s := range got {
		if !expected[s] {
			score.Extra = append(score.Extra, id(s))
		}
	}
	sort.Strings(score.Extra)
	score.Precision = share(score.Matched, score.Recorded)
	score.Recall = share(score.Matched, score.Expected)
	score.VersionAccuracy = share(right, score.Matched)
	if score.Expected > 0 && score.Matched == 0 {
		// Nothing found where sites were expected: no measure is perfect.
		score.Precision, score.VersionAccuracy = 0, 0
	}
	score.UnknownShare = 0
	if score.Matched > 0 {
		score.UnknownShare = ratio(unknown, score.Matched)
	}
}

// share is n/d to four places, and 1 for 0/0 (nothing expected, nothing
// recorded).
func share(n, d int) float64 {
	if d == 0 {
		return 1
	}
	return ratio(n, d)
}

func missingRequirements(reqs []string) string {
	var missing []string
	for _, r := range reqs {
		switch r {
		case "typescript":
			if ts := os.Getenv("GROVE_TEST_TYPESCRIPT"); ts == "" {
				missing = append(missing, "typescript (GROVE_TEST_TYPESCRIPT)")
			}
		default:
			if _, err := exec.LookPath(r); err != nil {
				missing = append(missing, r)
			}
		}
	}
	return strings.Join(missing, ", ")
}

func contains(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}

// copyTree copies a fixture tree, dotfiles included. A directory stored
// as _vendor or _node_modules (names the repository ignores) is restored
// to vendor or node_modules.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		parts := strings.Split(rel, string(filepath.Separator))
		for i, part := range parts {
			if part == "_vendor" || part == "_node_modules" {
				parts[i] = part[1:]
			}
		}
		target := filepath.Join(dst, filepath.Join(parts...))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}

// ExtRefMarkdown renders the scores as a table.
func ExtRefMarkdown(scores []ExtRefScore) string {
	var b strings.Builder
	b.WriteString("| Fixture | Language | Sites | Precision | Recall | Version accuracy | Unknown share |\n|---|---|---|---|---|---|---|\n")
	for _, s := range scores {
		if s.Skipped != "" {
			fmt.Fprintf(&b, "| %s | %s | %d | skipped: %s | | | |\n", s.Fixture, s.Language, s.Expected, s.Skipped)
			continue
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %.4f | %.4f | %.4f | %.4f |\n", s.Fixture, s.Language, s.Expected, s.Precision, s.Recall, s.VersionAccuracy, s.UnknownShare)
	}
	return b.String()
}
