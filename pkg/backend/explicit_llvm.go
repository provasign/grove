package backend

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Compile a closed copy of the declared sources. Fixed arguments only. No
// shell, linker, cargo build scripts, proc macros or project compiler flags.
func (m *ExplicitCompiler) llvmCalls(ctx context.Context, tasks []CompileTarget, files map[string]string) ([]CompilerCall, error) {
	dir, e := os.MkdirTemp("", "parts-llvm-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(dir)
	dir, e = filepath.EvalSymlinks(dir)
	if e != nil {
		return nil, e
	}
	for f, b := range files {
		dst := filepath.Join(dir, f)
		if e = os.MkdirAll(filepath.Dir(dst), 0700); e != nil {
			return nil, e
		}
		if e = os.WriteFile(dst, []byte(b), 0600); e != nil {
			return nil, e
		}
	}
	var units []irUnit
	for i, t := range tasks {
		roots := t.Files
		if t.Language == "rust" {
			roots = []string{t.Entry}
		}
		for _, f := range roots {
			out := filepath.Join(dir, ".parts.ll")
			args := []string{"-S", "-emit-llvm", "-g", "-O0", "-fno-inline", "-o", out}
			if t.Language == "rust" {
				args = []string{"--emit=llvm-ir", "--crate-name", "parts", "--crate-type", "lib", "--edition=2021", "-Cdebuginfo=2", "-Copt-level=0", "-Clink-dead-code=yes", "-o", out}
			} else {
				if t.Language == "cpp" {
					args = append(args, "-std=c++17")
				} else {
					args = append(args, "-std=c11")
				}
				for _, d := range t.Includes {
					args = append(args, "-I./"+d)
				}
			}
			args = append(args, "./"+f)
			cmd := exec.CommandContext(ctx, m.Tools[t.Language], args...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "LANG=C", "TMPDIR=" + dir}
			diag, err := m.RunLLVM(ctx, cmd)
			if err != nil {
				return nil, fmt.Errorf("compile %s: %w: %.3000s", f, err, diag)
			}
			u, err := parseIR(ctx, out, dir, files)
			if err != nil {
				return nil, err
			}
			if i+1 != len(tasks) {
				u.calls = nil
			}
			units = append(units, u)
		}
	}
	return resolveIR(units, files), nil
}

type irCall struct {
	owner, callee string
	line, col     int
}
type irUnit struct {
	defs    map[string]CallLocation
	private map[string]bool
	calls   []irCall
}

var (
	irFunc   = regexp.MustCompile(`^define .*?@([A-Za-z0-9_.$-]+)\(.*!dbg !(\d+)`)
	irDirect = regexp.MustCompile(`\b(?:call|invoke) [^@]*?@([A-Za-z0-9_.$-]+)\(`)
	irDbg    = regexp.MustCompile(`!dbg !(\d+)`)
	irFile   = regexp.MustCompile(`^!(\d+) = !DIFile\(filename: "([^"]+)", directory: "([^"]*)"`)
	irDecl   = regexp.MustCompile(`^!(\d+) = (?:distinct )?!DISubprogram\(name: "([^"]+)", .*?file: !(\d+), line: (\d+)`)
	irPos    = regexp.MustCompile(`^!(\d+) = !DILocation\(line: (\d+), column: (\d+),`)
	irPath   = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*(?:::|\.|->))*([A-Za-z_][A-Za-z0-9_]*)`)
)

// Resolve by the compiler's linkage identifier, never by the spelling alone.
// Ignore indirect calls, generated instructions, and locations outside the model.
func parseIR(ctx context.Context, file, dir string, sources map[string]string) (irUnit, error) {
	u := irUnit{defs: map[string]CallLocation{}, private: map[string]bool{}}
	in, e := os.Open(file)
	if e != nil {
		return u, e
	}
	defer in.Close()
	scan := bufio.NewScanner(in)
	scan.Buffer(nil, 16<<20)
	defs := map[string]string{}
	fileNames := map[string]string{}
	decl := map[string]CallLocation{}
	positions := map[string][2]int{}
	owner := ""
	var pending [][3]string
	for scan.Scan() {
		if e = ctx.Err(); e != nil {
			return u, e
		}
		line := scan.Text()
		switch {
		case strings.HasPrefix(line, "define "):
			owner = ""
			if m := irFunc.FindStringSubmatch(line); m != nil {
				owner = m[1]
				defs[owner] = m[2]
				u.private[owner] = strings.HasPrefix(line, "define internal ") || strings.HasPrefix(line, "define private ")
			}
		case line == "}":
			owner = ""
		case owner != "" && (strings.Contains(line, "call ") || strings.Contains(line, "invoke ")):
			target := irDirect.FindStringSubmatch(line)
			if target == nil || strings.HasPrefix(target[1], "llvm.") {
				continue
			}
			debug := irDbg.FindStringSubmatch(line)
			if debug == nil && strings.Contains(line, "invoke ") && scan.Scan() {
				debug = irDbg.FindStringSubmatch(scan.Text())
			}
			if debug != nil {
				pending = append(pending, [3]string{owner, target[1], debug[1]})
			}
		case strings.HasPrefix(line, "!"):
			if m := irFile.FindStringSubmatch(line); m != nil {
				f := m[2]
				if !filepath.IsAbs(f) {
					f = filepath.Join(m[3], f)
				}
				rel, err := filepath.Rel(dir, f)
				if err == nil {
					fileNames[m[1]] = filepath.ToSlash(rel)
				}
			} else if m := irDecl.FindStringSubmatch(line); m != nil {
				n, _ := strconv.Atoi(m[4])
				decl[m[1]] = CallLocation{File: m[3], Name: m[2], Line: n}
			} else if m := irPos.FindStringSubmatch(line); m != nil && !strings.Contains(line, "inlinedAt:") {
				n, _ := strconv.Atoi(m[2])
				col, _ := strconv.Atoi(m[3])
				positions[m[1]] = [2]int{n, col}
			}
		}
	}
	if e = scan.Err(); e != nil {
		return u, e
	}
	for sym, ref := range defs {
		d := decl[ref]
		d.File = fileNames[d.File]
		if _, ok := sources[d.File]; ok && d.Line > 0 {
			u.defs[sym] = d
		}
	}
	for _, c := range pending {
		p := positions[c[2]]
		if p[0] > 0 && p[1] > 0 {
			u.calls = append(u.calls, irCall{c[0], c[1], p[0], p[1]})
		}
	}
	return u, nil
}

func resolveIR(units []irUnit, files map[string]string) []CompilerCall {
	public := map[string]CallLocation{}
	for _, u := range units {
		for key, d := range u.defs {
			if u.private[key] {
				continue
			}
			if old, ok := public[key]; ok && old != d {
				d = CallLocation{}
			}
			public[key] = d
		}
	}
	lines := map[string][]string{}
	var calls []CompilerCall
	for _, u := range units {
		for _, c := range u.calls {
			from, to := u.defs[c.owner], u.defs[c.callee]
			if to.File == "" && !u.private[c.callee] {
				to = public[c.callee]
			}
			if from.File == "" || to.File == "" {
				continue
			}
			if lines[from.File] == nil {
				lines[from.File] = strings.Split(files[from.File], "\n")
			}
			src := lines[from.File]
			if c.line > len(src) || c.col > len(src[c.line-1]) {
				continue
			}
			// Rust points at the beginning of a path, whereas the graph uses the
			// identifier column. Require the spelling to agree before replacing a site.
			suffix := src[c.line-1][c.col-1:]
			at := irPath.FindStringSubmatchIndex(suffix)
			if at == nil || suffix[at[2]:at[3]] != to.Name {
				continue
			}
			calls = append(calls, CompilerCall{from, to, fmt.Sprintf("%d:%d", c.line, c.col+at[2])})
		}
	}
	return calls
}
