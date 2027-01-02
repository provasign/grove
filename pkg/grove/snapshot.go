package grove

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/store"
)

// records is what the link records of a repository are read from: an index
// on disk, or a finished build that was never written to one.
type records interface {
	AllExternalRefRecords(context.Context) ([]core.Edge, error)
	AllExternalCopyRecords(context.Context) ([]core.Edge, error)
	AllCapabilityArgRecords(context.Context) ([]core.Edge, error)
	AllInheritedMappingRecords(context.Context) ([]core.Edge, error)
	Overridden(context.Context, []string) (map[string][]string, error)
	CallsInto(context.Context, []string) ([]core.Edge, error)
}

// Snapshot answers what a Reader answers about references that leave the
// repository, from the symbols and edges of a build that is in memory.
type Snapshot struct {
	symbols []Symbol
	imports map[string][]string
	built
}

// NewSnapshot takes every indexed file, those without symbols too, every
// symbol and every edge of one build. It keeps the slices.
func NewSnapshot(files []string, symbols []Symbol, edges []core.Edge) *Snapshot {
	s := &Snapshot{symbols: slices.Clone(symbols), imports: make(map[string][]string, len(files)), built: built{
		markers: map[core.EdgeType][]core.Edge{}, into: map[string][]core.Edge{}, over: map[string][]string{}, ids: map[string]*Symbol{}, members: map[string][]string{}}}
	store.SortSymbols(s.symbols)
	for _, f := range files {
		s.imports[f] = nil
	}
	for i := 0; i < len(s.symbols); {
		j := i
		for j < len(s.symbols) && s.symbols[j].FilePath == s.symbols[i].FilePath {
			j++
		}
		s.imports[s.symbols[i].FilePath] = store.FileImports(s.symbols[i:j])
		i = j
	}
	s.imports = importedPaths(s.imports)
	for i := range s.symbols {
		sym := &s.symbols[i]
		s.ids[sym.ID] = sym
		name := sym.FilePath + "::" + sym.QualifiedName
		s.members[name] = append(s.members[name], sym.ID)
	}
	for _, e := range edges {
		switch {
		case e.Type == core.EdgeCalls:
			s.into[e.To] = append(s.into[e.To], e)
		case e.Type == core.EdgeOverrides:
			s.over[e.From] = append(s.over[e.From], e.To)
		case core.IsMarkerEdge(e.Type):
			s.markers[e.Type] = append(s.markers[e.Type], e)
		}
	}
	for _, list := range s.markers {
		sort.SliceStable(list, func(i, j int) bool { return list[i].From < list[j].From })
	}
	return s
}

// The methods below are those of Reader.

func (s *Snapshot) AllExternalRefs(ctx context.Context) ([]ExternalRef, error) {
	return allExternalRefs(ctx, s.built)
}

func (s *Snapshot) AllSymbols(context.Context) ([]Symbol, error) { return slices.Clone(s.symbols), nil }

func (s *Snapshot) InheritedMappings(ctx context.Context) (map[string][]InheritedMapping, error) {
	return inheritedMappings(ctx, s.built)
}

func (s *Snapshot) CallersInto(ctx context.Context, ids []string) ([]CallEdge, error) {
	return callersInto(ctx, s.built, ids)
}

func (s *Snapshot) FileImports(context.Context) (map[string][]string, error) { return s.imports, nil }

// built is the records of a build in memory, as the store gives them.
type built struct {
	markers map[core.EdgeType][]core.Edge
	into    map[string][]core.Edge // calls by target
	over    map[string][]string    // overriding symbol -> what it overrides
	ids     map[string]*Symbol
	members map[string][]string // file::qualified name -> symbol IDs
}

func (b built) AllExternalRefRecords(context.Context) ([]core.Edge, error) {
	return b.markers[core.EdgeExternalRef], nil
}

func (b built) AllExternalCopyRecords(context.Context) ([]core.Edge, error) {
	return b.markers[core.EdgeExternalCopy], nil
}

func (b built) AllCapabilityArgRecords(context.Context) ([]core.Edge, error) {
	return b.markers[core.EdgeCapabilityArg], nil
}

func (b built) AllInheritedMappingRecords(context.Context) ([]core.Edge, error) {
	return b.markers[core.EdgeInheritedMapping], nil
}

// Overridden is store.Store.Overridden: an edge can name the overridden
// method, or the type that declares it.
func (b built) Overridden(_ context.Context, ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, id := range ids {
		own := b.ids[id]
		for _, to := range b.over[id] {
			sup := b.ids[to]
			if sup == nil {
				continue
			}
			decls := []string{to}
			if sup.Kind != core.KindMethod && sup.Kind != core.KindFunction {
				if own == nil {
					continue
				}
				decls = b.members[sup.FilePath+"::"+sup.QualifiedName+"."+own.Name]
			}
			for _, d := range decls {
				if d != id {
					out[id] = append(out[id], d)
				}
			}
		}
	}
	return out, nil
}

func (b built) CallsInto(_ context.Context, ids []string) ([]core.Edge, error) {
	var out []core.Edge
	for _, id := range ids {
		out = append(out, b.into[id]...)
	}
	return out, nil
}

func allExternalRefs(ctx context.Context, st records) ([]ExternalRef, error) {
	records, err := st.AllExternalRefRecords(ctx)
	if err != nil {
		return nil, err
	}
	refs, err := withDeclaringCopies(ctx, st, parseExternalRefs(records, nil))
	if err != nil {
		return nil, err
	}
	return withArgs(ctx, st, refs)
}

