package grove

import (
	"github.com/provasign/grove/internal/regular"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Declaring-side keys for the languages whose callers are recorded
// import-scoped (internal/graph/importrefs.go): the key a consumer records
// when it calls the declaration through an import.

var (
	kotlinPackageDecl = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_][\w.]*)`)
	phpNamespaceDecl  = regexp.MustCompile(`(?m)^\s*namespace\s+([A-Za-z_][\w\\]*)\s*[;{]`)
	csNamespaceDecl   = regexp.MustCompile(`(?m)^\s*namespace\s+([A-Za-z_][\w.]*)\s*[;{]?`)
	cargoPackageName  = regexp.MustCompile(`(?ms)^\[package\][^\[]*?^\s*name\s*=\s*"([^"]+)"`)
	cargoLibName      = regexp.MustCompile(`(?ms)^\[lib\][^\[]*?^\s*name\s*=\s*"([^"]+)"`)
)

func readDecl(root, filePath string, re *regexp.Regexp) (string, bool) {
	data, err := regular.Read(filepath.Join(root, filepath.FromSlash(filePath)))
	if err != nil {
		return "", false
	}
	m := re.FindSubmatch(data)
	if m == nil {
		return "", false
	}
	return string(m[1]), true
}

// KotlinKey: "jvm:<package>#<Type.member>", the form javac records for a
// Java caller and the Kotlin recorder for a Kotlin one. A top-level function
// is "jvm:<package>#<name>" (a Java caller sees it on FileNameKt instead).
func KotlinKey(root, filePath, qualifiedName string) (string, bool) {
	if qualifiedName == "" || !(strings.HasSuffix(filePath, ".kt") || strings.HasSuffix(filePath, ".kts")) {
		return "", false
	}
	pkg, ok := readDecl(root, filePath, kotlinPackageDecl)
	if !ok {
		return "", false
	}
	return "jvm:" + pkg + "#" + qualifiedName, true
}

// PHPKey: "php:<Namespace>#<Class.member>"; a constructor is
// Class.__construct, as written.
func PHPKey(root, filePath, qualifiedName string) (string, bool) {
	if qualifiedName == "" || !strings.HasSuffix(filePath, ".php") {
		return "", false
	}
	ns, ok := readDecl(root, filePath, phpNamespaceDecl)
	if !ok {
		return "", false
	}
	return "php:" + ns + "#" + qualifiedName, true
}

// CSharpKey: "cs:<Namespace>#<Type.member>", from the file's first
// namespace declaration; a constructor is Type.Type.
func CSharpKey(root, filePath, qualifiedName string) (string, bool) {
	if qualifiedName == "" || !strings.HasSuffix(filePath, ".cs") {
		return "", false
	}
	ns, ok := readDecl(root, filePath, csNamespaceDecl)
	if !ok {
		return "", false
	}
	return "cs:" + ns + "#" + qualifiedName, true
}

// RustKeys: "rs:<crate>#<module::path::Item::member>" for the module the
// file is, and "rs:<crate>#<Item::member>" for a re-export at the crate
// root, the most common path a consumer imports through. The crate is the
// nearest Cargo.toml's [lib] name, else its package name, with "-" as
// "_"; the module path follows src/ (lib.rs and main.rs are the root,
// mod.rs is its directory).
func RustKeys(root, filePath, qualifiedName string) []string {
	if qualifiedName == "" || !strings.HasSuffix(filePath, ".rs") {
		return nil
	}
	file := filepath.ToSlash(filePath)
	for d := path.Dir(file); ; d = path.Dir(d) {
		data, err := regular.Read(filepath.Join(root, filepath.FromSlash(d), "Cargo.toml"))
		if err == nil {
			name := ""
			if m := cargoLibName.FindSubmatch(data); m != nil {
				name = string(m[1])
			} else if m := cargoPackageName.FindSubmatch(data); m != nil {
				name = string(m[1])
			}
			if name == "" {
				return nil
			}
			crate := strings.ReplaceAll(name, "-", "_")
			rel := strings.TrimPrefix(file, strings.TrimPrefix(d+"/", "./"))
			mod, ok := strings.CutPrefix(rel, "src/")
			if !ok {
				return nil // tests/, examples/, benches/: separate crates
			}
			mod = strings.TrimSuffix(mod, ".rs")
			var parts []string
			for _, p := range strings.Split(mod, "/") {
				if p != "lib" && p != "main" && p != "mod" {
					parts = append(parts, p)
				}
			}
			item := strings.ReplaceAll(qualifiedName, ".", "::")
			keys := []string{"rs:" + crate + "#" + strings.Join(append(parts, item), "::")}
			if len(parts) > 0 {
				keys = append(keys, "rs:"+crate+"#"+item)
			}
			return keys
		}
		if d == "." || d == "/" || d == "" {
			return nil
		}
	}
}
