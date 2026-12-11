package manifest

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func evidenceLines(rs []Resolved) []string {
	var out []string
	for _, r := range rs {
		l := r.Ecosystem + " " + r.Name + "@" + r.Version + " " + r.Evidence + " " + r.Source
		if r.Direct {
			l += " direct"
		}
		if r.Dev {
			l += " dev"
		}
		if r.Asks != "" {
			l += " asks " + r.Asks
		}
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

func unlockedLines(root string) []string {
	var out []string
	for _, u := range UnlockedManifests(root) {
		out = append(out, u.File+": "+u.Reason)
	}
	sort.Strings(out)
	return out
}

// A project installed without a lockfile: npm's hidden lockfile, or the
// package.json files under node_modules (Yarn 1, older npm), give the
// installed packages and which requires which; the unit stays unlocked.
func TestNPMInstalledTree(t *testing.T) {
	const pkg = `{"name":"app","dependencies":{"a":"^1.0.0"},"devDependencies":{"@s/d":"^3.0.0"}}`
	hidden := t.TempDir()
	writeTree(t, hidden, map[string]string{
		"package.json": pkg,
		"node_modules/.package-lock.json": `{"name":"app","lockfileVersion":3,"packages":{
			"node_modules/a":{"version":"1.2.0","dependencies":{"b":"^2.0.0"}},
			"node_modules/b":{"version":"2.1.0"},
			"node_modules/@s/d":{"version":"3.0.1","dev":true}}}`,
	})
	walked := t.TempDir()
	writeTree(t, walked, map[string]string{
		"package.json":                                 pkg,
		"node_modules/a/package.json":                  `{"name":"a","version":"1.2.0","dependencies":{"b":"^2.0.0"}}`,
		"node_modules/b/package.json":                  `{"name":"b","version":"3.0.0"}`,
		"node_modules/a/node_modules/b/package.json":   `{"name":"b","version":"2.1.0"}`,
		"node_modules/@s/d/package.json":               `{"name":"@s/d","version":"3.0.1","dependencies":{"b":"^3.0.0"},"devDependencies":{"zzz":"1"}}`,
		"node_modules/.bin/x":                          "",
		"node_modules/.yarn-integrity":                 "{}",
		"node_modules/a/node_modules/b/lib/index.json": "{}",
	})
	for name, root := range map[string]string{"hidden lockfile": hidden, "node_modules": walked} {
		src := "node_modules/.package-lock.json"
		if root == walked {
			src = "node_modules"
		}
		got := evidenceLines(ScanResolvedRepository(root))
		want := []string{
			"npm @s/d@3.0.1 observed " + src + " direct dev",
			"npm a@1.2.0 observed " + src + " direct",
			"npm b@2.1.0 observed " + src,
		}
		if root == walked {
			want = append(want, "npm b@3.0.0 observed "+src+" dev") // only the dev dependency needs it
		}
		checkLines(t, name, got, want)
		for _, r := range ScanResolvedRepository(root) {
			if r.Note != InstalledNote {
				t.Errorf("%s: %s note %q", name, r.Name, r.Note)
			}
		}
		edges, _ := ScanGraphRepository(root)
		lines := strings.Join(graphLines(edges), "\n")
		for _, e := range []string{"unit:. -> a@1.2.0", "a@1.2.0 -> b@2.1.0"} {
			if !strings.Contains(lines, e) {
				t.Errorf("%s: no edge %q in\n%s", name, e, lines)
			}
		}
		u := unlockedLines(root)
		if len(u) != 1 || !strings.Contains(u[0], "packages are read from "+src+", as installed on this machine") {
			t.Errorf("%s unlocked: %v", name, u)
		}
	}
}

// A node_modules directory kept in the repository (a test fixture) that no
// package manager wrote is not an installed tree; npm before 7 stamps the
// packages it installs.
func TestNPMInstalledTreeNeedsAPackageManager(t *testing.T) {
	fixture := t.TempDir()
	writeTree(t, fixture, map[string]string{
		"package.json":                       `{"name":"app","dependencies":{"a":"^1.0.0"}}`,
		"node_modules/fake-dep/package.json": `{"name":"fake-dep","version":"1.0.0"}`,
	})
	checkLines(t, "fixture", evidenceLines(ScanResolvedRepository(fixture)), []string{"npm a@ declared package.json direct asks ^1.0.0"})
	old := t.TempDir()
	writeTree(t, old, map[string]string{
		"package.json":                `{"name":"app","dependencies":{"a":"^1.0.0"}}`,
		"node_modules/a/package.json": `{"name":"a","version":"1.2.0","_id":"a@1.2.0","_resolved":"https://registry.npmjs.org/a/-/a-1.2.0.tgz"}`,
	})
	checkLines(t, "npm 6", evidenceLines(ScanResolvedRepository(old)), []string{"npm a@1.2.0 observed node_modules direct"})
}

// A build file naming a package the repository itself builds (a module
// its sibling, an example the project), or a Python requirement a
// lockfile above pins, adds nothing; a property in a Maven artifactId
// names no package.
func TestDeclaredOwnAndLockedAbove(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"pyproject.toml":         "[project]\nname = \"Flask\"\nversion = \"1.0\"\ndependencies = [\"click>=8\"]\n",
		"uv.lock":                "version = 1\n[[package]]\nname = \"click\"\nversion = \"8.1.7\"\nsource = { registry = \"https://pypi.org/simple\" }\n[[package]]\nname = \"flask\"\nversion = \"1.0\"\nsource = { editable = \".\" }\ndependencies = [{ name = \"click\" }]\n",
		"docs/requirements.txt":  "click>=8\nsphinx>=7\n",
		"example/pyproject.toml": "[project]\nname = \"tutorial\"\nversion = \"1.0\"\ndependencies = [\"flask\"]\n",
		"api/pom.xml":            `<project><groupId>com.acme</groupId><artifactId>api</artifactId><version>1</version></project>`,
		"impl/pom.xml": `<project><parent><groupId>com.acme</groupId><artifactId>root</artifactId><version>1</version></parent><artifactId>impl</artifactId><dependencies>
			<dependency><groupId>com.acme</groupId><artifactId>api</artifactId><version>${project.version}</version></dependency>
			<dependency><groupId>org.bouncycastle</groupId><artifactId>${bc.artifactId}</artifactId><version>1.78</version></dependency>
			<dependency><groupId>org.slf4j</groupId><artifactId>slf4j-api</artifactId><version>2.0.13</version></dependency></dependencies></project>`,
	})
	var got []string
	for _, l := range evidenceLines(ScanResolvedRepository(root)) {
		if strings.Contains(l, " declared ") {
			got = append(got, l)
		}
	}
	checkLines(t, "named", got, []string{
		"pypi sphinx@ declared docs/requirements.txt direct asks >=7",
		"maven org.slf4j:slf4j-api@2.0.13 declared impl/pom.xml direct asks 2.0.13",
	})
}

