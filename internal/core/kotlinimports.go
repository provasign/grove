package core

import "strings"

const kotlinImportAliasPrefix = "@kotlin-alias:"

// KotlinImportAlias records `import a.b.Name as Local`, beside the import
// itself: in the file Name is then not that class, and Local is.
func KotlinImportAlias(local, target string) string {
	if local == "" || target == "" {
		return ""
	}
	return kotlinImportAliasPrefix + local + "=" + target
}

func ParseKotlinImportAlias(value string) (local, target string, ok bool) {
	rest, ok := strings.CutPrefix(value, kotlinImportAliasPrefix)
	if !ok {
		return "", "", false
	}
	local, target, ok = strings.Cut(rest, "=")
	return local, target, ok && local != "" && target != ""
}
