package native

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// privateScript writes a helper program for a tool to run and returns its
// path: in the user's own cache directory, under a name that follows from
// its content, and only after checking that what is there is that content.
// A predictable name in the shared temporary directory let another user of
// the machine plant the program; a random one left a file behind per run.
func privateScript(prefix, ext, content string) (string, error) {
	if base, err := os.UserCacheDir(); err == nil && filepath.IsAbs(base) {
		dir := filepath.Join(base, "grove", "scripts")
		if os.MkdirAll(dir, 0o700) == nil {
			path := filepath.Join(dir, prefix+"-"+shortHash(content)+ext)
			if b, err := os.ReadFile(path); err == nil && string(b) == content {
				return path, nil
			}
			if tmp, err := writeTemp(dir, prefix+"-*"+ext, content); err == nil {
				if os.Rename(tmp, path) == nil {
					return path, nil
				}
				_ = os.Remove(tmp)
			}
		}
	}
	// No cache directory to write to (a container without a home): a random
	// name with owner-only permissions.
	return writeTemp("", prefix+"-*"+ext, content)
}

func writeTemp(dir, pattern, content string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// cargoEnv is the environment cargo and rust-analyzer get: the scrubbed one,
// what Rust builds commonly read, and what the user allows by name
// (GROVE_BUILD_ENV). rust-analyzer runs the crate's build scripts and proc
// macros, so a registry token or a cloud key in it was theirs to read.
func cargoEnv(r buildRun, extra ...string) []string {
	out := scrubbedEnv()
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" || envAllowlist[name] {
			continue
		}
		if cargoVariable(name) || r.passes(name) || proxyVariable[strings.ToUpper(name)] && !strings.Contains(kv, "@") {
			out = append(out, kv)
		}
	}
	return append(out, extra...)
}

func cargoVariable(name string) bool {
	if strings.HasPrefix(name, "CARGO_") || strings.HasPrefix(name, "RUSTUP_") {
		// CARGO_REGISTRY_TOKEN, CARGO_REGISTRIES_<NAME>_TOKEN and the
		// like; CARGO_REGISTRIES_<NAME>_INDEX is needed and may stay.
		for _, secret := range []string{"TOKEN", "SECRET", "PASSWORD", "CREDENTIAL"} {
			if strings.Contains(name, secret) {
				return false
			}
		}
		return true
	}
	return rustBuildEnv[name]
}

// proxyVariable are how a tool reaches the network; one that carries a user
// name and password (it has an @) is passed only by name.
var proxyVariable = map[string]bool{"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true}

// rustBuildEnv are variables that say where a crate's native libraries and
// tools are; none carries a credential.
var rustBuildEnv = map[string]bool{
	"RUSTFLAGS": true, "RUSTC": true, "RUST_SRC_PATH": true, "RUST_MIN_STACK": true,
	"CC": true, "CXX": true, "AR": true, "CFLAGS": true, "CXXFLAGS": true, "LDFLAGS": true,
	"PKG_CONFIG_PATH": true, "OPENSSL_DIR": true, "OPENSSL_LIB_DIR": true, "OPENSSL_INCLUDE_DIR": true,
	"LIBCLANG_PATH": true, "PROTOC": true, "PROTOC_INCLUDE": true, "SDKROOT": true, "DEVELOPER_DIR": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
}

// privateWorkDir is where a child runs that looks for code in its working
// directory: node goes up from it for node_modules, cargo and rustup read a
// toolchain file there, java and javac search it for classes. The system's
// temporary directory is every user's to write to on a shared machine, so
// another user's code ran there. This one is the user's own and outside
// root; where there is no such place, a new one is made, and the root of the
// file system is the last resort.
func privateWorkDir(root string) string {
	outside := func(dir string) bool { return root == "" || !isUnder(cleanResolved(root), cleanResolved(dir)) }
	if base, err := os.UserCacheDir(); err == nil && filepath.IsAbs(base) {
		dir := filepath.Join(base, "grove", "cwd")
		if os.MkdirAll(dir, 0o700) == nil && outside(dir) {
			if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && (runtime.GOOS == "windows" || fi.Mode().Perm()&0o022 == 0) {
				return dir
			}
		}
	}
	if dir, err := os.MkdirTemp("", "grove-cwd-*"); err == nil {
		if outside(dir) {
			return dir
		}
		_ = os.Remove(dir)
	}
	if abs, err := filepath.Abs(os.TempDir()); err == nil {
		return filepath.VolumeName(abs) + string(filepath.Separator)
	}
	return string(filepath.Separator)
}
