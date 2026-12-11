package manifest

import (
	"reflect"
	"strings"
	"testing"
)

const cratesIO = `source = "registry+https://github.com/rust-lang/crates.io-index"`

// A lockfile older than its build file: what the build file names and the
// lockfile does not hold is listed as the build file asks for it, and the
// build file is named as not covered.
func TestLockDoesNotMatchBuildFile(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"npm/package.json": `{"dependencies":{"a":"^1","b":"^2","c":"^3","w":"workspace:*"},"devDependencies":{"d":"^4"}}`,
		"npm/package-lock.json": `{"lockfileVersion":3,"packages":{"":{"dependencies":{"a":"^1","c":"^2"}},
			"node_modules/a":{"version":"1.0.0"},"node_modules/c":{"version":"2.0.0"}}}`,
		"pn/package.json": `{"dependencies":{"a":"^1","b":"^2"}}`,
		"pn/pnpm-lock.yaml": "lockfileVersion: '9.0'\n\nimporters:\n\n  .:\n    dependencies:\n      a:\n        specifier: ^1\n        version: 1.0.0\n\n" +
			"packages:\n\n  a@1.0.0:\n    resolution: {integrity: sha512-x}\n\nsnapshots:\n\n  a@1.0.0: {}\n",
		"ya/package.json":   `{"dependencies":{"a":"^1","b":"^2","c":"^3"}}`,
		"ya/yarn.lock":      "# yarn lockfile v1\n\na@^1:\n  version \"1.0.0\"\n\nc@^2:\n  version \"2.0.0\"\n",
		"rs/Cargo.toml":     "[package]\nname = \"demo\"\n[dependencies]\nserde = \"1\"\nlog = { version = \"0.4\", features = [\n  \"std\",\n], optional = true }\n[dev-dependencies]\nrand = \"0.8\"\n",
		"rs/Cargo.lock":     "version = 3\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\ndependencies = [\"serde\"]\n\n[[package]]\nname = \"serde\"\nversion = \"1.0.200\"\n" + cratesIO + "\n",
		"php/composer.json": `{"require":{"php":">=8","monolog/monolog":"^3","psr/log-implementation":"*","acme/new":"^1"}}`,
		"php/composer.lock": `{"packages":[{"name":"monolog/monolog","version":"3.5.0","provide":{"psr/log-implementation":"3.0.0"}}],"packages-dev":[]}`,
		"py/pyproject.toml": "[project]\nname = \"demo\"\ndependencies = [\n  \"requests>=2\", \"rich[jupyter]>=13,<15\"]\n\n[project.urls]\nHomepage = \"https://example.org\"\n",
		"py/uv.lock":        "version = 1\n\n[[package]]\nname = \"requests\"\nversion = \"2.32.3\"\nsource = { registry = \"https://pypi.org/simple\" }\n",
	})
	var got []string
	for _, l := range evidenceLines(ScanResolvedRepository(root)) {
		if strings.Contains(l, " declared ") {
			got = append(got, l)
		}
	}
	checkLines(t, "named, not locked", got, []string{
		"cargo log@ declared rs/Cargo.toml direct asks 0.4",
		"cargo rand@ declared rs/Cargo.toml direct dev asks 0.8",
		"composer acme/new@ declared php/composer.json direct asks ^1",
		"npm b@ declared npm/package.json direct asks ^2",
		"npm d@ declared npm/package.json direct dev asks ^4",
		"npm b@ declared pn/package.json direct asks ^2",
		"npm b@ declared ya/package.json direct asks ^2",
		"pypi rich@ declared py/pyproject.toml direct asks >=13,<15",
	})
	checkLines(t, "not covered", unlockedLines(root), []string{
		"npm/package.json: asks for 1 package in a range package-lock.json did not record (c ^3, was ^2): the lockfile does not match the build file, and a build may use other versions than the ones listed",
		"ya/package.json: asks for 1 package in a range yarn.lock did not record (c ^3): the lockfile does not match the build file, and a build may use other versions than the ones listed",
		"npm/package.json: names 2 packages package-lock.json does not hold (b, d): the lockfile does not match the build file; they are listed, what they bring in is not",
		"php/composer.json: names 1 package composer.lock does not hold (acme/new): the lockfile does not match the build file; the package is listed, what it brings in is not",
		"pn/package.json: names 1 package pnpm-lock.yaml does not hold (b): the lockfile does not match the build file; the package is listed, what it brings in is not",
		"py/pyproject.toml: names 1 package uv.lock does not hold (rich): the lockfile does not match the build file; the package is listed, what it brings in is not",
		"rs/Cargo.toml: names 2 packages Cargo.lock does not hold (log, rand): the lockfile does not match the build file; they are listed, what they bring in is not",
		"ya/package.json: names 1 package yarn.lock does not hold (b): the lockfile does not match the build file; the package is listed, what it brings in is not",
	})
}

