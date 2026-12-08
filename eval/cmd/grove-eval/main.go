// grove-eval scores Grove's graph edges against typed-toolchain ground truth.
//
//	grove-eval truth --repo PATH --out truth.jsonl [--include-tests] [--commit SHA]
//	grove-eval score --repo PATH --truth truth.jsonl --out-dir DIR
//	grove-eval run   --repo PATH --out-dir DIR [--include-tests] [--commit SHA]
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/provasign/grove/eval"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "truth":
		err = cmdTruth(os.Args[2:])
	case "score":
		err = cmdScore(os.Args[2:])
	case "score-impact":
		err = cmdScoreImpact(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "universe":
		err = cmdUniverse(os.Args[2:])
	case "extref":
		err = cmdExtRef(os.Args[2:])
	case "extref-kotlin":
		err = cmdExtRefKotlin(os.Args[2:])
	case "crypto":
		err = cmdCrypto(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "grove-eval:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  grove-eval truth --repo PATH --out truth.jsonl [--include-tests] [--commit SHA]
  grove-eval score --repo PATH --truth truth.jsonl --out-dir DIR
  grove-eval run   --repo PATH --out-dir DIR [--include-tests] [--commit SHA]
  grove-eval extref [--fixtures DIR] [--out-dir DIR] [--baseline baseline.json]
  grove-eval extref-kotlin --repo DIR [--out FILE]   (indexes DIR in place)
  grove-eval crypto --repo DIR [--lang go|java|ts] [--out FILE]   (indexes DIR in place)`)
	os.Exit(2)
}

func cmdUniverse(args []string) error {
	fs := flag.NewFlagSet("universe", flag.ExitOnError)
	repo := fs.String("repo", "", "repository root")
	truth := fs.String("truth", "", "truth JSONL path")
	_ = fs.Parse(args)
	if *repo == "" || *truth == "" {
		return fmt.Errorf("universe: --repo and --truth are required")
	}
	_, edges, err := eval.ReadTruth(*truth)
	if err != nil {
		return err
	}
	return eval.UniverseReport(context.Background(), *repo, edges)
}

func truthEnv() []string {
	// GOWORK=off keeps go.work files in parent directories from changing
	// what the oracle type-checks.
	return append(os.Environ(), "GOWORK=off")
}

func cmdTruth(args []string) error {
	fs := flag.NewFlagSet("truth", flag.ExitOnError)
	repo := fs.String("repo", "", "repository root")
	out := fs.String("out", "", "output truth JSONL path")
	commit := fs.String("commit", "", "commit SHA recorded in the header")
	lang := fs.String("lang", "go", "oracle language: go (ssa+vta), java (javac+javap), rust (rust-analyzer scip), csharp (Roslyn), php, cfamily/c/cpp (scip-clang), swift (sourcekitten index), kotlin (kotlinc+javap), or objc (clang AST)")
	includeTests := fs.Bool("include-tests", false, "include _test.go packages")
	_ = fs.Parse(args)
	if *repo == "" || *out == "" {
		return fmt.Errorf("truth: --repo and --out are required")
	}
	var header eval.TruthFile
	var edges []eval.TruthEdge
	var err error
	switch *lang {
	case "java":
		header, edges, err = eval.JavaCallTruth(*repo)
		header.Commit = *commit
	case "rust":
		header, edges, err = eval.RustCallTruth(*repo)
		header.Commit = *commit
	case "csharp":
		header, edges, err = eval.CSharpCallTruth(*repo)
		header.Commit = *commit
	case "php":
		header, edges, err = eval.PHPCallTruth(*repo)
		header.Commit = *commit
	case "cfamily", "c", "cpp":
		header, edges, err = eval.CFamilyCallTruth(*repo)
		header.Commit = *commit
	case "swift":
		header, edges, err = eval.SwiftCallTruth(*repo)
		header.Commit = *commit
	case "kotlin":
		header, edges, err = eval.KotlinCallTruth(*repo)
		header.Commit = *commit
	case "objc":
		header, edges, err = eval.ObjCCallTruth(*repo)
		header.Commit = *commit
	case "clang":
		header, edges, err = eval.CClangCallTruth(*repo)
		header.Commit = *commit
	default:
		header, edges, err = generateTruth(*repo, *commit, *includeTests)
	}
	if err != nil {
		return err
	}
	if err := eval.WriteTruth(*out, header, edges); err != nil {
		return err
	}
	fmt.Printf("truth: %d functions, %d edges -> %s\n", header.Functions, header.Edges, *out)
	return nil
}

func cmdScore(args []string) error {
	fs := flag.NewFlagSet("score", flag.ExitOnError)
	repo := fs.String("repo", "", "repository root")
	truth := fs.String("truth", "", "truth JSONL path")
	outDir := fs.String("out-dir", "", "directory for scorecard.json/.md")
	baseline := fs.String("baseline", "", "baseline JSON; exit 1 if precision/recall regress below it")
	_ = fs.Parse(args)
	if *repo == "" || *truth == "" || *outDir == "" {
		return fmt.Errorf("score: --repo, --truth and --out-dir are required")
	}
	header, edges, err := eval.ReadTruth(*truth)
	if err != nil {
		return err
	}
	card, err := score(*repo, *outDir, header, edges)
	if err != nil {
		return err
	}
	if *baseline != "" {
		return gate(card, *baseline)
	}
	return nil
}

func cmdScoreImpact(args []string) error {
	fs := flag.NewFlagSet("score-impact", flag.ExitOnError)
	repo := fs.String("repo", "", "repository root")
	truth := fs.String("truth", "", "calls truth JSONL path")
	depth := fs.Int("depth", 2, "reverse-reachability depth")
	minConf := fs.Float64("min-path-conf", 0, "prune when path confidence product falls below this")
	sweep := fs.Bool("sweep", false, "print a table over thresholds instead of one run")
	_ = fs.Parse(args)
	if *repo == "" || *truth == "" {
		return fmt.Errorf("score-impact: --repo and --truth are required")
	}
	header, edges, err := eval.ReadTruth(*truth)
	if err != nil {
		return err
	}
	thresholds := []float64{*minConf}
	if *sweep {
		thresholds = []float64{0, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9}
	}
	for _, t := range thresholds {
		card, err := eval.ScoreImpact(context.Background(), *repo, header, edges, *depth, t)
		if err != nil {
			return err
		}
		fmt.Println("score-impact:", card.SummaryLine())
	}
	return nil
}

type baselineEntry struct {
	Commit    string  `json:"commit"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	// MinUniverse is the symbol-match floor — the language-version-drift
	// canary. When a tree-sitter grammar falls behind new syntax, symbols
	// stop being extracted and drop out of universe matching before edge
	// scores move. Truth snapshots are pinned, so this is the first metric
	// to sag when a grammar bump (or extractor regression) loses symbols.
	MinUniverse float64 `json:"minUniverse"`
	Tolerance   float64 `json:"tolerance"`
	// External-reference fixtures ("extref/<fixture>"): the version
	// attribution floor and the unknown-origin ceiling.
	VersionAccuracy float64 `json:"versionAccuracy,omitempty"`
	MaxUnknownShare float64 `json:"maxUnknownShare,omitempty"`
}

func gate(card eval.Scorecard, baselinePath string) error {
	raw, err := os.ReadFile(baselinePath)
	if err != nil {
		return err
	}
	var entries map[string]baselineEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("%s: %w", baselinePath, err)
	}
	entry, ok := entries[card.Repo]
	if !ok {
		return fmt.Errorf("gate: no baseline entry for repo %q in %s", card.Repo, baselinePath)
	}
	tol := entry.Tolerance
	var failures []string
	if card.Precision < entry.Precision-tol {
		failures = append(failures, fmt.Sprintf("precision %.4f < baseline %.4f (tol %.4f)", card.Precision, entry.Precision, tol))
	}
	if card.Recall < entry.Recall-tol {
		failures = append(failures, fmt.Sprintf("recall %.4f < baseline %.4f (tol %.4f)", card.Recall, entry.Recall, tol))
	}
	if entry.MinUniverse > 0 && card.SymbolMatchRate < entry.MinUniverse-tol {
		failures = append(failures, fmt.Sprintf("universe match %.4f < floor %.4f — symbol extraction lost declarations (grammar drift?)", card.SymbolMatchRate, entry.MinUniverse))
	}
	if len(failures) > 0 {
		return fmt.Errorf("gate: %s regressed: %s", card.Repo, strings.Join(failures, "; "))
	}
	fmt.Printf("gate: %s within baseline (P %.4f ≥ %.4f, R %.4f ≥ %.4f, tol %.4f)\n",
		card.Repo, card.Precision, entry.Precision, card.Recall, entry.Recall, tol)
	return nil
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	repo := fs.String("repo", "", "repository root")
	outDir := fs.String("out-dir", "", "directory for truth + scorecard outputs")
	commit := fs.String("commit", "", "commit SHA recorded in the header")
	includeTests := fs.Bool("include-tests", false, "include _test.go packages")
	_ = fs.Parse(args)
	if *repo == "" || *outDir == "" {
		return fmt.Errorf("run: --repo and --out-dir are required")
	}
	header, edges, err := generateTruth(*repo, *commit, *includeTests)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	truthPath := filepath.Join(*outDir, "calls-truth.jsonl")
	if err := eval.WriteTruth(truthPath, header, edges); err != nil {
		return err
	}
	fmt.Printf("truth: %d functions, %d edges -> %s\n", header.Functions, header.Edges, truthPath)
	_, err = score(*repo, *outDir, header, edges)
	return err
}

