package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

// GoModulesFile records, under .grove, the module build list the Go pass
// asked the go command for, when the root go.mod does not hold it: a
// go.mod written for Go below 1.17 lists direct requirements only, and
// one that is not tidy lacks modules its imports need.
const GoModulesFile = "go-modules.json"

// GoModules is the content of GoModulesFile.
type GoModules struct {
	// Modules is `go list -m all` without the main module.
	Modules []GoModuleUsed `json:"modules,omitempty"`
	// Problem says why go.mod does not hold the build list and the go
	// command could not give it.
	Problem string `json:"problem,omitempty"`
	At      string `json:"at"`
}

// GoModuleUsed is one module of the build list, replacement applied.
type GoModuleUsed struct {
	Path     string `json:"path"`
	Version  string `json:"version,omitempty"`
	Indirect bool   `json:"indirect,omitempty"`
	// Dir: replaced by a directory.
	Dir bool `json:"dir,omitempty"`
}

// WriteGoModules records rec under root; an empty record removes the file.
func WriteGoModules(root string, rec GoModules) {
	file := filepath.Join(root, ".grove", GoModulesFile)
	if len(rec.Modules) == 0 && rec.Problem == "" {
		_ = os.Remove(file)
		return
	}
	sort.Slice(rec.Modules, func(i, j int) bool { return rec.Modules[i].Path < rec.Modules[j].Path })
	rec.At = time.Now().UTC().Format(time.RFC3339)
	if b, err := json.Marshal(rec); err == nil {
		_ = os.MkdirAll(filepath.Join(root, ".grove"), 0o755)
		_ = os.WriteFile(file, b, 0o644)
	}
}

func readGoModules(root string) (GoModules, bool) {
	var rec GoModules
	b, err := os.ReadFile(filepath.Join(root, ".grove", GoModulesFile))
	if err != nil || json.Unmarshal(b, &rec) != nil {
		return rec, false
	}
	return rec, true
}

// GoModDirectOnly: the go.mod in dir is written for Go below 1.17, which
// lists the main module's direct requirements only. It returns the go
// directive's version.
func GoModDirectOnly(dir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", false
	}
	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil || f.Module == nil {
		return "", false
	}
	if f.Go == nil {
		return "1.16", len(f.Require) > 0 // no directive: the go command assumes 1.16
	}
	return f.Go.Version, semver.Compare("v"+f.Go.Version, "v1.17") < 0 && len(f.Require) > 0
}

// goModulesBeyond lists the modules the build of the module in dir uses
// (path -> version, replacements applied) where go.mod does not hold the
// whole list: the vendored modules, or for the root module the build list
// the Go pass recorded. file is where they were read from, relative to dir.
func goModulesBeyond(root, dir string) (mods map[string]string, file, note string) {
	if v := goVendored(dir); v != nil {
		return v, "vendor/modules.txt", "vendored; go.mod does not list it"
	}
	// The Go pass records the root module's list; a record beside another
	// module is read the same way.
	_ = root
	rec, ok := readGoModules(dir)
	if !ok || len(rec.Modules) == 0 {
		return nil, "", ""
	}
	mods = map[string]string{}
	for _, m := range rec.Modules {
		if !m.Dir {
			mods[m.Path] = m.Version
		}
	}
	return mods, "go.mod", "selected by the go command (go list -m all); go.mod does not list it"
}