// A lockfile cut short still reads as a shorter list: the packages it
// names and does not hold show it. One that cannot be read is named.
func TestLockDamaged(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"rs/Cargo.toml":   "[package]\nname = \"demo\"\n[dependencies]\nserde = \"1\"\n",
		"rs/Cargo.lock":   "version = 3\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\ndependencies = [\"serde\"]\n\n[[package]]\nname = \"serde\"\nversion = \"1.0.200\"\n" + cratesIO + "\ndependencies = [\n \"serde_derive\",\n]\n",
		"ya/package.json": `{"dependencies":{"a":"^1"}}`,
		"ya/yarn.lock":    "# yarn lockfile v1\n\na@^1:\n  version \"1.0.0\"\n  dependencies:\n    b \"^2\"\n",
		"pn/package.json": `{"dependencies":{"a":"^1"}}`,
		"pn/pnpm-lock.yaml": "lockfileVersion: '9.0'\n\nimporters:\n\n  .:\n    dependencies:\n      a:\n        specifier: ^1\n        version: 1.0.0\n\n" +
			"packages:\n\n  a@1.0.0:\n    resolution: {integrity: sha512-x}\n\nsnapshots:\n\n  a@1.0.0:\n    dependencies:\n      b: 2.0.0\n",
		"py/pyproject.toml":     "[project]\nname = \"demo\"\ndependencies = [\"requests\"]\n",
		"py/uv.lock":            "version = 1\n\n[[package]]\nname = \"requests\"\nversion = \"2.32.3\"\ndependencies = [\n    { name = \"urllib3\" },\n]\n",
		"py2/pyproject.toml":    "[project]\nname = \"demo2\"\ndependencies = [\"requests\"]\n",
		"py2/uv.lock":           "version = 1\n\n[[package]]\nname = \"requests\"\nversion = \"2.32.3\"\nsdist = { url = \"https://files.python",
		"npm/package.json":      `{"dependencies":{"a":"^1"}}`,
		"npm/package-lock.json": `{"lockfileVersion":3,"packages":{"":{"dependencies":{"a":"^1"}},"node_modules/a":{"vers`,
		"go/go.mod":             "module example.org/m\n\ngo 1.22\n\nrequire (\n\tgithub.com/a/b v1.0.0\n",
	})
	checkLines(t, "damaged", unlockedLines(root), []string{
		"go/go.mod: not readable: the modules it requires are not listed",
		"npm/package-lock.json: not readable: it is damaged or cut short, and the packages it holds are not listed",
		"npm/package.json: package-lock.json is not readable: the 1 package it names is listed, the packages it brings in are not",
		"pn/pnpm-lock.yaml: names 1 package it does not hold (b@2.0.0): it is damaged or cut short, and packages may be missing",
		"py/uv.lock: names 1 package it does not hold (urllib3): it is damaged or cut short, and packages may be missing",
		"py2/uv.lock: not readable: it is damaged or cut short, and the packages it holds are not listed",
		"rs/Cargo.lock: names 1 package it does not hold (serde_derive): it is damaged or cut short, and packages may be missing",
		"ya/yarn.lock: names 1 package it does not hold (b@^2): it is damaged or cut short, and packages may be missing",
	})
}

// A package manager that is not read is named once per directory, by its
// lockfile when there is one.
func TestUnreadBuildFiles(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod":                    "module example.org/m\n\ngo 1.22\n",
		"Gemfile":                   "source 'https://rubygems.org'\ngem 'rake'\n",
		"Gemfile.lock":              "GEM\n  specs:\n    rake (13.0.6)\n",
		".config/dotnet-tools.json": `{"tools":{}}`,
		"app/pubspec.yaml":          "name: app\n",
		"docs/readme.md":            "x",
	})
	checkLines(t, "not read", unlockedLines(root), []string{
		".config/dotnet-tools.json: .NET tools are not read: the packages it names are not listed",
		"Gemfile.lock: Ruby gems are not read: the packages it names are not listed",
		"app/pubspec.yaml: Dart and Flutter packages are not read: the packages it names are not listed",
	})
}

func TestTomlArrayItems(t *testing.T) {
	for _, c := range []struct {
		line   string
		items  []string
		closed bool
	}{
		{`"a>=1", "rich[jupyter]>=13,<15"]`, []string{"a>=1", "rich[jupyter]>=13,<15"}, true},
		{`"a>=1", # "b"`, []string{"a>=1"}, false},
		{`]`, nil, true},
		{`'x'`, []string{"x"}, false},
	} {
		items, closed := tomlArrayItems(c.line)
		if !reflect.DeepEqual(items, c.items) || closed != c.closed {
			t.Errorf("%q: %v %v, want %v %v", c.line, items, closed, c.items, c.closed)
		}
	}
}
