package manifest

import (
	"encoding/binary"
	"errors"
	"github.com/provasign/grove/internal/regular"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DotnetType is one public top-level type an assembly declares.
type DotnetType struct {
	Namespace string
	Name      string // without the generic arity suffix ("List`1" is "List")
}

var errNotDotnet = errors.New("not a .NET assembly")

// AssemblyPublicTypes reads the public top-level types of a .NET assembly
// from its metadata (ECMA-335 TypeDef table). Nothing is loaded or run.
func AssemblyPublicTypes(path string) ([]DotnetType, error) {
	b, err := regular.Read(path)
	if err != nil {
		return nil, err
	}
	return assemblyPublicTypes(b)
}

func assemblyPublicTypes(b []byte) (types []DotnetType, err error) {
	// The file says where its own tables are; one that is cut short or made
	// for the purpose leads outside of it.
	defer func() {
		if recover() != nil {
			types, err = nil, errNotDotnet
		}
	}()
	u16 := func(o int) int {
		if o < 0 || o+2 > len(b) {
			return -1
		}
		return int(binary.LittleEndian.Uint16(b[o:]))
	}
	u32 := func(o int) int {
		if o < 0 || o+4 > len(b) {
			return -1
		}
		return int(binary.LittleEndian.Uint32(b[o:]))
	}
	if len(b) < 0x40 || b[0] != 'M' || b[1] != 'Z' {
		return nil, errNotDotnet
	}
	pe := u32(0x3c)
	if pe < 0 || pe+24 > len(b) || string(b[pe:pe+4]) != "PE\x00\x00" {
		return nil, errNotDotnet
	}
	coff := pe + 4
	sections, optSize := u16(coff+2), u16(coff+16)
	opt := coff + 20
	var dirs int
	switch u16(opt) {
	case 0x10b:
		dirs = opt + 96
	case 0x20b:
		dirs = opt + 112
	default:
		return nil, errNotDotnet
	}
	cliRVA := u32(dirs + 14*8)
	if cliRVA <= 0 {
		return nil, errNotDotnet
	}
	secTable := opt + optSize
	offset := func(rva int) int {
		for i := 0; i < sections; i++ {
			s := secTable + i*40
			va, vsize, raw, rawSize := u32(s+12), u32(s+8), u32(s+20), u32(s+16)
			if vsize < rawSize {
				vsize = rawSize
			}
			if va >= 0 && rva >= va && rva < va+vsize {
				return rva - va + raw
			}
		}
		return -1
	}
	cli := offset(cliRVA)
	md := offset(u32(cli + 8))
	if cli < 0 || md < 0 || u32(md) != 0x424A5342 {
		return nil, errNotDotnet
	}
	verLen := u32(md + 12)
	p := md + 16 + verLen + 2 // flags
	nStreams := u16(p)
	p += 2
	var tables, strs, strsSize int = -1, -1, 0
	for i := 0; i < nStreams && p > 0 && p < len(b); i++ {
		off, size := u32(p), u32(p+4)
		end := p + 8
		for end < len(b) && b[end] != 0 {
			end++
		}
		name := string(b[p+8 : end])
		p = (end + 1 + 3) &^ 3
		switch name {
		case "#~", "#-":
			tables = md + off
		case "#Strings":
			strs, strsSize = md+off, size
		}
	}
	if tables < 0 || strs < 0 {
		return nil, errNotDotnet
	}
	heap := int(b[tables+6])
	valid := binary.LittleEndian.Uint64(b[tables+8:])
	rows := make([]int, 64)
	q := tables + 24
	for i := 0; i < 64; i++ {
		if valid&(1<<uint(i)) != 0 {
			rows[i] = u32(q)
			q += 4
		}
	}
	if heap&0x40 != 0 {
		q += 4 // extra data
	}
	strIdx, guidIdx := 2, 2
	if heap&0x01 != 0 {
		strIdx = 4
	}
	if heap&0x02 != 0 {
		guidIdx = 4
	}
	coded := func(bits int, tabs ...int) int {
		max := 0
		for _, t := range tabs {
			if rows[t] > max {
				max = rows[t]
			}
		}
		if max < 1<<(16-bits) {
			return 2
		}
		return 4
	}
	simple := func(t int) int {
		if rows[t] < 1<<16 {
			return 2
		}
		return 4
	}
	moduleRow := 2 + strIdx + 3*guidIdx
	typeRefRow := coded(2, 0x00, 0x1A, 0x23, 0x01) + 2*strIdx
	typeDefRow := 4 + 2*strIdx + coded(2, 0x02, 0x01, 0x1B) + simple(0x04) + simple(0x06)
	at := q + rows[0x00]*moduleRow + rows[0x01]*typeRefRow
	str := func(idx int) string {
		if idx < 0 || idx >= strsSize {
			return ""
		}
		s := strs + idx
		e := s
		for e < len(b) && b[e] != 0 {
			e++
		}
		return string(b[s:e])
	}
	readIdx := func(o, size int) int {
		if size == 2 {
			return u16(o)
		}
		return u32(o)
	}
	var out []DotnetType
	for i := 0; i < rows[0x02]; i++ {
		r := at + i*typeDefRow
		if r+typeDefRow > len(b) {
			return out, errors.New("truncated TypeDef table")
		}
		flags := u32(r)
		if flags&0x7 != 1 { // public, top-level
			continue
		}
		name := str(readIdx(r+4, strIdx))
		ns := str(readIdx(r+4+strIdx, strIdx))
		if name == "" || ns == "" || strings.HasPrefix(name, "<") {
			continue
		}
		if i := strings.IndexByte(name, '`'); i > 0 {
			name = name[:i]
		}
		out = append(out, DotnetType{Namespace: ns, Name: name})
	}
	return out, nil
}

// NuGetPackagesDir is the NuGet global packages folder: $NUGET_PACKAGES,
// else ~/.nuget/packages.
func NuGetPackagesDir() string {
	if d := os.Getenv("NUGET_PACKAGES"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".nuget", "packages")
}

// oneElement reports a name that stays in the directory it is joined to.
func oneElement(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\:\x00")
}

// NuGetAssemblies lists the assemblies of a restored package: its
// lib/<framework>/ and ref/<framework>/ DLLs, satellite resource assemblies
// left out. The exact version's folder, else (no version, a range, or not
// restored at that version) the highest restored one; "" with no folder.
func NuGetAssemblies(name, version string) (dir string, dlls []string) {
	// Both come from the project's files, and each is one folder's name.
	if !oneElement(name) || version != "" && !oneElement(version) {
		return "", nil
	}
	base := filepath.Join(NuGetPackagesDir(), strings.ToLower(name))
	dir = filepath.Join(base, strings.ToLower(version))
	if st, err := os.Stat(dir); version == "" || err != nil || !st.IsDir() {
		entries, err := os.ReadDir(base)
		if err != nil {
			return "", nil
		}
		var versions []string
		for _, e := range entries {
			if e.IsDir() {
				versions = append(versions, e.Name())
			}
		}
		if len(versions) == 0 {
			return "", nil
		}
		sort.Slice(versions, func(i, j int) bool { return compareLooseVersions(versions[i], versions[j]) < 0 })
		dir = filepath.Join(base, versions[len(versions)-1])
	}
	for _, sub := range []string{"lib", "ref"} {
		matches, _ := filepath.Glob(filepath.Join(dir, sub, "*", "*.dll"))
		for _, m := range matches {
			if !strings.HasSuffix(strings.ToLower(m), ".resources.dll") {
				dlls = append(dlls, m)
			}
		}
	}
	sort.Strings(dlls)
	return dir, dlls
}

// NuGetNamespaces maps each namespace the restored package's assemblies
// declare public types in to those type names.
func NuGetNamespaces(name, version string) map[string]map[string]bool {
	_, dlls := NuGetAssemblies(name, version)
	if len(dlls) == 0 {
		return nil
	}
	out := map[string]map[string]bool{}
	for _, d := range dlls {
		types, _ := AssemblyPublicTypes(d)
		for _, t := range types {
			if out[t.Namespace] == nil {
				out[t.Namespace] = map[string]bool{}
			}
			out[t.Namespace][t.Name] = true
		}
	}
	return out
}

// compareLooseVersions orders dotted versions numerically where it can
// ("4.11.0" after "4.9.0"); a prerelease sorts before its release.
func compareLooseVersions(a, b string) int {
	ac, apre, _ := strings.Cut(a, "-")
	bc, bpre, _ := strings.Cut(b, "-")
	as, bs := strings.Split(ac, "."), strings.Split(bc, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y string
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		if len(x) != len(y) && x != "" && y != "" && isDigits(x) && isDigits(y) {
			if len(x) < len(y) {
				return -1
			}
			return 1
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	switch {
	case apre == bpre:
		return 0
	case apre == "":
		return 1
	case bpre == "":
		return -1
	case apre < bpre:
		return -1
	}
	return 1
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