func generateTruth(repo, commit string, includeTests bool) (eval.TruthFile, []eval.TruthEdge, error) {
	header, edges, err := eval.GoCallTruth(eval.GoTruthOptions{
		RepoRoot:     repo,
		IncludeTests: includeTests,
		Env:          truthEnv(),
	})
	if err != nil {
		return header, edges, err
	}
	header.Commit = commit
	return header, edges, nil
}

func score(repo, outDir string, header eval.TruthFile, edges []eval.TruthEdge) (eval.Scorecard, error) {
	card, err := eval.ScoreCalls(context.Background(), repo, header, edges)
	if err != nil {
		return card, err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return card, err
	}
	js, err := json.MarshalIndent(card, "", "  ")
	if err != nil {
		return card, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "scorecard.json"), append(js, '\n'), 0o644); err != nil {
		return card, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "scorecard.md"), []byte(card.Markdown()), 0o644); err != nil {
		return card, err
	}
	fmt.Printf("score: universe %d/%d (%.1f%%) · grove %d edges · oracle %d edges · P %.4f R %.4f F1 %.4f\n",
		card.MatchedUniverse, card.TruthFunctions, card.SymbolMatchRate*100,
		card.GroveEdges, card.TruthEdges, card.Precision, card.Recall, card.F1)
	if card.DeclCovered > 0 {
		fmt.Printf("score: %d missed runtime edges bound to the overridden declaration (recall counting them %.4f; not gated)\n",
			card.DeclCovered, card.RecallWithDecl)
	}
	fmt.Printf("score: wrote %s and %s\n", filepath.Join(outDir, "scorecard.json"), filepath.Join(outDir, "scorecard.md"))
	return card, nil
}

