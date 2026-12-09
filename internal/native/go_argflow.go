package native

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// goArgFlow answers, inside one function, where the value of a call's
// argument comes from when it is no constant (core.ArgOrigin): the
// function's own parameter, the capability call or value that produced
// it, or a byte sequence whose length the code fixes.
type goArgFlow struct {
	info  *types.Info
	lines func(token.Pos) (int, int)
	// crypto reports a function of a recorded cryptography API: the
	// standard library's capability allowlist, or golang.org/x/crypto.
	crypto func(*types.Func) bool
	params map[types.Object]int
	// vals: the expressions a parameter or local is defined or assigned
	// with, in source order.
	vals map[types.Object][]ast.Expr
	// opaque: given a value this does not read (one result of several,
	// x += y, x++, a range variable) or its address taken: its value at a
	// use is not known.
	opaque map[types.Object]bool
	// results: a local given one result of a call of several results
	// (keyLen, h := params(alg)): the call and the result's index.
	results map[types.Object]goResult
	// decls, fset: the package's functions, for a value a function of the
	// same file returns.
	decls map[*types.Func]*ast.FuncDecl
	fset  *token.FileSet
}

type goResult struct {
	call *ast.CallExpr
	i    int
}

// goCryptoModule is the module whose calls are recorded with their
// arguments although it is no part of the standard library.
const goCryptoModule = "go:golang.org/x/crypto/"

// newGoArgFlow reads fn's parameters and the definitions and assignments
// in its body. fn nil: code outside a function (a package-level
// initializer), where only an argument's own expression is read.
func newGoArgFlow(fn *ast.FuncDecl, info *types.Info, lines func(token.Pos) (int, int), crypto func(*types.Func) bool) *goArgFlow {
	f := &goArgFlow{info: info, lines: lines, crypto: crypto, params: map[types.Object]int{},
		vals: map[types.Object][]ast.Expr{}, opaque: map[types.Object]bool{}, results: map[types.Object]goResult{}}
	if fn == nil || fn.Body == nil {
		return f
	}
	i := 0
	for _, field := range fn.Type.Params.List {
		if len(field.Names) == 0 {
			i++
			continue
		}
		for _, name := range field.Names {
			if obj := info.Defs[name]; obj != nil {
				f.params[obj] = i
			}
			i++
		}
	}
	object := func(id *ast.Ident) types.Object {
		if obj := info.Defs[id]; obj != nil {
			return obj
		}
		return info.Uses[id]
	}
	assign := func(id *ast.Ident, value ast.Expr) {
		obj := object(id)
		if id.Name == "_" || obj == nil {
			return
		}
		if value == nil {
			f.opaque[obj] = true
			return
		}
		f.vals[obj] = append(f.vals[obj], value)
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				var value ast.Expr
				if x.Tok == token.DEFINE || x.Tok == token.ASSIGN {
					if len(x.Rhs) == len(x.Lhs) {
						value = x.Rhs[i]
					} else if call, ok := x.Rhs[0].(*ast.CallExpr); ok && len(x.Rhs) == 1 {
						if i == 0 {
							value = x.Rhs[0] // block, err := aes.NewCipher(key): the first result
						} else if obj := object(id); obj != nil && id.Name != "_" {
							// keyLen, h := params(alg): h is the second result.
							if _, seen := f.results[obj]; seen || len(f.vals[obj]) > 0 {
								f.opaque[obj] = true
							}
							f.results[obj] = goResult{call, i}
							continue
						}
					}
				}
				if obj := object(id); obj != nil {
					if _, ok := f.results[obj]; ok {
						f.opaque[obj] = true // assigned again
					}
				}
				assign(id, value)
			}
		case *ast.ValueSpec:
			// var x T has its zero value until it is assigned.
			for i, name := range x.Names {
				if len(x.Values) == len(x.Names) {
					assign(name, x.Values[i])
				} else if len(x.Values) > 0 {
					assign(name, nil)
				}
			}
		case *ast.RangeStmt:
			for _, e := range []ast.Expr{x.Key, x.Value} {
				if id, ok := e.(*ast.Ident); ok {
					assign(id, nil)
				}
			}
		case *ast.IncDecStmt:
			if id, ok := x.X.(*ast.Ident); ok {
				assign(id, nil)
			}
		case *ast.UnaryExpr:
			if id, ok := x.X.(*ast.Ident); ok && x.Op == token.AND {
				assign(id, nil)
			}
		}
		return true
	})
	return f
}

// args is each argument's constant (a string's value, a number's exact
// text) or origin, "" for one that has neither.
func (f *goArgFlow) args(args []ast.Expr) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = f.value(a, 0)
	}
	return out
}

// callArgs is a call's arguments and, for a method called on a value a
// recorded cryptography call made (key := ecdsa.GenerateKey(...);
// key.Public()), that call's position as core.ArgReceiver, as the Java
// resolver records it.
func (f *goArgFlow) callArgs(call *ast.CallExpr) []string {
	out := f.args(call.Args)
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return out
	}
	if s, ok := f.info.Selections[sel]; !ok || s.Kind() != types.MethodVal {
		return out
	}
	v := f.value(sel.X, 0)
	if strings.Contains(v, core.ArgAlternatives) {
		return out
	}
	if kind, line, col, ok := core.ParseArgOrigin(v); ok && kind == 's' {
		out = append(out, core.ArgReceiver(line, col))
	}
	return out
}

func (f *goArgFlow) site(pos token.Pos) string {
	line, col := f.lines(pos)
	if line <= 0 || col <= 0 {
		return ""
	}
	return core.ArgSite(line, col)
}