// npm-shrinkwrap.json is package-lock.json under another name, and wins.
func TestNPMShrinkwrap(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"package.json": `{"name":"app","dependencies":{"a":"^1.0.0"}}`,
		"npm-shrinkwrap.json": `{"name":"app","lockfileVersion":3,"packages":{"":{"name":"app","dependencies":{"a":"^1.0.0"}},
			"node_modules/a":{"version":"1.2.0"}}}`,
	})
	checkLines(t, "shrinkwrap", evidenceLines(ScanResolvedRepository(root)), []string{"npm a@1.2.0 locked npm-shrinkwrap.json direct"})
	if u := unlockedLines(root); len(u) != 0 {
		t.Errorf("unlocked: %v", u)
	}
}

// A workspace member's own dependency is direct, though the root
// package.json does not name it.
func TestNPMWorkspaceDirect(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"package.json":              `{"name":"mono","workspaces":["packages/*"]}`,
		"packages/web/package.json": `{"name":"web","version":"1.0.0","dependencies":{"a":"^1.0.0"}}`,
		"package-lock.json": `{"name":"mono","lockfileVersion":3,"packages":{"":{"name":"mono","workspaces":["packages/*"]},
			"node_modules/web":{"resolved":"packages/web","link":true},
			"packages/web":{"name":"web","version":"1.0.0","dependencies":{"a":"^1.0.0"}},
			"node_modules/a":{"version":"1.2.0","dependencies":{"b":"^2.0.0"}},
			"node_modules/b":{"version":"2.1.0"}}}`,
	})
	direct := map[string]bool{}
	for _, r := range ScanResolvedRepository(root) {
		if r.Scope == "" {
			direct[r.Name] = r.Direct
		}
	}
	if !direct["a"] || direct["b"] {
		t.Errorf("direct: %v", direct)
	}
}

