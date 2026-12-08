// Package csrefs derives C# external-reference keys from a file's using
// directives. The graph stage uses it from the symbol alone; the C# native
// pass adds which namespace declares each type (the repository's own
// declarations and the restored NuGet assemblies), which settles a type
// named through one of several namespace usings.
package csrefs

import (
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/provasign/grove/internal/core"
)

// Types says which namespaces declare a type.
type Types interface {
	// Covers: the declarations of namespace ns are known.
	Covers(ns string) bool
	// Declares: ns declares a top-level type named name.
	Declares(ns, name string) bool
}

// Platform: the namespaces of .NET itself.
func Platform(ns string) bool {
	root, _, _ := strings.Cut(ns, ".")
	return root == "System" || ns == "Microsoft.CSharp" || strings.HasPrefix(ns, "Microsoft.Win32") ||
		strings.HasPrefix(ns, "Microsoft.VisualBasic") || root == "Windows"
}

func capitalized(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r)
	}
	return false
}

// Keyer returns the key function for a file's using directives, or nil
// when they import nothing outside the platform. Keys are
// "cs:<Namespace>#<Type.member>", a constructor "Type.Type". Through a
// using alias the type is known. Through namespace usings only Type.Member
// is recorded (a bare capitalized call is as likely the file's own
// method): with types, under the one imported namespace that declares the
// type; without, only when one non-platform namespace is imported.
func Keyer(imports []string, types Types) func(callee string) string {
	aliases := map[string]string{} // local -> Namespace.Type
	var namespaces []string
	for _, imp := range imports {
		imp = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(imp), "global::"))
		if local, full, ok := strings.Cut(imp, "="); ok {
			local, full = strings.TrimSpace(local), strings.TrimSpace(full)
			if strings.Contains(full, ".") && !Platform(full) {
				aliases[local] = full
			}
			continue
		}
		if imp != "" && !Platform(imp) {
			namespaces = append(namespaces, imp)
		}
	}
	if len(aliases)+len(namespaces) == 0 {
		return nil
	}
	return func(callee string) string {
		head, rest, _ := strings.Cut(callee, ".")
		head = strings.TrimSuffix(head, "()")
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
		if rest == "" {
			return ""
		}
		ns, ok := namespaceOf(head, namespaces, types)
		if !ok {
			return ""
		}
		return "cs:" + ns + "#" + head + "." + member
	}
}

func namespaceOf(typ string, namespaces []string, types Types) (string, bool) {
	if types == nil {
		if len(namespaces) == 1 {
			return namespaces[0], true
		}
		return "", false
	}
	var found []string
	uncovered := 0
	for _, ns := range namespaces {
		switch {
		case types.Declares(ns, typ):
			found = append(found, ns)
		case !types.Covers(ns):
			uncovered++
		}
	}
	switch {
	case len(found) == 1:
		return found[0], true
	case len(found) == 0 && len(namespaces) == 1 && uncovered == 1:
		return namespaces[0], true // nothing known about it: the one guess
	}
	return "", false
}

// Marks lists a symbol's references as "key@line:col", sorted, one per
// call site keyOf names.
func Marks(symbol *core.SymbolRecord, keyOf func(string) string) []string {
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
	sort.Strings(marks)
	return marks
}
