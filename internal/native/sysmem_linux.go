//go:build linux

package native

import (
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/regular"
	"golang.org/x/sys/unix"
)

// systemMemoryBytes is the memory this process may use: the machine's
// physical memory, or the container's limit when that is lower (a Link
// Server pod sees the node's memory in sysinfo, not its own limit). 0 when
// unknown.
func systemMemoryBytes() uint64 {
	var total uint64
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err == nil {
		total = uint64(info.Totalram) * uint64(info.Unit)
	}
	for _, path := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
		data, err := regular.Read(path)
		if err != nil {
			continue
		}
		limit, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
		if err != nil || limit == 0 { // "max": no limit
			continue
		}
		if total == 0 || limit < total {
			total = limit
		}
	}
	return total
}
