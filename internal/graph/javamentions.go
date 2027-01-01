package graph

import (
	"regexp"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// javaMentions finds the types that the signatures of Java and Kotlin files
// mention. A signature says Request, and dozens of classes have that name:
// the one meant is found as for a parent (javaNamed), and a type parameter is
// no class at all. Taking every class of the name in the files that are
// imported gave Elasticsearch 107,000 links to another class than the one
// its file imports.
type javaMentions struct {
	idx    *edgeIndex
	named  map[string][]*core.SymbolRecord // file, scope, name -> types
	params map[string]map[string]bool      // file, class -> its type parameters and those around it
}

func newJavaMentions(idx *edgeIndex) *javaMentions {
	return &javaMentions{idx: idx, named: map[string][]*core.SymbolRecord{}, params: map[string]map[string]bool{}}
}

// typesNamed are the types that a name in the signature of symbol stands for.
// files are those its file imports: Kotlin, where the folders do not always
// say the package, takes only types declared there.
func (m *javaMentions) typesNamed(symbol *core.SymbolRecord, written string, files map[string]struct{}) []*core.SymbolRecord {
	own := javaTypeName(symbol)
	first, _, _ := strings.Cut(written, ".")
	for _, p := range symbol.TypeParameters {
		if javaParameterName(p) == first {
			return nil
		}
	}
	scope := javaScopeOf(own)
	if m.paramsAround(symbol.FilePath, scope)[first] {
		return nil
	}
	if javaRecord(symbol) {
		scope = own // its components see what the record declares
	}
	key := symbol.FilePath + "\x00" + scope + "\x00" + written
	if known, ok := m.named[key]; ok {
		return known
	}
	written = kotlinUnaliased(m.idx, symbol.FilePath, written)
	simple := javaSimpleName(written)
	var types []*core.SymbolRecord
	for _, t := range m.idx.byName[strings.ToLower(simple)] {
		if t.Name != simple || !typeRefLanguagesCompatible(symbol.Language, t.Language) {
			continue
		}
		switch t.Kind {
		case core.KindClass, core.KindInterface, core.KindStruct, core.KindTrait, core.KindEnum, core.KindType:
		default:
			continue
		}
		if _, ok := files[t.FilePath]; !ok && symbol.Language == "kotlin" {
			continue
		}
		types = append(types, t)
	}
	types = javaNamed(m.idx, symbol.FilePath, scope, written, types)
	if symbol.Language == "java" {
		types = javaNearestCopies(m.idx, symbol.FilePath, types)
	}
	m.named[key] = types
	return types
}

func (m *javaMentions) paramsAround(file, class string) map[string]bool {
	if class == "" {
		return nil
	}
	key := file + "\x00" + class
	if known, ok := m.params[key]; ok {
		return known
	}
	out := map[string]bool{}
	for _, s := range m.idx.byFile[file] {
		if len(s.TypeParameters) == 0 {
			continue
		}
		if name := javaTypeName(s); name == class || strings.HasPrefix(class, name+".") {
			for _, p := range s.TypeParameters {
				out[javaParameterName(p)] = true
			}
		}
	}
	m.params[key] = out
	return out
}

// javaParameterName is the name of a type parameter: of `T extends Foo`, and
// in Kotlin of `reified T : Foo` and `out T`.
func javaParameterName(p string) string {
	p, _, _ = strings.Cut(p, ":")
	p, _, _ = strings.Cut(p, " extends ")
	if words := strings.Fields(p); len(words) > 0 {
		return words[len(words)-1]
	}
	return ""
}

var (
	javaRecordRe = regexp.MustCompile(`(?:^|\s)record\s+\w+\s*[<(]`)
	javaDottedRe = regexp.MustCompile(`[A-Za-z_$][\w$]*(?:\s*\.\s*[A-Za-z_$][\w$]*)*`)
)

func javaRecord(s *core.SymbolRecord) bool {
	return s.Kind == core.KindClass && s.Language == "java" && javaRecordRe.MatchString(s.Signature)
}

// javaNamesIn are the names in a signature that can be types, each with what
// is written before it: of `a.b.Outer.Inner x` a.b.Outer and a.b.Outer.Inner.
// Type arguments in between are left out: Outer<T>.Inner is Outer.Inner.
func javaNamesIn(sig string) []string {
	var out []string
	before := map[int]string{} // where a name ends -> the name
	for _, at := range javaDottedRe.FindAllStringIndex(sig, -1) {
		chain := strings.Join(strings.Fields(sig[at[0]:at[1]]), "")
		n := 0
		if outer := before[javaOuterEnd(sig, at[0])]; outer != "" {
			chain, n = outer+"."+chain, len(outer)+1
		}
		before[at[1]] = chain
		for n < len(chain) {
			end := strings.IndexByte(chain[n:], '.')
			if end < 0 {
				end = len(chain) - n
			}
			if usesTypeIdent.FindString(chain[n:n+end]) == chain[n:n+end] {
				out = append(out, chain[:n+end])
			}
			n += end + 1
		}
	}
	return out
}

// javaOuterEnd is where the name ends that stands before `<...>.` and then
// at, or -1.
func javaOuterEnd(sig string, at int) int {
	s := strings.TrimRight(sig[:at], " \t\r\n")
	s, ok := strings.CutSuffix(s, ".")
	if s = strings.TrimRight(s, " \t\r\n"); !ok || !strings.HasSuffix(s, ">") {
		return -1
	}
	depth := 0
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case '>':
			depth++
		case '<':
			if depth--; depth == 0 {
				return len(strings.TrimRight(s[:i], " \t\r\n"))
			}
		}
	}
	return -1
}
