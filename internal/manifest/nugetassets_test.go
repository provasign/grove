package manifest

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A C# project with no packages.lock.json but a restore output lists what
// the restore resolved, with edges; one whose output is older than the
// project file, or that has none, lists its declared references.
func TestNuGetAssets(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "App", "App.csproj"), `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup>
    <PackageReference Include="Serilog.Sinks.Console" Version="6.0.0" />
    <ProjectReference Include="../Lib/Lib.csproj" />
  </ItemGroup>
</Project>`)
	write(t, filepath.Join(root, "Lib", "Lib.csproj"), `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup><PackageReference Include="Newtonsoft.Json" Version="13.0.3" /></ItemGroup>
</Project>`)
	write(t, filepath.Join(root, "Old", "Old.csproj"), `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup><PackageReference Include="Dapper" Version="2.1.35" /></ItemGroup>
</Project>`)
	write(t, filepath.Join(root, "App", "obj", "project.assets.json"), `{
  "version": 3,
  "targets": {"net8.0": {
    "Serilog/4.0.0": {"type": "package"},
    "Serilog.Sinks.Console/6.0.0": {"type": "package", "dependencies": {"Serilog": "4.0.0"}},
    "Lib/1.0.0": {"type": "project", "dependencies": {"Newtonsoft.Json": "13.0.3"}}
  }},
  "projectFileDependencyGroups": {"net8.0": ["Lib >= 1.0.0", "Serilog.Sinks.Console >= 6.0.0"]},
  "project": {"restore": {"projectPath": "C:\\build\\App\\App.csproj"}}
}`)
	old := filepath.Join(root, "Old", "obj", "project.assets.json")
	write(t, old, `{"version": 3, "targets": {"net8.0": {"Dapper/2.0.0": {"type": "package"}}},
  "projectFileDependencyGroups": {"net8.0": ["Dapper >= 2.0.0"]}, "project": {"restore": {"projectPath": "/x/Old/Old.csproj"}}}`)
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	checkLines(t, "restored, declared", resolvedLines(ScanResolvedRepository(root)), []string{
		"nuget Dapper 2.1.35 declared direct",
		"nuget Newtonsoft.Json 13.0.3 declared direct",
		"nuget Serilog 4.0.0 locked | from the last restore (obj/project.assets.json), not a committed lockfile",
		"nuget Serilog.Sinks.Console 6.0.0 locked direct | from the last restore (obj/project.assets.json), not a committed lockfile",
	})
	edges, _ := ScanGraphRepository(root)
	wantEdges(t, edges, "nuget",
		"unit:App -> Serilog.Sinks.Console@6.0.0",
		"unit:App -> unit:Lib",
		"Serilog.Sinks.Console@6.0.0 -> Serilog@4.0.0",
		"unit:Lib -> Newtonsoft.Json@13.0.3", // declared, from Lib.csproj
		"unit:Old -> Dapper@2.1.35",          // the restore is older than Old.csproj
	)
	var unlocked []string
	for _, u := range UnlockedManifests(root) {
		unlocked = append(unlocked, u.File)
	}
	checkLines(t, "unlocked", unlocked, []string{"Lib/Lib.csproj", "Old/Old.csproj"})
}
