package native

import (
	"math"
	"os"
	"runtime/debug"
)

// LimitMemory tells the Go runtime how much memory there is. By itself it
// lets garbage grow to the size of the data in use, whatever the machine has:
// building Elasticsearch's index took 10 GB for 4 GB of data. The limit is
// soft: below it nothing changes, near it garbage is collected sooner, and
// an index that needs more still gets it. GOMEMLIMIT, when set, decides.
// For the main function of a program; a library's host has its own say.
func LimitMemory() {
	if limit := memoryLimit(os.Getenv("GOMEMLIMIT"), systemMemoryBytes()); limit > 0 {
		debug.SetMemoryLimit(limit)
	}
}

// memoryLimit is two fifths of the memory there is: the compilers Grove
// starts need room beside it, javac by default a quarter. 0 leaves the
// runtime as it is.
func memoryLimit(set string, total uint64) int64 {
	if set != "" || total == 0 || total > math.MaxInt64 {
		return 0
	}
	return int64(total / 5 * 2)
}
