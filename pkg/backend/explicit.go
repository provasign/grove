package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// Each unit owns its inputs. Dependencies provide a closed source view.
// Go consumers depend on declarations. Other languages use the full closure.
type CompileTarget struct {
	Entry      string              `json:"entry,omitempty"`
	Headers    []string            `json:"headers,omitempty"`
	Includes   []string            `json:"includes,omitempty"`
	Project    string              `json:"project,omitempty"`
	Name       string              `json:"name"`
	Language   string              `json:"language"`
	Package    string              `json:"package,omitempty"`
	Files      []string            `json:"files"`
	Depends    []string            `json:"depends,omitempty"`
	Ambient    string              `json:"ambient,omitempty"`
	Exports    map[string]GoExport `json:"exports,omitempty"`
	GoPlatform string              `json:"goPlatform,omitempty"`
	Inputs     map[string]string   `json:"inputs,omitempty"`
}

type GoExport struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type CallLocation struct {
	File, Name  string
	Line        int
	LocalColumn int `json:",omitempty"`
}
type CompilerCall struct {
	From, To CallLocation
	Pos      string
}

// ExplicitCompiler analyzes one build profile. The host verifies content,
// opens pinned archives and bounds child processes. Unlike autodiscovery,
// it has no permission to follow other workspace or classpath inputs.
type ExplicitCompiler struct {
	OpenArchive               func(string) (io.ReadCloser, error)
	Node, TypeScript, Program string
	Tools                     map[string]string
	RunNode, RunLLVM          func(context.Context, *exec.Cmd) ([]byte, error)
	std                       *goStandard
}

func (m *ExplicitCompiler) HasPackage(name string) bool {
	return m.std != nil && m.std.packages[name] != nil && m.std.packages[name].Complete()
}

// Analyze expects a topologically sorted dependency closure ending in the
// requested target. Files and configs contain only verified workspace bytes.
func (m *ExplicitCompiler) Analyze(ctx context.Context, tasks []CompileTarget, files, configs map[string]string) ([]CompilerCall, error) {
	if len(tasks) == 0 {
		return nil, fmt.Errorf("empty compiler model")
	}
	t := tasks[len(tasks)-1]
	switch t.Language {
	case "go":
		return m.goCalls(ctx, tasks, files)
	case "rust", "cpp", "c":
		return m.llvmCalls(ctx, tasks, files)
	case "typescript":
	default:
		return nil, fmt.Errorf("unsupported compiler %q", t.Language)
	}
	data, e := json.Marshal(map[string]any{"files": files, "targets": tasks, "owned": t.Files, "configs": configs})
	if e != nil {
		return nil, e
	}
	cmd := exec.CommandContext(ctx, m.Node, "-e", m.Program, m.TypeScript)
	cmd.Dir = os.TempDir()
	cmd.Env = []string{"LANG=C", "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = bytes.NewReader(data)
	var diag bytes.Buffer
	cmd.Stderr = &diag
	out, e := m.RunNode(ctx, cmd)
	if e != nil {
		return nil, fmt.Errorf("TypeScript: %w: %s", e, diag.String())
	}
	var calls []CompilerCall
	e = json.Unmarshal(out, &calls)
	return calls, e
}
