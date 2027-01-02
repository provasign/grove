package native

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestScreenedToolIdentity(t *testing.T) {
	of := func(names ...string) string {
		t.Helper()
		id, err := ScreenedToolIdentity(t.Context(), names)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if of("go") != of("go") || of("go") == of("go", "java") {
		t.Error("identity does not follow the analyzers")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires Node")
	}
	dir := t.TempDir()
	t.Setenv("GROVE_TYPESCRIPT", dir)
	none := of("js-ts")
	source(t, dir, map[string]string{"package.json": `{"name":"typescript","version":"5.0.0"}`, "lib/typescript.js": "a"})
	first := of("js-ts")
	source(t, dir, map[string]string{"lib/typescript.js": "b"})
	second := of("js-ts")
	source(t, dir, map[string]string{"lib/lib.d.ts": "interface X {}"})
	third := of("js-ts")
	if none == first || first == second || second == third {
		t.Error("a typescript was installed, replaced and changed, and the identity stayed")
	}
	if of("go") != of("go") {
		t.Error("unstable")
	}
	// The launcher is the same, the tool behind it is not.
	bin := t.TempDir()
	version := filepath.Join(bin, "v")
	script(t, filepath.Join(bin, "cargo"), "read v < '"+version+"'; echo $v\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source(t, bin, map[string]string{"v": "cargo 1\n"})
	old := of("rust")
	source(t, bin, map[string]string{"v": "cargo 2\n"})
	if old == of("rust") {
		t.Error("missed another version behind a launcher")
	}
}
