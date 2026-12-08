package graph

import (
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/provasign/grove/internal/core"
)

// importExternalRefMarker records, for Rust, Kotlin, PHP and C# symbols,
// calls through names the file imported, as Python's marker does
// (pyexternalrefs.go): import-scoped, not resolved by a compiler. A call
// on a value (x.go()) names no import and is not recorded. Keys:
//
//	rs:<crate>#<path::to::item>        Rust: use paths, groups and aliases
//	jvm:<package>#<Type.member>        Kotlin: the key space javac uses, so a
//	                                   Java library's change finds Kotlin callers
//	php:<Namespace\Sub>#<Class.member> PHP: use statements
//	cs:<Namespace>#<Type.member>       C#: using aliases; Type.Member through
//	                                   a namespace using only when exactly one
//	                                   non-platform namespace is imported
//
// A constructor call is Type.Type (javac's form) for Kotlin and C#, and
// Type.__construct for PHP. As in Python, the record depends on the symbol
// alone; the repository's own namespaces are not known here and are left
// to the reader.
func importExternalRefMarker(symbol *core.SymbolRecord) []core.Edge {
	if len(symbol.CallSites) == 0 || len(symbol.Imports) == 0 {
		return nil
	}
	var keyOf func(callee string) string
	switch symbol.Language {
	case "rust":
		keyOf = rustImportKeyer(symbol.Imports)
	case "kotlin":
		keyOf = kotlinImportKeyer(symbol.Imports)
	case "php":
		keyOf = phpImportKeyer(symbol.Imports)
	case "csharp":
		keyOf = csharpImportKeyer(symbol.Imports)
	default:
		return nil
	}
	if keyOf == nil {
		return nil
	}
	seen := map[string]bool{}
	var marks []string
	for _, cs := range symbol.CallSites {
		if cs.Line <= 0 {
			continue
		}
		key := keyOf(cs.Callee)
		if key == "" {
			continue
		}
		mark := key + "@" + strconv.Itoa(cs.Line)
		if cs.Col > 0 {
			mark += ":" + strconv.Itoa(cs.Col)
		}
		if !seen[mark] {
			seen[mark] = true
			marks = append(marks, mark)
		}
	}
	if len(marks) == 0 {
		return nil
	}
	sort.Strings(marks)
	return []core.Edge{{From: symbol.ID, To: symbol.ID, Type: core.EdgeExternalRef, Confidence: 0.6,
		Source: core.EvidenceSourceHeuristic, Lines: strings.Join(marks, ",")}}
}

func capitalized(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r)
	}
	return false
}

// calleeParts splits a recorded callee ("A.b", "A().b", "A") into its head
// name, whether the head was itself called (a constructor), and the rest.
func calleeParts(callee string) (head string, called bool, rest string) {
	head, rest, _ = strings.Cut(callee, ".")
	if h, ok := strings.CutSuffix(head, "()"); ok {
		head, called = h, true
	}
	return head, called, rest
}

// --- Rust ---------------------------------------------------------------

// rustUseBindings expands one use tree ("a::{b, c::{self, D as E}}") into
// local name -> full path. Globs bind nothing.
func rustUseBindings(prefix, tree string, out map[string]string) {
	tree = strings.TrimSpace(tree)
	if tree == "" {
		return
	}
	if i := strings.Index(tree, "{"); i >= 0 && strings.HasSuffix(tree, "}") {
		base := strings.TrimSuffix(strings.TrimSpace(tree[:i]), "::")
		if prefix != "" && base != "" {
			base = prefix + "::" + base
		} else if base == "" {
			base = prefix
		}
		for _, part := range rustSplitUseGroup(tree[i+1 : len(tree)-1]) {
			rustUseBindings(base, part, out)
		}
		return
	}
	full, alias, hasAlias := strings.Cut(tree, " as ")
	full, alias = strings.TrimSpace(full), strings.TrimSpace(alias)
	if prefix != "" {
		if full == "self" {
			full = prefix
		} else {
			full = prefix + "::" + full
		}
	}
	if strings.HasSuffix(full, "*") || alias == "_" {
		return
	}
	local := full[strings.LastIndex(full, ":")+1:]
	if hasAlias {
		local = alias
	}
	if local != "" {
		out[local] = full
	}
}

// rustSplitUseGroup splits on commas outside braces.
func rustSplitUseGroup(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// rustCrateName: a crate is named by a lowercase identifier in code.
func rustCrateName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if !(r == '_' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

var rustPlatformCrates = map[string]bool{"std": true, "core": true, "alloc": true, "proc_macro": true, "test": true,
	"crate": true, "self": true, "super": true, "Self": true}

func rustImportKeyer(imports []string) func(string) string {
	bindings := map[string]string{}
	crates := map[string]bool{}
	for _, imp := range imports {
		imp = strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(imp, "pub ")), "::")
		rustUseBindings("", imp, bindings)
		root, _, _ := strings.Cut(imp, "::")
		crates[strings.TrimSpace(root)] = true
	}
	return func(callee string) string {
		segs := strings.Split(callee, ".")
		head := segs[0]
		full, bound := bindings[head]
		switch {
		case bound:
		case crates[head] && len(segs) > 1:
			full = head // a crate the file uses, named by path (rand::random)
		default:
			return ""
		}
		path := strings.Split(full, "::")
		path = append(path, segs[1:]...)
		if len(path) < 2 || rustPlatformCrates[path[0]] || !rustCrateName(path[0]) {
			return "" // an enum or type in scope (use Action::*), not a crate
		}
		for _, p := range path {
			if p == "" || strings.ContainsAny(p, "()<>!") {
				return ""
			}
		}
		return "rs:" + path[0] + "#" + strings.Join(path[1:], "::")
	}
}

