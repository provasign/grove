package native

import (
	"slices"
	"testing"
)

func TestGoExperimentNeeded(t *testing.T) {
	jwx := "package github.com/lestrrat-go/jwx/v4/jwt imports encoding/json/jsontext: build constraints exclude all Go files in /x/go/src/encoding/json/jsontext"
	if got := goExperimentNeeded(jwx); got != "jsonv2" {
		t.Errorf("jsontext: %q", got)
	}
	if got := goExperimentNeeded("build constraints exclude all Go files in /x/proj/internal/win"); got != "" {
		t.Errorf("own package: %q", got)
	}
	env := withGoExperiment([]string{"PATH=/bin", "GOEXPERIMENT=arenas"}, "jsonv2")
	if !slices.Contains(env, "GOEXPERIMENT=arenas,jsonv2") {
		t.Errorf("merged: %v", env)
	}
	if env := withGoExperiment([]string{"GOEXPERIMENT=jsonv2"}, "jsonv2"); len(env) != 1 {
		t.Errorf("kept once: %v", env)
	}
}

// A repository that imports encoding/json/v2 is listed and type-checked with
// the experiment on, and later runs start with it.
func TestGoExperimentRetry(t *testing.T) {
	root := t.TempDir()
	setGoExperiment(root, "jsonv2")
	goExperiments.Delete(root)
	if got := goExperiment(root); got != "jsonv2" {
		t.Errorf("read back: %q", got)
	}
	if env := goAnalyzerEnv(root); !slices.Contains(env, "GOEXPERIMENT=jsonv2") {
		t.Errorf("env: %v", env)
	}
}
