package grove

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/native"
)

func capabilityKeys(t *testing.T, root string) (caps, ext map[string]bool) {
	t.Helper()
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	cr, err := r.CapabilityRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	er, err := r.AllExternalRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	caps, ext = map[string]bool{}, map[string]bool{}
	for _, x := range cr {
		caps[x.Key] = true
	}
	for _, x := range er {
		ext[x.Key] = true
	}
	return caps, ext
}

// Standard-library calls on the capability allowlist are recorded apart
// from external references; other standard-library calls are not recorded.
func TestCapabilityRefsGoAndPython(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.22\n",
		"main.go": "package main\n\nimport (\n\t\"crypto/md5\"\n\t\"fmt\"\n\t\"net/http\"\n\t\"os\"\n\t\"os/exec\"\n)\n\n" +
			"func main() {\n\t_ = md5.Sum(nil)\n\t_ = exec.Command(\"ls\").Run()\n\t_, _ = http.Get(\"http://x\")\n\tfmt.Println(1)\n\t_, _ = os.Open(\"f\")\n}\n",
		"tool.py": "import hashlib\nimport subprocess\nimport json\nimport os\n\n\ndef run():\n    hashlib.md5(b'')\n    subprocess.run(['ls'])\n    json.loads('1')\n    os.system('ls')\n    os.path.join('a', 'b')\n",
	})
	indexRepo(t, root)
	caps, ext := capabilityKeys(t, root)
	for _, k := range []string{"go:crypto/md5#Sum", "go:os/exec#Command", "go:os/exec#Cmd.Run", "go:net/http#Get",
		"py:hashlib#md5", "py:subprocess#run", "py:os#system"} {
		if !caps[k] {
			t.Errorf("capability %s not recorded (have %v)", k, caps)
		}
	}
	for k := range caps {
		if strings.Contains(k, "fmt") || strings.Contains(k, "os#Open") || strings.Contains(k, "json") || strings.Contains(k, "path.join") {
			t.Errorf("recorded %s", k)
		}
	}
	for k := range ext {
		if strings.HasPrefix(k, "go:crypto") || strings.HasPrefix(k, "py:hashlib") || strings.HasPrefix(k, "go:os") {
			t.Errorf("a standard-library call is an external reference: %s", k)
		}
	}
}

func TestCapabilityRefsJava(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	noMaven(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"pom.xml": "<project><modelVersion>4.0.0</modelVersion><groupId>com.acme</groupId><artifactId>app</artifactId><version>1.0</version></project>\n",
		"src/main/java/com/acme/App.java": "package com.acme;\n\nimport javax.crypto.Cipher;\n\npublic class App {\n  public void run() throws Exception {\n" +
			"    Cipher.getInstance(\"AES\");\n    Runtime.getRuntime().exec(\"ls\");\n    String.valueOf(1);\n    new java.security.SecureRandom();\n  }\n}\n",
	})
	indexRepo(t, root)
	caps, ext := capabilityKeys(t, root)
	for _, k := range []string{"jvm:javax.crypto#Cipher.getInstance", "jvm:java.lang#Runtime.exec", "jvm:java.lang#Runtime.getRuntime",
		"jvm:java.security#SecureRandom.SecureRandom"} {
		if !caps[k] {
			t.Errorf("capability %s not recorded (have %v)", k, caps)
		}
	}
	for k := range caps {
		if strings.Contains(k, "String") {
			t.Errorf("recorded %s", k)
		}
	}
	for k := range ext {
		if strings.HasPrefix(k, "jvm:java") {
			t.Errorf("a JDK call is an external reference: %s", k)
		}
	}
}

// Node's own modules (declared in @types/node) are capability records when
// allowlisted, and never external references.
func TestCapabilityRefsNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	tsDir := findTypeScript()
	if tsDir == "" {
		t.Skip("no typescript package found")
	}
	typesNode := filepath.Join(filepath.Dir(tsDir), "@types", "node")
	if _, err := os.Stat(filepath.Join(typesNode, "crypto.d.ts")); err != nil {
		t.Skip("no @types/node next to typescript")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"package.json":  `{"name":"app","devDependencies":{"typescript":"5","@types/node":"22"}}`,
		"tsconfig.json": `{"compilerOptions":{"strict":true,"module":"commonjs","target":"es2020","moduleResolution":"node","types":["node"]},"include":["src"]}`,
		"src/main.ts":   "import { createHash } from 'crypto'\nimport { execSync } from 'node:child_process'\nimport { readFileSync } from 'fs'\n\nexport function run(): string {\n  execSync('ls')\n  readFileSync('x')\n  return createHash('md5').update('x').digest('hex')\n}\n",
	})
	for link, target := range map[string]string{
		filepath.Join(root, "node_modules", "typescript"):     tsDir,
		filepath.Join(root, "node_modules", "@types", "node"): typesNode,
	} {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
	}
	indexRepo(t, root)
	caps, ext := capabilityKeys(t, root)
	for _, k := range []string{"npm:node:crypto#createHash", "npm:node:child_process#execSync"} {
		if !caps[k] {
			t.Errorf("capability %s not recorded (have %v)", k, caps)
		}
	}
	for k := range caps {
		if strings.Contains(k, "node:fs") {
			t.Errorf("recorded %s", k)
		}
	}
	for k := range ext {
		if strings.Contains(k, "node:") {
			t.Errorf("a Node module is an external reference: %s", k)
		}
	}
}

