package store

import (
	"bytes"
	"compress/flate"
	"io"
	"strings"
	"sync"
)

// Symbol bodies, docstrings and call-site lists are most of the symbols
// table (prism: raw_text 9 MB, call_sites 3, docstring 3 of 19 MB). They are
// stored deflated when that is smaller (IDX-03, 2026-11-28). The stored text
// stays exact: Prism shows what was indexed even after the file changed, so
// bodies are not re-read from the working tree.
//
// A stored value is one of:
//   - plain text (never starts with NUL): stored as is, as every older row;
//   - "\x00F" + deflate stream: compressed;
//   - "\x00R" + text: a text that itself starts with NUL, escaped.
const (
	fieldCompressMin = 256 // shorter values rarely shrink by enough to matter
	fieldMarkDeflate = "\x00F"
	fieldMarkRaw     = "\x00R"
)

var flateWriters = sync.Pool{New: func() any {
	w, _ := flate.NewWriter(nil, 5)
	return w
}}

// encodeField returns the value to store for text.
func encodeField(text string) string {
	if len(text) >= fieldCompressMin {
		var buf bytes.Buffer
		buf.WriteString(fieldMarkDeflate)
		w := flateWriters.Get().(*flate.Writer)
		w.Reset(&buf)
		_, err := w.Write([]byte(text))
		if err == nil {
			err = w.Close()
		}
		flateWriters.Put(w)
		if err == nil && buf.Len() < len(text) {
			return buf.String()
		}
	}
	if strings.HasPrefix(text, "\x00") {
		return fieldMarkRaw + text
	}
	return text
}

// decodeField returns the text a stored value holds.
func decodeField(stored string) (string, error) {
	switch {
	case strings.HasPrefix(stored, fieldMarkDeflate):
		r := flate.NewReader(strings.NewReader(stored[len(fieldMarkDeflate):]))
		defer r.Close()
		var out strings.Builder
		out.Grow(4 * len(stored))
		if _, err := io.Copy(&out, r); err != nil {
			return "", err
		}
		return out.String(), nil
	case strings.HasPrefix(stored, fieldMarkRaw):
		return stored[len(fieldMarkRaw):], nil
	}
	return stored, nil
}
