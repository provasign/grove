package manifest

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// resolvedLines is the repository's view as "ecosystem name version
// evidence [direct] [dev] [local] [| note]", sorted; "-" for no version.
func resolvedLines(rs []Resolved) []string {
	var out []string
	for _, r := range rs {
		version := r.Version
		if version == "" {
			version = "-"
		}
		l := r.Ecosystem + " " + r.Name + " " + version + " " + r.Evidence
		if r.Direct {
			l += " direct"
		}
		if r.Dev {
			l += " dev"
		}
		if r.Local {
			l += " local"
		}
		if r.Note != "" {
			l += " | " + r.Note
		}
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

func checkLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n%s\nwant:\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func graphLines(edges []GraphEdge) []string {
	var out []string
	name := func(n GraphNode) string {
		if n.Unit != "" {
			return "unit:" + n.Unit
		}
		return n.Name + "@" + n.Version
	}
	for _, e := range edges {
		l := name(e.From) + " -> " + name(e.To)
		if e.Kind != "" {
			l += " (" + e.Kind + ")"
		}
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// Package.resolved in its two formats, beside Package.swift or inside an
// Xcode project: a package is named by its repository; a pin to a commit
// has the commit as its version.
func TestResolvedSwift(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Package.swift"), `let package = Package(name: "App", dependencies: [
    .package(url: "https://github.com/apple/swift-nio.git", from: "2.60.0"),
    .package(name: "Tools", url: "git@github.com:Example/Tools.git", branch: "main"),
])`)
	write(t, filepath.Join(root, "Package.resolved"), `{"pins":[
 {"identity":"swift-nio","kind":"remoteSourceControl","location":"https://github.com/apple/swift-nio.git","state":{"revision":"aaa","version":"2.62.0"}},
 {"identity":"swift-atomics","kind":"remoteSourceControl","location":"https://github.com/apple/swift-atomics","state":{"revision":"bbb","version":"1.2.0"}},
 {"identity":"tools","kind":"remoteSourceControl","location":"git@github.com:Example/Tools.git","state":{"branch":"main","revision":"ccc111"}}
],"version":2}`)
	write(t, filepath.Join(root, "ios", "App.xcodeproj", "project.pbxproj"), `repositoryURL = "https://github.com/Alamofire/Alamofire.git";`)
	write(t, filepath.Join(root, "ios", "App.xcodeproj", "project.xcworkspace", "xcshareddata", "swiftpm", "Package.resolved"),
		`{"object":{"pins":[{"package":"Alamofire","repositoryURL":"https://github.com/Alamofire/Alamofire.git","state":{"branch":null,"revision":"ddd","version":"5.8.1"}}]},"version":1}`)
	checkLines(t, "swift packages", resolvedLines(ScanResolvedRepository(root)), []string{
		"swift github.com/apple/swift-nio 2.62.0 locked direct",
		"swift github.com/apple/swift-atomics 1.2.0 locked",
		"swift github.com/example/tools ccc111 locked direct | a revision, not a version (branch main)",
		"swift github.com/alamofire/alamofire 5.8.1 locked direct",
	})
	_, gaps := ScanGraphRepository(root)
	if len(gaps) == 0 || !strings.Contains(gaps[0].Reason, "no recorded edge") && !strings.Contains(gaps[0].Reason, "no lockfile edges") {
		t.Errorf("Package.resolved records no edges, and no gap says so: %v", gaps)
	}
}

// Conan: the lockfile of either version; with none, what the conanfile
// itself names (a range is not a version).
func TestResolvedConan(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "conanfile.txt"), "[requires]\nopenssl/3.2.1\nfmt/10.2.1@me/stable\n\n[tool_requires]\ncmake/3.28.1\n\n[generators]\nCMakeDeps\n")
	write(t, filepath.Join(root, "conan.lock"), `{"version":"0.5","requires":["zlib/1.3.1#f52e%1708593606.497","openssl/3.2.1#edbe%1706884474.789","fmt/10.2.1@me/stable#9199"],"build_requires":["cmake/3.28.1#92f7"],"python_requires":[]}`)
	write(t, filepath.Join(root, "old", "conanfile.py"), "class App(ConanFile):\n    requires = \"boost/1.81.0@conan/stable\"\n")
	write(t, filepath.Join(root, "old", "conan.lock"), `{"graph_lock":{"nodes":{
 "0":{"ref":"app/1.0","requires":["1","2"],"path":"conanfile.py"},
 "1":{"ref":"zlib/1.2.13#13c9","package_id":"abc"},
 "2":{"ref":"boost/1.81.0@conan/stable#rev","requires":["1"]}}},"version":"0.4"}`)
	write(t, filepath.Join(root, "bare", "conanfile.txt"), "[requires]\nzlib/1.3.1\nboost/[>=1.80 <1.90]\n")
	checkLines(t, "conan packages", resolvedLines(ScanResolvedRepository(root)), []string{
		"conan cmake 3.28.1 locked direct dev",
		"conan fmt 10.2.1 locked direct | conan user/channel me/stable",
		"conan openssl 3.2.1 locked direct",
		"conan zlib 1.3.1 locked",
		"conan boost 1.81.0 locked direct | conan user/channel conan/stable",
		"conan zlib 1.2.13 locked",
		"conan boost - declared direct | a version range: boost/[>=1.80 <1.90]",
		"conan zlib 1.3.1 declared direct",
	})
	edges, _ := ScanGraphRepository(root)
	var old []GraphEdge
	for _, e := range edges {
		if e.Scope == "old" {
			old = append(old, e)
		}
	}
	checkLines(t, "conan 1 edges", graphLines(old), []string{"unit:old -> zlib@1.2.13", "unit:old -> boost@1.81.0", "boost@1.81.0 -> zlib@1.2.13"})
	var unlocked []string
	for _, u := range UnlockedManifests(root) {
		unlocked = append(unlocked, u.File+": "+u.Reason)
	}
	checkLines(t, "unlocked", unlocked, []string{"bare/conanfile.txt: no conan.lock"})
}

// vcpkg.json names packages; only an override states a version.
func TestResolvedVcpkg(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "vcpkg.json"), `{"name":"app","builtin-baseline":"abc123","dependencies":["fmt",{"name":"boost-asio","version>=":"1.84.0"},{"name":"protobuf","host":true}],"overrides":[{"name":"fmt","version":"10.1.1"}]}`)
	checkLines(t, "vcpkg packages", resolvedLines(ScanResolvedRepository(root)), []string{
		"vcpkg fmt 10.1.1 locked direct",
		"vcpkg boost-asio - declared direct | the version is the one vcpkg's registry had at baseline abc123, at least 1.84.0",
		"vcpkg protobuf - declared direct dev | the version is the one vcpkg's registry had at baseline abc123",
	})
	// A vcpkg checkout at the baseline commit gives the registry's version;
	// a version>= constraint still leaves it to vcpkg.
	t.Setenv("VCPKG_ROOT", "")
	write(t, filepath.Join(root, "vcpkg", ".git", "HEAD"), "ref: refs/heads/master\n")
	write(t, filepath.Join(root, "vcpkg", ".git", "packed-refs"), "# pack-refs\nabc123 refs/heads/master\n")
	write(t, filepath.Join(root, "vcpkg", "versions", "baseline.json"), `{"default":{"fmt":{"baseline":"11.0.2","port-version":0},"boost-asio":{"baseline":"1.85.0","port-version":0},"protobuf":{"baseline":"4.25.1","port-version":2}}}`)
	checkLines(t, "vcpkg at baseline", resolvedLines(ScanResolvedRepository(root)), []string{
		"vcpkg fmt 10.1.1 locked direct",
		"vcpkg boost-asio - declared direct | the version is the one vcpkg's registry had at baseline abc123, at least 1.84.0",
		"vcpkg protobuf 4.25.1#2 locked direct dev | the version vcpkg's registry has at baseline abc123",
	})
	write(t, filepath.Join(root, "vcpkg", ".git", "packed-refs"), "def456 refs/heads/master\n")
	if rs := resolvedLines(ScanResolvedRepository(root)); rs[len(rs)-1] != "vcpkg protobuf - declared direct dev | the version is the one vcpkg's registry had at baseline abc123" {
		t.Errorf("a checkout at another commit was read: %v", rs)
	}
}

// A Package.swift, Podfile or Cartfile that names packages without its
// lockfile is an unlocked build file; a directory holding only one of
// these files is still a build unit of the repository's view. The index's
// own view reads none of them.
func TestUnlockedMoreEcosystems(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "svc", "api", "deep", "Podfile"), "target 'App' do\n  pod 'Alamofire'\nend\n")
	write(t, filepath.Join(root, "ios", "Package.swift"), `let p = Package(name: "A", dependencies: [.package(url: "https://github.com/apple/swift-log", from: "1.0.0")])`)
	write(t, filepath.Join(root, "mac", "Cartfile"), "github \"Quick/Nimble\" ~> 9.2\n")
	write(t, filepath.Join(root, "empty", "Package.swift"), `let p = Package(name: "Empty")`)
	var got []string
	for _, u := range UnlockedManifests(root) {
		got = append(got, u.File+": "+u.Reason)
	}
	sort.Strings(got)
	checkLines(t, "unlocked", got, []string{
		"ios/Package.swift: no Package.resolved: the 1 package it names is listed, the packages it brings in are not",
		"mac/Cartfile: no Cartfile.resolved",
		"svc/api/deep/Podfile: no Podfile.lock: the 1 package it names is listed, the packages it brings in are not"})
	write(t, filepath.Join(root, "ios", "Package.resolved"), `{"pins":[{"identity":"swift-log","location":"https://github.com/apple/swift-log","state":{"revision":"a","version":"1.5.0"}}],"version":2}`)
	if rs := ScanResolved(root); len(rs) != 0 {
		t.Errorf("the index's view read Package.resolved: %v", rs)
	}
	// The lockfile's package, and the pod only the Podfile names.
	rs := ScanResolvedRepository(root)
	if len(rs) != 2 || rs[0].Evidence != EvidenceLocked || rs[1].Asks == "" || rs[1].Version != "" {
		t.Errorf("the repository's view: %v", rs)
	}
}

// CocoaPods: a subspec belongs to its pod; the lockfile says which pod
// needs which, and which are built from a directory. Carthage: a
// repository and the tag or commit checked out.
func TestResolvedPodsAndCarthage(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Podfile.lock"), `PODS:
  - AFNetworking/NSURLSession (2.7.0):
    - AFNetworking/Reachability
    - AFNetworking/Security
  - AFNetworking/Reachability (2.7.0)
  - AFNetworking/Security (2.7.0)
  - Firebase/Messaging (12.1.0):
    - Firebase/CoreOnly
    - FirebaseMessaging (~> 12.1.0)
  - Firebase/CoreOnly (12.1.0)
  - FirebaseMessaging (12.1.0):
    - "GoogleUtilities/Environment (~> 8.1)"
  - "GoogleUtilities/Environment (8.1.0)"
  - mine (0.1.0):
    - AFNetworking/NSURLSession

DEPENDENCIES:
  - Firebase/Messaging
  - mine (from `+"`../mine`"+`)

SPEC REPOS:
  trunk:
    - AFNetworking

EXTERNAL SOURCES:
  mine:
    :path: "../mine"

SPEC CHECKSUMS:
  AFNetworking: 3bd23d814e976cd148d7d44c3ab78017b744cd58

COCOAPODS: 1.15.2
`)
	write(t, filepath.Join(root, "Cartfile"), "github \"Quick/Nimble\" ~> 9.2\n")
	write(t, filepath.Join(root, "Cartfile.resolved"), "github \"Quick/Nimble\" \"v9.2.1\"\ngithub \"ReactiveCocoa/ReactiveSwift\" \"f4f3d4d7375ce26a797f7f0b4c246444c3afd43f\"\nbinary \"https://example.com/Thing.json\" \"1.2.0\"\n")
	checkLines(t, "pods", resolvedLines(ScanResolvedRepository(root)), []string{
		"cocoapods AFNetworking 2.7.0 locked",
		"cocoapods Firebase 12.1.0 locked direct",
		"cocoapods FirebaseMessaging 12.1.0 locked",
		"cocoapods GoogleUtilities 8.1.0 locked",
		"cocoapods mine 0.1.0 locked direct local",
		"swift github.com/quick/nimble 9.2.1 locked direct | from Carthage",
		"swift github.com/reactivecocoa/reactiveswift f4f3d4d7375ce26a797f7f0b4c246444c3afd43f locked | from Carthage",
		"swift example.com/thing.json 1.2.0 locked | a prebuilt framework, from Carthage",
	})
	edges, _ := ScanGraphRepository(root)
	checkLines(t, "pod edges", graphLines(edges), []string{
		"unit:. -> Firebase@12.1.0", "unit:. -> mine@0.1.0", "unit:. -> github.com/quick/nimble@9.2.1", "Firebase@12.1.0 -> FirebaseMessaging@12.1.0",
		"FirebaseMessaging@12.1.0 -> GoogleUtilities@8.1.0", "mine@0.1.0 -> AFNetworking@2.7.0",
	})
}

// A feature's dependencies are declared by the manifest too: listed, and
// said to belong to the feature. The project naming itself is not one.
func TestVcpkgFeatureDependencies(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "vcpkg.json"), `{"name":"app","dependencies":["pegtl"],"features":{"tests":{"description":"t","dependencies":["gtest",{"name":"app","features":["schemagen"]}]},"schemagen":{"description":"s","dependencies":["boost-program-options","pegtl"]}}}`)
	checkLines(t, "vcpkg features", resolvedLines(ScanResolvedRepository(root)), []string{
		"vcpkg pegtl - declared direct | no version stated: the vcpkg checkout decides it",
		"vcpkg boost-program-options - declared direct | needed by the feature schemagen (built when the feature is on); no version stated: the vcpkg checkout decides it",
		"vcpkg gtest - declared direct | needed by the feature tests (built when the feature is on); no version stated: the vcpkg checkout decides it",
	})
	// The older array form.
	write(t, filepath.Join(root, "vcpkg.json"), `{"name":"app","dependencies":[],"features":[{"name":"net","dependencies":["curl"]}]}`)
	checkLines(t, "vcpkg feature array", resolvedLines(ScanResolvedRepository(root)), []string{
		"vcpkg curl - declared direct | needed by the feature net (built when the feature is on); no version stated: the vcpkg checkout decides it",
	})
}
