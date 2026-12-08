package core

import (
	"net/url"
	"strings"
)

// EdgeCapabilityRef records, on a caller (From == To), its calls into an
// allowlist of standard-library packages whose use is a capability:
// cryptography, TLS and randomness, process execution, the network,
// deserialization and reflection, and SQL. Lines and keys are as for
// EdgeExternalRef ("go:crypto/md5#Sum@12:9"). It is a separate type so
// link bundles and cross-repository matching, which read external-ref
// records and assume no standard-library key, never see these.
const EdgeCapabilityRef EdgeType = "capability-ref"

// EdgeExternalCopy records, on a caller (From == To), the install
// directory of the npm copy that declares a reference's target, when it is
// not the copy Node's resolution loads from the calling file (a package
// re-exported through another): "npm:left-pad#leftPad=node_modules/wrap/node_modules/left-pad@4:10".
const EdgeExternalCopy EdgeType = "external-copy"

// EdgeCapabilityArg records, on a caller (From == To), the compile-time
// constant arguments of a capability call, for the calls with at least one:
// "jvm:javax.crypto#Cipher.getInstance=AES%2FGCM%2FNoPadding@12:20". Each
// argument is query-escaped, "&" separates them, and an argument that is
// not a constant is empty. A string is its value, a number its exact
// decimal text, a boolean true or false.
const EdgeCapabilityArg EdgeType = "capability-arg"

// CapabilityArgKey is the marker name of a capability call's constant
// arguments (EdgeCapabilityArg), or "" when none is a constant.
func CapabilityArgKey(key string, args []string) string {
	any := false
	enc := make([]string, len(args))
	for i, a := range args {
		if a != "" {
			any = true
		}
		enc[i] = url.QueryEscape(a)
	}
	if !any {
		return ""
	}
	return key + "=" + strings.Join(enc, "&")
}

// ParseCapabilityArgKey takes a CapabilityArgKey apart.
func ParseCapabilityArgKey(s string) (key string, args []string, ok bool) {
	key, rest, ok := strings.Cut(s, "=")
	if !ok {
		return "", nil, false
	}
	for _, a := range strings.Split(rest, "&") {
		v, err := url.QueryUnescape(a)
		if err != nil {
			return "", nil, false
		}
		args = append(args, v)
	}
	return key, args, true
}

// capabilityPackages is the recording allowlist per key space: a package
// matches itself and, for an entry ending in "/" or ".", every package
// below it; an entry with "#" names one type or function. Classification
// (which call does what) is the reader's: this list only decides what is
// recorded, coarsely. Filesystem calls are left out: too common.
var capabilityPackages = map[string][]string{
	"go": {"crypto/", "crypto", "math/rand", "math/rand/", "os/exec", "syscall", "os#StartProcess",
		"net", "net/", "encoding/gob", "reflect", "plugin", "database/sql", "database/sql/"},
	"jvm": {"java.security", "java.security.", "javax.crypto", "javax.crypto.", "javax.net.ssl", "java.util#Random",
		"java.lang#Runtime", "java.lang#ProcessBuilder", "java.net", "java.net.", "java.io#ObjectInputStream",
		"java.lang.reflect", "java.sql", "javax.sql"},
	"npm": {"node:crypto", "node:tls", "node:child_process", "node:http", "node:https", "node:http2", "node:net",
		"node:dgram", "node:vm", "node:worker_threads"},
	"py": {"hashlib", "hmac", "ssl", "secrets", "random", "subprocess", "os#system", "os#popen",
		"os#execv", "os#execve", "os#execvp", "os#execvpe", "os#execl", "os#execle", "os#execlp", "os#execlpe",
		"os#posix_spawn", "os#posix_spawnp", "os#spawnv", "os#spawnve", "os#spawnl", "os#spawnle",
		"socket", "urllib", "urllib.", "http.client", "ftplib", "smtplib", "pickle", "marshal", "shelve", "sqlite3"},
}

// CapabilityKey reports whether key ("<space>:<package>#<name>") names a
// standard-library target the capability records keep.
func CapabilityKey(key string) bool {
	space, rest, ok := strings.Cut(key, ":")
	if !ok {
		return false
	}
	pkg, name, _ := strings.Cut(rest, "#")
	for _, entry := range capabilityPackages[space] {
		if p, n, one := strings.Cut(entry, "#"); one {
			if pkg == p && (name == n || strings.HasPrefix(name, n+".")) {
				return true
			}
			continue
		}
		switch {
		case strings.HasSuffix(entry, "/") || strings.HasSuffix(entry, "."):
			if strings.HasPrefix(pkg, entry) {
				return true
			}
		case pkg == entry:
			return true
		}
	}
	return false
}
