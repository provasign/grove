package graph

import (
	"bytes"
	"compress/flate"
	"encoding/gob"
	"errors"

	"github.com/provasign/grove/internal/core"
)

// Symbol and file ordinals refer to the deterministic order of one snapshot.
// They survive edits only if the caller proves that order is unchanged.
type partsCatalog struct {
	Count        int
	Importers    map[string][]int
	Declaring    map[string][]int
	Implementors map[int]map[string][]int
}

func PartsBodyCompatible(a, b core.SymbolRecord) bool { return bodyOnlyKey(&a) == bodyOnlyKey(&b) }

func PrepareParts(syms []core.SymbolRecord) ([]byte, error) {
	idx := newEdgeIndex(syms)
	sat, _ := buildInterfaceSatisfaction(idx, syms)
	c := partsCatalog{Count: len(syms), Importers: map[string][]int{}, Implementors: map[int]map[string][]int{}}
	rank := make(map[string]int, len(syms))
	for i := range syms {
		rank[syms[i].ID] = i
	}
	for _, f := range sortedFileKeys(idx.byFile) {
		if fileLanguage(idx, f) != "java" {
			continue
		}
		start := rank[idx.byFile[f][0].ID]
		for target := range idx.importedFiles(f) {
			if fileLanguage(idx, target) == "java" {
				c.Importers[target] = append(c.Importers[target], start)
			}
		}
	}
	encode := func(m map[string][]*core.SymbolRecord) map[string][]int {
		out := map[string][]int{}
		for n, list := range m {
			for _, v := range list {
				out[n] = append(out[n], rank[v.ID])
			}
		}
		return out
	}
	c.Declaring = encode(sat.declaringIfaces)
	for id, m := range sat.implementors {
		c.Implementors[rank[id]] = encode(m)
	}
	var b bytes.Buffer
	z, e := flate.NewWriter(&b, flate.BestSpeed)
	if e != nil {
		return nil, e
	}
	if e = gob.NewEncoder(z).Encode(c); e != nil {
		return nil, e
	}
	if e = z.Close(); e != nil {
		return nil, e
	}
	return b.Bytes(), nil
}

// Re-run importers AND names, including qualifier segments. Existing resolved
// edges alone miss a caller whose previous candidate failed visibility checks.
func ResolveParts(data []byte, syms []core.SymbolRecord, changed, names map[string]bool, hydrate func(map[string]bool) error) ([]string, []core.Edge, int, error) {
	var c partsCatalog
	z := flate.NewReader(bytes.NewReader(data))
	defer z.Close()
	if e := gob.NewDecoder(z).Decode(&c); e != nil {
		return nil, nil, 0, e
	}
	invalid := errors.New("incompatible dependency catalog")
	if c.Count != len(syms) {
		return nil, nil, 0, invalid
	}
	valid := true
	at := func(i int) *core.SymbolRecord {
		if i < 0 || i >= len(syms) {
			valid = false
			return &core.SymbolRecord{}
		}
		return &syms[i]
	}
	decode := func(m map[string][]int) map[string][]*core.SymbolRecord {
		out := map[string][]*core.SymbolRecord{}
		for name, ords := range m {
			for _, i := range ords {
				out[name] = append(out[name], at(i))
			}
		}
		return out
	}
	sat := &interfaceSatisfaction{declaringIfaces: decode(c.Declaring), implementors: map[string]map[string][]*core.SymbolRecord{}}
	for i, m := range c.Implementors {
		sat.implementors[at(i).ID] = decode(m)
	}
	files := map[string]bool{}
	for f, api := range changed {
		files[f] = true
		if !api {
			continue
		}
		if len(c.Importers[f]) == 0 {
			return nil, nil, 0, invalid
		}
		for _, i := range c.Importers[f] {
			files[at(i).FilePath] = true
		}
	}
	if !valid {
		return nil, nil, 0, invalid
	}
	if err := hydrate(files); err != nil {
		return nil, nil, 0, err
	}
	idx := newEdgeIndex(syms)
	var owners []string
	var calls []core.Edge
	var constructors []core.SymbolRecord
	touched := map[string]bool{}
	for i := range syms {
		s := &syms[i]
		if s.Kind != core.KindMethod && s.Kind != core.KindFunction && (s.Language != "java" || s.Kind != core.KindConstructor) {
			continue
		}
		if s.Language != "java" && !files[s.FilePath] {
			continue
		}
		if !files[s.FilePath] && (len(names) == 0 || (!callSitesTouchNames(s.CallSites, names) && !callSitesTouchNames(s.AttrSites, names))) {
			continue
		}
		touched[s.FilePath] = true
		owners = append(owners, s.ID)
		for _, e := range resolveCallEdges(idx, *s, sat) {
			if e.Type != core.EdgeCalls && e.Reason != core.ReasonMemberRef {
				return nil, nil, 0, errors.New("global marker or derived reference")
			}
			calls = append(calls, e)
		}
		if s.Kind == core.KindConstructor {
			constructors = append(constructors, *s)
		}
	}
	calls = append(calls, buildImplicitSuperCalls(idx, constructors)...)
	// A newly selected target may have a wrapper even if the old one
	// had none. Never drop derived edges in the local replacement.
	selected := map[string]bool{}
	for _, id := range owners {
		selected[id] = true
	}
	for _, e := range buildDecoratorEdges(idx, syms, calls) {
		if selected[e.From] {
			return nil, nil, 0, errors.New("decorator resolution")
		}
	}
	return owners, mergeEdges(calls, nil), len(touched), nil
}
