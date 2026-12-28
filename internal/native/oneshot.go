package native

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// oneShot is a command that ends when ctx does, with everything it started.
// exec.CommandContext kills the process it started and then waits for
// whoever still holds the output pipe: a Gradle wrapper that starts Gradle
// as a child, rather than becoming it, kept an index waiting for as long as
// that child ran, whatever the deadline was.
//
// The children stay in this process's group, so that Ctrl-C in a terminal
// still reaches them (a resident worker is different, isolateProcessGroup).
func oneShot(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		killWithChildren(cmd.Process.Pid)
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// buildRunError is a build tool's own failure: that a process it left
// behind (a daemon) still held its output is none.
func buildRunError(err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

// descendants lists the processes pid started, and those they started,
// from "pid ppid" lines.
func descendants(table string, pid int) []int {
	children := map[int][]int{}
	for _, line := range strings.Split(table, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		p, err1 := strconv.Atoi(f[0])
		parent, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil && p > 1 {
			children[parent] = append(children[parent], p)
		}
	}
	var out []int
	seen := map[int]bool{pid: true}
	for queue := []int{pid}; len(queue) > 0; queue = queue[1:] {
		for _, c := range children[queue[0]] {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
				queue = append(queue, c)
			}
		}
	}
	return out
}
