package graph

import (
	"testing"

	"github.com/provasign/grove/internal/core"
)

// GAP-11: C++ member definitions written outside the class body belong to
// the family, a query may use Type::method, and a query scoped to the .cpp
// file finds the type declared in the header.
func TestCppOutOfLineDefinitionsJoinTheFamily(t *testing.T) {
	g := New()
	sym := func(id, file string, kind core.SymbolKind, name, qual, parent string, line int) core.SymbolRecord {
		return core.SymbolRecord{ID: id, FilePath: file, Language: "cpp", Kind: kind, Name: name, QualifiedName: qual,
			ParentSymbol: parent, Span: core.LineRange{Start: line, End: line}, Signature: "double " + name + "() const"}
	}
	g.ReplaceWithEdges([]core.SymbolRecord{
		sym("h::Shape", "shapes.h", core.KindClass, "Shape", "Shape", "", 3),
		sym("h::Shape.area", "shapes.h", core.KindMethod, "area", "Shape::area", "Shape", 6),
		sym("h::Circle", "shapes.h", core.KindClass, "Circle", "Circle", "", 9),
		sym("h::Circle.area", "shapes.h", core.KindMethod, "area", "Circle::area", "Circle", 11),
		sym("cpp::Circle.area", "shapes.cpp", core.KindMethod, "area", "Circle::area", "Circle", 3),
	}, []core.Edge{
		{From: "h::Shape", To: "h::Shape.area", Type: core.EdgeContains},
		{From: "h::Circle", To: "h::Circle.area", Type: core.EdgeContains},
		{From: "h::Circle", To: "h::Shape", Type: core.EdgeExtends},
	}, 1)
	r, err := g.ChangeImpact("Shape::area")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, f := range r.Family {
		ids[f.ID] = true
	}
	if !ids["h::Circle.area"] || !ids["cpp::Circle.area"] {
		t.Fatalf("family %v: want the header declaration and the .cpp definition", ids)
	}
	scoped, err := g.ChangeImpactScoped("Circle.area", "shapes.cpp")
	if err != nil {
		t.Fatalf("scoped to the .cpp file: %v", err)
	}
	found := false
	for _, d := range scoped.Declarations {
		found = found || d.ID == "cpp::Circle.area"
	}
	if !found {
		t.Fatalf("declarations %v: want the .cpp definition", scoped.Declarations)
	}
}
