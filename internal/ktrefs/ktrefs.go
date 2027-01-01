// Package ktrefs derives Kotlin external-reference keys from a file's
// imports. The graph stage uses it from the symbol alone (calls through
// imported names); the Kotlin native pass reads the source and the
// classpath's class files and replaces a symbol's record where it knows
// more, so it compares against this guess.
package ktrefs

import (
	"strings"
	"unicode"

	"github.com/provasign/grove/internal/core"
)

// Platform: Kotlin's and the JDK's own packages.
func Platform(pkg string) bool {
	return pkg == "kotlin" || strings.HasPrefix(pkg, "kotlin.") || pkg == "java" || strings.HasPrefix(pkg, "java.")
}

func capitalized(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r)
	}
	return false
}

// calleeParts splits a recorded callee ("A.b", "A().b", "A") into its head
// name, whether the head was itself called (a constructor), and the rest.
func calleeParts(callee string) (head string, called bool, rest string) {
	head, rest, _ = strings.Cut(callee, ".")
	if h, ok := strings.CutSuffix(head, "()"); ok {
		head, called = h, true
	}
	return head, called, rest
}

// Keyer returns the key function for a file's imports, or nil when they
// bind no name. Keys are "jvm:<package>#<Type.member>", javac's key space,
// so a Java library's change finds Kotlin callers; a constructor is
// Type.Type, a top-level function pkg#name.
func Keyer(imports []string) func(callee string) string {
	bindings := map[string]string{} // local -> full name
	for _, imp := range imports {
		imp = strings.TrimSpace(imp)
		if strings.HasSuffix(imp, ".*") || !strings.Contains(imp, ".") {
			continue
		}
		if _, own := core.ParseJavaPackage(imp); own {
			continue // the file's own package, not an import
		}
		if _, _, renamed := core.ParseKotlinImportAlias(imp); !renamed {
			bindings[imp[strings.LastIndex(imp, ".")+1:]] = imp
		}
	}
	for _, imp := range imports {
		// `import a.b.Name as Local`: only Local is bound.
		if local, full, ok := core.ParseKotlinImportAlias(strings.TrimSpace(imp)); ok && strings.Contains(full, ".") {
			if name := full[strings.LastIndex(full, ".")+1:]; bindings[name] == full {
				delete(bindings, name)
			}
			bindings[local] = full
		}
	}
	if len(bindings) == 0 {
		return nil
	}
	return func(callee string) string {
		head, called, rest := calleeParts(callee)
		full, ok := bindings[head]
		if !ok {
			return ""
		}
		i := strings.LastIndex(full, ".")
		pkg, name := full[:i], full[i+1:]
		if Platform(pkg) {
			return ""
		}
		if !capitalized(name) {
			if rest != "" || called {
				return ""
			}
			return "jvm:" + pkg + "#" + name // a top-level function
		}
		switch {
		case rest == "" && !called:
			return "jvm:" + pkg + "#" + name + "." + name // constructor
		case rest == "":
			return ""
		}
		member, _, _ := strings.Cut(rest, ".")
		member = strings.TrimSuffix(member, "()")
		if member == "" {
			return ""
		}
		if !called && capitalized(member) && !strings.Contains(rest, ".") {
			// A.B(): a nested class's constructor.
			return "jvm:" + pkg + "#" + name + "." + member + "." + member
		}
		return "jvm:" + pkg + "#" + name + "." + member
	}
}
