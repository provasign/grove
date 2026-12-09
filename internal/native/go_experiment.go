package native

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// A repository can need a Go experiment to build: jwx v4 imports
// encoding/json/v2, which Go 1.25 and 1.26 ship behind GOEXPERIMENT=jsonv2
// (its Makefile sets it). Without it `go list` fails ("build constraints
// exclude all Go files in .../encoding/json/jsontext") and the whole Go pass
// is name-based. When the listing fails that way the pass retries with the
// experiment on, and keeps the choice in .grove/go-experiment so later runs
// (and the commands a cached listing skips) use it from the start.

var goExperiments sync.Map // root -> experiment ("" when none)

const goExperimentFile = "go-experiment"

// goExperiment is the experiment the Go pass turns on for root.
func goExperiment(root string) string {
	if v, ok := goExperiments.Load(root); ok {
		return v.(string)
	}
	e := ""
	if b, err := os.ReadFile(filepath.Join(root, ".grove", goExperimentFile)); err == nil {
		e = strings.TrimSpace(string(b))
	}
	goExperiments.Store(root, e)
	return e
}

// goExperimentNeeded is the experiment a failed listing's error asks for.
func goExperimentNeeded(stderr string) string {
	if !strings.Contains(stderr, "build constraints exclude all Go files in") {
		return ""
	}
	for _, p := range []string{"encoding/json/jsontext", "encoding/json/v2"} {
		if strings.Contains(stderr, filepath.FromSlash("src/"+p)) || strings.Contains(stderr, "src/"+p) {
			return "jsonv2"
		}
	}
	return ""
}

// setGoExperiment records the experiment the Go pass turns on for root.
func setGoExperiment(root, e string) {
	goExperiments.Store(root, e)
	dir := filepath.Join(root, ".grove")
	if err := os.MkdirAll(dir, 0o755); err == nil {
		_ = os.WriteFile(filepath.Join(dir, goExperimentFile), []byte(e+"\n"), 0o644)
	}
}

// withGoExperiment adds e to env's GOEXPERIMENT.
func withGoExperiment(env []string, e string) []string {
	if e == "" {
		return env
	}
	cur := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GOEXPERIMENT="); ok {
			cur = v
		}
	}
	for _, x := range strings.Split(cur, ",") {
		if x == e {
			return env
		}
	}
	if cur != "" {
		e = cur + "," + e
	}
	return append(withoutEnv(env, "GOEXPERIMENT"), "GOEXPERIMENT="+e)
}