// --- Kotlin -------------------------------------------------------------

func kotlinPlatform(pkg string) bool {
	return pkg == "kotlin" || strings.HasPrefix(pkg, "kotlin.") || pkg == "java" || strings.HasPrefix(pkg, "java.")
}

func kotlinImportKeyer(imports []string) func(string) string {
	bindings := map[string]string{} // local -> full name
	for _, imp := range imports {
		imp = strings.TrimSpace(imp)
		if strings.HasSuffix(imp, ".*") || !strings.Contains(imp, ".") {
			continue
		}
		bindings[imp[strings.LastIndex(imp, ".")+1:]] = imp
	}
	if len(bindings) == 0 {
		return nil
	}
	return func(callee string) string {
		head, called, rest := calleeParts(callee)
		full, ok := bindings[head]
		if !ok {
			return ""
		}
		i := strings.LastIndex(full, ".")
		pkg, name := full[:i], full[i+1:]
		if kotlinPlatform(pkg) {
			return ""
		}
		if !capitalized(name) {
			if rest != "" || called {
				return ""
			}
			return "jvm:" + pkg + "#" + name // a top-level function
		}
		switch {
		case rest == "" && !called:
			return "jvm:" + pkg + "#" + name + "." + name // constructor
		case rest == "":
			return ""
		}
		member, _, _ := strings.Cut(rest, ".")
		member = strings.TrimSuffix(member, "()")
		if member == "" {
			return ""
		}
		if !called && capitalized(member) && !strings.Contains(rest, ".") {
			// A.B(): a nested class's constructor.
			return "jvm:" + pkg + "#" + name + "." + member + "." + member
		}
		return "jvm:" + pkg + "#" + name + "." + member
	}
}

// --- PHP ----------------------------------------------------------------

func phpImportKeyer(imports []string) func(string) string {
	bindings := map[string]string{} // local -> Namespace\Name
	for _, imp := range imports {
		imp = strings.TrimPrefix(strings.TrimSpace(imp), `\`)
		if !strings.Contains(imp, `\`) || strings.ContainsAny(imp, "/. ") {
			continue // a namespace-less name, or a require/include path
		}
		bindings[imp[strings.LastIndex(imp, `\`)+1:]] = imp
	}
	if len(bindings) == 0 {
		return nil
	}
	return func(callee string) string {
		head, _, rest := calleeParts(callee)
		full, ok := bindings[head]
		if !ok {
			return ""
		}
		i := strings.LastIndex(full, `\`)
		ns, name := full[:i], full[i+1:]
		member, _, _ := strings.Cut(rest, ".")
		switch {
		case !capitalized(name) && rest == "":
			return "php:" + ns + "#" + name // a function imported with `use function`
		case !capitalized(name):
			return ""
		case rest == "":
			return "php:" + ns + "#" + name + ".__construct"
		}
		return "php:" + ns + "#" + name + "." + member
	}
}

// --- C# -----------------------------------------------------------------

func csharpPlatform(ns string) bool {
	root, _, _ := strings.Cut(ns, ".")
	return root == "System" || ns == "Microsoft.CSharp" || strings.HasPrefix(ns, "Microsoft.Win32") ||
		strings.HasPrefix(ns, "Microsoft.VisualBasic") || root == "Windows"
}

func csharpImportKeyer(imports []string) func(string) string {
	aliases := map[string]string{} // local -> Namespace.Type
	var namespaces []string
	for _, imp := range imports {
		imp = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(imp), "global::"))
		if local, full, ok := strings.Cut(imp, "="); ok {
			local, full = strings.TrimSpace(local), strings.TrimSpace(full)
			if strings.Contains(full, ".") && !csharpPlatform(full) {
				aliases[local] = full
			}
			continue
		}
		if imp != "" && !csharpPlatform(imp) {
			namespaces = append(namespaces, imp)
		}
	}
	if len(aliases)+len(namespaces) == 0 {
		return nil
	}
	return func(callee string) string {
		head, _, rest := calleeParts(callee)
		if !capitalized(head) {
			return ""
		}
		member, _, _ := strings.Cut(rest, ".")
		if full, ok := aliases[head]; ok {
			i := strings.LastIndex(full, ".")
			if rest == "" {
				return "cs:" + full[:i] + "#" + full[i+1:] + "." + full[i+1:] // constructor
			}
			return "cs:" + full[:i] + "#" + full[i+1:] + "." + member
		}
		// Through a namespace using: Type.Member only (a bare capitalized
		// call is as likely the file's own method), and only when one
		// non-platform namespace is imported.
		if len(namespaces) != 1 || rest == "" {
			return ""
		}
		return "cs:" + namespaces[0] + "#" + head + "." + member
	}
}
