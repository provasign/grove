package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/provasign/grove/internal/native"
)

// Java's cryptography references, from bytecode: the repository's sources
// are compiled with javac against the classpath the index recorded, and
// every instruction that reaches a member of java.security, javax.crypto
// or javax.net.ssl (and the packages below them) is a site, at its
// LineNumberTable line: invoke* (methods and constructors), get/put of
// fields. The string constants loaded for a call's arguments are its
// Args: a constant javac inlines (MessageDigestAlgorithms.SHA_256) shows as
// its value, which is what a CBOM must name.
//
// Owners are normalized to the declaring class, as javac's key does. What
// bytecode cannot show: a JDK compile-time constant (Cipher.ENCRYPT_MODE)
// is inlined, and a method reference is an invokedynamic handle.

// JavaCryptoKey: a key in the Java cryptography scope.
func JavaCryptoKey(key string) bool {
	rest, ok := strings.CutPrefix(key, "jvm:")
	pkg, _, _ := strings.Cut(rest, "#")
	return ok && javaCryptoPackage(pkg)
}

func javaCryptoPackage(pkg string) bool {
	for _, p := range []string{"java.security", "javax.crypto", "javax.net.ssl"} {
		if pkg == p || strings.HasPrefix(pkg, p+".") {
			return true
		}
	}
	return false
}

var (
	// the member's descriptor at the end of an instruction's comment
	jvmInsnDescRe = regexp.MustCompile(`:(\(.*\)\S*|[^:()\s]+)$`)
	javaPackageRe = regexp.MustCompile(`(?m)^\s*package\s+([\w.]+)\s*;`)
)

