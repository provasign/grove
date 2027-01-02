package backend

import (
	"strconv"
	"strings"

	"github.com/provasign/grove/internal/core"
)

// A compiler gives the value of an argument, not where it came from: a
// constant of a withheld file reads like one of the caller's own. Its value is
// therefore kept only where the call itself spells it out. Whether the value,
// or its words, occur elsewhere in admitted files says nothing: the record
// would still tell what the withheld constant holds.

// spelledArguments edits a capability-arg record of one file: a value the call
// does not spell becomes unknown, and a call with nothing left is dropped.
// Origins (a parameter, another call's result) are positions in the caller's
// own file and stay.
func spelledArguments(lines string, source *sourceLines) string {
	var kept []string
	at := 0
	for _, p := range position.FindAllStringIndex(lines, -1) {
		record, place := lines[at:p[0]], strings.TrimSuffix(lines[p[0]:p[1]], ",")
		at = p[1]
		key, values, ok := core.ParseCapabilityArgKey(record)
		if !ok {
			continue
		}
		row, col, _ := strings.Cut(place[1:], ":")
		r, _ := strconv.Atoi(row)
		c, _ := strconv.Atoi(col)
		written := source.arguments(r, c)
		known := false
		for i, v := range values {
			kind, _, _, origin := core.ParseArgOrigin(v)
			if origin && kind != 'n' || i < len(written) && v != "" && spells(written[i], v) {
				known = true
				continue
			}
			values[i] = ""
		}
		if known {
			kept = append(kept, core.CapabilityArgKey(key, values)+place)
		}
	}
	return strings.Join(kept, ",")
}

// spells reports whether the source text of an argument is a literal of value.
func spells(text, value string) bool {
	text = strings.TrimSpace(text)
	// key_size=2048, count: 3. An operator (a == b) leaves no literal.
	if i := strings.IndexAny(text, "=:"); i > 0 && word.FindString(strings.TrimSpace(text[:i])) == strings.TrimSpace(text[:i]) {
		text = strings.TrimSpace(text[i+1:])
	}
	if text == value && (text == "true" || text == "false") {
		return true
	}
	if n := strings.TrimLeft(text, "-"); n != "" && n[0] >= '0' && n[0] <= '9' {
		return word.FindString(strings.NewReplacer(".", "", "-", "", "+", "").Replace(n)) != "" && sameNumber(text, value)
	}
	start := strings.IndexAny(text, "\"'`")
	if start < 0 || start > 2 || strings.Trim(strings.ToLower(text[:start]), "rubfl@") != "" {
		return false
	}
	quote := text[start:][:1]
	if long := strings.Repeat(quote, 3); strings.HasPrefix(text[start:], long) && len(text) >= start+6 {
		quote = long
	}
	body, ok := strings.CutSuffix(text[start+len(quote):], quote)
	if !ok || len(quote) == 1 && closes(body, quote[0]) {
		return false // more than one literal
	}
	if body == value {
		return true
	}
	plain, err := strconv.Unquote(`"` + strings.ReplaceAll(strings.ReplaceAll(body, `\'`, `'`), "\n", `\n`) + `"`)
	return err == nil && plain == value
}

// closes reports an unescaped quote inside the body of a literal.
func closes(body string, quote byte) bool {
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '\\':
			i++
		case quote:
			return true
		}
	}
	return false
}

// sameNumber compares a literal (0x800, 1_000, 2048L) with a decimal value.
func sameNumber(text, value string) bool {
	if text == value {
		return true
	}
	negative := strings.HasPrefix(text, "-")
	text = strings.TrimRight(strings.TrimPrefix(text, "-"), "lLuU")
	n, err := strconv.ParseUint(text, 0, 64)
	if err != nil {
		return false
	}
	got := strconv.FormatUint(n, 10)
	if negative {
		got = "-" + got
	}
	return got == value
}

// sourceLines finds a call's arguments in the text of a file.
type sourceLines struct {
	text   string
	starts []int
}

func newSourceLines(text string) *sourceLines {
	s := &sourceLines{text: text, starts: []int{0}}
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			s.starts = append(s.starts, i+1)
		}
	}
	return s
}

// arguments returns the source text of each argument of the call whose name
// starts at line:col. Columns count bytes or characters by compiler, which
// only moves the start within the name or what stands before it.
func (s *sourceLines) arguments(line, col int) []string {
	if s == nil || line < 1 || line > len(s.starts) || col < 1 {
		return nil
	}
	at := s.starts[line-1] + col - 1
	if at >= len(s.text) {
		return nil
	}
	rest := s.text[at:min(len(s.text), at+1<<14)]
	open := strings.IndexByte(rest, '(')
	// Only the name, its type arguments and blanks may stand before it.
	if open < 0 || strings.ContainsAny(rest[:open], ";{}\"'`=") {
		return nil
	}
	var out []string
	depth, from := 0, open+1
	for i := open; i < len(rest); i++ {
		switch c := rest[i]; c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth--; depth == 0 {
				if text := rest[from:i]; strings.TrimSpace(text) != "" || len(out) > 0 {
					out = append(out, text)
				}
				return out
			}
		case ',':
			if depth == 1 {
				out = append(out, rest[from:i])
				from = i + 1
			}
		case '"', '\'', '`':
			end := literalEnd(rest, i)
			if end < 0 {
				return nil
			}
			i = end
		case '/':
			// A comment can hold anything, a literal included.
			if strings.HasPrefix(rest[i:], "//") || strings.HasPrefix(rest[i:], "/*") {
				return nil
			}
		}
	}
	return nil
}

// literalEnd is the place of the quote that closes the literal opened at i.
func literalEnd(s string, i int) int {
	if long := strings.Repeat(s[i:i+1], 3); strings.HasPrefix(s[i:], long) {
		if n := strings.Index(s[i+3:], long); n >= 0 {
			return i + 3 + n + 2
		}
		return -1
	}
	for j := i + 1; j < len(s); j++ {
		switch {
		case s[j] == '\\' && s[i] != '`':
			j++
		case s[j] == s[i]:
			return j
		case s[j] == '\n' && s[i] != '`':
			return -1
		}
	}
	return -1
}
