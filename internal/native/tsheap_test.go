package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

func TestTSHeapLimitFollowsMemoryAndOverride(t *testing.T) {
	const gb = uint64(1) << 30
	for _, tc := range []struct {
		override string
		mem      uint64
		want     int64
	}{
		{"", 0, 0},              // unknown memory: Node's default
		{"", 2 * gb, 2048},      // floor
		{"", 8 * gb, 4096},      // half
		{"", 24 * gb, 12288},    // half
		{"", 128 * gb, 16384},   // ceiling
		{"6000", 8 * gb, 6000},  // the user's value wins
		{" 900 ", 64 * gb, 900}, // also below the floor
		{"x", 16 * gb, 8192},    // not a number: ignored
		{"0", 16 * gb, 8192},
	} {
		if got := tsHeapMBFor(tc.override, tc.mem); got != tc.want {
			t.Errorf("tsHeapMBFor(%q, %d GiB) = %d, want %d", tc.override, tc.mem/gb, got, tc.want)
		}
	}
	if got := tsNodeArgs(0); len(got) != 2 || got[0] != "-e" {
		t.Errorf("no limit: args = %q", got)
	}
	if got := tsNodeArgs(6000); len(got) != 3 || got[0] != "--max-old-space-size=6000" || got[1] != "-e" {
		t.Errorf("limit: args = %q", got)
	}
}

// A Node child that dies at its heap limit is reported as that: the limit,
// the project it was in and the setting that raises the limit. It used to
// read "language service bootstrap failed".
func TestTSOutOfMemoryIsReportedAsSuch(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".grove"), 0o755); err != nil {
		t.Fatal(err)
	}
	stderr := tsProjectMarker + `["packages/a/tsconfig.json",120]` + "\n" +
		tsProjectMarker + `["packages/web/tsconfig.json",4310]` + "\n" +
		"<--- Last few GCs --->\n[1:0x1] 88000 ms: Mark-Compact 4090.1 (4140.2) -> 4088.9 (4141.0) MB\n" +
		"FATAL ERROR: Ineffective mark-compacts near heap limit Allocation failed - JavaScript heap out of memory\n"
	msg := tsBootstrapFailure(root, errors.New("signal: abort trap"), stderr, 4096)
	for _, want := range []string{"ran out of memory", "4096 MB heap limit", "packages/web/tsconfig.json (4310 files)",
		"GROVE_TS_HEAP_MB=8192", "ts-bootstrap.log"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "bootstrap failed") || strings.Contains(msg, tsProjectMarker) {
		t.Errorf("message keeps the generic wording or a progress line: %s", msg)
	}
	// Node's default limit, no project announced.
	msg = tsBootstrapFailure(root, errors.New("signal: abort trap"), "FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory", 0)
	if !strings.Contains(msg, "Node's default heap limit") || !strings.Contains(msg, "GROVE_TS_HEAP_MB=8192") {
		t.Errorf("default-limit message: %s", msg)
	}
	// Any other failure keeps its own first error line, without progress lines.
	msg = tsBootstrapFailure(root, errors.New("exit status 1"), tsProjectMarker+`["tsconfig.json",3]`+"\nTypeError: x is not a function\n    at y", 4096)
	if !strings.Contains(msg, "bootstrap failed") || !strings.Contains(msg, "TypeError: x is not a function") || strings.Contains(msg, tsProjectMarker) {
		t.Errorf("other failure: %s", msg)
	}
	rest, project, files := tsSplitProgress("warn 1\n" + tsProjectMarker + `["a/tsconfig.json",7]` + "\nwarn 2")
	if rest != "warn 1\nwarn 2" || project != "a/tsconfig.json" || files != 7 {
		t.Errorf("tsSplitProgress = %q, %q, %d", rest, project, files)
	}
}

