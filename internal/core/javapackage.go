package core

import "strings"

const javaPackagePrefix = "@java-package:name="

// JavaPackage records, among a file's imports, the package it declares. Only
// a file whose directory says something else carries it.
func JavaPackage(name string) string { return javaPackagePrefix + name }

// ParseJavaPackage decodes a JavaPackage value.
func ParseJavaPackage(value string) (name string, ok bool) {
	return strings.CutPrefix(value, javaPackagePrefix)
}
