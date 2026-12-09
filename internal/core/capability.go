package core

import (
	"net/url"
	"strconv"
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

// EdgeCapabilityArg records, on a caller (From == To), the arguments of a
// capability call that are compile-time constants or have a known origin
// (ArgOrigin), for the calls with at least one:
// "jvm:javax.crypto#Cipher.getInstance=AES%2FGCM%2FNoPadding@12:20". Each
// argument is query-escaped, "&" separates them, and an argument that is
// neither is empty. A string is its value, a number its exact decimal
// text, a boolean true or false.
const EdgeCapabilityArg EdgeType = "capability-arg"

// An argument that is no constant is still recorded when the calling
// function's own code fixes where its value comes from. Such a value
// starts with ArgOrigin, a byte no constant's text starts with:
//
//	ArgParam(i)        the calling function's parameter i (0-based, the
//	                   receiver not counted), which its body never assigns
//	ArgSite(line, col) the value the capability reference recorded at
//	                   line:col of the same file gives: a call's result
//	                   (block from aes.NewCipher(key)) or the function or
//	                   value itself (sha256.New, crypto.SHA256)
//	ArgBytes(n)        a byte sequence of n bytes (make([]byte, 32))
//
// ArgReceiver(line, col) is not an argument: it follows a method call's
// arguments and names, as ArgSite does, the reference that made the
// receiver (kg from KeyGenerator.getInstance("AES"), for kg.init(256)).
const ArgOrigin = "\x01"

// ArgAlternatives separates the values of an argument held by a local the
// function assigns in more than one place, each before the call (a key
// that is new byte[32] on one branch and a digest's output on the other):
// the argument is one of them. Each is a constant or an origin.
const ArgAlternatives = "\x02"

func ArgParam(i int) string { return ArgOrigin + "p:" + strconv.Itoa(i) }
func ArgSite(line, col int) string {
	return ArgOrigin + "s:" + strconv.Itoa(line) + ":" + strconv.Itoa(col)
}
func ArgBytes(n int) string { return ArgOrigin + "n:" + strconv.Itoa(n) }
func ArgReceiver(line, col int) string {
	return ArgOrigin + "r:" + strconv.Itoa(line) + ":" + strconv.Itoa(col)
}

// ParseArgOrigin takes an origin value apart: kind is 'p' (a is the
// parameter index), 's' or 'r' (a, b are line and column) or 'n' (a is the
// byte count). ok is false for a constant.
func ParseArgOrigin(s string) (kind byte, a, b int, ok bool) {
	rest, found := strings.CutPrefix(s, ArgOrigin)
	if !found || len(rest) < 3 || rest[1] != ':' {
		return 0, 0, 0, false
	}
	kind = rest[0]
	first, second, two := strings.Cut(rest[2:], ":")
	a, err := strconv.Atoi(first)
	if err != nil || a < 0 {
		return 0, 0, 0, false
	}
	switch kind {
	case 'p', 'n':
		return kind, a, 0, !two
	case 's', 'r':
		b, err = strconv.Atoi(second)
		return kind, a, b, two && err == nil && a > 0
	}
	return 0, 0, 0, false
}

// CapabilityArgKey is the marker name of a capability call's recorded
// arguments (EdgeCapabilityArg), or "" when none is a constant or has a
// known origin.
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
	"py": {"hashlib", "hmac", "ssl", "secrets", "random", "subprocess", "os#urandom", "os#system", "os#popen",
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

// pythonCryptoModules: the top-level modules of Python's cryptography: the
// standard library's, and the distributions that implement primitives
// (cryptography, PyCryptodome, PyNaCl, pyOpenSSL, bcrypt, argon2-cffi,
// scrypt, ecdsa, rsa).
var pythonCryptoModules = map[string]bool{"hashlib": true, "hmac": true, "ssl": true, "secrets": true,
	"cryptography": true, "Crypto": true, "Cryptodome": true, "nacl": true, "OpenSSL": true, "bcrypt": true,
	"argon2": true, "scrypt": true, "ecdsa": true, "rsa": true}

// PythonCryptoModule reports whether module ("cryptography.hazmat.primitives")
// is, or is under, one of Python's cryptography modules.
func PythonCryptoModule(module string) bool {
	top, _, _ := strings.Cut(module, ".")
	return pythonCryptoModules[top]
}
