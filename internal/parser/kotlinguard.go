package parser

import (
	"bytes"
	"context"
	"errors"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/provasign/astkit"
)

// maxKotlinStrings is how deep strings may lie in each other through ${...}
// in a Kotlin file that is parsed. The grammar keeps the open ones in a
// buffer of 1,024 and calls abort() when that is full, which ends the
// process: 3 KB of "${"${"${ did. Written code stays below ten.
const maxKotlinStrings = 200

var errKotlinStrings = errors.New("strings nested too deep for the Kotlin grammar")

// parseTree is how source gets to the parser: what would end the process
// there is refused first.
func parseTree(ctx context.Context, eng *astkit.Engine, key astkit.LanguageKey, src []byte) (*sitter.Tree, error) {
	if key == astkit.LangKotlin && kotlinStringDepth(src) > maxKotlinStrings {
		return nil, errKotlinStrings
	}
	return eng.Parse(ctx, key, src)
}

// kotlinStringDepth is the most strings open at once in src.
func kotlinStringDepth(src []byte) int {
	// Each one in another needs a ${ of its own.
	if n := bytes.Count(src, []byte("${")); n < maxKotlinStrings {
		return n + 1
	}
	// What is open, innermost last: a string ('"', or 't' with three
	// quotes) or a brace in code ('{').
	var open []byte
	strs, most := 0, 0
	push := func(b byte) {
		open = append(open, b)
		if b != '{' {
			strs++
			most = max(most, strs)
		}
	}
	pop := func() {
		if open[len(open)-1] != '{' {
			strs--
		}
		open = open[:len(open)-1]
	}
	at := func(i int, s string) bool { return bytes.HasPrefix(src[i:], []byte(s)) }
	for i := 0; i < len(src); i++ {
		top := byte(0)
		if len(open) > 0 {
			top = open[len(open)-1]
		}
		if top == '"' || top == 't' {
			switch {
			case top == '"' && src[i] == '\\':
				i++
			case at(i, "${"):
				push('{')
				i++
			case top == '"' && src[i] == '"':
				pop()
			case top == 't' && at(i, `"""`):
				i += 2
				for i+1 < len(src) && src[i+1] == '"' {
					i++
				}
				pop()
			}
			continue
		}
		switch {
		case at(i, "//"):
			for i+1 < len(src) && src[i+1] != '\n' {
				i++
			}
		case at(i, "/*"):
			depth := 1
			for i += 2; i < len(src) && depth > 0; i++ {
				if at(i, "/*") {
					depth++
					i++
				} else if at(i, "*/") {
					depth--
					i++
				}
			}
			i--
		case at(i, `"""`):
			push('t')
			i += 2
		case src[i] == '"':
			push('"')
		case src[i] == '{':
			push('{')
		case src[i] == '}' && top == '{':
			pop()
		case src[i] == '\'':
			// A character: one, or an escape. Anything else is no literal.
			if i+2 < len(src) && src[i+1] == '\\' {
				i += 2
				for i+1 < len(src) && src[i] != '\'' && src[i] != '\n' {
					i++
				}
			} else if end := bytes.IndexByte(src[i+1:min(len(src), i+6)], '\''); end > 0 {
				i += end + 1
			}
		}
	}
	return most
}
