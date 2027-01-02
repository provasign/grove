package index

import (
	"slices"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// EditPolicy checks a file against a retained structural baseline. The
// store identifies symbols across content revisions. A scoped build also
// supplies the resolver's exact body compatibility predicate.
type EditPolicy struct {
	Identity       func(core.SymbolRecord) string
	BodyCompatible func(core.SymbolRecord, core.SymbolRecord) bool
}

func (p EditPolicy) SameDeclarations(a, b []core.SymbolRecord) bool {
	return slices.EqualFunc(a, b, func(x, y core.SymbolRecord) bool {
		return p.Identity(x) == p.Identity(y) && x.Language == y.Language && x.Kind == y.Kind && x.Name == y.Name && x.QualifiedName == y.QualifiedName &&
			x.ParentSymbol == y.ParentSymbol && x.Signature == y.Signature && x.Exports == y.Exports &&
			slices.Equal(x.Imports, y.Imports) && slices.Equal(x.Annotations, y.Annotations) &&
			slices.Equal(x.Modifiers, y.Modifiers) && slices.Equal(x.TypeParameters, y.TypeParameters)
	})
}

func (p EditPolicy) visibilityEdit(a, b core.SymbolRecord) bool {
	if a.Kind != "method" || a.RawText == b.RawText {
		return false
	}
	for _, x := range []string{"public", "private", "protected"} {
		if !strings.HasPrefix(a.RawText, x+" static ") {
			continue
		}
		for _, y := range []string{"public", "private", "protected"} {
			if x == y || !strings.HasPrefix(b.RawText, y+" static ") {
				continue
			}
			a.RawText = y + strings.TrimPrefix(a.RawText, x)
			a.Signature = strings.TrimPrefix(a.Signature, x+" ")
			b.Signature = strings.TrimPrefix(b.Signature, y+" ")
			a.Modifiers = slices.DeleteFunc(slices.Clone(a.Modifiers), func(v string) bool { return v == x })
			b.Modifiers = slices.DeleteFunc(slices.Clone(b.Modifiers), func(v string) bool { return v == y })
			a.Exports = b.Exports
			return p.BodyCompatible(a, b)
		}
	}
	return false
}

// The catalog uses ordinals in the ordered symbol list. Java resolves all
// methods and constructors in a changed file again, so line movement alone
// is safe if the same symbols still occupy exactly the same ordinals.
func sameSymbolOrder(before, after []core.SymbolRecord) bool {
	order := func(syms []core.SymbolRecord) []int {
		idx := make([]int, len(syms))
		for i := range idx {
			idx[i] = i
		}
		slices.SortFunc(idx, func(i, j int) int {
			a, b := syms[i], syms[j]
			if a.Span.Start != b.Span.Start {
				return a.Span.Start - b.Span.Start
			}
			return strings.Compare(a.ID, b.ID)
		})
		return idx
	}
	return slices.Equal(order(before), order(after))
}

func (p EditPolicy) EligibleEdit(before, after []core.SymbolRecord, names map[string]bool) (bool, bool) {
	if p.BodyCompatible == nil || len(before) == 0 || len(before) != len(after) {
		return false, false
	}
	visibility := false
	moved := false
	var edits []int
	for i, a := range before {
		b := after[i]
		switch a.Language {
		case "java", "go", "typescript", "tsx", "javascript", "kotlin", "rust", "c", "cpp", "csharp", "objc", "swift", "php":
		default:
			// Python value flow, mainframe include closures and documents
			// require the ordinary whole-graph passes.
			return false, false
		}
		if a.Span != b.Span {
			if a.Language != "java" {
				return false, false
			}
			moved = true
		}
		if a.Language != b.Language || p.Identity(a) != p.Identity(b) || a.Kind != b.Kind || a.Name != b.Name ||
			a.QualifiedName != b.QualifiedName || a.ParentSymbol != b.ParentSymbol || !slices.Equal(a.Imports, b.Imports) ||
			!slices.Equal(a.Annotations, b.Annotations) || !slices.Equal(a.TypeParameters, b.TypeParameters) {
			return false, false
		}
		if a.Language == "java" && p.visibilityEdit(a, b) {
			visibility = true
			names[strings.ToLower(a.Name)] = true
			names[strings.ToLower(a.ParentSymbol)] = true
			edits = append(edits, i)
			continue
		}
		if a.Signature != b.Signature || a.Exports != b.Exports || !slices.Equal(a.Modifiers, b.Modifiers) {
			return false, false
		}
		if a.RawText == b.RawText {
			continue
		}
		switch a.Kind {
		case "method", "function":
			if a.Name == "<top-level>" && (a.Language == "typescript" || a.Language == "tsx" || a.Language == "javascript") {
				// The parser masks each nested function with spaces. Only
				// the width of otherwise blank lines may change here.
				if !SameMaskedLines(a.RawText, b.RawText) {
					return false, false
				}
				continue
			}
			if !p.BodyCompatible(a, b) || strings.HasPrefix(a.Name, "<") || a.Name == "constructor" || a.Name == "__construct" || a.Name == "init" {
				return false, false
			}
			edits = append(edits, i)
		case "class", "enum", "interface", "namespace":
			// Enclosing source can include the edited method. Check it below.
		default:
			return false, false
		}
	}
	if moved && (visibility || len(edits) == 0 || !sameSymbolOrder(before, after)) {
		return false, false
	}
	for i, a := range before {
		if a.Kind == "method" || a.Kind == "function" || a.RawText == after[i].RawText {
			continue
		}
		text := a.RawText
		for _, j := range edits {
			if before[j].RawText != "" {
				text = strings.Replace(text, before[j].RawText, after[j].RawText, 1)
			}
		}
		if text != after[i].RawText {
			return false, false
		}
	}
	return visibility, len(edits) > 0
}

func SameMaskedLines(before, after string) bool {
	a, b := strings.Split(before, "\n"), strings.Split(after, "\n")
	return slices.EqualFunc(a, b, func(x, y string) bool {
		return x == y || strings.TrimSpace(x) == "" && strings.TrimSpace(y) == ""
	})
}
