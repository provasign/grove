package backend

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// JavaCompiler runs the pinned helper in a private workspace. The caller
// materializes screened files, ordered classpath slots and approved binaries.
type JavaCompiler struct {
	Home, Dir string
	Helper    []byte
	Run       func(context.Context, *exec.Cmd, bool) ([]byte, error)
	Ready     bool
}

func (w *JavaCompiler) command(ctx context.Context, bin string, args ...string) error {
	cmd := exec.CommandContext(ctx, filepath.Join(w.Home, "bin", bin), args...)
	cmd.Dir = w.Dir
	cmd.Env = []string{"JAVA_HOME=" + w.Home, "LANG=en_US.UTF-8", "PATH=" + os.Getenv("PATH")}
	if out, e := w.Run(ctx, cmd, bin == "javac"); e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %w: %s", bin, e, out)
	}
	return nil
}

func (w *JavaCompiler) Bootstrap(ctx context.Context) error {
	if !w.Ready {
		if err := os.WriteFile(filepath.Join(w.Dir, "PartsCompiler.java"), w.Helper, 0600); err != nil {
			return err
		}
		if err := w.command(ctx, "javac", "-proc:none", "-encoding", "UTF-8", "-d", w.Dir, "PartsCompiler.java"); err != nil {
			return err
		}
		w.Ready = true
	}
	return nil
}

func (w *JavaCompiler) Analyze(ctx context.Context, dir string, files, classpath []string, release int, flags []string) (api, facts []byte, err error) {
	for name, lines := range map[string][]string{"inputs": files, "classpath": classpath} {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")), 0600); err != nil {
			return nil, nil, err
		}
	}
	args := []string{"-cp", w.Dir, "PartsCompiler", filepath.Join(dir, "src"), dir, strconv.Itoa(release)}
	for _, flag := range flags {
		if flag != "-proc:none" {
			args = append(args, flag)
		}
	}
	if err = w.command(ctx, "java", args...); err != nil {
		return nil, nil, err
	}
	api, err = os.ReadFile(filepath.Join(dir, "api"))
	if err != nil {
		return nil, nil, err
	}
	facts, err = os.ReadFile(filepath.Join(dir, "facts"))
	return api, facts, err
}