// JavaCryptoTruth compiles the repository's Java sources against the
// classpath its index recorded (run ScoreCrypto's indexing first) and
// lists the cryptography sites in the bytecode.
func JavaCryptoTruth(ctx context.Context, root string) ([]CryptoSite, error) {
	var used native.JavaClasspathUsed
	b, err := os.ReadFile(filepath.Join(root, ".grove", native.JavaClasspathUsedFile))
	if err != nil {
		return nil, fmt.Errorf("no recorded classpath: %w", err)
	}
	if err := json.Unmarshal(b, &used); err != nil {
		return nil, err
	}
	cp := append([]string{}, used.Classpath...)
	for _, c := range used.Contexts {
		cp = append(cp, c.Classpath...)
	}
	var sources []string
	byPkgFile := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() && rel != "." && (d.Name() == "target" || d.Name() == "build" || strings.HasPrefix(d.Name(), ".")) {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".java") || d.Name() == "module-info.java" || d.Name() == "package-info.java" {
			return nil
		}
		r := filepath.ToSlash(rel)
		src, _ := os.ReadFile(p)
		pkg := ""
		if m := javaPackageRe.FindSubmatch(src); m != nil {
			pkg = strings.ReplaceAll(string(m[1]), ".", "/")
		}
		byPkgFile[pkg+"/"+d.Name()] = r
		sources = append(sources, p)
		return nil
	})
	sort.Strings(sources)
	out, err := os.MkdirTemp("", "grove-java-crypto-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(out)
	argFile := filepath.Join(out, "sources.txt")
	if err := os.WriteFile(argFile, []byte(strings.Join(sources, "\n")+"\n"), 0o644); err != nil {
		return nil, err
	}
	classes := filepath.Join(out, "classes")
	// A source that is not UTF-8 (a Latin-1 comment) is read as
	// ISO-8859-1, which keeps every line; algorithm names are ASCII.
	for _, enc := range []string{"UTF-8", "ISO-8859-1"} {
		cmd := exec.CommandContext(ctx, jdkTool("javac"), "-d", classes, "-g", "-proc:none", "-nowarn", "-encoding", enc,
			"-XDcompilePolicy=simple", "-cp", strings.Join(cp, string(os.PathListSeparator)), "@"+argFile)
		msg, err := cmd.CombinedOutput()
		if err == nil {
			break
		}
		if enc == "UTF-8" && strings.Contains(string(msg), "unmappable character") {
			continue
		}
		return nil, fmt.Errorf("javac: %v\n%s", err, firstN(string(msg), 40))
	}
	var files []string
	_ = filepath.WalkDir(classes, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".class") {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	decl := newJDKDeclarer(ctx)
	seen := map[string]bool{}
	var sites []CryptoSite
	for start := 0; start < len(files); start += 200 {
		batch := files[start:min(start+200, len(files))]
		dump, err := exec.CommandContext(ctx, jdkTool("javap"), append([]string{"-c", "-l", "-p"}, batch...)...).Output()
		if err != nil {
			return nil, fmt.Errorf("javap: %w", err)
		}
		sites = readJavapCrypto(string(dump), byPkgFile, decl, seen, sites)
	}
	sortCryptoSites(sites)
	return sites, nil
}

// javapInsn is one scope instruction of a method, before its line is known.
type javapInsn struct {
	pc   int
	key  string
	call bool
	args []string
}

var (
	javapOpRe       = regexp.MustCompile(`^\s+(\d+): (\w+)\s*(.*)$`)
	javapCaseRe     = regexp.MustCompile(`^\s+(?:-?\d+|default): (\d+)$`)
	javapExcRowRe   = regexp.MustCompile(`^\s+(\d+)\s+(\d+)\s+(\d+)\s+\S`)
	javapBranchOpRe = regexp.MustCompile(`^(?:if\w*|goto(?:_w)?|jsr(?:_w)?)$`)
	javapLoadOpRe   = regexp.MustCompile(`^[ailfd]load(?:_\d)?$`)
	javapStoreOpRe  = regexp.MustCompile(`^[ailfd]store(?:_\d)?$`)
	javapConstOpRe  = regexp.MustCompile(`^[il]const_(m1|\d)$`)
	javapLdcRe      = regexp.MustCompile(`// (String|int|long|float|double|class|MethodType|MethodHandle|Dynamic) ?(.*)$`)
)

// javapMethod is one method's code as javap prints it: the instruction
// lines, and the pcs a branch, switch or exception handler jumps to.
type javapMethod struct {
	lines   []string
	targets map[int]bool
}

// readJavapCrypto lists the cryptography references in a javap -c -l -p
// dump. A call's arguments come from simulating the operand stack in
// straight-line code: a constant javac folded (ldc, iconst, bipush, sipush)
// is known, a load, field read or call result is not a constant, and
// anything the simulation does not model, a branch, or a jump target makes
// every value below it ArgUnknown (never compared).
func readJavapCrypto(dump string, byPkgFile map[string]string, decl *jdkDeclarer, seen map[string]bool, out []CryptoSite) []CryptoSite {
	file := ""
	var insns []javapInsn
	var lineTable [][2]int // (line, pc)
	var code *javapMethod
	index := map[string]int{} // site id -> position in out
	flush := func() {
		if code != nil {
			insns = append(insns, simulateJavap(code, decl)...)
		}
		if file != "" && len(insns) > 0 {
			for _, in := range insns {
				line, best := 0, -1
				for _, lt := range lineTable {
					if lt[1] <= in.pc && lt[1] > best {
						best, line = lt[1], lt[0]
					}
				}
				id := fmt.Sprintf("%s %s:%d", in.key, file, line)
				if line == 0 {
					continue
				}
				if seen[id] {
					// Two references of one key on one line: their arguments
					// cannot be told apart without a column.
					if k, ok := index[id]; ok && in.call {
						out[k].ArgsUnknown, out[k].Args = true, nil
					}
					continue
				}
				seen[id] = true
				index[id] = len(out)
				out = append(out, CryptoSite{Key: in.key, File: file, Line: line, Call: in.call, Args: in.args})
			}
		}
		insns, lineTable, code = nil, nil, nil
	}
	cls := ""
	inCode, inSwitch := false, false
	for _, l := range strings.Split(dump, "\n") {
		if m := javapCompiledRe.FindStringSubmatch(l); m != nil {
			flush()
			cls, file = "", ""
			continue
		}
		if cls == "" {
			if m := javapClassRe.FindStringSubmatch(l); m != nil {
				cls = m[1]
				pkg := ""
				if i := strings.LastIndexByte(cls, '.'); i >= 0 {
					pkg = strings.ReplaceAll(cls[:i], ".", "/")
				}
				// "Compiled from" names the source file; the class's package
				// says which directory.
				file = javapSourceOf(dump, l, pkg, byPkgFile)
			}
			continue
		}
		if strings.HasPrefix(l, "    Code:") {
			if code != nil {
				insns = append(insns, simulateJavap(code, decl)...)
			}
			code = &javapMethod{targets: map[int]bool{}}
			inCode, inSwitch = true, false
			continue
		}
		if strings.HasPrefix(l, "  ") && strings.HasSuffix(l, ";") && !strings.HasPrefix(l, "    ") {
			flush() // a new member
			inCode = false
			continue
		}
		if m := javapLineNumRe.FindStringSubmatch(l); m != nil {
			var ln, pc int
			fmt.Sscan(m[1], &ln)
			fmt.Sscan(m[2], &pc)
			lineTable = append(lineTable, [2]int{ln, pc})
			inCode = false
			continue
		}
		if !inCode || code == nil {
			continue
		}
		if inSwitch {
			if strings.TrimSpace(l) == "}" {
				inSwitch = false
			} else if m := javapCaseRe.FindStringSubmatch(l); m != nil {
				var t int
				fmt.Sscan(m[1], &t)
				code.targets[t] = true
			}
			continue
		}
		if m := javapOpRe.FindStringSubmatch(l); m != nil {
			code.lines = append(code.lines, l)
			op := m[2]
			if op == "tableswitch" || op == "lookupswitch" {
				inSwitch = true
			} else if javapBranchOpRe.MatchString(op) {
				var t int
				fmt.Sscan(m[3], &t)
				code.targets[t] = true
			}
			continue
		}
		if m := javapExcRowRe.FindStringSubmatch(l); m != nil {
			var t int
			fmt.Sscan(m[3], &t)
			code.targets[t] = true
		}
	}
	flush()
	return out
}

// simulateJavap runs one method's operand stack and returns its
// cryptography references with their arguments.
func simulateJavap(code *javapMethod, decl *jdkDeclarer) []javapInsn {
	var stack []string
	pop := func(n int) []string {
		vals := make([]string, n)
		for i := n - 1; i >= 0; i-- {
			if len(stack) > 0 {
				vals[i] = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
			} else {
				vals[i] = ArgUnknown
			}
		}
		return vals
	}
	push := func(v string) { stack = append(stack, v) }
	var out []javapInsn
	for _, l := range code.lines {
		m := javapOpRe.FindStringSubmatch(l)
		var pc int
		fmt.Sscan(m[1], &pc)
		op, rest := m[2], m[3]
		if code.targets[pc] {
			stack = nil
		}
		switch {
		case op == "ldc" || op == "ldc_w" || op == "ldc2_w":
			c := javapLdcRe.FindStringSubmatch(rest)
			switch {
			case c == nil:
				push(ArgUnknown)
			case c[1] == "String":
				if strings.Contains(c[2], "\\") {
					push(ArgUnknown) // javap's escapes are not the value
				} else {
					push(c[2])
				}
			case c[1] == "int" || c[1] == "long":
				push(strings.TrimSuffix(c[2], "l"))
			case c[1] == "class":
				push("")
			default:
				push(ArgUnknown)
			}
		case javapConstOpRe.MatchString(op):
			v := javapConstOpRe.FindStringSubmatch(op)[1]
			if v == "m1" {
				v = "-1"
			}
			push(v)
		case op == "bipush" || op == "sipush":
			push(strings.TrimSpace(rest))
		case op == "aconst_null" || op == "new" || op == "getstatic" || javapLoadOpRe.MatchString(op) ||
			strings.HasPrefix(op, "aload") || strings.HasPrefix(op, "iload") || strings.HasPrefix(op, "lload") ||
			strings.HasPrefix(op, "fload") || strings.HasPrefix(op, "dload"):
			push("")
		case op == "dup":
			if len(stack) > 0 {
				push(stack[len(stack)-1])
			} else {
				push(ArgUnknown)
			}
		case op == "getfield":
			pop(1)
			push("")
		case op == "putstatic" || op == "pop" || javapStoreOpRe.MatchString(op) ||
			strings.HasPrefix(op, "astore") || strings.HasPrefix(op, "istore") || strings.HasPrefix(op, "lstore") ||
			strings.HasPrefix(op, "fstore") || strings.HasPrefix(op, "dstore"):
			pop(1)
		case op == "putfield":
			pop(2)
		case op == "checkcast":
		case strings.HasPrefix(op, "invoke"):
			desc := ""
			if d := jvmInsnDescRe.FindStringSubmatch(l); d != nil {
				desc = d[1]
			}
			params, ret, ok := jvmMethodDesc(desc)
			if !ok {
				stack = nil
				continue
			}
			args := pop(len(params))
			if op != "invokestatic" && op != "invokedynamic" {
				pop(1)
			}
			if in, ok := javapCryptoRef(l, pc, decl); ok {
				in.args = renderJavapArgs(args, params)
				out = append(out, in)
			}
			if ret != "V" {
				push("")
			}
		default:
			stack = nil // not modelled: nothing below is known
		}
		if javapBranchOpRe.MatchString(op) || op == "tableswitch" || op == "lookupswitch" ||
			strings.HasSuffix(op, "return") || op == "athrow" {
			stack = nil
		}
		// A field reference in scope (no call): recorded without arguments.
		if op == "getstatic" || op == "putstatic" || op == "getfield" || op == "putfield" {
			if in, ok := javapCryptoRef(l, pc, decl); ok {
				out = append(out, in)
			}
		}
	}
	return out
}

// javapCryptoRef: the cryptography reference an invoke or field
// instruction makes, keyed as grove keys it (the declaring JDK type).
func javapCryptoRef(l string, pc int, decl *jdkDeclarer) (javapInsn, bool) {
	m := javapInsnRe.FindStringSubmatch(l)
	if m == nil {
		return javapInsn{}, false
	}
	kind, ref := m[3], strings.ReplaceAll(m[4], `"`, "")
	i := strings.LastIndexByte(ref, '.')
	if i < 0 {
		return javapInsn{}, false
	}
	owner, member := ref[:i], ref[i+1:]
	method := kind != "Field"
	desc := ""
	if d := jvmInsnDescRe.FindStringSubmatch(l); d != nil {
		desc = d[1]
	}
	if !strings.HasPrefix(owner, "[") && strings.Contains(owner, "/") {
		owner = decl.declaring(owner, member, desc, method)
	}
	if strings.HasPrefix(owner, "[") || !javaCryptoPackage(strings.ReplaceAll(owner[:max(strings.LastIndexByte(owner, '/'), 0)], "/", ".")) {
		return javapInsn{}, false
	}
	k := strings.LastIndexByte(owner, '/')
	pkg, typ := strings.ReplaceAll(owner[:k], "/", "."), strings.ReplaceAll(owner[k+1:], "$", ".")
	name := member
	if member == "<init>" {
		name = typ[strings.LastIndexByte(typ, '.')+1:]
	}
	return javapInsn{pc: pc, key: "jvm:" + pkg + "#" + typ + "." + name, call: method}, true
}

// jvmMethodDesc splits "(Ljava/lang/String;I[B)V" into its parameter
// types and return type, one entry per parameter (long and double too).
func jvmMethodDesc(desc string) (params []string, ret string, ok bool) {
	if !strings.HasPrefix(desc, "(") {
		return nil, "", false
	}
	end := strings.IndexByte(desc, ')')
	if end < 0 {
		return nil, "", false
	}
	p := desc[1:end]
	for i := 0; i < len(p); {
		j := i
		for j < len(p) && p[j] == '[' {
			j++
		}
		if j >= len(p) {
			return nil, "", false
		}
		if p[j] == 'L' {
			k := strings.IndexByte(p[j:], ';')
			if k < 0 {
				return nil, "", false
			}
			j += k
		}
		params = append(params, p[i:j+1])
		i = j + 1
	}
	return params, desc[end+1:], true
}

// renderJavapArgs writes stack values as the source's constants: a
// boolean parameter's 0/1 as false/true, a char's code as the character.
func renderJavapArgs(vals, params []string) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = v
		if v == "" || v == ArgUnknown {
			continue
		}
		var n int64
		if _, err := fmt.Sscan(v, &n); err != nil {
			continue
		}
		switch params[i] {
		case "Z":
			out[i] = map[bool]string{true: "true", false: "false"}[n != 0]
		case "C":
			out[i] = string(rune(n))
		}
	}
	return out
}