// Composer's record of what it installed stands in for a missing
// composer.lock; SwiftPM's workspace state for Package.resolved, with the
// checkouts' own manifests giving the edges; Pods/Manifest.lock for
// Podfile.lock.
func TestInstalledComposerSwiftPods(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"php/composer.json": `{"name":"acme/app","require":{"guzzlehttp/guzzle":"^7.0","php":">=8.1"},"require-dev":{"phpunit/phpunit":"^10"}}`,
		"php/vendor/composer/installed.json": `{"packages":[
			{"name":"guzzlehttp/guzzle","version":"7.8.0","require":{"psr/http-client":"^1.0","php":"^7.2"}},
			{"name":"psr/http-client","version":"1.0.3"},
			{"name":"phpunit/phpunit","version":"10.5.0"}],"dev":true,"dev-package-names":["phpunit/phpunit"]}`,
		"ios/Package.swift": `let package = Package(name: "app", dependencies: [.package(url: "https://github.com/vapor/vapor.git", from: "4.99.0")])`,
		"ios/.build/workspace-state.json": `{"object":{"dependencies":[
			{"packageRef":{"identity":"vapor","kind":"remoteSourceControl","location":"https://github.com/vapor/vapor.git"},"state":{"checkoutState":{"revision":"a","version":"4.100.0"}},"subpath":"vapor"},
			{"packageRef":{"identity":"swift-nio","kind":"remoteSourceControl","location":"https://github.com/apple/swift-nio.git"},"state":{"checkoutState":{"revision":"b","version":"2.70.0"}},"subpath":"swift-nio"}]},"version":7}`,
		"ios/.build/checkouts/vapor/Package.swift": `let package = Package(name: "vapor", dependencies: [.package(url: "https://github.com/apple/swift-nio.git", from: "2.60.0")])`,
		"pods/Podfile":            "target 'App' do\n  pod 'AFNetworking', '~> 4.0'\nend\n",
		"pods/Pods/Manifest.lock": "PODS:\n  - AFNetworking (4.0.1)\n\nDEPENDENCIES:\n  - AFNetworking (~> 4.0)\n\nCOCOAPODS: 1.15.2\n",
	})
	checkLines(t, "installed", evidenceLines(ScanResolvedRepository(root)), []string{
		"composer guzzlehttp/guzzle@7.8.0 observed php/vendor/composer/installed.json direct",
		"composer phpunit/phpunit@10.5.0 observed php/vendor/composer/installed.json direct dev",
		"composer psr/http-client@1.0.3 observed php/vendor/composer/installed.json",
		"swift github.com/vapor/vapor@4.100.0 observed ios/.build/workspace-state.json direct",
		"swift github.com/apple/swift-nio@2.70.0 observed ios/.build/workspace-state.json",
		"cocoapods AFNetworking@4.0.1 observed pods/Pods/Manifest.lock direct",
	})
	edges, _ := ScanGraphRepository(root)
	lines := strings.Join(graphLines(edges), "\n")
	for _, e := range []string{"guzzlehttp/guzzle@7.8.0 -> psr/http-client@1.0.3",
		"github.com/vapor/vapor@4.100.0 -> github.com/apple/swift-nio@2.70.0"} {
		if !strings.Contains(lines, e) {
			t.Errorf("no edge %q in\n%s", e, lines)
		}
	}
	checkLines(t, "unlocked", unlockedLines(root), []string{
		"ios/Package.swift: no Package.resolved: its 2 packages are read from ios/.build/workspace-state.json, as installed on this machine",
		"php/composer.json: no composer.lock: its 3 packages are read from php/vendor/composer/installed.json, as installed on this machine",
		"pods/Podfile: no Podfile.lock: its 1 packages are read from pods/Pods/Manifest.lock, as installed on this machine",
	})
}

