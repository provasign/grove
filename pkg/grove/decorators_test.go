package grove

import (
	"context"
	"sort"
	"strings"
	"testing"
)

// Change impact on a decorator names the methods it is on, not the ones
// after them in the class.
func TestDecoratorImpactNamesItsMethods(t *testing.T) {
	root := t.TempDir()
	put(t, root, "src/guard.ts", "export function Guard(): any {\n  return () => {};\n}\n")
	put(t, root, "src/cats.ts", "import { Guard } from './guard';\n\nexport class Cats {\n  @Guard()\n  a() {}\n\n  b() {}\n\n  @Guard()\n  c() {}\n\n  d() {}\n}\n")
	oneShotIndex(t, root)
	e := engineAt(t, root, true)
	defer e.Close()
	symbols, err := e.Symbols(context.Background(), "Cats.", 20)
	if err != nil {
		t.Fatal(err)
	}
	var with []string
	for _, s := range symbols {
		if len(s.Annotations) > 0 {
			with = append(with, s.QualifiedName)
		}
	}
	sort.Strings(with)
	if got := strings.Join(with, " "); got != "Cats.a Cats.c" {
		t.Errorf("decorated: %q", got)
	}
	n, err := e.Neighbors(context.Background(), "Guard", "out", EdgeCalls)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range n {
		if x.Symbol.QualifiedName == "Cats.b" || x.Symbol.QualifiedName == "Cats.d" {
			t.Errorf("%s is linked to a decorator it does not have", x.Symbol.QualifiedName)
		}
	}
}
