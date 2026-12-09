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

// A name of a Python cryptography module is recorded where it is read
// without being called: a digest handed to hmac, a mode constant, a
// protocol constant. Names of other modules are recorded only where called.
func TestCapabilityRefsPythonNamesRead(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"requirements.txt": "pycryptodome==3.20.0\nrequests==2.32.0\n",
		"tool.py": "import hashlib\nimport hmac\nimport os\nimport ssl\nimport json\nimport requests\nfrom Crypto.Cipher import AES\n\n\n" +
			"def run(key, msg):\n    m = hmac.new(key, msg, hashlib.sha512)\n    c = AES.new(key, AES.MODE_GCM)\n" +
			"    return m, c, ssl.PROTOCOL_TLSv1_2, os.urandom(16), json.JSONDecodeError, requests.codes, os.sep\n",
	})
	indexRepo(t, root)
	caps, ext := capabilityKeys(t, root)
	for _, k := range []string{"py:hmac#new", "py:hashlib#sha512", "py:ssl#PROTOCOL_TLSv1_2", "py:os#urandom"} {
		if !caps[k] {
			t.Errorf("capability %s not recorded (have %v)", k, caps)
		}
	}
	for _, k := range []string{"py:Crypto.Cipher#AES.new", "py:Crypto.Cipher#AES.MODE_GCM"} {
		if !ext[k] {
			t.Errorf("external reference %s not recorded (have %v)", k, ext)
		}
	}
	for _, m := range []map[string]bool{caps, ext} {
		for k := range m {
			if strings.Contains(k, "json") || strings.Contains(k, "codes") || strings.Contains(k, "os#sep") {
				t.Errorf("recorded %s, a name read outside the cryptography modules", k)
			}
		}
	}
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

// capabilityArgs is each recorded capability site's arguments, by
// "key@line", with origins written p:0, s:12:9, n:32 and a receiver as a
// trailing r:12:9.
func capabilityArgs(t *testing.T, root string) map[string]string {
	t.Helper()
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	refs, err := r.CapabilityRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ext, err := r.AllExternalRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, x := range append(refs, ext...) {
		if x.Args == nil && x.RecvLine == 0 {
			continue
		}
		parts := make([]string, len(x.Args))
		for i, a := range x.Args {
			alts := strings.Split(a, ArgAlternatives)
			for j := range alts {
				alts[j] = strings.TrimPrefix(alts[j], ArgOrigin)
			}
			parts[i] = strings.Join(alts, "|")
		}
		if x.RecvLine > 0 {
			parts = append(parts, "r:"+strconv.Itoa(x.RecvLine)+":"+strconv.Itoa(x.RecvCol))
		}
		out[x.Key+"@"+strconv.Itoa(x.Line)] = strings.Join(parts, ",")
	}
	return out
}

// An argument that is no constant is recorded by where the function's own
// code takes it from: its parameter, an earlier capability call, or a byte
// sequence of a fixed length. A value the body assigns again has no origin.
func TestCapabilityArgOriginsGo(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.22\n",
		"main.go": `package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"hash"
)

func seal(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func mac(h func() hash.Hash, key []byte) hash.Hash { return hmac.New(h, key) }

func fixed() hash.Hash {
	var k [32]byte
	_, _ = aes.NewCipher(k[:])
	short := make([]byte, 16)
	_, _ = aes.NewCipher(short)
	return hmac.New(sha256.New, k[:16])
}

func reassigned(key []byte, n int) {
	key = append(key, 0)
	_, _ = aes.NewCipher(key)
	block, _ := aes.NewCipher(nil)
	if n > 0 {
		block = nil
	}
	_, _ = cipher.NewGCM(block)
}

func main() {
	_, _ = seal(nil)
	_ = mac(sha256.New, nil)
	_ = fixed()
	reassigned(nil, 1)
}
`,
	})
	indexRepo(t, root)
	got := capabilityArgs(t, root)
	want := map[string]string{
		"go:crypto/aes#NewCipher@12": "p:0",
		"go:crypto/cipher#NewGCM@16": "s:12:20",
		"go:crypto/hmac#New@19":      "p:0,p:1",
		"go:crypto/aes#NewCipher@23": "n:32",
		"go:crypto/aes#NewCipher@25": "n:16",
		"go:crypto/hmac#New@26":      "s:26:25,n:16",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: args %q, want %q", k, got[k], v)
		}
	}
	for _, k := range []string{"go:crypto/aes#NewCipher@31", "go:crypto/cipher#NewGCM@36"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s: args %q recorded for a value the body assigns again", k, v)
		}
	}
}