// packages.config and gradle.lockfile list every package at one version.
func TestPackagesConfigAndGradleLock(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"cs/app.csproj": `<Project><ItemGroup><Reference Include="Newtonsoft.Json"/></ItemGroup></Project>`,
		"cs/packages.config": `<?xml version="1.0"?><packages>
  <package id="Newtonsoft.Json" version="13.0.3" targetFramework="net48" />
  <package id="NUnit" version="3.14.0" targetFramework="net48" developmentDependency="true" />
</packages>`,
		"jvm/build.gradle": "plugins { id 'java' }\n",
		"jvm/gradle.lockfile": "# This is a Gradle generated file for dependency locking.\n" +
			"com.google.guava:guava:33.2.1-jre=compileClasspath,runtimeClasspath\n" +
			"org.junit.jupiter:junit-jupiter:5.10.2=testCompileClasspath,testRuntimeClasspath\nempty=annotationProcessor\n",
	})
	checkLines(t, "lists", evidenceLines(ScanResolvedRepository(root)), []string{
		"nuget Newtonsoft.Json@13.0.3 locked cs/packages.config direct",
		"nuget NUnit@3.14.0 locked cs/packages.config direct dev",
		"maven com.google.guava:guava@33.2.1-jre locked jvm/gradle.lockfile",
		"maven org.junit.jupiter:junit-jupiter@5.10.2 locked jvm/gradle.lockfile dev",
	})
	if u := unlockedLines(root); len(u) != 0 {
		t.Errorf("unlocked: %v", u)
	}
}

