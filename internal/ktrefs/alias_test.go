package ktrefs

import (
	"testing"

	"github.com/provasign/grove/internal/core"
)

func TestKeyerKnowsImportsByTheirOwnName(t *testing.T) {
	key := Keyer([]string{"org.lib.Flow", core.KotlinImportAlias("JFlow", "org.lib.Flow"), "org.lib.Job"})
	for callee, want := range map[string]string{
		"JFlow.of": "jvm:org.lib#Flow.of", "Flow.of": "", "Job.start": "jvm:org.lib#Job.start", "JFlow": "jvm:org.lib#Flow.Flow",
	} {
		if got := key(callee); got != want {
			t.Errorf("%s: got %q, want %q", callee, got, want)
		}
	}
}
