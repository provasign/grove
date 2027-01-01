package native

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
)

// guarded runs an analyzer. A panic in it, on code nobody thought of, is
// that analyzer's failure: what it had stored stays, the others run, and
// the index says so. It used to end the process, for every run on that
// repository.
func guarded(ctx context.Context, a Analyzer, req Request) (res Result) {
	defer func() {
		if p := recover(); p != nil {
			res = failed("internal error: " + clip(fmt.Sprint(p), 300) + panicSite(debug.Stack()))
		}
	}()
	return a.Analyze(ctx, req)
}

// panicSite is " (file.go:123)" for the place in Grove that panicked.
func panicSite(stack []byte) string {
	_, after, _ := strings.Cut(string(stack), "\npanic(")
	for _, line := range strings.Split(after, "\n") {
		if at := strings.LastIndex(line, "/internal/"); strings.HasPrefix(line, "\t") && at >= 0 {
			place, _, _ := strings.Cut(line[at+len("/internal/"):], " ")
			return " (" + place + ")"
		}
	}
	return ""
}