// A go.mod for Go below 1.17 names direct requirements only. The vendored
// module list, or the build list the Go pass recorded, holds the rest;
// with neither the module is reported.
func TestGoModulesBeyondGoMod(t *testing.T) {
	const gomod = "module example.com/app\n\ngo 1.16\n\nrequire github.com/gin-gonic/gin v1.7.7\n"
	bare := t.TempDir()
	write(t, filepath.Join(bare, "go.mod"), gomod)
	if u := unlockedLines(bare); len(u) != 1 || !strings.HasPrefix(u[0], "go.mod: written for go 1.16, which lists direct requirements only") {
		t.Errorf("bare: %v", u)
	}

	vendored := t.TempDir()
	write(t, filepath.Join(vendored, "go.mod"), gomod)
	write(t, filepath.Join(vendored, "vendor", "modules.txt"), "# github.com/gin-gonic/gin v1.7.7\n## explicit\ngithub.com/gin-gonic/gin\n"+
		"# github.com/ugorji/go/codec v1.1.7\ngithub.com/ugorji/go/codec\n# gopkg.in/yaml.v2 v2.2.8 => gopkg.in/yaml.v2 v2.4.0\ngopkg.in/yaml.v2\n")
	checkLines(t, "vendored", evidenceLines(ScanResolvedRepository(vendored)), []string{
		"go github.com/gin-gonic/gin@v1.7.7 locked go.mod direct",
		"go github.com/ugorji/go/codec@v1.1.7 locked vendor/modules.txt",
		"go gopkg.in/yaml.v2@v2.4.0 locked vendor/modules.txt",
	})
	if u := unlockedLines(vendored); len(u) != 0 {
		t.Errorf("vendored unlocked: %v", u)
	}

	recorded := t.TempDir()
	write(t, filepath.Join(recorded, "go.mod"), gomod)
	WriteGoModules(recorded, GoModules{Modules: []GoModuleUsed{
		{Path: "github.com/gin-gonic/gin", Version: "v1.7.7"},
		{Path: "github.com/ugorji/go/codec", Version: "v1.1.7", Indirect: true},
		{Path: "example.com/local", Dir: true},
	}})
	checkLines(t, "recorded", evidenceLines(ScanResolvedRepository(recorded)), []string{
		"go github.com/gin-gonic/gin@v1.7.7 locked go.mod direct",
		"go github.com/ugorji/go/codec@v1.1.7 locked go.mod",
	})
	if u := unlockedLines(recorded); len(u) != 0 {
		t.Errorf("recorded unlocked: %v", u)
	}
	WriteGoModules(recorded, GoModules{Problem: "go.mod is not tidy: missing go.sum entry"})
	if u := unlockedLines(recorded); len(u) != 1 || u[0] != "go.mod: go.mod is not tidy: missing go.sum entry" {
		t.Errorf("problem: %v", u)
	}
	WriteGoModules(recorded, GoModules{})
	if _, ok := readGoModules(recorded); ok {
		t.Error("an empty record was kept")
	}
}

// pip-compile's output is a lockfile; a virtual environment's METADATA
// says which distribution requires which.
func TestPipCompiledAndVenvEdges(t *testing.T) {
	compiled := t.TempDir()
	write(t, filepath.Join(compiled, "requirements.txt"), "#\n# This file is autogenerated by pip-compile with Python 3.12\n#\n"+
		"click==8.1.7\n    # via flask\nflask==3.0.3\n    # via -r requirements.in\n")
	checkLines(t, "compiled", evidenceLines(ScanResolvedRepository(compiled)), []string{
		"pypi click@8.1.7 locked requirements.txt", "pypi flask@3.0.3 locked requirements.txt direct"})
	if u := unlockedLines(compiled); len(u) != 0 {
		t.Errorf("compiled unlocked: %v", u)
	}
	if pipCompiled([]byte("flask==3.0.3\nrequests>=2\n")) || pipCompiled([]byte("flask==3.0.3\n")) {
		t.Error("a hand-written requirements.txt read as compiled")
	}

	venv := t.TempDir()
	site := ".venv/lib/python3.12/site-packages/"
	writeTree(t, venv, map[string]string{
		"pyproject.toml":                        "[project]\nname = \"demo\"\ndependencies = [\"flask>=3\"]\n",
		site + "flask-3.0.3.dist-info/METADATA": "Metadata-Version: 2.1\nName: Flask\nVersion: 3.0.3\nRequires-Dist: click>=8.1.3\nRequires-Dist: asgiref>=3.2; extra == 'async'\n\nbody\nRequires-Dist: nothing\n",
		site + "click-8.1.7.dist-info/METADATA": "Metadata-Version: 2.1\nName: click\nVersion: 8.1.7\n",
	})
	edges, _ := ScanGraphRepository(venv)
	checkLines(t, "venv edges", graphLines(edges), []string{"unit:. -> flask@3.0.3", "flask@3.0.3 -> click@8.1.7"})
	if u := unlockedLines(venv); len(u) != 1 || !strings.HasSuffix(u[0], "its 2 packages are read from .venv, as installed on this machine") {
		t.Errorf("venv unlocked: %v", u)
	}
}

