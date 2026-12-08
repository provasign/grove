package grove

import (
	"context"
	"sort"
	"testing"

	"github.com/provasign/grove/internal/store"
)

// The key a consumer records for a call through an import is one of the
// keys the library's own declaration gives (KeysFor), for each language
// recorded import-scoped.
func TestImportScopedKeysMatchDeclarations(t *testing.T) {
	lib, app := t.TempDir(), t.TempDir()
	writeTree(t, lib, map[string]string{
		"Cargo.toml":    "[package]\nname = \"my-lib\"\nversion = \"0.1.0\"\n",
		"src/lib.rs":    "pub mod client;\npub use client::Client;\n",
		"src/client.rs": "pub struct Client;\n\nimpl Client {\n    pub fn new() -> Self { Client }\n}\n\npub fn connect() {}\n",
		"lib/Box.kt":    "package com.acme.lib\n\nclass Box {\n  fun open() {}\n}\n\nfun helper() {}\n",
		"php/Box.php":   "<?php\nnamespace Acme\\Lib;\n\nclass Box {\n  public function __construct() {}\n  public static function open() {}\n}\n",
		"cs/Box.cs":     "namespace Acme.Lib {\n  public class Box {\n    public static void Open() {}\n  }\n}\n",
	})
	writeTree(t, app, map[string]string{
		"src/main.rs": "use my_lib::Client;\nuse my_lib::client;\n\nfn main() {\n    Client::new();\n    client::connect();\n}\n",
		"src/App.kt":  "package com.acme.app\n\nimport com.acme.lib.Box\nimport com.acme.lib.helper\n\nfun run() {\n  Box().open()\n  helper()\n}\n",
		"src/app.php": "<?php\nnamespace Acme\\App;\n\nuse Acme\\Lib\\Box;\n\nfunction run() {\n  new Box();\n  Box::open();\n}\n",
		"src/App.cs":  "using Acme.Lib;\n\nnamespace Acme.App {\n  class App {\n    void Run() { Box.Open(); }\n  }\n}\n",
	})
	indexRepo(t, lib)
	indexRepo(t, app)
	ctx := context.Background()
	st, err := store.Open(lib)
	if err != nil {
		t.Fatal(err)
	}
	syms, _ := st.AllSymbols(ctx)
	st.Close()
	declared := map[string]bool{}
	for _, s := range syms {
		for _, k := range KeysFor(lib, s.Language, string(s.Kind), s.FilePath, s.QualifiedName) {
			declared[k] = true
		}
	}
	r, err := OpenReader(app)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	refs, err := r.AllExternalRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recorded := map[string]bool{}
	for _, x := range refs {
		recorded[x.Key] = true
	}
	want := []string{"rs:my_lib#Client::new", "rs:my_lib#client::connect", "jvm:com.acme.lib#Box.open", "jvm:com.acme.lib#helper",
		"php:Acme\\Lib#Box.__construct", "php:Acme\\Lib#Box.open", "cs:Acme.Lib#Box.Open"}
	for _, k := range want {
		if !recorded[k] {
			t.Errorf("consumer did not record %s", k)
		}
		if !declared[k] {
			var all []string
			for d := range declared {
				all = append(all, d)
			}
			sort.Strings(all)
			t.Errorf("no declaration gives %s (declared: %v)", k, all)
		}
	}
}
