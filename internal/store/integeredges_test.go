package store

import (
	"context"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// Endpoint names no edge uses are removed when the edge set shrinks, so the
// dictionary does not grow without bound across re-indexes (IDX-02).
func TestEdgeNodesGarbageCollected(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	e := func(from, to string) core.Edge {
		return core.Edge{From: from, To: to, Type: core.EdgeCalls, Confidence: 1, Source: "astkit"}
	}
	if err := st.ReplaceEdges(ctx, []core.Edge{e("a.go::A@1", "b.go::B@1"), e("a.go::A@1", "c.go::C@1")}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceEdges(ctx, []core.Edge{e("a.go::A@1", "b.go::B@1")}); err != nil {
		t.Fatal(err)
	}
	var names []string
	rows, err := st.db.QueryContext(ctx, `SELECT name FROM edge_nodes ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	if len(names) != 2 || names[0] != "a.go::A@1" || names[1] != "b.go::B@1" {
		t.Fatalf("edge_nodes = %v, want the two names still in use", names)
	}
}

// The stored and in-memory fingerprints agree whatever the row order, and
// change when any edge field changes.
func TestEdgeFingerprintOrderIndependent(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	edges := []core.Edge{
		{From: "z.go::Z@1", To: "a.go::A@1", Type: core.EdgeCalls, Confidence: 0.9, Source: "native", Lines: "3:4"},
		{From: "a.go::A@1", To: "z.go::Z@1", Type: core.EdgeUsesType, Confidence: 1, Source: "astkit", Reason: "r"},
		{From: "file:a.go", To: "a.go::A@1", Type: core.EdgeContains, Confidence: 1, Source: "astkit"},
	}
	if err := st.ReplaceEdges(ctx, edges); err != nil {
		t.Fatal(err)
	}
	stored, err := st.EdgeFingerprint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reversed := []core.Edge{edges[2], edges[0], edges[1]}
	if mem := FingerprintEdges(reversed); mem != stored {
		t.Fatalf("stored %x/%d != memory %x/%d", stored.Digest, stored.Count, mem.Digest, mem.Count)
	}
	changed := append([]core.Edge(nil), edges...)
	changed[0].Lines = "3:5"
	if FingerprintEdges(changed) == stored {
		t.Fatal("fingerprint ignored a changed lines field")
	}
}
