package store

import (
	"strings"
	"testing"
)

// Any text stored comes back byte for byte (ENG-07).
func FuzzFieldCodecRoundTrip(f *testing.F) {
	for _, s := range []string{"", "x", "\x00F", "\x00R", "\x00", strings.Repeat("ab", 300), "\x00Fnot deflate"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		got, err := decodeField(encodeField(text))
		if err != nil || got != text {
			t.Fatalf("round trip of %q: got %q, %v", text, got, err)
		}
	})
}

// A corrupt stored value returns an error, never panics.
func FuzzDecodeFieldCorrupt(f *testing.F) {
	f.Add("\x00F\x01\x02")
	f.Add(encodeField(strings.Repeat("func f() {}\n", 50)))
	f.Fuzz(func(t *testing.T, stored string) {
		_, _ = decodeField(stored)
	})
}
