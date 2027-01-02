package native

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// A TypeScript compiler from outside the repository, for a project whose
// own does not serve: plain JavaScript that never installed typescript
// (jsonwebtoken before its dependencies brought one, node-forge), or a
// project whose typescript is version 7, the native compiler with no
// JavaScript API. The checker reads JavaScript as well (an inferred
// project), so such a repository gets the same type-resolved pass. The
// compiler is the one GROVE_TYPESCRIPT names (a typescript package
// directory, or a node_modules holding one), else the global npm install's.
// Neither is inside the repository, so loading it runs no code the clone
// brought.

// tsExternal caches the lookup of the global npm root: `npm root -g` costs
// a process start.
var tsExternal struct {
	sync.Mutex
	done bool
	npm  string
}

// tsExternalModule is the directory of a typescript package with a
// JavaScript API outside the repository, or "".
func tsExternalModule(root string) string {
	if dir := os.Getenv("GROVE_TYPESCRIPT"); dir != "" {
		for _, d := range []string{dir, filepath.Join(dir, "typescript")} {
			if tsUsableModule(d) {
				return d
			}
		}
		return ""
	}
	tsExternal.Lock()
	defer tsExternal.Unlock()
	if !tsExternal.done {
		tsExternal.done = true
		if commandExists("npm") {
			cmd := exec.Command("npm", "root", "-g")
			cmd.Dir = neutralNodeCWD(root)
			cmd.Env = scrubbedEnv()
			if out, err := cmd.Output(); err == nil {
				tsExternal.npm = strings.TrimSpace(string(out))
			}
		}
	}
	if tsExternal.npm == "" {
		return ""
	}
	if d := filepath.Join(tsExternal.npm, "typescript"); tsUsableModule(d) {
		return d
	}
	return ""
}

// tsUsableModule reports a typescript package directory whose version has
// the JavaScript compiler API (before 7).
func tsUsableModule(dir string) bool {
	v := typescriptVersion(filepath.Join(dir, "package.json"))
	return v != "" && tsMajor(v) < 7
}

// tsResolvedFrom is the file that require('typescript') loads in dir, or "".
func tsResolvedFrom(dir string) string {
	cmd := exec.Command("node", "-e", "process.stdout.write(require.resolve('typescript'))")
	cmd.Dir = dir
	cmd.Env = scrubbedEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// tsModuleFor is the typescript the analyzer loads for root: "" for the
// project's own (resolved by require from the run directory), else the
// path of an external one. ok is false when neither serves; reason then
// says why.
func tsModuleFor(root string) (module string, ok bool, reason string) {
	cwd := root
	if untrustedMode(root) {
		cwd = neutralNodeCWD(root)
	}
	own := ""
	if resolved := tsResolvedFrom(cwd); resolved != "" {
		if v := typescriptVersion(resolved); tsMajor(v) >= 7 {
			own = v
		} else {
			return "", true, ""
		}
	}
	if ext := tsExternalModule(root); ext != "" {
		return ext, true, ""
	}
	switch {
	case own != "":
		return "", false, tsNativeCompilerReason(own)
	case untrustedMode(root):
		return "", false, tsUntrustedSkipReason
	case plainJavaScriptProject(root):
		return "", false, tsPlainJSReason
	}
	return "", false, "typescript not resolvable in the project"
}

// tsExternalTypes is the @types directory beside an external typescript
// when it holds Node's types, or "": a plain JavaScript project that never
// installed @types/node reads require('crypto') through it, where it would
// otherwise type as any (node-forge).
func tsExternalTypes(module string) string {
	if module == "" {
		return ""
	}
	dir := filepath.Join(filepath.Dir(module), "@types")
	if _, err := os.Stat(filepath.Join(dir, "node", "package.json")); err != nil {
		return ""
	}
	return dir
}
