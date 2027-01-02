package native

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
)

// readFrom adds the resolver's answer to p, one entry at a time. A large
// repository's answer is close to a gigabyte of text that repeats the same
// file and type names millions of times: read whole and then decoded, it took
// more memory than everything else in the index run together (Elasticsearch:
// 11 GB for the process). Each name is kept once (javacNames). When the
// answer cannot be read to its end, p is left as it was.
func (p *javacPayload) readFrom(r io.Reader, names javacNames) (err error) {
	before := *p
	defer func() {
		if err != nil {
			*p = before
		}
	}()
	dec := json.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	if err := expectDelim(dec, '{'); err != nil {
		return err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		switch key {
		case "files":
			err = addCount(dec, &p.Files)
		case "errors":
			err = addCount(dec, &p.Errors)
		case "calls":
			err = readEntries(dec, &p.Calls, names.ref)
		case "members":
			err = readEntries(dec, &p.Members, names.ref)
		case "decls":
			err = readEntries(dec, &p.Decls, names.decl)
		case "parents":
			err = readEntries(dec, &p.Parents, names.ref)
		case "exts":
			err = readEntries(dec, &p.Exts, names.ref)
		case "inherited":
			err = readEntries(dec, &p.Inherited, nil)
		case "crashed":
			err = readEntries(dec, &p.Crashed, nil)
		case "error":
			var why string
			if err = dec.Decode(&why); err == nil {
				err = fmt.Errorf("javac resolver: %s", why)
			}
		default:
			var skipped json.RawMessage
			err = dec.Decode(&skipped)
		}
		if err != nil {
			return err
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("text after the resolver's answer")
	}
	return nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	t, err := dec.Token()
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	if err == nil && t != want {
		err = fmt.Errorf("%v where %v was expected", t, want)
	}
	return err
}

func addCount(dec *json.Decoder, to *int) error {
	n := 0
	err := dec.Decode(&n)
	*to += n
	return err
}

func readEntries[T any](dec *json.Decoder, to *[]T, share func(*T)) error {
	if err := expectDelim(dec, '['); err != nil {
		return err
	}
	for dec.More() {
		var x T
		if err := dec.Decode(&x); err != nil {
			return err
		}
		if share != nil {
			share(&x)
		}
		*to = append(*to, x)
	}
	return expectDelim(dec, ']')
}

// javacNames holds one copy of each name the resolver's answers repeat.
type javacNames map[string]string

func (n javacNames) one(fields ...*string) {
	for _, f := range fields {
		if *f == "" {
			continue
		}
		kept, ok := n[*f]
		if !ok {
			kept = *f
			n[kept] = kept
		}
		*f = kept
	}
}

func (n javacNames) ref(r *javacRef) {
	n.one(&r.From, &r.FromName, &r.To, &r.ToName, &r.Ext, &r.ExtOwner, &r.ExtPkg, &r.ExtType)
}

func (n javacNames) decl(d *compilerDecl) { n.one(&d.File, &d.Kind, &d.Name, &d.Parent, &d.Base) }
