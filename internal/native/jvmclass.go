package native

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"github.com/provasign/grove/internal/regular"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// jvmClass is what the Kotlin pass needs of a compiled class: its
// supertypes and its non-private members' types. Names are internal
// ("example/lib/Codec", nested "example/lib/Codec$Inner").
type jvmClass struct {
	name   string
	super  string
	ifaces []string
	fields map[string]string   // field -> its type's internal name ("" when primitive or an array)
	method map[string][]jvmSig // method -> its overloads
	// Generic signatures (the Signature attributes), when the class has
	// them: the class's own, and each field's.
	sig      string
	fieldSig map[string]string
	// innerOf: for an inner (non-static) member class, its outer class,
	// whose type parameters it also sees.
	innerOf string
}

// jvmSig is one overload: how many parameters it takes and the class it
// returns ("" when primitive, an array or void).
type jvmSig struct {
	params int
	ret    string
	sig    string // the generic signature, "" when none
}

var errNotClass = errors.New("not a class file")

// parseJVMClass reads the constant pool, supertypes, fields and methods of
// a class file. Nothing is loaded or run.
func parseJVMClass(b []byte) (*jvmClass, error) {
	p := 0
	u1 := func() int {
		if p+1 > len(b) {
			p = len(b) + 1
			return 0
		}
		v := int(b[p])
		p++
		return v
	}
	u2 := func() int {
		if p+2 > len(b) {
			p = len(b) + 1
			return 0
		}
		v := int(binary.BigEndian.Uint16(b[p:]))
		p += 2
		return v
	}
	if len(b) < 10 || binary.BigEndian.Uint32(b) != 0xCAFEBABE {
		return nil, errNotClass
	}
	p = 8
	n := u2()
	utf := make([]string, n)
	classIdx := make([]int, n)
	for i := 1; i < n && p <= len(b); i++ {
		switch tag := u1(); tag {
		case 1:
			l := u2()
			if p+l > len(b) {
				return nil, errNotClass
			}
			utf[i] = string(b[p : p+l])
			p += l
		case 7:
			classIdx[i] = u2()
		case 8, 16, 19, 20:
			p += 2
		case 3, 4, 9, 10, 11, 12, 17, 18:
			p += 4
		case 15:
			p += 3
		case 5, 6:
			p += 8
			i++ // takes two slots
		default:
			return nil, errNotClass
		}
	}
	cls := func(i int) string {
		if i <= 0 || i >= n || classIdx[i] <= 0 || classIdx[i] >= n {
			return ""
		}
		return utf[classIdx[i]]
	}
	str := func(i int) string {
		if i <= 0 || i >= n {
			return ""
		}
		return utf[i]
	}
	u2() // access flags
	c := &jvmClass{name: cls(u2()), super: cls(u2()), fields: map[string]string{}, method: map[string][]jvmSig{}, fieldSig: map[string]string{}}
	for k, ni := 0, u2(); k < ni; k++ {
		c.ifaces = append(c.ifaces, cls(u2()))
	}
	// readAttrs reads an attribute table: the Signature attribute's value,
	// and each InnerClasses entry to inner.
	readAttrs := func(inner func(innerCls, outerCls string, flags int)) (signature string) {
		for k, na := 0, u2(); k < na && p <= len(b); k++ {
			name := str(u2())
			if p+4 > len(b) {
				p = len(b) + 1
				return
			}
			l := int(binary.BigEndian.Uint32(b[p:]))
			p += 4
			end := p + l
			switch {
			case name == "Signature" && l == 2:
				signature = str(u2())
			case name == "InnerClasses" && inner != nil:
				for e, ne := 0, u2(); e < ne && p+8 <= end; e++ {
					ic, oc := cls(u2()), cls(u2())
					u2()
					inner(ic, oc, u2())
				}
			}
			p = end
		}
		return signature
	}
	for k, nf := 0, u2(); k < nf && p <= len(b); k++ {
		acc, name, desc := u2(), str(u2()), str(u2())
		sig := readAttrs(nil)
		if acc&0x0002 == 0 { // not private
			c.fields[name] = descriptorClass(desc)
			if sig != "" {
				c.fieldSig[name] = sig
			}
		}
	}
	for k, nm := 0, u2(); k < nm && p <= len(b); k++ {
		acc, name, desc := u2(), str(u2()), str(u2())
		sig := readAttrs(nil)
		if acc&0x0002 != 0 || acc&0x1000 != 0 { // private or synthetic
			continue
		}
		if i := strings.LastIndexByte(desc, ')'); i >= 0 {
			c.method[name] = append(c.method[name], jvmSig{params: descriptorParams(desc[:i]), ret: descriptorClass(desc[i+1:]), sig: sig})
		}
	}
	c.sig = readAttrs(func(ic, oc string, flags int) {
		if ic == c.name && oc != "" && flags&0x0008 == 0 {
			c.innerOf = oc
		}
	})
	if p > len(b) {
		return nil, errNotClass
	}
	return c, nil
}