// cmdExtRef scores the external-reference fixtures (design section 7):
// per language, reference-site precision and recall, version attribution
// accuracy and the share of sites with unknown origin.
// cmdExtRefKotlin scores a Kotlin repository's library member references
// against kotlinc bytecode (eval.ScoreKotlinRefs). It indexes the
// repository in place: give it a copy.
func cmdExtRefKotlin(args []string) error {
	fs := flag.NewFlagSet("extref-kotlin", flag.ExitOnError)
	repo := fs.String("repo", "", "Kotlin repository with a Maven or Gradle build (indexed in place)")
	out := fs.String("out", "", "write the score as JSON here")
	_ = fs.Parse(args)
	if *repo == "" {
		return fmt.Errorf("--repo is required")
	}
	s, err := eval.ScoreKotlinRefs(context.Background(), *repo)
	if err != nil {
		return err
	}
	fmt.Printf("%s: %d Kotlin file(s); bytecode references %d, recorded %d, matched %d; precision %.4f, recall %.4f\n",
		s.Repo, s.Files, s.Truth, s.Recorded, s.Matched, s.Precision, s.Recall)
	for _, m := range s.Missing {
		fmt.Println("  missing: " + m)
	}
	for _, e := range s.Extra {
		fmt.Println("  extra:   " + e)
	}
	if *out != "" {
		js, _ := json.MarshalIndent(s, "", "  ")
		return os.WriteFile(*out, append(js, '\n'), 0o644)
	}
	return nil
}

