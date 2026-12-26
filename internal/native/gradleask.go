package native

import (
	"context"
	"os"
)

// GradleBuildContexts asks the Gradle build at root (its wrapper when
// present) for every project's resolved classpaths, outside an index
// pass, and records nothing. It is for a Gradle build the index does not
// ask: one beside a pom.xml, where the index takes Maven's classpath. The
// note says why there is no or a partial answer.
func GradleBuildContexts(ctx context.Context, root string) ([]JavaClasspathContext, string) {
	if !anyFile(root, "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts") {
		return nil, "no Gradle build found"
	}
	if untrustedMode(root) {
		// A Gradle build executes repository-defined build logic.
		return nil, "the Gradle build is not run in untrusted mode"
	}
	j := findJDK()
	if j == nil {
		return nil, NoJDKNote
	}
	tmp, err := os.MkdirTemp("", "grove-gradle-")
	if err != nil {
		return nil, "the Gradle build was not asked: " + err.Error()
	}
	defer os.RemoveAll(tmp)
	_, note, contexts := gradleClasspath(withBuildOptions(ctx, root), j, root, tmp)
	if note == "" {
		note = failedContextsNote(contexts)
	}
	return contexts, note
}
