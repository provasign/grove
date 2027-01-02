package native

import "context"

// A pass can finish and still lack types: a build tool that could not resolve
// a classpath, a package that does not type-check. Its edges are good as far
// as they go, and some are not there. A diagnostic says so to a person; what
// depends on it in code reads Result.MissingTypes.

type missingTypesKey struct{}

// withMissingTypes gives one analyzer's run a place for its reasons.
func withMissingTypes(ctx context.Context) (context.Context, *[]string) {
	reasons := new([]string)
	return context.WithValue(ctx, missingTypesKey{}, reasons), reasons
}

// missingTypes records the diagnostic why as a reason that types are missing,
// and returns it. Call it from the goroutine that runs the pass.
func missingTypes(ctx context.Context, why string) string {
	if reasons, _ := ctx.Value(missingTypesKey{}).(*[]string); reasons != nil && why != "" {
		*reasons = append(*reasons, why)
	}
	return why
}