func cmdCrypto(args []string) error {
	fs := flag.NewFlagSet("crypto", flag.ExitOnError)
	repo := fs.String("repo", "", "repository (indexed in place)")
	lang := fs.String("lang", "go", "go | java | ts")
	out := fs.String("out", "", "write the score, with the oracle's sites, as JSON here")
	_ = fs.Parse(args)
	if *repo == "" {
		return fmt.Errorf("--repo is required")
	}
	ctx := context.Background()
	var oracle func() ([]eval.CryptoSite, map[string]bool, error)
	var inScope func(string) bool
	switch *lang {
	case "go":
		oracle = func() ([]eval.CryptoSite, map[string]bool, error) {
			return eval.GoCryptoTruth(*repo, []string{"GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off"})
		}
		inScope = eval.GoCryptoKey
	case "java":
		oracle = func() ([]eval.CryptoSite, map[string]bool, error) {
			sites, err := eval.JavaCryptoTruth(ctx, *repo)
			return sites, nil, err
		}
		inScope = eval.JavaCryptoKey
	case "ts":
		oracle = func() ([]eval.CryptoSite, map[string]bool, error) {
			sites, err := eval.TSCryptoTruth(ctx, *repo)
			return sites, nil, err
		}
		inScope = eval.TSCryptoKey
	default:
		return fmt.Errorf("--lang %s: not supported yet", *lang)
	}
	s, err := eval.ScoreCrypto(ctx, *repo, *lang, oracle, inScope)
	if err != nil {
		return err
	}
	fmt.Printf("%s (%s): oracle %d site(s), recorded %d, matched %d, missing %d, extra %d; constant arguments checked %d, differing %d\n",
		s.Repo, s.Language, s.Truth, s.Recorded, s.Matched, len(s.Missing), len(s.Extra), s.ArgsChecked, len(s.ArgMismatch))
	for _, m := range s.Missing {
		fmt.Printf("  missing: %s %s:%d\n", m.Key, m.File, m.Line)
	}
	for _, e := range s.Extra {
		fmt.Println("  extra:   " + e)
	}
	for _, e := range s.ArgMismatch {
		fmt.Println("  args:    " + e)
	}
	if *out != "" {
		js, _ := json.MarshalIndent(s, "", "  ")
		return os.WriteFile(*out, append(js, '\n'), 0o644)
	}
	return nil
}

func cmdExtRef(args []string) error {
	fs := flag.NewFlagSet("extref", flag.ExitOnError)
	dir := fs.String("fixtures", "testdata/extref", "directory of fixtures (each: expect.json, tree/)")
	outDir := fs.String("out-dir", "", "directory for extref-scorecard.json and .md")
	baseline := fs.String("baseline", "", "baseline JSON; exit 1 if a fixture regresses or a gated fixture was skipped")
	_ = fs.Parse(args)
	scores, err := eval.ScoreExtRefFixtures(context.Background(), *dir)
	if err != nil {
		return err
	}
	md := eval.ExtRefMarkdown(scores)
	fmt.Print(md)
	for _, s := range scores {
		for _, m := range s.Missing {
			fmt.Printf("  %s missing: %s\n", s.Fixture, m)
		}
		for _, m := range s.Extra {
			fmt.Printf("  %s extra: %s\n", s.Fixture, m)
		}
		for _, m := range s.WrongVersion {
			fmt.Printf("  %s version: %s\n", s.Fixture, m)
		}
	}
	if *outDir != "" {
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			return err
		}
		js, _ := json.MarshalIndent(scores, "", "  ")
		if err := os.WriteFile(filepath.Join(*outDir, "extref-scorecard.json"), append(js, '\n'), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(*outDir, "extref-scorecard.md"), []byte(md), 0o644); err != nil {
			return err
		}
	}
	if *baseline == "" {
		return nil
	}
	return gateExtRef(scores, *baseline)
}

func gateExtRef(scores []eval.ExtRefScore, baselinePath string) error {
	raw, err := os.ReadFile(baselinePath)
	if err != nil {
		return err
	}
	var entries map[string]baselineEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("%s: %w", baselinePath, err)
	}
	var failures []string
	for _, s := range scores {
		name := "extref/" + s.Fixture
		entry, ok := entries[name]
		if !ok {
			failures = append(failures, name+": no baseline entry")
			continue
		}
		if s.Skipped != "" {
			failures = append(failures, name+": skipped ("+s.Skipped+")")
			continue
		}
		tol := entry.Tolerance
		if s.Precision < entry.Precision-tol {
			failures = append(failures, fmt.Sprintf("%s: precision %.4f < baseline %.4f", name, s.Precision, entry.Precision))
		}
		if s.Recall < entry.Recall-tol {
			failures = append(failures, fmt.Sprintf("%s: recall %.4f < baseline %.4f", name, s.Recall, entry.Recall))
		}
		if s.VersionAccuracy < entry.VersionAccuracy-tol {
			failures = append(failures, fmt.Sprintf("%s: version accuracy %.4f < baseline %.4f", name, s.VersionAccuracy, entry.VersionAccuracy))
		}
		if s.UnknownShare > entry.MaxUnknownShare+tol {
			failures = append(failures, fmt.Sprintf("%s: unknown share %.4f > ceiling %.4f", name, s.UnknownShare, entry.MaxUnknownShare))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("gate: external references regressed:\n  %s", strings.Join(failures, "\n  "))
	}
	fmt.Printf("gate: %d external-reference fixtures within baseline\n", len(scores))
	return nil
}