// capabilitySites: each capability record as "key file:line".
func capabilitySites(t *testing.T, root string) map[string]bool {
	t.Helper()
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cr, err := r.CapabilityRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, x := range cr {
		out[x.Key+" "+x.File+":"+strconv.Itoa(x.Line)] = true
	}
	return out
}

// References outside function bodies: a struct field's type, a
// function's parameters and results, a package-level initializer.
func TestCapabilityRefsGoOutsideBodies(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.22\n",
		"main.go": "package main\n\nimport (\n\t\"crypto/md5\"\n\t\"crypto/sha1\"\n\t\"crypto/sha256\"\n)\n\n" +
			"type digest struct {\n\tsum [sha256.Size]byte\n}\n\n" + // line 10
			"func check(b *[sha1.Size]byte) [md5.Size]byte {\n\treturn [md5.Size]byte{}\n}\n\n" + // lines 13, 14
			"var h = sha256.New()\n\n" + // line 17
			"func main() { _ = check(nil); _ = digest{}; _ = h }\n",
	})
	indexRepo(t, root)
	sites := capabilitySites(t, root)
	for _, s := range []string{"go:crypto/sha256#Size main.go:10", "go:crypto/sha1#Size main.go:13", "go:crypto/md5#Size main.go:13",
		"go:crypto/md5#Size main.go:14", "go:crypto/sha256#New main.go:17"} {
		if !sites[s] {
			t.Errorf("%s not recorded (have %v)", s, sites)
		}
	}
}

// A JDK field is a capability record like a call (Cipher.ENCRYPT_MODE,
// inlined by javac, still named in source); a class literal is not a field.
func TestCapabilityRefsJavaFields(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	noMaven(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"pom.xml": "<project><modelVersion>4.0.0</modelVersion><groupId>com.acme</groupId><artifactId>app</artifactId><version>1.0</version></project>\n",
		"src/main/java/com/acme/App.java": "package com.acme;\n\nimport javax.crypto.Cipher;\nimport static javax.crypto.Cipher.DECRYPT_MODE;\n\npublic class App {\n" +
			"  int a = Cipher.ENCRYPT_MODE;\n  int b = DECRYPT_MODE;\n  Object c = javax.net.ssl.SSLSocket.class;\n" +
			"  java.security.KeyRep.Type d = java.security.KeyRep.Type.SECRET;\n}\n",
	})
	indexRepo(t, root)
	sites := capabilitySites(t, root)
	for _, s := range []string{"jvm:javax.crypto#Cipher.ENCRYPT_MODE src/main/java/com/acme/App.java:7",
		"jvm:javax.crypto#Cipher.DECRYPT_MODE src/main/java/com/acme/App.java:8",
		"jvm:java.security#KeyRep.Type.SECRET src/main/java/com/acme/App.java:10"} {
		if !sites[s] {
			t.Errorf("%s not recorded (have %v)", s, sites)
		}
	}
	for s := range sites {
		if strings.Contains(s, ".class") {
			t.Errorf("a class literal recorded: %s", s)
		}
	}
}

// const { createHmac: mac } = require("crypto") binds, as an import does:
// the call through the binding is the site, the binding is not.
func TestCapabilityRefsNodeRequireBinding(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	tsDir := findTypeScript()
	if tsDir == "" {
		t.Skip("no typescript package found")
	}
	typesNode := filepath.Join(filepath.Dir(tsDir), "@types", "node")
	if _, err := os.Stat(filepath.Join(typesNode, "crypto.d.ts")); err != nil {
		t.Skip("no @types/node next to typescript")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"package.json":  `{"name":"app","devDependencies":{"typescript":"5","@types/node":"22"}}`,
		"tsconfig.json": `{"compilerOptions":{"allowJs":true,"checkJs":false,"module":"commonjs","target":"es2020","moduleResolution":"node","types":["node"]},"include":["src"]}`,
		"src/a.js": "const { createHmac: mac, createHash, constants: { RSA_PKCS1_PADDING: pad } } = require('crypto')\n\n" +
			"module.exports = (k) => [mac('sha256', k), createHash('sha1'), pad]\n",
	})
	for link, target := range map[string]string{
		filepath.Join(root, "node_modules", "typescript"):     tsDir,
		filepath.Join(root, "node_modules", "@types", "node"): typesNode,
	} {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
	}
	indexRepo(t, root)
	sites := capabilitySites(t, root)
	for _, s := range []string{"npm:node:crypto#createHmac src/a.js:3", "npm:node:crypto#createHash src/a.js:3",
		"npm:node:crypto#RSA_PKCS1_PADDING src/a.js:1"} {
		if !sites[s] {
			t.Errorf("%s not recorded (have %v)", s, sites)
		}
	}
	for _, s := range []string{"npm:node:crypto#createHmac src/a.js:1", "npm:node:crypto#createHash src/a.js:1"} {
		if sites[s] {
			t.Errorf("the require binding recorded: %s", s)
		}
	}
}
