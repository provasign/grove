package backend

import (
	"slices"
	"strings"
)

type CallPair struct{ From, To string }

// ApplyCalls changes only sites resolved to one exact target. Keep other
// structural sites in the same edge and preserve the unmodified baseline.
func ApplyCalls(edges []Edge, covered map[string]map[string]string, added map[CallPair][]string) []Edge {
	var out []Edge
	for _, edge := range edges {
		if edge.Type == "calls" && covered[edge.From] != nil && edge.Lines != "" {
			pos := strings.Split(edge.Lines, ",")
			pos = slices.DeleteFunc(pos, func(loc string) bool { return covered[edge.From][loc] != "" })
			if len(pos) == 0 {
				continue
			}
			edge.Lines = strings.Join(pos, ",")
		}
		out = append(out, edge)
	}
	for pair, positions := range added {
		slices.Sort(positions)
		out = append(out, Edge{From: pair.From, To: pair.To, Type: "calls", Source: "native", Confidence: 1, Lines: strings.Join(positions, ",")})
	}

	return out
}
