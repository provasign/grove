package store

import (
	"context"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

func TestFieldCodecRoundTrip(t *testing.T) {
	for _, text := range []string{
		"",
		"short body",
		strings.Repeat("func f() { return g() }\n", 200),           // compresses
		"\x00starts with NUL",                                      // escaped
		"\x00F looks like the marker",                              // escaped, not decompressed
		string([]byte{0x9f, 0x92, 0x96, 0xe2, 0x82}) + "binaryish", // not UTF-8
	} {
		enc := encodeField(text)
		dec, err := decodeField(enc)
		if err != nil || dec != text {
			t.Fatalf("round trip %q: got %q, %v", text[:min(len(text), 20)], dec[:min(len(dec), 20)], err)
		}
		if len(text) > 1000 && len(enc) >= len(text)/2 {
			t.Errorf("repetitive %d-byte text stored in %d bytes", len(text), len(enc))
		}
	}
	if enc := encodeField("plain"); enc != "plain" {
		t.Errorf("short text changed on store: %q", enc)
	}
}

// A symbol's body, docstring and call sites come back byte for byte; an
// older plain row still reads.
func TestCompressedSymbolFieldsReadBack(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	body := strings.Repeat("\treturn helper(a, b) // why\n", 100)
	sym := core.SymbolRecord{ID: "a.go::F@s", FilePath: "a.go", BlobSHA: "s", Language: "go", Kind: core.KindFunction,
		Name: "F", QualifiedName: "F", Docstring: strings.Repeat("F does a thing. ", 40), RawText: body,
		Span: core.LineRange{Start: 1, End: 100}}
	for i := 0; i < 60; i++ {
		sym.CallSites = append(sym.CallSites, core.CallSite{Callee: "helper", Line: i + 2, Col: 9, Argc: 2})
	}
	if err := st.UpsertFile(ctx, "a.go", "s", "go", -1, -1, []core.SymbolRecord{sym}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO symbols (id, file_path, blob_sha, language, kind, name, qualified_name, span_start, span_end, raw_text)
		VALUES ('b.go::G@s','b.go','s','go','function','G','G',1,1,'func G() {}')`); err != nil {
		t.Fatal(err)
	}
	var stored string
	_ = st.db.QueryRowContext(ctx, `SELECT raw_text FROM symbols WHERE id = 'a.go::F@s'`).Scan(&stored)
	if !strings.HasPrefix(stored, fieldMarkDeflate) || len(stored) >= len(body) {
		t.Fatalf("body not stored compressed (%d bytes for %d)", len(stored), len(body))
	}
	got, err := st.AllSymbols(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]core.SymbolRecord{}
	for _, s := range got {
		byID[s.ID] = s
	}
	f := byID["a.go::F@s"]
	if f.RawText != body || f.Docstring != sym.Docstring || len(f.CallSites) != 60 || f.CallSites[59].Line != 61 {
		t.Fatalf("compressed fields did not read back: body=%v doc=%v calls=%d", f.RawText == body, f.Docstring == sym.Docstring, len(f.CallSites))
	}
	if byID["b.go::G@s"].RawText != "func G() {}" {
		t.Fatalf("plain row: %q", byID["b.go::G@s"].RawText)
	}
}