func TestCapabilityArgOriginsJava(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	noMaven(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"pom.xml": "<project><modelVersion>4.0.0</modelVersion><groupId>com.acme</groupId><artifactId>app</artifactId><version>1.0</version></project>\n",
		"src/main/java/com/acme/App.java": `package com.acme;

import java.security.MessageDigest;
import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.spec.SecretKeySpec;

public class App {
  static MessageDigest digest(String algorithm) throws Exception {
    return MessageDigest.getInstance(algorithm);
  }
  static MessageDigest changed(String algorithm) throws Exception {
    algorithm = algorithm.trim();
    return MessageDigest.getInstance(algorithm);
  }
  static void key() throws Exception {
    KeyGenerator kg = KeyGenerator.getInstance("AES");
    kg.init(256);
    String name = "AES/GCM/NoPadding";
    Cipher c = Cipher.getInstance(name);
    byte[] raw = new byte[32];
    c.init(Cipher.ENCRYPT_MODE, new SecretKeySpec(raw, "AES"));
  }
  static void branches(boolean plain) throws Exception {
    final byte[] key;
    if (plain) {
      key = new byte[32];
    } else {
      final MessageDigest d;
      d = MessageDigest.getInstance("SHA-256");
      key = d.digest();
    }
    new SecretKeySpec(key, "AES");
    String late = "AES";
    Cipher.getInstance(late);
    late = "DES";
  }
}
`,
	})
	indexRepo(t, root)
	got := capabilityArgs(t, root)
	want := map[string]string{
		"jvm:java.security#MessageDigest.getInstance@10":       "p:0",
		"jvm:javax.crypto#KeyGenerator.getInstance@17":         "AES",
		"jvm:javax.crypto#KeyGenerator.init@18":                "256,r:17:36",
		"jvm:javax.crypto#Cipher.getInstance@20":               "AES/GCM/NoPadding",
		"jvm:javax.crypto.spec#SecretKeySpec.SecretKeySpec@22": "n:32,AES",
		"jvm:javax.crypto#Cipher.init@22":                      "1,s:22:33,r:20:23",
		"jvm:java.security#MessageDigest.digest@31":            "r:30:25",
		"jvm:javax.crypto.spec#SecretKeySpec.SecretKeySpec@33": "n:32|s:31:15,AES",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: args %q, want %q", k, got[k], v)
		}
	}
	if v, ok := got["jvm:java.security#MessageDigest.getInstance@14"]; ok {
		t.Errorf("args %q recorded for a parameter the body assigns", v)
	}
	if v, ok := got["jvm:javax.crypto#Cipher.getInstance@35"]; ok {
		t.Errorf("args %q recorded for a local assigned again after the call", v)
	}
}

func TestCapabilityArgOriginsNode(t *testing.T) {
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
		"src/main.ts": `import { createHash, createHmac } from 'crypto'

export function digest(algorithm: string, data: string): string {
  return createHash(algorithm).update(data).digest('hex')
}

export const mac = (data: string, name: string, key: string) => {
  const alg = name
  return createHmac(alg, key).update(data).digest('hex')
}

export function changed(algorithm: string): string {
  algorithm = algorithm.toLowerCase()
  let other = 'sha1'
  other += '0'
  createHash(other)
  return createHash(algorithm).digest('hex')
}
`,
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
	got := capabilityArgs(t, root)
	want := map[string]string{
		"npm:node:crypto#createHash@4": "p:0",
		"npm:node:crypto#createHmac@9": "p:1,p:2",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: args %q, want %q (have %v)", k, got[k], v, got)
		}
	}
	for _, k := range []string{"npm:node:crypto#createHash@16", "npm:node:crypto#createHash@17"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s: args %q recorded for a value the body assigns", k, v)
		}
	}
}