// descriptorClass: the class a field descriptor or return type names
// ("Lexample/lib/Codec;" is example/lib/Codec), else "".
func descriptorClass(d string) string {
	if strings.HasPrefix(d, "L") && strings.HasSuffix(d, ";") {
		return d[1 : len(d)-1]
	}
	return ""
}

// descriptorParams counts a method descriptor's parameters ("(ILjava/lang/String;[J" is 3).
func descriptorParams(d string) int {
	n := 0
	for i := strings.IndexByte(d, '(') + 1; i > 0 && i < len(d); i++ {
		switch d[i] {
		case '[':
			continue
		case 'L':
			if j := strings.IndexByte(d[i:], ';'); j >= 0 {
				i += j
			}
		}
		n++
	}
	return n
}

// jvmClasspath finds classes on one build context's classpath: jars and
// class directories, in the build's order. Jars are opened on first use and
// stay open until close.
type jvmClasspath struct {
	entries []string
	jars    map[string]*zip.ReadCloser
	index   map[string]*zip.File // class entry -> its jar file, every jar read
	indexed bool
	classes map[string]*jvmClass // internal name -> class, nil when absent
}

func newJVMClasspath(entries []string) *jvmClasspath {
	return &jvmClasspath{entries: entries, jars: map[string]*zip.ReadCloser{}, classes: map[string]*jvmClass{}}
}

func (cp *jvmClasspath) close() {
	for _, z := range cp.jars {
		z.Close()
	}
}

func (cp *jvmClasspath) readIndex() {
	if cp.indexed {
		return
	}
	cp.indexed = true
	cp.index = map[string]*zip.File{}
	for _, e := range cp.entries {
		if !strings.HasSuffix(strings.ToLower(e), ".jar") {
			continue
		}
		z, err := zip.OpenReader(e)
		if err != nil {
			continue
		}
		cp.jars[e] = z
		for _, f := range z.File {
			if strings.HasSuffix(f.Name, ".class") {
				if _, ok := cp.index[f.Name]; !ok { // the first entry wins, as on the JVM
					cp.index[f.Name] = f
				}
			}
		}
	}
}

// class returns the named class (internal name), nil when the classpath
// has no such class.
func (cp *jvmClasspath) class(name string) *jvmClass {
	if c, ok := cp.classes[name]; ok {
		return c
	}
	cp.classes[name] = nil
	file := name + ".class"
	var data []byte
	for _, e := range cp.entries {
		if st, err := os.Stat(e); err == nil && st.IsDir() {
			if b, err := regular.Read(filepath.Join(e, filepath.FromSlash(file))); err == nil {
				data = b
				break
			}
		}
	}
	if data == nil {
		cp.readIndex()
		if f := cp.index[file]; f != nil {
			if r, err := f.Open(); err == nil {
				data, _ = io.ReadAll(io.LimitReader(r, 64<<20))
				r.Close()
			}
		}
	}
	if data == nil {
		return nil
	}
	c, err := parseJVMClass(data)
	if err != nil {
		return nil
	}
	cp.classes[name] = c
	return c
}

