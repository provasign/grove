package index

import (
	"bytes"
	"path"
	"slices"
	"strings"
	"text/scanner"
	"unicode"

	"github.com/provasign/grove/internal/core"
)

// Generated sources sometimes have extra directory segments inside their
// package path. Supply the declared package as a resolver-only on-demand
// lookup. A single-type import still takes precedence. Never infer from a
// comment or a package-like string inside a declaration.
func javaPackageHint(file string, data []byte, syms []core.SymbolRecord) string {
	if !strings.HasSuffix(file, ".java") || len(syms) == 0 {
		return ""
	}
	// Prefer the package marker emitted by Grove. Keep the fallback for
	// legal Java declarations split by comments or whitespace between names.
	for _, sym := range syms {
		for _, imp := range sym.Imports {
			if _, ok := core.ParseJavaPackage(imp); ok {
				return ""
			}
		}
	}
	var s scanner.Scanner
	s.Init(bytes.NewReader(data))
	s.Mode = scanner.ScanIdents | scanner.ScanComments | scanner.SkipComments
	s.Error = func(*scanner.Scanner, string) {}
	s.IsIdentRune = func(r rune, i int) bool {
		return r == '_' || r == '$' || unicode.IsLetter(r) || i > 0 && unicode.IsDigit(r)
	}
	if s.Scan() != scanner.Ident || s.TokenText() != "package" {
		return ""
	}
	var names []string
	for {
		if s.Scan() != scanner.Ident {
			return ""
		}
		names = append(names, s.TokenText())
		switch s.Scan() {
		case '.':
			continue
		case ';':
			if s.ErrorCount != 0 || strings.HasSuffix("/"+path.Dir(file), "/"+strings.Join(names, "/")) {
				return ""
			}
			hint := strings.Join(names, ".") + ".*"
			for i := range syms {
				if slices.Contains(syms[i].Imports, hint) {
					return ""
				}
			}
			return hint
		default:
			return ""
		}
	}
}