func (f *goArgFlow) cryptoValue(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Func:
		return f.crypto != nil && f.crypto(o)
	case nil:
		return false
	}
	_, ok := goCapabilityValueKey(obj)
	return ok
}

func (f *goArgFlow) value(e ast.Expr, depth int) string {
	if depth > 8 {
		return ""
	}
	if v := f.info.Types[e].Value; v != nil {
		if v.Kind() == constant.String {
			return constant.StringVal(v)
		}
		return v.ExactString()
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return f.value(x.X, depth+1)
	case *ast.Ident:
		obj := f.info.Uses[x]
		if obj == nil {
			return ""
		}
		if f.cryptoValue(obj) { // a dot-imported name
			return f.site(x.Pos())
		}
		if f.opaque[obj] {
			break
		}
		if r, ok := f.results[obj]; ok {
			if r.call.End() <= x.Pos() {
				return f.returned(r.call, r.i, depth+1)
			}
			break
		}
		vals := f.vals[obj]
		if i, ok := f.params[obj]; ok {
			if len(vals) == 0 {
				return core.ArgParam(i)
			}
			break
		}
		// A local: its one value, or one of the few it is given before
		// this use.
		if len(vals) == 0 || len(vals) > 4 {
			break
		}
		var alts []string
		for _, value := range vals {
			v := ""
			if value.End() <= x.Pos() {
				v = f.value(value, depth+1)
			}
			if v == "" {
				alts = nil
				break
			}
			if !slices.Contains(alts, v) {
				alts = append(alts, v)
			}
		}
		if len(alts) > 0 {
			return strings.Join(alts, core.ArgAlternatives)
		}
	case *ast.SelectorExpr:
		if f.cryptoValue(f.info.Uses[x.Sel]) {
			return f.site(x.Sel.Pos())
		}
	case *ast.CallExpr:
		if fn := goCalledFunc(x.Fun, f.info); fn != nil {
			if f.cryptoValue(fn) {
				return f.site(goCalledName(x.Fun))
			}
			return f.returned(x, 0, depth+1)
		}
		// make([]byte, n)
		if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "make" && len(x.Args) >= 2 {
			if _, builtin := f.info.Uses[id].(*types.Builtin); builtin && goByteSlice(f.info.TypeOf(x.Args[0])) {
				if n, ok := goConstInt(f.info, x.Args[1]); ok && n > 0 {
					return core.ArgBytes(n)
				}
			}
		}
		return ""
	case *ast.SliceExpr:
		low, okLow := 0, x.Low == nil
		if x.Low != nil {
			low, okLow = goConstInt(f.info, x.Low)
		}
		if x.High != nil {
			// key[:32], key[16:32]
			if high, ok := goConstInt(f.info, x.High); ok && okLow && high > low {
				return core.ArgBytes(high - low)
			}
			return ""
		}
		if !okLow {
			return ""
		}
		if n, ok := goByteArrayLen(f.info.TypeOf(x.X)); ok && n > low {
			return core.ArgBytes(n - low) // key[:] of a [32]byte
		}
		if low == 0 {
			return f.value(x.X, depth+1)
		}
		return ""
	}
	if n, ok := goByteArrayLen(f.info.TypeOf(e)); ok && n > 0 {
		return core.ArgBytes(n)
	}
	return ""
}

// returned is the value result i of a call of a function in the same file
// has: each of its return statements' value (a cryptography call or
// value, a constant), joined as alternatives when they differ
// (return 16, sha256.New / return 32, sha512.New). Not known when one is
// not known or names the function's own parameter.
func (f *goArgFlow) returned(call *ast.CallExpr, i, depth int) string {
	if f.decls == nil || f.fset == nil || depth > 8 {
		return ""
	}
	callee := goCalledFunc(call.Fun, f.info)
	decl := f.decls[callee]
	if decl == nil || f.fset.File(decl.Pos()) != f.fset.File(call.Pos()) {
		return ""
	}
	inner := newGoArgFlow(decl, f.info, f.lines, f.crypto)
	inner.decls, inner.fset = f.decls, f.fset
	var alts []string
	ok := true
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		if !ok {
			return false
		}
		switch r := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if i >= len(r.Results) {
				ok = false
				return false
			}
			v := inner.value(r.Results[i], depth)
			if kind, _, _, isOrigin := core.ParseArgOrigin(v); v == "" || strings.Contains(v, core.ArgAlternatives) || (isOrigin && kind != 's' && kind != 'n') {
				ok = false
				return false
			}
			if !slices.Contains(alts, v) {
				alts = append(alts, v)
			}
		}
		return true
	})
	if !ok || len(alts) == 0 || len(alts) > 4 {
		return ""
	}
	return strings.Join(alts, core.ArgAlternatives)
}

func goConstInt(info *types.Info, e ast.Expr) (int, bool) {
	v := info.Types[e].Value
	if v == nil || v.Kind() != constant.Int {
		return 0, false
	}
	n, ok := constant.Int64Val(v)
	if !ok || n < 0 || n > 1<<30 {
		return 0, false
	}
	return int(n), true
}

func goByte(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.Uint8
}

func goByteSlice(t types.Type) bool {
	if t == nil {
		return false
	}
	s, ok := t.Underlying().(*types.Slice)
	return ok && goByte(s.Elem())
}

// goByteArrayLen is the length of a [n]byte or a *[n]byte.
func goByteArrayLen(t types.Type) (int, bool) {
	if t == nil {
		return 0, false
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	a, ok := t.Underlying().(*types.Array)
	if !ok || !goByte(a.Elem()) {
		return 0, false
	}
	return int(a.Len()), true
}