// nestedClasses lists a class's named nested classes by simple name, for
// a wildcard import of the class (import a.Outer.*).
func (cp *jvmClasspath) nestedClasses(internal string) []string {
	cp.readIndex()
	prefix := internal + "$"
	var out []string
	for name := range cp.index {
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		rest = strings.TrimSuffix(rest, ".class")
		if rest == "" || strings.Contains(rest, "$") || rest[0] >= '0' && rest[0] <= '9' {
			continue
		}
		out = append(out, rest)
	}
	sort.Strings(out)
	return out
}

// packageClasses lists the top-level classes of a package (dotted) the
// classpath's jars declare, by simple name, for a wildcard import.
func (cp *jvmClasspath) packageClasses(pkg string) []string {
	cp.readIndex()
	prefix := strings.ReplaceAll(pkg, ".", "/") + "/"
	var out []string
	for name := range cp.index {
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok || strings.ContainsAny(rest, "/$") {
			continue
		}
		out = append(out, strings.TrimSuffix(rest, ".class"))
	}
	for _, e := range cp.entries {
		if st, err := os.Stat(e); err == nil && st.IsDir() {
			ents, _ := os.ReadDir(filepath.Join(e, filepath.FromSlash(prefix)))
			for _, d := range ents {
				if n := d.Name(); strings.HasSuffix(n, ".class") && !strings.Contains(n, "$") {
					out = append(out, strings.TrimSuffix(n, ".class"))
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// member finds a field or method named name on the class or its
// supertypes: the class that declares it (internal name) and its type
// ("" when unknown, primitive or an array). For methods, the return type
// of the overloads taking argc arguments (all of them when argc < 0 or
// none takes that many) when they agree.
func (cp *jvmClasspath) member(class, name string, method bool, argc int) (owner, typ string, ok bool) {
	seen := map[string]bool{}
	queue := []string{class}
	for len(queue) > 0 {
		cn := queue[0]
		queue = queue[1:]
		if cn == "" || seen[cn] {
			continue
		}
		seen[cn] = true
		c := cp.class(cn)
		if c == nil {
			continue
		}
		if method {
			if sigs, found := c.method[name]; found {
				var fit []jvmSig
				for _, s := range sigs {
					if s.params == argc {
						fit = append(fit, s)
					}
				}
				if len(fit) == 0 {
					fit = sigs
				}
				t := fit[0].ret
				for _, s := range fit[1:] {
					if s.ret != t {
						t = ""
					}
				}
				return cn, t, true
			}
		} else if t, found := c.fields[name]; found {
			return cn, t, true
		}
		queue = append(queue, c.super)
		queue = append(queue, c.ifaces...)
	}
	return "", "", false
}

// JVMClassFinder answers, for measurement (grove-eval), what the Kotlin
// pass asks of a classpath: whether it has a class, and which class
// declares a member.
type JVMClassFinder struct{ cp *jvmClasspath }

// NewJVMClassFinder reads classes from the given jars and directories.
func NewJVMClassFinder(entries []string) *JVMClassFinder {
	return &JVMClassFinder{cp: newJVMClasspath(entries)}
}

// Has: the classpath declares the class (internal name).
func (f *JVMClassFinder) Has(class string) bool { return f.cp.class(class) != nil }

// DeclaringClass: the class or supertype of class that declares member.
func (f *JVMClassFinder) DeclaringClass(class, member string, method bool) (string, bool) {
	owner, _, ok := f.cp.member(class, member, method, -1)
	return owner, ok
}

// Close closes the jars read.
func (f *JVMClassFinder) Close() { f.cp.close() }
