// Package gitcmd runs git on a repository that someone else may have
// written. Its .git/config can name programs for git to run, and an unpacked
// archive or a shared checkout brings that file along.
package gitcmd

import (
	"context"
	"os"
	"os/exec"
)

// FSMonitorOff are the variables that keep any git below a process from
// running the program core.fsmonitor names, which git does on a mere status
// or ls-files. A tool that starts git itself is given them too.
var FSMonitorOff = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false"}

// Output runs a git command that only reads, in root. Nothing the
// repository's configuration names is run: no file system monitor, no hook,
// and no transport for an object that is missing. It is not for commands
// that compare the work tree (status, diff): those run the content filters
// the configuration defines.
func Output(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-C", root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=none", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	return cmd.Output()
}
