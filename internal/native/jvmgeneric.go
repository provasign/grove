package native

import "strings"

// Generic types from class files' Signature attributes, for following a
// call chain through a library's generic return types: a fluent builder
// whose methods return its type parameter (PodFluent<A>.withName returns
// A, which PodBuilder binds to itself), a nested builder that returns its
// parent (SpecNested<N>.endSpec returns N).

// jType is a type as a signature gives it: a class with type arguments
// (nil for one that is not known), a type variable, or neither (a
// primitive, an array).
type jType struct {
	class string
	args  []*jType
	tvar  string
}

// jTParam is a declared type parameter and its first class bound.
type jTParam struct {
	name  string
	bound *jType
}

// parseTypeSig reads one type signature at s[i:]: a class type (an inner
// class's arguments follow its outer class's, as an inner class's type
// parameters do), a type variable, an array or a primitive.
func parseTypeSig(s string, i int) (*jType, int) {
	if i >= len(s) {
		return nil, i
	}
	switch s[i] {
	case 'L':
		i++
		t := &jType{}
		start := i
		for i < len(s) && s[i] != '<' && s[i] != ';' && s[i] != '.' {
			i++
		}
		t.class = s[start:i]
		for i < len(s) {
			switch s[i] {
			case '<':
				i++
				for i < len(s) && s[i] != '>' {
					switch s[i] {
					case '*':
						t.args = append(t.args, nil)
						i++
					case '+':
						a, j := parseTypeSig(s, i+1)
						t.args = append(t.args, a)
						i = j
					case '-':
						_, j := parseTypeSig(s, i+1)
						t.args = append(t.args, nil)
						i = j
					default:
						a, j := parseTypeSig(s, i)
						t.args = append(t.args, a)
						if j <= i {
							return t, len(s)
						}
						i = j
					}
				}
				i++
			case '.':
				i++
				start := i
				for i < len(s) && s[i] != '<' && s[i] != ';' && s[i] != '.' {
					i++
				}
				t.class += "$" + s[start:i]
			case ';':
				return t, i + 1
			default:
				return t, len(s)
			}
		}
		return t, i
	case 'T':
		j := strings.IndexByte(s[i:], ';')
		if j < 0 {
			return nil, len(s)
		}
		return &jType{tvar: s[i+1 : i+j]}, i + j + 1
	case '[':
		_, j := parseTypeSig(s, i+1)
		return &jType{}, j
	}
	return &jType{}, i + 1
}

// parseTypeParams reads "<A:Lx/B;C::Lx/I;>" at s[i:].
func parseTypeParams(s string, i int) ([]jTParam, int) {
	if i >= len(s) || s[i] != '<' {
		return nil, i
	}
	i++
	var out []jTParam
	for i < len(s) && s[i] != '>' {
		j := strings.IndexByte(s[i:], ':')
		if j <= 0 {
			return out, len(s)
		}
		p := jTParam{name: s[i : i+j]}
		i += j
		for i < len(s) && s[i] == ':' {
			i++
			if i < len(s) && (s[i] == ':' || s[i] == '>') {
				continue // no class bound
			}
			b, k := parseTypeSig(s, i)
			if p.bound == nil || p.bound.class == "java/lang/Object" {
				p.bound = b
			}
			i = k
		}
		out = append(out, p)
	}
	return out, i + 1
}

// typeParams: a class's type parameters, an inner class's after its outer
// class's.
func (cp *jvmClasspath) typeParams(class string) []jTParam {
	var own [][]jTParam // innermost first
	seen := map[string]bool{}
	// A class file can name any other as its outer class, one that names it
	// back included.
	for class != "" && !seen[class] {
		seen[class] = true
		c := cp.class(class)
		if c == nil {
			break
		}
		params, _ := parseTypeParams(c.sig, 0)
		own = append(own, params)
		class = c.innerOf
	}
	var out []jTParam
	for i := len(own) - 1; i >= 0; i-- {
		out = append(out, own[i]...)
	}
	return out
}

// supertypes: a class's superclass and interfaces, with the type arguments
// it gives them in terms of its own parameters.
func (cp *jvmClasspath) supertypes(c *jvmClass) []*jType {
	if c.sig == "" {
		var out []*jType
		for _, n := range append([]string{c.super}, c.ifaces...) {
			if n != "" {
				out = append(out, &jType{class: n})
			}
		}
		return out
	}
	_, i := parseTypeParams(c.sig, 0)
	var out []*jType
	for i < len(c.sig) {
		t, j := parseTypeSig(c.sig, i)
		if j <= i {
			break
		}
		if t != nil && t.class != "" {
			out = append(out, t)
		}
		i = j
	}
	return out
}

type jEnv map[string]*jType

