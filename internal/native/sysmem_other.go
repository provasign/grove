//go:build !darwin && !linux && !windows

package native

// systemMemoryBytes is the machine's physical memory, 0 when unknown.
func systemMemoryBytes() uint64 { return 0 }
