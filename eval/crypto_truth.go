package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/provasign/grove/pkg/grove"
)

// Cryptography references, measured against an oracle independent of the
// recorders: every reference first-party code makes to a cryptographic
// API, with the constant value of each argument where the compiler knows
// one (the algorithm a call names). A CBOM is built from what grove
// records; this says what it should have recorded.
//
// Scope, per language:
//   - Go: the standard library's crypto and crypto/... packages and
//     golang.org/x/crypto/...: functions and methods, called or used as
//     values, and package-level constants and variables. Struct fields
//     and type names are not references to an algorithm.

// CryptoSite is one reference to a cryptographic API.
type CryptoSite struct {
	Key  string   `json:"key"` // "go:crypto/sha256#New", grove's key form
	File string   `json:"file"`
	Line int      `json:"line"`
	Col  int      `json:"col"`
	Call bool     `json:"call,omitempty"` // the reference is the called function
	Args []string `json:"args,omitempty"` // each argument's constant value, "" when not constant
	// An argument the oracle could not determine is ArgUnknown; it is not
	// compared. ArgsUnknown: none of the call's arguments is known (two
	// calls of one key on one line, told apart by no column).
	ArgsUnknown bool `json:"argsUnknown,omitempty"`
}

// ArgUnknown marks an argument the oracle could not determine.
const ArgUnknown = "\x00"

// CryptoScore compares grove's records with the oracle.
type CryptoScore struct {
	Repo     string       `json:"repo"`
	Language string       `json:"language"`
	Truth    int          `json:"truth"`
	Recorded int          `json:"recorded"`
	Matched  int          `json:"matched"`
	Missing  []CryptoSite `json:"missing,omitempty"`
	Extra    []string     `json:"extra,omitempty"`
	// ArgsChecked: capability calls whose constant arguments were
	// compared; ArgMismatch: those where grove's differ from the oracle's.
	ArgsChecked int          `json:"argsChecked"`
	ArgMismatch []string     `json:"argMismatch,omitempty"`
	Sites       []CryptoSite `json:"sites"` // the oracle's, for checking a CBOM
	// TypeKeys: type names in scope the oracle saw (grove records type
	// uses of other modules' types as external references; a CBOM may list
	// them).
	TypeKeys []string `json:"typeKeys,omitempty"`
}

// GoCryptoKey: a grove key ("go:crypto/sha256#New") in the Go
// cryptography scope.
func GoCryptoKey(key string) bool {
	rest, ok := strings.CutPrefix(key, "go:")
	pkg, _, _ := strings.Cut(rest, "#")
	return ok && goCryptoPackage(pkg)
}

// goCryptoPackage: a Go import path in the cryptography scope.
func goCryptoPackage(path string) bool {
	return path == "crypto" || strings.HasPrefix(path, "crypto/") ||
		path == "golang.org/x/crypto" || strings.HasPrefix(path, "golang.org/x/crypto/")
}

// GoCryptoTruth lists the Go repository's references to cryptographic APIs
// from its own files (tests included), from the type checker: once in the
// default build, and once more with every build tag the repository's
// files name, for files only a tagged build compiles. Types names the
// cryptographic types its files mention, which are not references to an
// algorithm.
func GoCryptoTruth(root string, env []string) (sites []CryptoSite, typeKeys map[string]bool, err error) {
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	typeKeys = map[string]bool{}
	loaded := map[string]bool{}
	tags := goBuildTags(root)
	type build struct {
		goos  string
		flags []string
	}
	builds := []build{{"", nil}}
	if len(tags) > 0 {
		builds = append(builds, build{"", []string{"-tags=" + strings.Join(tags, ",")}})
	}
	for _, goos := range []string{"linux", "windows", "darwin"} {
		builds = append(builds, build{goos, builds[len(builds)-1].flags})
	}
	for pass, b := range builds {
		e := append(os.Environ(), env...)
		if b.goos != "" {
			e = append(e, "GOOS="+b.goos, "CGO_ENABLED=0")
		}
		cfg := &packages.Config{Mode: packages.LoadSyntax, Dir: root, Tests: true, Env: e, BuildFlags: b.flags}
		pkgs, err := packages.Load(cfg, "./...")
		if err != nil {
			return nil, nil, fmt.Errorf("load packages: %w", err)
		}
		var loadErr error
		packages.Visit(pkgs, nil, func(p *packages.Package) {
			if loadErr == nil && len(p.Errors) > 0 {
				loadErr = fmt.Errorf("%s: %v", p.PkgPath, p.Errors[0])
			}
		})
		if loadErr != nil {
			if pass > 0 {
				continue // a tagged or other-platform build that does not check: the files it alone compiles stay unread
			}
			return nil, nil, fmt.Errorf("the oracle needs a clean type check: %w", loadErr)
		}
		sites = goCryptoSites(root, pkgs, seen, typeKeys, loaded, pass > 0, sites)
	}
	sortCryptoSites(sites)
	return sites, typeKeys, nil
}

