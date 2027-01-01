//go:build !windows

package native

import (
	"github.com/provasign/grove/internal/regular"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// isolateProcessGroup starts a resident worker in its own process group, so
// stopping it can stop whatever it spawned (node's typings installer, a JVM's
// children) instead of leaving them holding the worker's pipes.
func isolateProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProcessTree kills a worker and its process group.
func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// killWithChildren kills the processes pid started. The list is read before
// pid itself is killed: afterwards its children have another parent.
func killWithChildren(pid int) {
	for _, child := range descendants(processTable(), pid) {
		_ = syscall.Kill(child, syscall.SIGKILL)
	}
}

// processTable is every process as a "pid ppid" line, from /proc where there
// is one (a container may have no ps) and from ps otherwise.
func processTable() string {
	if stats, _ := filepath.Glob("/proc/[0-9]*/stat"); len(stats) > 0 {
		var b strings.Builder
		for _, f := range stats {
			data, err := regular.Read(f)
			if err != nil {
				continue
			}
			// "pid (name) state ppid ...", and the name may hold anything.
			text := string(data)
			end := strings.LastIndexByte(text, ')')
			if end < 0 {
				continue
			}
			if after := strings.Fields(text[end+1:]); len(after) > 1 {
				b.WriteString(filepath.Base(filepath.Dir(f)) + " " + after[1] + "\n")
			}
		}
		return b.String()
	}
	out, _ := exec.Command("ps", "-A", "-o", "pid=,ppid=").Output()
	return string(out)
}