// tsMonorepoForTest writes n projects, each with its own tsconfig and files
// that call into a shared package and into each other.
func tsMonorepoForTest(t *testing.T, root string, n int) ([]string, []core.SymbolRecord) {
	t.Helper()
	write := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{"shared/util.ts", "scripts/loose.ts"}
	var symbols []core.SymbolRecord
	sym := func(file string, kind core.SymbolKind, qualified, parent string, start, end int) {
		name := qualified[strings.LastIndex(qualified, ".")+1:]
		symbols = append(symbols, core.SymbolRecord{ID: file + "::" + qualified + "@b", FilePath: file, BlobSHA: "b",
			Language: "typescript", Kind: kind, Name: name, QualifiedName: qualified, ParentSymbol: parent,
			Span: core.LineRange{Start: start, End: end}})
	}
	sym("shared/util.ts", core.KindInterface, "Shape", "", 1, 1)
	sym("shared/util.ts", core.KindFunction, "total", "", 2, 2)
	sym("scripts/loose.ts", core.KindFunction, "run", "", 2, 2)
	write("shared/tsconfig.json", `{"compilerOptions":{"strict":true,"module":"esnext","moduleResolution":"bundler"},"include":["*.ts"]}`)
	write("shared/util.ts", "export interface Shape { area(): number }\nexport function total(xs: Shape[]): number { return xs.reduce((a, x) => a + x.area(), 0) }\n")
	// No config includes this file: it gets an inferred project.
	write("scripts/loose.ts", "import { total } from '../shared/util';\nexport function run() { return total([]) }\n")
	for p := 0; p < n; p++ {
		dir := fmt.Sprintf("packages/p%d", p)
		write(dir+"/tsconfig.json", `{"compilerOptions":{"strict":true,"module":"esnext","moduleResolution":"bundler"},"include":["src"]}`)
		write(dir+"/src/shape.ts", fmt.Sprintf("import { Shape } from '../../../shared/util';\nexport class Box%d implements Shape {\n  constructor(private w: number) {}\n  area(): number { return this.w * %d }\n}\n", p, p+1))
		write(dir+"/src/main.ts", fmt.Sprintf("import { total } from '../../../shared/util';\nimport { Box%d } from './shape';\nexport function sum%d(): number { return total([new Box%d(2)]) + new Box%d(3).area() }\n", p, p, p, p))
		files = append(files, dir+"/src/shape.ts", dir+"/src/main.ts")
		box := fmt.Sprintf("Box%d", p)
		sym(dir+"/src/shape.ts", core.KindClass, box, "", 2, 5)
		sym(dir+"/src/shape.ts", core.KindMethod, box+".area", box, 4, 4)
		sym(dir+"/src/main.ts", core.KindFunction, fmt.Sprintf("sum%d", p), "", 3, 3)
	}
	return files, symbols
}

// A one-shot run releases each project's program when it is done and drops
// the shared parsed files when the heap is short. Neither may change what
// the run reports: with the cache emptied after every project (and while
// each program is built) the edges are the ones a run that never empties it
// reports.
func TestJsTSOneShotReleaseDoesNotChangeResults(t *testing.T) {
	root := t.TempDir()
	linkTypeScriptForTest(t, root)
	files, symbols := tsMonorepoForTest(t, root, 6)
	run := func(share string) []string {
		t.Helper()
		t.Setenv("GROVE_TS_SHED_SHARE", share)
		res := (jsTSAnalyzer{}).Analyze(context.Background(), Request{Root: root, Files: files, Symbols: symbols})
		for _, d := range res.Diagnostics {
			if strings.Contains(d, "failed") || strings.Contains(d, "memory") {
				t.Fatalf("share %s: %s", share, d)
			}
		}
		var out []string
		for _, e := range res.Edges {
			out = append(out, fmt.Sprintf("%s|%s|%s|%s", e.Type, e.From, e.To, e.Lines))
		}
		for _, sym := range res.Symbols {
			out = append(out, fmt.Sprintf("symbol|%s|%s|%d", sym.FilePath, sym.QualifiedName, sym.Span.Start))
		}
		slices.Sort(out)
		return out
	}
	kept := run("2") // never past twice the heap limit: nothing is dropped
	if n := tsLastCacheSheds.Load(); n != 0 {
		t.Fatalf("share 2: the cache was emptied %d times", n)
	}
	shed := run("0") // always past it: dropped after every project
	if n := tsLastCacheSheds.Load(); n < 6 {
		t.Fatalf("share 0: the cache was emptied %d times, want one per project at least", n)
	}
	if len(kept) == 0 {
		t.Fatal("no edges")
	}
	if os.Getenv("GROVE_TEST_DUMP") != "" {
		t.Log(strings.Join(kept, "\n"))
	}
	if !slices.Equal(kept, shed) {
		t.Fatalf("results differ when the cache is emptied:\nkept %d edges, shed %d edges", len(kept), len(shed))
	}
	// Every project was walked with its checker: each sum<p> calls its own
	// Box<p>.area and the shared total; so does the file no config includes,
	// from its inferred project.
	joined := strings.Join(kept, "\n")
	for p := 0; p < 6; p++ {
		from := fmt.Sprintf("calls|packages/p%d/src/main.ts::sum%d@b|", p, p)
		for _, to := range []string{fmt.Sprintf("packages/p%d/src/shape.ts::Box%d.area@b", p, p), "shared/util.ts::total@b"} {
			if !strings.Contains(joined, from+to) {
				t.Errorf("no call edge %s%s", from, to)
			}
		}
	}
	if !strings.Contains(joined, "calls|scripts/loose.ts::run@b|shared/util.ts::total@b") {
		t.Error("the file outside every config (inferred project) has no call edge to total")
	}
}
