package native

import (
	"math"
	"testing"
)

func TestMemoryLimit(t *testing.T) {
	const gb = 1 << 30
	for _, c := range []struct {
		set   string
		total uint64
		want  int64
	}{
		{"", 10 * gb, 4 * gb},
		{"", 0, 0},                 // unknown
		{"", math.MaxUint64, 0},    // no real size
		{"5GiB", 10 * gb, 0},       // the user's own
		{"off", 10 * gb, 0},        // the user wants none
		{"", 512 << 20, 214748364}, // a small container
	} {
		// Within a few bytes: the division is not exact.
		if got := memoryLimit(c.set, c.total); got > c.want || c.want-got > 8 {
			t.Errorf("memoryLimit(%q, %d) = %d, want %d", c.set, c.total, got, c.want)
		}
	}
}
