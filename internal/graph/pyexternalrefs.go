package graph

import (
	"sort"
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// pyExternalRefMarker records, on a Python symbol, its calls through names
// it imported from another distribution: "py:<module>#<name>@line:col".
// A second repository that declares the module can then find its callers
// here (core.EdgeExternalRef).
//
// Python has no compiler pass, so this is import-scoped, not resolved: the
// call names something the file imported, and what that name is at run time
// is not checked. A method called on an instance (m.save()) names no import
// and is not recorded. Names of the cryptography modules
// (core.PythonCryptoModule) are recorded where they are read, too.
//
// The record depends on the symbol alone, never on which other files the
// repository holds, so an incremental run that leaves the symbol untouched
// carries the same record a full run would write. That is why "is this
// module the project's own?" is answered from the file's own path only:
// relative imports, and absolute imports under the file's own top-level
// package, are the project's. An absolute import of the project's package
// from a file outside it (tests/) is recorded too; nothing queries it.
func pyExternalRefMarker(symbol *core.SymbolRecord) []core.Edge {
	if len(symbol.CallSites) == 0 && len(symbol.AttrSites) == 0 {
		return nil
	}
	bindings := map[string]string{} // local name -> "module" or "module#name"
	// dotted: the modules bound through their top-level package's name by
	// a plain "import a.b" (several such imports share the name a).
	dotted := map[string][]string{}
	for _, imp := range symbol.Imports {
		if _, local, target, ok := core.ParsePythonImportBinding(imp); ok {
			bindings[local] = target
			if strings.HasPrefix(target, local+".") && !strings.Contains(target, "#") {
				dotted[local] = append(dotted[local], target)
			}
		}
	}
	if len(bindings) == 0 {
		return nil
	}
	own := pyOwnTopLevels(symbol.FilePath)
	seen := map[string]bool{}
	var marks, caps []string
	// A name read without being called (hashlib.sha512 passed as a digest,
	// AES.MODE_GCM, ssl.PROTOCOL_TLSv1_2) is recorded only for the
	// cryptography modules: a bill of cryptography reads them. The parser
	// gives such a read its line, not its column.
	sites := append([]core.CallSite(nil), symbol.CallSites...)
	reads := len(sites)
	for _, as := range symbol.AttrSites {
		if !as.Write {
			sites = append(sites, as)
		}
	}
	// A read that only starts a call's path on its line
	// (mlkem.MLKEM768PrivateKey in mlkem.MLKEM768PrivateKey.generate()) is
	// that call, not a second reference.
	startsCall := func(read core.CallSite) bool {
		for _, call := range sites[:reads] {
			if call.Line == read.Line && strings.HasPrefix(call.Callee, read.Callee+".") {
				return true
			}
		}
		return false
	}
	for i, cs := range sites {
		if cs.Line <= 0 || (i >= reads && startsCall(cs)) {
			continue
		}
		head, rest, _ := strings.Cut(cs.Callee, ".")
		target, ok := bindings[head]
		if !ok {
			continue
		}
		if mods := dotted[head]; len(mods) > 0 && !strings.Contains(target, "#") {
			// "import a.b" and "import a.c" both bind a: the path is under
			// the longest of them that spells its start, or under a itself
			// when none does (a.d.go(), reached through the package).
			target = head
			for _, m := range mods {
				if (cs.Callee == m || strings.HasPrefix(cs.Callee, m+".")) && len(m) > len(target) {
					target = m
				}
			}
		}
		module, name, named := strings.Cut(target, "#")
		switch {
		case !named && cs.Callee == module:
			continue // the module itself: the start of a longer path
		case named && rest != "":
			name += "." + rest // Model.create through `from m import Model`
		case named:
		case strings.HasPrefix(cs.Callee, module+"."):
			name = strings.TrimPrefix(cs.Callee, module+".") // `import a.b`; a.b.go()
		case rest != "":
			name = rest // `import a.b as ab`; ab.go()
		default:
			continue // the module itself called
		}
		top, _, _ := strings.Cut(module, ".")
		if name == "" || strings.HasPrefix(module, ".") || own[top] || strings.Contains(name, "(") {
			// A name through a call's result (requests.get().json) names
			// nothing the module declares; the inner call is its own site.
			continue
		}
		key := "py:" + module + "#" + name
		if i >= reads && !core.PythonCryptoModule(module) {
			continue
		}
		mark := key + "@" + strconv.Itoa(cs.Line)
		if cs.Col > 0 {
			mark += ":" + strconv.Itoa(cs.Col)
		}
		if seen[mark] {
			continue
		}
		seen[mark] = true
		switch {
		case !pyStdlib[top]:
			marks = append(marks, mark)
		case core.CapabilityKey(key):
			caps = append(caps, mark) // the standard library, on the capability allowlist
		}
	}
	var out []core.Edge
	for _, m := range []struct {
		t     core.EdgeType
		marks []string
	}{{core.EdgeExternalRef, marks}, {core.EdgeCapabilityRef, caps}} {
		if len(m.marks) == 0 {
			continue
		}
		sort.Strings(m.marks)
		out = append(out, core.Edge{From: symbol.ID, To: symbol.ID, Type: m.t, Confidence: 0.6,
			Source: core.EvidenceSourceHeuristic, Lines: strings.Join(m.marks, ",")})
	}
	return out
}

// pyOwnTopLevels returns the top-level package names a file's own path
// places it under: its first directory, and the second when the first is a
// conventional source root.
func pyOwnTopLevels(filePath string) map[string]bool {
	parts := strings.Split(filePath, "/")
	own := map[string]bool{}
	if len(parts) > 1 {
		own[parts[0]] = true
		if (parts[0] == "src" || parts[0] == "lib" || parts[0] == "python") && len(parts) > 2 {
			own[parts[1]] = true
		}
	}
	return own
}

// pyStdlib: top-level standard library modules. Calls into them are the
// platform, not a dependency another repository declares. An omission only
// adds a record nobody queries.
var pyStdlib = func() map[string]bool {
	m := map[string]bool{}
	for _, name := range strings.Fields(`__future__ abc argparse array ast asyncio atexit base64 bdb binascii bisect builtins bz2
calendar cmath cmd code codecs codeop collections colorsys compileall concurrent configparser contextlib contextvars copy
copyreg cProfile csv ctypes curses dataclasses datetime dbm decimal difflib dis doctest email encodings ensurepip enum errno
faulthandler fcntl filecmp fileinput fnmatch fractions ftplib functools gc getopt getpass gettext glob graphlib grp gzip hashlib
heapq hmac html http idlelib imaplib importlib inspect io ipaddress itertools json keyword linecache locale logging lzma mailbox
marshal math mimetypes mmap modulefinder multiprocessing netrc numbers operator optparse os pathlib pdb pickle pickletools pkgutil
platform plistlib poplib posix posixpath pprint profile pstats pty pwd py_compile pyclbr pydoc queue quopri random re readline
reprlib resource rlcompleter runpy sched secrets select selectors shelve shlex shutil signal site smtplib socket socketserver
sqlite3 ssl stat statistics string stringprep struct subprocess symtable sys sysconfig syslog tabnanny tarfile tempfile termios
textwrap threading time timeit tkinter token tokenize tomllib trace traceback tracemalloc tty turtle types typing unicodedata
unittest urllib uuid venv warnings wave weakref webbrowser winreg winsound wsgiref xml xmlrpc zipapp zipfile zipimport zlib
zoneinfo`) {
		m[name] = true
	}
	return m
}()