// javapSourceOf finds the repository file of a class: the "Compiled from"
// line before its header names the file, its package the directory.
func javapSourceOf(dump, header, pkg string, byPkgFile map[string]string) string {
	i := strings.Index(dump, header)
	if i < 0 {
		return ""
	}
	before := dump[:i]
	j := strings.LastIndex(before, "Compiled from \"")
	if j < 0 {
		return ""
	}
	rest := before[j+len("Compiled from \""):]
	name := rest[:strings.IndexByte(rest, '"')]
	return byPkgFile[pkg+"/"+name]
}

// jdkDeclarer finds the JDK class that declares a member a bytecode
// instruction names on a subclass, with javap on the JDK's classes.
type jdkDeclarer struct {
	ctx   context.Context
	cache map[string]*jdkClass
}

type jdkClass struct {
	super   string
	ifaces  []string
	members map[string]bool // "m(" for methods, "f" for fields
}

func newJDKDeclarer(ctx context.Context) *jdkDeclarer {
	return &jdkDeclarer{ctx: ctx, cache: map[string]*jdkClass{}}
}

var (
	javapHeaderRe = regexp.MustCompile(`(?:class|interface) [\w.$]+(?:<.*?>)?(?: extends ([\w.$<>, ?]+?))?(?: implements ([\w.$<>, ?]+))? \{`)
	jdkMethodRe   = regexp.MustCompile(`([\w$]+)\(`)
	javapFieldRe  = regexp.MustCompile(`([\w$]+);$`)
)

