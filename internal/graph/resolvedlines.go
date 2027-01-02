package graph

import (
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// ResolvedCallLines lists, by file, the lines on which a compiler resolved a
// call of name, whatever it is a call to: a declaration of the project, one of
// a library, or the calling function itself. A line that names a declaration
// and is not among them was decided by nobody: it must not be told apart from
// the calls of that declaration as if it had been.
func (g *CodeGraph) ResolvedCallLines(name string) map[string]map[int]bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := map[string]map[int]bool{}
	add := func(from, pos string) {
		line, _, _ := strings.Cut(pos, ":")
		n, err := strconv.Atoi(line)
		if err != nil {
			return
		}
		file, _, _ := strings.Cut(from, "::")
		if out[file] == nil {
			out[file] = map[int]bool{}
		}
		out[file][n] = true
	}
	for _, id := range g.idsNamed(name) {
		for _, i := range g.inbound[id] {
			if e := &g.edges[i]; e.Type == core.EdgeCalls && e.Source == core.EvidenceSourceNative && e.Lines != "" {
				for _, pos := range strings.Split(e.Lines, ",") {
					add(e.From, pos)
				}
			}
		}
	}
	for i := range g.markers {
		e := &g.markers[i]
		if e.Type != core.EdgeResolvedCalls && e.Type != core.EdgeExternalIfaceCall || !strings.Contains(e.Lines, name+"@") {
			continue
		}
		for _, part := range strings.Split(e.Lines, ",") {
			called, pos, ok := strings.Cut(part, "@")
			if ok && called[strings.LastIndexByte(called, '.')+1:] == name {
				add(e.From, pos)
			}
		}
	}
	return out
}
