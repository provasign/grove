package grove

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// OnIndexProgress is told the phases of an index run in order, the
// compiler pass by name, and "complete" last.
func TestOnIndexProgress(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod":  "module example.com/app\n\ngo 1.22\n",
		"main.go": "package main\n\nfunc helper() int { return 1 }\n\nfunc main() { _ = helper() }\n",
	})
	var mu sync.Mutex
	var phases, details []string
	ctx := context.Background()
	eng, err := Open(ctx, Config{RepoRoot: root, OneShot: true, OnIndexProgress: func(p IndexProgress) {
		mu.Lock()
		defer mu.Unlock()
		if len(phases) == 0 || phases[len(phases)-1] != p.Phase {
			phases = append(phases, p.Phase)
		}
		if p.Detail != "" {
			details = append(details, p.Phase+": "+p.Detail)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	if _, err := eng.Index(ctx, root); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	got := strings.Join(phases, " ")
	for _, want := range []string{"walking", "parsing", "persisting", "native", "resolving", "writing-edges"} {
		if !strings.Contains(got, want) {
			t.Errorf("phases = %q, want %s in them", got, want)
		}
	}
	if len(phases) == 0 || phases[len(phases)-1] != "complete" {
		t.Errorf("phases = %q, want complete last", got)
	}
	all := strings.Join(details, "\n")
	if !strings.Contains(all, "parsing: 1/1 changed files parsed") && !strings.Contains(all, "parsing: 0/1 changed files parsed") {
		t.Errorf("no parsing progress in:\n%s", all)
	}
	if !strings.Contains(all, "native: go: full pass over 1 file(s)") {
		t.Errorf("the Go pass is not named in:\n%s", all)
	}
}
