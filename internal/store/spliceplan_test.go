package store

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// The per-file native deletes in SpliceEdges (and NativeEdgesInto) must use
// the from_node / to_node range index. With a plain source = 'native' SQLite
// chose the source index and scanned every native edge once per file: 25s of
// a 31s guava edit. A query edit that loses the "+source" guard regresses
// this silently, so pin the plans.
func TestNativeEdgeRangeQueriesUseNodeIndexes(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	plans := map[string]string{
		// Integer endpoints (IDX-02): edges by primary key / to_id index,
		// the name range by the dictionary's name index.
		sqlDeleteNativeFromFile:   "PRIMARY KEY (from_id=?)",
		sqlDeleteNativeFromFileID: "PRIMARY KEY (from_id=?)",
		sqlNativeEdgesInto:        "idx_e3_to",
	}
	for q, want := range plans {
		rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, "a::", "a:;", "a::", "a:;")
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail + "; ")
		}
		rows.Close()
		if !strings.Contains(plan.String(), want) {
			t.Errorf("%s\n  plan %q, want %s", q, plan.String(), want)
		}
	}
}

// NativeEdgesFrom reads a file's own compiler edges (from its symbols or
// the file node) by the node range, not by scanning every native edge.
func TestNativeEdgesFrom(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	edges := []core.Edge{
		{From: "a.go::f", To: "b.go::g", Type: core.EdgeCalls, Confidence: 1, Source: core.EvidenceSourceNative},
		{From: "a.go::f", To: "a.go::f", Type: core.EdgeCapabilityRef, Confidence: 1, Source: core.EvidenceSourceNative, Lines: "crypto@3:4"},
		{From: "file:a.go", To: "file:b.go", Type: core.EdgeImports, Confidence: 1, Source: core.EvidenceSourceNative},
		{From: "b.go::g", To: "a.go::f", Type: core.EdgeCalls, Confidence: 1, Source: core.EvidenceSourceNative},
		{From: "a.go::f", To: "b.go::h", Type: core.EdgeCalls, Confidence: 0.5, Source: core.EvidenceSourceTreeSitter},
		{From: "ab.go::x", To: "b.go::g", Type: core.EdgeCalls, Confidence: 1, Source: core.EvidenceSourceNative},
	}
	if err := st.ReplaceEdges(ctx, edges); err != nil {
		t.Fatal(err)
	}
	got, err := st.NativeEdgesFrom(ctx, "a.go")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got {
		names = append(names, e.From+">"+e.To+" "+string(e.Type))
	}
	sort.Strings(names)
	want := "a.go::f>a.go::f capability-ref, a.go::f>b.go::g calls, file:a.go>file:b.go imports"
	if strings.Join(names, ", ") != want {
		t.Errorf("got  %s\nwant %s", strings.Join(names, ", "), want)
	}
	rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+sqlNativeEdgesFrom, "a::", "a:;", "file:a")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "; ")
	}
	if strings.Contains(plan.String(), "SCAN e") {
		t.Errorf("plan scans edges: %s", plan.String())
	}
}