func (d *jdkDeclarer) class(name string) *jdkClass {
	if c, ok := d.cache[name]; ok {
		return c
	}
	d.cache[name] = nil
	out, err := exec.CommandContext(d.ctx, jdkTool("javap"), "-p", "-s", strings.ReplaceAll(name, "/", ".")).Output()
	if err != nil {
		return nil
	}
	c := &jdkClass{members: map[string]bool{}}
	pending := "" // the member whose descriptor line follows
	for _, l := range strings.Split(string(out), "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "descriptor: ") {
			if pending != "" {
				desc := strings.TrimPrefix(t, "descriptor: ")
				if strings.HasSuffix(pending, "(") {
					desc = desc[:strings.LastIndexByte(desc, ')')+1] // parameters: a covariant return still overrides
				}
				c.members[pending+desc] = true
			}
			pending = ""
			continue
		}
		if m := javapHeaderRe.FindStringSubmatch(l); m != nil && !strings.HasPrefix(l, " ") {
			strip := func(s string) []string {
				var r []string
				depth := 0
				cur := ""
				for _, ch := range s {
					switch {
					case ch == '<':
						depth++
					case ch == '>':
						depth--
					case ch == ',' && depth == 0:
						r = append(r, strings.TrimSpace(cur))
						cur = ""
					case depth == 0:
						cur += string(ch)
					}
				}
				if strings.TrimSpace(cur) != "" {
					r = append(r, strings.TrimSpace(cur))
				}
				return r
			}
			if supers := strip(m[1]); len(supers) > 0 {
				if strings.Contains(l, "interface ") {
					c.ifaces = append(c.ifaces, supers...)
				} else {
					c.super = supers[0]
				}
			}
			c.ifaces = append(c.ifaces, strip(m[2])...)
			continue
		}
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(l, "  ") || t == "" || t == "}" {
			continue
		}
		if i := strings.IndexByte(t, '('); i >= 0 {
			if m := jdkMethodRe.FindStringSubmatch(t[:i+1]); m != nil {
				pending = m[1] + "(" // a constructor too, by its class name; declaring skips those
			}
		} else if m := javapFieldRe.FindStringSubmatch(t); m != nil {
			pending = m[1] + ":"
		}
	}
	d.cache[name] = c
	return c
}

// declaring: the class (internal name) that declares member with this
// descriptor (a method's parameters; a field's type), starting at owner
// and walking up its superclasses and interfaces; owner when none is
// found.
func (d *jdkDeclarer) declaring(owner, member, desc string, method bool) string {
	want := member + ":" + desc
	if method {
		want = member + "(" + desc[:strings.LastIndexByte(desc, ')')+1]
	}
	if member == "<init>" {
		return owner
	}
	queue := []string{owner}
	seen := map[string]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == "" || seen[cur] {
			continue
		}
		seen[cur] = true
		c := d.class(cur)
		if c == nil {
			continue
		}
		if c.members[want] {
			return cur
		}
		for _, s := range append([]string{c.super}, c.ifaces...) {
			if s != "" {
				queue = append(queue, strings.ReplaceAll(s, ".", "/"))
			}
		}
	}
	return owner
}
