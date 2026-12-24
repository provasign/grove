//go:build darwin

package native

import "golang.org/x/sys/unix"

// systemMemoryBytes is the machine's physical memory, 0 when unknown.
func systemMemoryBytes() uint64 {
	v, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return v
}