// bind maps a class's type parameters to the arguments given; a missing
// or unknown argument is its bound, erased.
func (cp *jvmClasspath) bind(class string, args []*jType) jEnv {
	env := jEnv{}
	for i, p := range cp.typeParams(class) {
		var a *jType
		if i < len(args) {
			a = args[i]
		}
		if a == nil || a.class == "" {
			a = nil
			if p.bound != nil && p.bound.class != "" {
				a = &jType{class: p.bound.class}
			}
		}
		env[p.name] = a
	}
	return env
}

func subst(t *jType, env jEnv) *jType {
	switch {
	case t == nil:
		return nil
	case t.tvar != "":
		return env[t.tvar]
	case t.class == "":
		return nil
	}
	out := &jType{class: t.class}
	for _, a := range t.args {
		out.args = append(out.args, subst(a, env))
	}
	return out
}

// memberType finds a member on recv's class or its supertypes, as member
// does, and its type with recv's type arguments substituted: the declaring
// class and the type, nil when not known.
func (cp *jvmClasspath) memberType(recv *jType, name string, method bool, argc int) (string, *jType, bool) {
	type step struct {
		class string
		env   jEnv
	}
	seen := map[string]bool{}
	queue := []step{{recv.class, cp.bind(recv.class, recv.args)}}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if s.class == "" || seen[s.class] {
			continue
		}
		seen[s.class] = true
		c := cp.class(s.class)
		if c == nil {
			continue
		}
		if method {
			if sigs, found := c.method[name]; found {
				return s.class, cp.returnType(sigs, argc, s.env), true
			}
		} else if raw, found := c.fields[name]; found {
			if sig, ok := c.fieldSig[name]; ok {
				t, _ := parseTypeSig(sig, 0)
				return s.class, subst(t, s.env), true
			}
			if raw == "" {
				return s.class, nil, true
			}
			return s.class, &jType{class: raw}, true
		}
		for _, st := range cp.supertypes(c) {
			sub := subst(st, s.env)
			if sub == nil {
				sub = &jType{class: st.class}
			}
			queue = append(queue, step{sub.class, cp.bind(sub.class, sub.args)})
		}
	}
	return "", nil, false
}

// returnType: what the overloads taking argc arguments (all of them when
// none does) return, when they agree on the class.
func (cp *jvmClasspath) returnType(sigs []jvmSig, argc int, env jEnv) *jType {
	var fit []jvmSig
	for _, s := range sigs {
		if s.params == argc {
			fit = append(fit, s)
		}
	}
	if len(fit) == 0 {
		fit = sigs
	}
	var out *jType
	for k, s := range fit {
		var t *jType
		if s.sig != "" {
			tparams, i := parseTypeParams(s.sig, 0)
			menv := jEnv{}
			for n, v := range env {
				menv[n] = v
			}
			for _, p := range tparams {
				menv[p.name] = nil // a method's own type parameter is not known
				if p.bound != nil && p.bound.class != "" {
					menv[p.name] = &jType{class: p.bound.class}
				}
			}
			if j := strings.IndexByte(s.sig[i:], ')'); j >= 0 {
				r, _ := parseTypeSig(s.sig, i+j+1)
				t = subst(r, menv)
			}
		} else if s.ret != "" {
			t = &jType{class: s.ret}
		}
		if k == 0 {
			out = t
		} else if t == nil || out == nil || t.class != out.class {
			return nil
		}
	}
	return out
}

// String encodes the type for the Kotlin pass's scopes: "a/B<a/C,?>".
func (t *jType) String() string {
	if t == nil || t.class == "" {
		return ""
	}
	if len(t.args) == 0 {
		return t.class
	}
	parts := make([]string, len(t.args))
	for i, a := range t.args {
		parts[i] = a.String()
		if parts[i] == "" {
			parts[i] = "?"
		}
	}
	return t.class + "<" + strings.Join(parts, ",") + ">"
}

// decodeJType reads String's encoding back.
func decodeJType(s string) *jType {
	t, _ := decodeJTypeAt(s, 0)
	return t
}

func decodeJTypeAt(s string, i int) (*jType, int) {
	start := i
	for i < len(s) && s[i] != '<' && s[i] != ',' && s[i] != '>' {
		i++
	}
	name := s[start:i]
	t := &jType{class: name}
	if name == "?" || name == "" {
		t = nil
	}
	if i < len(s) && s[i] == '<' {
		i++
		for i < len(s) && s[i] != '>' {
			a, j := decodeJTypeAt(s, i)
			if t != nil {
				t.args = append(t.args, a)
			}
			i = j
			if i < len(s) && s[i] == ',' {
				i++
			}
		}
		i++
	}
	return t, i
}

// jtClass: the class of an encoded type.
func jtClass(s string) string {
	if i := strings.IndexByte(s, '<'); i >= 0 {
		return s[:i]
	}
	return s
}