// With only a build file, the packages it names are listed with what it
// asks for; a version is given only when the requirement is one version.
func TestDeclaredOnly(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"js/package.json":     `{"name":"app","dependencies":{"express":"^4.19.0","left-pad":"1.3.0","lib":"file:../lib"},"devDependencies":{"jest":"~29.7.0"},"peerDependencies":{"react":">=18"}}`,
		"rs/Cargo.toml":       "[package]\nname = \"demo\"\nversion = \"0.1.0\"\n[dependencies]\nserde = { version = \"1\", features = [\"derive\"] }\nlog = \"=0.4.21\"\n",
		"php/composer.json":   `{"name":"acme/app","require":{"monolog/monolog":"^3.0","php":">=8.1","ext-json":"*"}}`,
		"py/requirements.txt": "flask>=3\nrequests==2.32.3\n",
		"sw/Package.swift":    `let package = Package(name: "app", dependencies: [.package(url: "https://github.com/vapor/vapor.git", exact: "4.99.0")])`,
		"gr/build.gradle":     "dependencies { implementation 'com.google.guava:guava:33.2.1-jre'; testImplementation 'junit:junit:4.13.2' }\n// implementation 'not:this:1'\n",
		"jv/pom.xml": `<project><groupId>com.acme</groupId><artifactId>svc</artifactId><version>1</version><dependencies>
			<dependency><groupId>commons-codec</groupId><artifactId>commons-codec</artifactId><version>1.16.0</version></dependency>
			<dependency><groupId>org.slf4j</groupId><artifactId>slf4j-api</artifactId><version>${slf4j.version}</version></dependency></dependencies></project>`,
	})
	checkLines(t, "declared", evidenceLines(ScanResolvedRepository(root)), []string{
		"npm express@ declared js/package.json direct asks ^4.19.0",
		"npm left-pad@1.3.0 declared js/package.json direct asks 1.3.0",
		"npm jest@ declared js/package.json direct dev asks ~29.7.0",
		"cargo serde@ declared rs/Cargo.toml direct asks 1",
		"cargo log@0.4.21 declared rs/Cargo.toml direct asks =0.4.21",
		"composer monolog/monolog@ declared php/composer.json direct asks ^3.0",
		"pypi flask@ declared py/requirements.txt direct asks >=3",
		"pypi requests@2.32.3 declared py/requirements.txt direct",
		"swift github.com/vapor/vapor@4.99.0 declared sw/Package.swift direct asks exact: \"4.99.0\"",
		"maven com.google.guava:guava@33.2.1-jre declared gr/build.gradle direct asks 33.2.1-jre",
		"maven junit:junit@4.13.2 declared gr/build.gradle direct asks 4.13.2",
		"maven commons-codec:commons-codec@1.16.0 declared jv/pom.xml direct asks 1.16.0",
		"maven org.slf4j:slf4j-api@ declared jv/pom.xml direct asks any version",
	})
	got := unlockedLines(root)
	for _, want := range []string{
		"js/package.json: no package-lock.json, npm-shrinkwrap.json, pnpm-lock.yaml, yarn.lock or bun.lock covers it: the 3 packages it names are listed, the packages they bring in are not",
		"rs/Cargo.toml: no Cargo.lock: the 2 packages it names are listed, the packages they bring in are not",
		"py/requirements.txt: not a lockfile: the 1 package it names is listed, the packages it brings in are not",
	} {
		if !strings.Contains(strings.Join(got, "\n"), want) {
			t.Errorf("no %q in\n%s", want, strings.Join(got, "\n"))
		}
	}
	// A lockfile's packages are not joined by the build file's names.
	write(t, filepath.Join(root, "rs", "Cargo.lock"), "version = 3\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\ndependencies = [\"serde\"]\n\n[[package]]\nname = \"serde\"\nversion = \"1.0.200\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n")
	for _, r := range ScanResolvedRepository(root) {
		if r.Ecosystem == "cargo" && r.Asks != "" {
			t.Errorf("declared beside a lockfile: %+v", r)
		}
	}
}