// goBuildTags: the build tags the repository's //go:build lines name.
func goBuildTags(root string) []string {
	tags := map[string]bool{}
	ident := regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_.]*`)
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() && (d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".") && p != root) {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for _, line := range strings.SplitN(string(b), "\n", 40) {
			if expr, ok := strings.CutPrefix(strings.TrimSpace(line), "//go:build "); ok {
				for _, t := range ident.FindAllString(expr, -1) {
					if !goKnownPlatformTag(t) {
						tags[t] = true
					}
				}
			}
		}
		return nil
	})
	out := make([]string, 0, len(tags))
	for t := range tags {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// goKnownPlatformTag: an operating system, architecture, compiler or Go
// version tag, which selects a platform rather than optional code.
func goKnownPlatformTag(t string) bool {
	if strings.HasPrefix(t, "go1") {
		return true
	}
	switch t {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "js", "linux", "nacl", "netbsd",
		"openbsd", "plan9", "solaris", "wasip1", "windows", "zos", "unix", "386", "amd64", "arm", "arm64", "loong64",
		"mips", "mipsle", "mips64", "mips64le", "ppc64", "ppc64le", "riscv64", "s390x", "wasm", "gc", "gccgo", "cgo",
		"ignore", "purego", "race", "msan", "asan", "appengine", "boringcrypto", "goexperiment.boringcrypto":
		return true
	}
	return false
}

func goCryptoSites(root string, pkgs []*packages.Package, seen, typeKeys, loaded map[string]bool, onlyNew bool, out []CryptoSite) []CryptoSite {
	newFile := map[string]bool{}
	for _, p := range pkgs {
		for i, f := range p.Syntax {
			if i >= len(p.CompiledGoFiles) {
				break
			}
			rel, err := filepath.Rel(root, p.CompiledGoFiles[i])
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "vendor/") || strings.Contains(rel, "/vendor/") {
				continue
			}
			if onlyNew && loaded[rel] && !newFile[rel] {
				continue // the default build read it
			}
			if !loaded[rel] {
				loaded[rel] = true
				newFile[rel] = true
			}
			calls := map[*ast.Ident]*ast.CallExpr{}
			// fields: x.Field selected directly on a value of another
			// module's struct (not promoted), keyed by the struct.
			fields := map[*ast.Ident]string{}
			ast.Inspect(f, func(n ast.Node) bool {
				if se, ok := n.(*ast.SelectorExpr); ok {
					if sel := p.TypesInfo.Selections[se]; sel != nil && sel.Kind() == types.FieldVal && len(sel.Index()) == 1 {
						if v, ok := sel.Obj().(*types.Var); ok && v.Pkg() != nil && goCryptoPackage(v.Pkg().Path()) &&
							strings.Contains(strings.SplitN(v.Pkg().Path(), "/", 2)[0], ".") {
							t := sel.Recv()
							if ptr, ok := t.(*types.Pointer); ok {
								t = ptr.Elem()
							}
							owner := ""
							switch n := t.(type) {
							case *types.Named:
								owner = n.Obj().Name()
							case *types.Alias:
								owner = n.Obj().Name()
							}
							if owner != "" {
								fields[se.Sel] = "go:" + v.Pkg().Path() + "#" + owner + "." + v.Name()
							}
						}
					}
				}
				if c, ok := n.(*ast.CallExpr); ok {
					switch fn := ast.Unparen(c.Fun).(type) {
					case *ast.Ident:
						calls[fn] = c
					case *ast.SelectorExpr:
						calls[fn.Sel] = c
					case *ast.IndexExpr: // a generic function instantiated
						if id, ok := goCalleeIdent(fn.X); ok {
							calls[id] = c
						}
					case *ast.IndexListExpr:
						if id, ok := goCalleeIdent(fn.X); ok {
							calls[id] = c
						}
					}
				}
				return true
			})
			ast.Inspect(f, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				obj := p.TypesInfo.Uses[id]
				if tn, ok := obj.(*types.TypeName); ok && tn.Pkg() != nil && goCryptoPackage(tn.Pkg().Path()) {
					typeKeys["go:"+tn.Pkg().Path()+"#"+tn.Name()] = true
					return true
				}
				key, ok := goCryptoKey(obj)
				if fk, isField := fields[id]; isField {
					key, ok = fk, true
				}
				if !ok {
					return true
				}
				pos := p.Fset.Position(id.Pos())
				site := CryptoSite{Key: key, File: rel, Line: pos.Line, Col: pos.Column}
				if c, ok := calls[id]; ok {
					site.Call = true
					for _, a := range c.Args {
						site.Args = append(site.Args, goConstText(p.TypesInfo.Types[a].Value))
					}
				}
				id2 := fmt.Sprintf("%s %s:%d:%d", key, rel, pos.Line, pos.Column)
				if !seen[id2] {
					seen[id2] = true
					out = append(out, site)
				}
				return true
			})
		}
	}
	return out
}

func goCalleeIdent(e ast.Expr) (*ast.Ident, bool) {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return x, true
	case *ast.SelectorExpr:
		return x.Sel, true
	}
	return nil, false
}

// goCryptoKey: grove's key for a reference to a cryptographic function,
// method, constant or package-level variable.
func goCryptoKey(obj types.Object) (string, bool) {
	if obj == nil || obj.Pkg() == nil || !goCryptoPackage(obj.Pkg().Path()) {
		return "", false
	}
	switch o := obj.(type) {
	case *types.Func:
		o = o.Origin()
		name := o.Name()
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			t := sig.Recv().Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			switch n := t.(type) {
			case *types.Named:
				name = n.Origin().Obj().Name() + "." + name
			case *types.Alias:
				name = n.Obj().Name() + "." + name
			default:
				return "", false // a method of an unnamed interface
			}
		}
		return "go:" + o.Pkg().Path() + "#" + name, true
	case *types.Const:
		if o.Parent() != o.Pkg().Scope() {
			return "", false
		}
		return "go:" + o.Pkg().Path() + "#" + o.Name(), true
	case *types.Var:
		if o.IsField() || o.Parent() != o.Pkg().Scope() {
			return "", false
		}
		return "go:" + o.Pkg().Path() + "#" + o.Name(), true
	}
	return "", false
}

func goConstText(v constant.Value) string {
	if v == nil {
		return ""
	}
	if v.Kind() == constant.String {
		return constant.StringVal(v)
	}
	return v.ExactString()
}

// TSCryptoKey: a key in the TypeScript/JavaScript cryptography scope:
// Node's crypto and tls modules, and WebCrypto.
func TSCryptoKey(key string) bool {
	for _, p := range []string{"npm:node:crypto#", "npm:node:tls#"} {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// TSCryptoTruth runs tstruth/crypto_truth.mjs (the TypeScript checker)
// over the repository.
func TSCryptoTruth(ctx context.Context, root string) ([]CryptoSite, error) {
	_, self, _, _ := runtime.Caller(0)
	script := filepath.Join(filepath.Dir(self), "tstruth", "crypto_truth.mjs")
	tmp, err := os.CreateTemp("", "grove-ts-crypto-*.json")
	if err != nil {
		return nil, err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	cmd := exec.CommandContext(ctx, "node", script, "--repo", root, "--out", tmp.Name())
	if msg, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("crypto_truth.mjs: %v\n%s", err, msg)
	}
	b, err := os.ReadFile(tmp.Name())
	if err != nil {
		return nil, err
	}
	var sites []CryptoSite
	if err := json.Unmarshal(b, &sites); err != nil {
		return nil, err
	}
	return sites, nil
}

func sortCryptoSites(s []CryptoSite) {
	sort.Slice(s, func(i, j int) bool {
		a, b := s[i], s[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Col != b.Col {
			return a.Col < b.Col
		}
		return a.Key < b.Key
	})
}

// ScoreCrypto indexes the repository in place and compares grove's
// capability and external-reference records in the cryptography scope
// with the oracle's sites, by key, file and line.
//
// oracle runs after indexing (Java's reads the classpath the index
// recorded); typeKeys are type names, whose mentions are not sites.
func ScoreCrypto(ctx context.Context, root, language string, oracle func() ([]CryptoSite, map[string]bool, error), inScope func(key string) bool) (CryptoScore, error) {
	score := CryptoScore{Repo: filepath.Base(root), Language: language}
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
	truth, typeKeys, err := oracle()
	if err != nil {
		return score, err
	}
	score.Sites = truth
	for k := range typeKeys {
		score.TypeKeys = append(score.TypeKeys, k)
	}
	sort.Strings(score.TypeKeys)
	r, err := grove.OpenReader(root)
	if err != nil {
		return score, err
	}
	defer r.Close()
	caps, err := r.CapabilityRefs(ctx)
	if err != nil {
		return score, err
	}
	ext, err := r.AllExternalRefs(ctx)
	if err != nil {
		return score, err
	}
	files := map[string]bool{}
	for _, t := range truth {
		files[t.File] = true
	}
	got := map[string]bool{}
	for _, ref := range append(caps, ext...) {
		if inScope(ref.Key) && !typeKeys[ref.Key] {
			got[fmt.Sprintf("%s %s:%d", ref.Key, ref.File, ref.Line)] = true
		}
	}
	want := map[string]bool{}
	for _, t := range truth {
		id := fmt.Sprintf("%s %s:%d", t.Key, t.File, t.Line)
		if want[id] {
			continue
		}
		want[id] = true
		if got[id] {
			score.Matched++
		} else {
			score.Missing = append(score.Missing, t)
		}
	}
	for g := range got {
		if !want[g] {
			score.Extra = append(score.Extra, g)
		}
	}
	sort.Strings(score.Extra)
	score.ArgsChecked, score.ArgMismatch = compareCryptoArgs(truth, caps)
	score.Truth, score.Recorded = len(want), len(got)
	return score, nil
}

// compareCryptoArgs compares each oracle call's known constant arguments
// with those grove recorded at the same capability call: by column when the
// oracle has one, else only when the line holds one such call on each side.
func compareCryptoArgs(truth []CryptoSite, caps []grove.ExternalRef) (int, []string) {
	byLine := map[string][]grove.ExternalRef{}
	for _, c := range caps {
		id := fmt.Sprintf("%s %s:%d", c.Key, c.File, c.Line)
		byLine[id] = append(byLine[id], c)
	}
	oracleCount := map[string]int{}
	for _, t := range truth {
		if t.Call {
			oracleCount[fmt.Sprintf("%s %s:%d", t.Key, t.File, t.Line)]++
		}
	}
	checked := 0
	var bad []string
	for _, t := range truth {
		if !t.Call || t.ArgsUnknown {
			continue
		}
		id := fmt.Sprintf("%s %s:%d", t.Key, t.File, t.Line)
		var ref *grove.ExternalRef
		for i, c := range byLine[id] {
			if t.Col > 0 && c.Col == t.Col || t.Col == 0 && len(byLine[id]) == 1 && oracleCount[id] == 1 {
				ref = &byLine[id][i]
			}
		}
		if ref == nil {
			continue // not a capability record (golang.org/x/crypto), or ambiguous
		}
		n := len(t.Args)
		if len(ref.Args) > 0 && len(ref.Args) != n {
			// A variadic call: the compiled call passes one array where the
			// source lists several arguments. The fixed ones still line up.
			n = min(n, len(ref.Args)) - 1
		}
		known := false
		ok := true
		for i := 0; i < n; i++ {
			if t.Args[i] == ArgUnknown {
				continue
			}
			known = true
			g := ""
			if i < len(ref.Args) {
				g = ref.Args[i]
			}
			if g != t.Args[i] {
				ok = false
			}
		}
		if !known {
			continue
		}
		checked++
		if !ok {
			bad = append(bad, fmt.Sprintf("%s:%d oracle %q grove %q", id, t.Col, t.Args, ref.Args))
		}
	}
	sort.Strings(bad)
	return checked, bad
}