// withDeclaringCopies fills ExternalRef.Declared from the declaring-copy
// records (few: only re-exported targets have one).
func withDeclaringCopies(ctx context.Context, st records, refs []ExternalRef) ([]ExternalRef, error) {
	records, err := st.AllExternalCopyRecords(ctx)
	if err != nil || len(records) == 0 {
		return refs, err
	}
	type site struct {
		file, from, key string
		line, col       int
	}
	dirs := map[site]string{}
	for _, x := range parseExternalRefs(records, nil) {
		key, dir, ok := strings.Cut(x.Key, "=")
		if ok {
			dirs[site{x.File, x.From, key, x.Line, x.Col}] = dir
		}
	}
	for i := range refs {
		x := &refs[i]
		x.Declared = dirs[site{x.File, x.From, x.Key, x.Line, x.Col}]
	}
	return refs, nil
}

// withArgs fills each reference's recorded arguments and receiver.
func withArgs(ctx context.Context, st records, refs []ExternalRef) ([]ExternalRef, error) {
	argRecords, err := st.AllCapabilityArgRecords(ctx)
	if err != nil || len(argRecords) == 0 {
		return refs, err
	}
	type site struct {
		file, from, key string
		line, col       int
	}
	args := map[site][]string{}
	for _, x := range parseExternalRefs(argRecords, nil) {
		if key, values, ok := core.ParseCapabilityArgKey(x.Key); ok {
			args[site{x.File, x.From, key, x.Line, x.Col}] = values
		}
	}
	for i := range refs {
		x := &refs[i]
		values := args[site{x.File, x.From, x.Key, x.Line, x.Col}]
		if n := len(values); n > 0 {
			if kind, line, col, ok := core.ParseArgOrigin(values[n-1]); ok && kind == 'r' {
				x.RecvLine, x.RecvCol, values = line, col, values[:n-1]
			}
		}
		if len(values) > 0 {
			x.Args = values
		}
	}
	return refs, nil
}

func inheritedMappings(ctx context.Context, st records) (map[string][]InheritedMapping, error) {
	records, err := st.AllInheritedMappingRecords(ctx)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	out := make(map[string][]InheritedMapping, len(records))
	for _, e := range records {
		var list []InheritedMapping
		if err := json.Unmarshal([]byte(e.Lines), &list); err != nil {
			return nil, fmt.Errorf("inherited mappings of %s: %w", e.From, err)
		}
		out[e.From] = list
	}
	return out, nil
}

func callersInto(ctx context.Context, st records, ids []string) ([]CallEdge, error) {
	// via: a declaration -> the asked targets that override it, directly or
	// through a chain of overrides.
	via := map[string][]string{}
	asked := map[string]bool{}
	for _, id := range ids {
		asked[id] = true
	}
	ask := append([]string{}, ids...)
	inAsk := map[string]bool{}
	for _, id := range ids {
		inAsk[id] = true
	}
	frontier := ids
	for depth := 0; depth < 4 && len(frontier) > 0; depth++ {
		over, err := st.Overridden(ctx, frontier)
		if err != nil {
			return nil, err
		}
		var next []string
		for _, impl := range frontier {
			targets := via[impl]
			if asked[impl] {
				targets = append([]string{impl}, targets...)
			}
			for _, decl := range over[impl] {
				for _, t := range targets {
					if t != decl && !slices.Contains(via[decl], t) {
						via[decl] = append(via[decl], t)
					}
				}
				if !inAsk[decl] {
					inAsk[decl] = true
					ask = append(ask, decl)
					next = append(next, decl)
				}
			}
		}
		frontier = next
	}
	edges, err := st.CallsInto(ctx, ask)
	if err != nil {
		return nil, err
	}
	out := make([]CallEdge, 0, len(edges))
	for _, e := range edges {
		file, _ := splitSymbolID(e.From)
		ce := CallEdge{From: e.From, To: e.To, File: file, Source: string(e.Source), Reason: string(e.Reason)}
		for _, item := range strings.Split(e.Lines, ",") {
			lineStr, _, _ := strings.Cut(item, ":")
			if line, _ := strconv.Atoi(lineStr); line > 0 && (len(ce.Lines) == 0 || ce.Lines[len(ce.Lines)-1] != line) {
				ce.Lines = append(ce.Lines, line)
			}
		}
		if asked[e.To] {
			out = append(out, ce)
		}
		for _, t := range via[e.To] {
			if t != e.From {
				o := ce
				o.To, o.Reason = t, "override"
				out = append(out, o)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.To != b.To {
			return a.To < b.To
		}
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Reason != b.Reason {
			return a.Reason < b.Reason
		}
		// A method can reach one target through several declarations it
		// overrides: without this the order is that of the storage.
		return slices.Compare(a.Lines, b.Lines) < 0
	})
	return out, nil
}

// importedPaths reduces the parser's annotations of an import (aliases,
// imported names) to the path it names.
func importedPaths(raw map[string][]string) map[string][]string {
	out := make(map[string][]string, len(raw))
	for f, list := range raw {
		seen := map[string]bool{}
		var kept []string
		for _, imp := range list {
			if _, own := core.ParseJavaPackage(imp); own {
				continue // the package of the file itself
			}
			if strings.HasPrefix(imp, "@") && strings.Contains(imp, ":") && strings.Contains(imp, "=") {
				// "@go-alias:g=github.com/x/y", "@js-package:Name=pkg"
				_, path, _ := strings.Cut(imp, "=")
				imp = path
			}
			if imp != "" && !seen[imp] {
				seen[imp] = true
				kept = append(kept, imp)
			}
		}
		out[f] = kept
	}
	return out
}
