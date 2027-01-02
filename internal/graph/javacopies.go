package graph

import (
	"strings"

	"github.com/provasign/grove/internal/core"
)

// MeantFile says which copy of a declaration code in file from means, given
// the file to of one of them: native.JavaCopies.Meant.
type MeantFile func(from, to string) (file string, said bool)

// SettleCopies puts each Java link made by name on the copy of the class its
// source is compiled with. A repository with guava/ and android/guava/
// declares every class twice; by name alone each test extended both, and the
// change set of one copy held overrides and callers of the other.
//
// A compiler's link is left alone. So is every link where nothing tells the
// copies apart, and one to a declaration that the meant copy lacks when only
// nearness speaks for that copy.
func SettleCopies(edges []core.Edge, symbols []core.SymbolRecord, meant MeantFile) []core.Edge {
	if meant == nil {
		return edges
	}
	type pair struct{ from, to string }
	type answer struct {
		file string
		said bool
	}
	asked := map[pair]answer{}
	stray := func(e *core.Edge) (answer, bool) {
		if e.Source == core.EvidenceSourceNative || core.IsMarkerEdge(e.Type) || !javaSymbolID(e.From) || !javaSymbolID(e.To) {
			return answer{}, false
		}
		from, _, _ := strings.Cut(e.From, "::")
		to, _, _ := strings.Cut(e.To, "::")
		if from == to {
			return answer{}, false
		}
		a, ok := asked[pair{from, to}]
		if !ok {
			a.file, a.said = meant(from, to)
			asked[pair{from, to}] = a
		}
		return a, a.file != "" && a.file != to
	}
	// What the sources of stray links are linked to already.
	type link struct {
		from string
		typ  core.EdgeType
		file string
		name string
	}
	sources, wanted := map[string]bool{}, map[string]bool{}
	for i := range edges {
		if a, yes := stray(&edges[i]); yes {
			sources[edges[i].From] = true
			wanted[a.file] = true
		}
	}
	if len(sources) == 0 {
		return edges
	}
	have := map[link]bool{}
	for i := range edges {
		if e := &edges[i]; sources[e.From] {
			to, _, _ := strings.Cut(e.To, "::")
			have[link{e.From, e.Type, to, calleeNameOf(e.To)}] = true
		}
	}
	byQual := map[string][]*core.SymbolRecord{} // file::qualified name
	signature := map[string]string{}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "java" {
			continue
		}
		signature[s.ID] = s.Signature
		if wanted[s.FilePath] {
			k := s.FilePath + "::" + calleeQualOf(s.ID)
			byQual[k] = append(byQual[k], s)
		}
	}
	type key struct {
		from, to string
		typ      core.EdgeType
	}
	added := map[key]bool{}
	out := make([]core.Edge, 0, len(edges))
	for i := range edges {
		e := edges[i]
		a, yes := stray(&e)
		if !yes {
			out = append(out, e)
			continue
		}
		if have[link{e.From, e.Type, a.file, calleeNameOf(e.To)}] {
			continue
		}
		twins := byQual[a.file+"::"+calleeQualOf(e.To)]
		var same []*core.SymbolRecord
		for _, t := range twins {
			if t.Signature == signature[e.To] {
				same = append(same, t)
			}
		}
		if len(same) > 0 {
			twins = same
		}
		if len(twins) == 0 && !a.said {
			out = append(out, e)
		}
		for _, t := range twins {
			if k := (key{e.From, t.ID, e.Type}); !added[k] && t.ID != e.From {
				added[k] = true
				moved := e
				moved.To = t.ID
				out = append(out, moved)
			}
		}
	}
	return out
}
