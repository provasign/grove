package manifest

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"github.com/provasign/grove/internal/regular"
	"io"
	"strings"
	"unicode/utf16"
)

// readFile reads a build file as UTF-8, whatever its first bytes say it is:
// Windows tools write a byte order mark, which no parser here takes, and
// `pip freeze > requirements.txt` in PowerShell writes UTF-16.
func readFile(name string) ([]byte, error) {
	data, err := regular.Read(name)
	return asUTF8(data), err
}

func asUTF8(data []byte) []byte {
	if rest, ok := bytes.CutPrefix(data, []byte("\xef\xbb\xbf")); ok {
		return rest
	}
	little := bytes.HasPrefix(data, []byte("\xff\xfe"))
	if !little && !bytes.HasPrefix(data, []byte("\xfe\xff")) || len(data)%2 != 0 {
		return data
	}
	units := make([]uint16, 0, len(data)/2)
	for i := 2; i < len(data); i += 2 {
		if little {
			units = append(units, uint16(data[i])|uint16(data[i+1])<<8)
		} else {
			units = append(units, uint16(data[i])<<8|uint16(data[i+1]))
		}
	}
	return []byte(string(utf16.Decode(units)))
}

// readXML is xml.Unmarshal for the encodings a pom.xml is written in.
func readXML(data []byte, v any) error {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.CharsetReader = func(charset string, in io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "utf-8", "utf8", "us-ascii", "ascii", "utf-16", "utf-16le", "utf-16be": // readFile has made it UTF-8
			return in, nil
		case "iso-8859-1", "latin1", "latin-1", "iso-8859-15", "windows-1252", "cp1252":
			// One byte each, and the names, versions and marks of a build file
			// are ASCII in all of them.
			b, err := io.ReadAll(in)
			if err != nil {
				return nil, err
			}
			r := make([]rune, len(b))
			for i, c := range b {
				r[i] = rune(c)
			}
			return strings.NewReader(string(r)), nil
		}
		return nil, fmt.Errorf("encoding %q is not read", charset)
	}
	return d.Decode(v)
}
