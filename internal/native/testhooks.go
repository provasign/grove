package native

// HideJDK makes the Java pass find no JDK until restore is called, for tests
// of what an index does without one.
func HideJDK() (restore func()) {
	findJDK()
	found, all := jdkFound, jdkAll
	jdkFound, jdkAll = nil, nil
	return func() { jdkFound, jdkAll = found, all }
}
