package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/regular"
)

// conceal removes what the compilers learned from hidden files only.
// Endpoints are filtered by file, but a record on an admitted function can
// name the type of a value it got from a hidden one, or hold a constant
// declared there. A word of a hidden file that no admitted file contains
// must not appear in any record.
func (p *NativePass) conceal(ctx context.Context, root string, files, hidden []string) error {
	if len(hidden) == 0 {
		return ctx.Err()
	}
	// written holds the words of hidden files, secret those no admitted file has.
	written, secret, public := map[string]bool{}, map[string]bool{}, map[string]bool{}
	use := func(w string) { written[w], secret[w] = true, true }
	for _, f := range hidden {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := regular.Read(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil && !errors.Is(err, fs.ErrPermission) { // closed to the compilers as well
			return err
		}
		eachWord(f, use)
		eachWord(string(data), use)
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := regular.Read(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			return err
		}
		eachWord(f, func(w string) { public[w] = true })
		eachWord(string(data), func(w string) { public[w] = true })
	}
	for w := range public {
		delete(secret, w)
	}
	// Records are joined by these names (a function stored into a field,
	// a call through that field), so a name gets a stand-in, the same one in
	// every record. Numbers follow the order of use and say nothing.
	standIn := map[string]string{}
	rename := func(w string) string {
		if !secret[w] {
			return w
		}
		if standIn[w] == "" {
			standIn[w] = "_withheld" + strconv.Itoa(len(standIn)+1)
		}
		return standIn[w]
	}
	sources := map[string]*sourceLines{}
	for i := range p.edges {
		if e := &p.edges[i]; e.Type == core.EdgeCapabilityArg {
			file, _, _ := strings.Cut(e.From, "::")
			if sources[file] == nil {
				data, err := regular.Read(filepath.Join(root, filepath.FromSlash(file)))
				if err != nil {
					return err
				}
				sources[file] = newSourceLines(string(data))
			}
			e.Lines = spelledArguments(e.Lines, sources[file])
		}
	}
	p.edges = slices.DeleteFunc(p.edges, func(e Edge) bool {
		switch e.Type {
		// These hold values, which a stand-in would turn into a wrong answer.
		case core.EdgeCapabilityArg:
			return e.Lines == ""
		case core.EdgeInheritedMapping:
			return mentions(e.Lines, secret) || declaredIn(e.Lines, written)
		}
		return false
	})
	for i := range p.edges {
		// The lines of any other edge are bare positions.
		if e := &p.edges[i]; core.IsMarkerEdge(e.Type) {
			e.Lines = outsidePositions(e.Lines, func(s string) string {
				args := ""
				if e.Type == core.EdgeCapabilityArg {
					// Spelled by the call, and encoded: %01s is no word.
					if n := strings.IndexByte(s, '='); n >= 0 {
						s, args = s[:n], s[n:]
					}
				}
				return word.ReplaceAllStringFunc(s, func(w string) string {
					if strings.Trim(w, "0123456789") == "" {
						return w // where an unnamed function stands: <anonymous@98:41>
					}
					return rename(w)
				}) + args
			})
		}
	}
	// The parser did not see these: their text comes from the compiler, with
	// inferred types and the values of constants. Their names are in the
	// admitted file that declares them.
	edit := func(s string) string { return word.ReplaceAllStringFunc(s, rename) }
	for i := range p.Declared {
		d := &p.Declared[i]
		if !valuesIn(d.Signature, d.RawText) {
			d.Signature, _, _ = strings.Cut(d.RawText, "\n")
		}
		d.Signature, d.Docstring, d.RawText = edit(d.Signature), edit(d.Docstring), edit(d.RawText)
		for _, list := range []*[]string{&d.Modifiers, &d.TypeParameters, &d.Annotations} {
			*list = slices.Clone(*list)
			for j := range *list {
				(*list)[j] = edit((*list)[j])
			}
		}
	}
	return nil
}

// declaredIn: a hidden file may declare the supertype the mappings come from.
// They are then its values, which can be folded from constants and have no word
// in common with any file. Going by the name alone also drops mappings of a
// library's type that a hidden file merely uses.
func declaredIn(lines string, written map[string]bool) bool {
	var mappings []core.InheritedMapping
	if json.Unmarshal([]byte(lines), &mappings) != nil {
		return true
	}
	return slices.ContainsFunc(mappings, func(m core.InheritedMapping) bool {
		return written[m.Owner[strings.LastIndexAny(m.Owner, ".$")+1:]]
	})
}

var word = regexp.MustCompile(`[\p{L}\p{N}_$]+`)

var position = regexp.MustCompile(`@\d+:\d+(,|$)`)

// outsidePositions edits a record but for its line and column numbers.
func outsidePositions(lines string, edit func(string) string) string {
	var out strings.Builder
	at := 0
	for _, p := range position.FindAllStringIndex(lines, -1) {
		out.WriteString(edit(lines[at:p[0]]) + lines[p[0]:p[1]])
		at = p[1]
	}
	return out.String() + edit(lines[at:])
}

// valuesIn: every number and quoted text of a signature is in the source of
// its declaration. Others are values the compiler worked out.
func valuesIn(signature, source string) bool {
	for _, v := range signatureValue.FindAllString(signature, -1) {
		if !strings.Contains(source, strings.Trim(v, "\"'`")) {
			return false
		}
	}
	return true
}

var signatureValue = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'|`[^`]*`|\\b[0-9][\\w.]*")

func mentions(text string, secret map[string]bool) bool {
	found := false
	outsidePositions(text, func(s string) string {
		eachWord(s, func(w string) { found = found || secret[w] })
		return s
	})
	return found
}

// eachWord is word over a whole file, without the cost of a regexp.
func eachWord(text string, use func(string)) {
	start := -1
	for i, c := range text {
		if c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c > 127 && (unicode.IsLetter(c) || unicode.IsNumber(c)) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			use(text[start:i])
			start = -1
		}
	}
	if start >= 0 {
		use(text[start:])
	}
}
