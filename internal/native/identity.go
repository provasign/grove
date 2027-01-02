package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"time"
)

// ScreenedToolIdentity changes when a screened (untrusted) pass of the named
// analyzers would run with another tool: one that was installed, removed or
// replaced since. Results of an unchanged repository may be used again only
// under the same identity. Each tool is found the way its analyzer finds it.
func ScreenedToolIdentity(ctx context.Context, analyzers []string) (string, error) {
	// Nothing of a repository is in reach from here.
	away, err := os.MkdirTemp("", "grove-tools-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(away)
	h := sha256.New()
	file := func(path string) {
		fmt.Fprintf(h, "file %q\n", path)
		f, err := os.Open(path)
		if err != nil {
			fmt.Fprintln(h, "missing")
			return
		}
		defer f.Close()
		if n, err := io.Copy(h, f); err != nil {
			fmt.Fprintln(h, "unreadable after", n)
		}
	}
	// What is on PATH is often a small launcher of a version manager. Ask the
	// tool itself as well.
	says := func(name string, args ...string) {
		path, err := exec.LookPath(name)
		if err != nil {
			fmt.Fprintln(h, name, "missing")
			return
		}
		file(path)
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Dir, cmd.Env = away, scrubbedEnv("GOTOOLCHAIN=local")
		out, err := cmd.Output()
		fmt.Fprintf(h, "%q %v\n", out, err != nil)
	}
	use := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return slices.Contains(analyzers, n) })
	}
	if use("go") {
		says("go", "version")
	}
	if use("python") {
		if name := firstExistingExecutable("python3", "python"); name != "" {
			says(name, "-I", "-c", "import sys; print(sys.version, sys.executable)")
		}
	}
	if use("rust") {
		says("cargo", "--version")
	}
	if use("java", "kotlin") {
		if j := findJDK(); j == nil {
			fmt.Fprintln(h, "no JDK")
		} else {
			fmt.Fprintf(h, "%q\n", j.home)
			file(j.java)
			file(filepath.Join(j.home, "release"))
		}
	}
	if use("js-ts") {
		says("node", "-p", "process.version + process.execPath")
		dir := tsResolvedFrom(privateWorkDir(away))
		if dir != "" {
			dir = filepath.Dir(filepath.Dir(dir)) // lib/typescript.js
		}
		// The second choice counts even while the first is used.
		for _, d := range []string{dir, tsExternalModule(away)} {
			if d == "" {
				fmt.Fprintln(h, "no typescript")
				continue
			}
			file(filepath.Join(d, "package.json"))
			file(filepath.Join(d, "lib", "typescript.js"))
			declared, _ := filepath.Glob(filepath.Join(d, "lib", "lib*.d.ts"))
			for _, f := range declared {
				file(f)
			}
			if t := tsExternalTypes(d); t != "" {
				file(filepath.Join(t, "node", "package.json"))
			}
		}
	}
	fmt.Fprintln(h, runtime.GOOS, runtime.GOARCH)
	return hex.EncodeToString(h.Sum(nil)), ctx.Err()
}
