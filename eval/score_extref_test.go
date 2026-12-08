package eval

import (
	"testing"

	"github.com/provasign/grove/pkg/grove"
)

func TestScoreExtRefsCounts(t *testing.T) {
	want := []ExtRefExpect{
		{Key: "go:x#A", File: "a.go", Line: 1},
		{Key: "go:x#B", File: "a.go", Line: 2},
	}
	var s ExtRefScore
	s.Expected = len(want)
	scoreExtRefs(&s, want, []grove.ExternalRef{
		{Key: "go:x#A", File: "a.go", Line: 1},
		{Key: "go:x#C", File: "a.go", Line: 3},
	}, t.TempDir())
	if s.Matched != 1 || s.Recorded != 2 || s.Precision != 0.5 || s.Recall != 0.5 {
		t.Errorf("score = %+v", s)
	}
	// No manifest: the matched site is unattributed, which the expectation
	// ("" "") says it must be.
	if s.VersionAccuracy != 1 || s.UnknownShare != 1 {
		t.Errorf("attribution = %+v", s)
	}
	if len(s.Missing) != 1 || len(s.Extra) != 1 {
		t.Errorf("lists = %+v", s)
	}
}

// Nothing recorded where sites were expected scores zero, not a perfect
// 0/0 precision.
func TestScoreExtRefsEmptyAnswer(t *testing.T) {
	want := []ExtRefExpect{{Key: "go:x#A", File: "a.go", Line: 1}}
	s := ExtRefScore{Expected: 1}
	scoreExtRefs(&s, want, nil, t.TempDir())
	if s.Precision != 0 || s.Recall != 0 || s.VersionAccuracy != 0 {
		t.Errorf("score = %+v", s)
	}
}
