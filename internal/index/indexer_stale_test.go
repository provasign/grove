package index

import (
	"reflect"
	"testing"
)

// A completed analyzer that could not run while a file in its languages
// changed no longer describes those files: its pass is stale. Unavailable
// with nothing changed, or changed and ran: still complete.
func TestStaleCompleted(t *testing.T) {
	completed := map[string]bool{"js-ts": true, "go": true}
	cases := []struct {
		skipped []string
		changed map[string]bool
		want    []string
	}{
		{[]string{"js-ts"}, map[string]bool{"javascript": true}, []string{"js-ts"}},
		{[]string{"js-ts"}, map[string]bool{}, nil},
		{nil, map[string]bool{"javascript": true}, nil},
		{[]string{"go"}, map[string]bool{"javascript": true}, nil},
	}
	for i, c := range cases {
		if got := staleCompleted(completed, c.skipped, c.changed); !reflect.DeepEqual(got, c.want) {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}
