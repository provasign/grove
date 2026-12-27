package native

import (
	"context"
	"os/exec"
	"slices"
	"sort"
	"strings"

	"github.com/provasign/grove/internal/core"
)

type pythonAnalyzer struct{}

func (pythonAnalyzer) Name() string { return "python" }

func (pythonAnalyzer) Languages() []string { return []string{"python"} }

func (pythonAnalyzer) Available(_ context.Context, root string) Availability {
	if !anyFile(root, "pyproject.toml", "setup.py", "setup.cfg", "requirements.txt") {
		return Availability{Reason: "no Python project config"}
	}
	if firstExistingExecutable("python3", "python") == "" {
		return Availability{Reason: "python executable not found"}
	}
	return Availability{Available: true}
}

func (pythonAnalyzer) Analyze(ctx context.Context, req Request) Result {
	name := firstExistingExecutable("python3", "python")
	// -I (isolated): python -c puts the working directory, the repository,
	// first on sys.path, so a repository file named json.py or ast.py was
	// imported in place of the standard library (SEC-01). The root is never
	// on sys.path either: the interpreter imports more of its library as it
	// goes (ast.parse on an invalid escape warns, and showing the warning
	// imports linecache or tokenize), and found the repository's there. It
	// is an argument to PathFinder, which only looks for files.
	cmd := exec.CommandContext(ctx, name, "-I", "-c", `
import ast, functools, json, os, sys, warnings
from importlib.machinery import PathFinder
root = os.getcwd()
request = json.load(sys.stdin)
files = request["files"]
# Incremental run: parse only these files (the changed files' directories);
# the full list above still drives module resolution.
only = request.get("only")
warnings.simplefilter("ignore")
search_path = [root] + sys.path
edges = []
calls = []
types = []
skipped = []
file_set = set(files)
def local_module_file(rel, module, level):
    if not module and not level:
        return None
    module_path = (module or "").replace(".", "/")
    candidates = []
    if level:
        base = os.path.dirname(rel)
        for _ in range(level - 1):
            base = os.path.dirname(base)
        stem = os.path.normpath(os.path.join(base, module_path)).replace(os.sep, "/")
        candidates.extend((stem + ".py", stem + "/__init__.py"))
    elif module_path:
        candidates.extend((module_path + ".py", module_path + "/__init__.py"))
        suffixes = ("/" + module_path + ".py", "/" + module_path + "/__init__.py")
        candidates.extend(path for path in files if path.endswith(suffixes))
    matches = list(dict.fromkeys(path for path in candidates if path in file_set))
    return matches[0] if len(matches) == 1 else None
def type_names(node, out=None):
    # Every type an annotation references, not just its outermost name.
    # A PEP 604 union ("X | None") is an ast.BinOp and a parameterized
    # generic ("Optional[X]", "dict[str, X]") carries its argument in the
    # slice; the old outermost-name-only walk returned None for the first
    # and "Optional"/"dict" for the second, so both dropped the real type.
    # Measured on urllib3 (2026-09-07): every one of the 8 sites annotated
    # "ProxyConfig | None" was lost, leaving change-impact on ProxyConfig
    # reporting 1 site (its own declaration) for a type used in 7 files.
    if out is None:
        out = []
    if node is None:
        return out
    if isinstance(node, ast.Name):
        out.append(node.id)
    elif isinstance(node, ast.Attribute):
        out.append(node.attr)
    elif isinstance(node, ast.Subscript):
        type_names(node.value, out)
        type_names(node.slice, out)
    elif isinstance(node, ast.BinOp):
        type_names(node.left, out)
        type_names(node.right, out)
    elif isinstance(node, (ast.Tuple, ast.List)):
        for elt in node.elts:
            type_names(elt, out)
    elif isinstance(node, ast.Constant) and isinstance(node.value, str):
        # Forward reference: "ProxyConfig", or "ProxyConfig | None" under a
        # quoted annotation. ast.parse only builds a tree; nothing executes.
        try:
            type_names(ast.parse(node.value, mode="eval").body, out)
        except Exception:
            pass
    elif hasattr(ast, "Index") and isinstance(node, ast.Index):
        type_names(node.value, out)
    return out
def type_qualifiers(node, out=None):
    if out is None:
        out = {}
    if node is None:
        return out
    if isinstance(node, ast.Attribute):
        parts = []
        root = node
        while isinstance(root, ast.Attribute):
            parts.append(root.attr)
            root = root.value
        if isinstance(root, ast.Name):
            parts.append(root.id)
            parts.reverse()
            out[node.attr] = ".".join(parts[:-1])
    elif isinstance(node, ast.Constant) and isinstance(node.value, str):
        # A forward annotation stores its expression as a string constant.
        # Parse that expression just as type_names does so module qualifiers
        # survive a value: "models.Widget" annotation and pin homonyms.
        try:
            type_qualifiers(ast.parse(node.value, mode="eval").body, out)
        except Exception:
            pass
    for child in ast.iter_child_nodes(node):
        type_qualifiers(child, out)
    return out
def add_types(rel, from_name, from_line, node, seen, imported_names, imported_modules):
    qualifiers = type_qualifiers(node)
    for name in type_names(node):
        key = (from_name, name)
        if name and key not in seen:
            seen.add(key)
            imported = imported_names.get(name)
            if not imported:
                target_file = imported_modules.get(qualifiers.get(name))
                if target_file:
                    imported = (name, target_file)
            target_name, target_file = imported if imported else (name, rel)
            types.append({"from": rel, "fromName": from_name, "fromLine": from_line,
                          "to": target_file, "toName": target_name,
                          "localImport": imported is not None})
@functools.lru_cache(maxsize=None)
def find_spec_no_import(mod):
    # importlib.util.find_spec imports parent packages for dotted names,
    # which executes the repository's __init__.py at index time. Walk the
    # dotted path with PathFinder instead: pure filesystem resolution, no
    # code from the indexed repo ever runs.
    path = search_path
    spec = None
    for part in mod.split("."):
        try:
            spec = PathFinder.find_spec(part, path)
        except Exception:
            return None
        if spec is None:
            return None
        path = spec.submodule_search_locations
    return spec
for rel in (only if only is not None else files):
    path = os.path.join(root, rel)
    try:
        source = open(path, "r", encoding="utf-8").read()
        tree = ast.parse(source, filename=path)
    except Exception:
        continue
    mods = []
    imported_names = {}
    imported_modules = {}
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                target_file = local_module_file(rel, alias.name, 0)
                if target_file:
                    imported_modules[alias.asname or alias.name] = target_file
                    edges.append({"from": rel, "to": target_file})
                else:
                    mods.append(alias.name)
        elif isinstance(node, ast.ImportFrom):
            if node.module:
                target_file = local_module_file(rel, node.module, node.level)
                if target_file:
                    edges.append({"from": rel, "to": target_file})
                elif not node.level:
                    mods.append(node.module)
                for alias in node.names:
                    if alias.name != "*" and target_file:
                        imported_names[alias.asname or alias.name] = (alias.name, target_file)
            else:
                package_file = local_module_file(rel, None, node.level)
                for alias in node.names:
                    if alias.name == "*":
                        continue
                    target_file = local_module_file(rel, alias.name, node.level)
                    if target_file:
                        imported_modules[alias.asname or alias.name] = target_file
                        edges.append({"from": rel, "to": target_file})
                    elif package_file:
                        imported_names[alias.asname or alias.name] = (alias.name, package_file)
                        edges.append({"from": rel, "to": package_file})
    for mod in mods:
        spec = find_spec_no_import(mod)
        origin = getattr(spec, "origin", None) if spec else None
        if not origin or origin in ("built-in", "frozen"):
            continue
        origin = os.path.realpath(origin)
        try:
            target = os.path.relpath(origin, root).replace(os.sep, "/")
        except ValueError:
            continue
        if target.startswith("../") or os.path.isabs(target):
            continue
        edges.append({"from": rel, "to": target})
    stack = []
    class Visitor(ast.NodeVisitor):
        def visit_FunctionDef(self, node):
            stack.append(node.name)
            seen = set()
            for arg in node.args.args + node.args.kwonlyargs:
                add_types(rel, node.name, node.lineno, arg.annotation, seen, imported_names, imported_modules)
            add_types(rel, node.name, node.lineno, node.returns, seen, imported_names, imported_modules)
            self.generic_visit(node)
            stack.pop()
        def visit_AsyncFunctionDef(self, node):
            self.visit_FunctionDef(node)
        def visit_ClassDef(self, node):
            seen = set()
            for base in node.bases:
                add_types(rel, node.name, node.lineno, base, seen, imported_names, imported_modules)
            stack.append(node.name)
            self.generic_visit(node)
            stack.pop()
        def visit_Call(self, node):
            if stack:
                name = None
                if isinstance(node.func, ast.Name):
                    name = node.func.id
                elif isinstance(node.func, ast.Attribute):
                    name = node.func.attr
                # Calls are resolved by the graph's receiver-aware resolver.
                # A name-only match here is not native binding evidence.
            self.generic_visit(node)
    try:
        Visitor().visit(tree)
    except RecursionError:
        skipped.append(rel)
print(json.dumps({"edges": edges, "calls": calls, "types": types, "skipped": skipped}))
`)
	cmd.Dir = req.Root
	// PYTHONSAFEPATH=1 keeps the working directory off sys.path as well, for
	// a Python whose -I does not. The environment is the scrubbed one. The
	// file lists go in on standard input: Linux allows one environment
	// variable 128 KB, about 2,900 file names.
	only, scopedDirs := pythonScope(req)
	input, err := jsonMarshal(struct {
		Files []string `json:"files"`
		Only  []string `json:"only"`
	}{append([]string{}, req.Files...), only})
	if err != nil {
		return Result{Diagnostics: []string{"failed to encode file list: " + err.Error()}}
	}
	cmd.Stdin = strings.NewReader(string(input))
	cmd.Env = appendEnv("PYTHONSAFEPATH=1", "PYTHONIOENCODING=utf-8")
	out, err := cmd.Output()
	if err != nil {
		return Result{Diagnostics: []string{name + " failed: " + err.Error()}}
	}
	var payload struct {
		Edges []struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"edges"`
		Calls []struct {
			From     string `json:"from"`
			FromName string `json:"fromName"`
			FromLine int    `json:"fromLine"`
			To       string `json:"to"`
			ToName   string `json:"toName"`
		} `json:"calls"`
		Types []struct {
			From        string `json:"from"`
			FromName    string `json:"fromName"`
			FromLine    int    `json:"fromLine"`
			To          string `json:"to"`
			ToName      string `json:"toName"`
			LocalImport bool   `json:"localImport"`
		} `json:"types"`
		Skipped []string `json:"skipped"`
	}
	if err := unmarshalJSON(out, &payload); err != nil {
		return Result{Diagnostics: []string{"python resolver JSON decode failed: " + err.Error()}}
	}
	fileScope := fileSet(req.Files)
	// Span-aware resolution: a (file, name) map collapses every same-named
	// method in a file to the earliest span, so werkzeug's six __init__ in
	// routing/rules.py all resolved to Subdomain.__init__ — RuleTemplate's
	// genuine "t.Iterable[Rule]" parameter was reported 82 lines away, on a
	// method that does not mention Rule. js_ts has used the locator since it
	// hit the same collision.
	//
	// __init__ instance attributes (self.x = ..., indexed since 2026-09-26)
	// are never a type-use endpoint; left in, a same-named attribute earlier
	// in the file captured the name lookup (OrderedSet.dict took django's
	// `class MultiValueDict(dict)` edge from MultiValueDict.dict).
	locatable := make([]core.SymbolRecord, 0, len(req.Symbols))
	for _, symbol := range req.Symbols {
		if !slices.Contains(symbol.Modifiers, "instance-attr") {
			locatable = append(locatable, symbol)
		}
	}
	symbols := newSymbolLocator(locatable, map[string]bool{"python": true})
	// A local re-export can point first at a module that contains only an import
	// alias, not the original declaration (urllib3.connection.ProxyConfig is
	// one). If direct file resolution misses, follow only a proven-local import
	// whose original name has one unambiguous Python type declaration. External
	// imports never take this fallback, even if the repo happens to declare the
	// same name.
	importedTypes := make(map[string][]core.SymbolRecord)
	for _, symbol := range req.Symbols {
		if symbol.Language == "python" && typeKind(symbol.Kind) {
			importedTypes[symbol.Name] = append(importedTypes[symbol.Name], symbol)
		}
	}
	edges := make([]core.Edge, 0, len(payload.Edges)+len(payload.Calls)+len(payload.Types))
	for _, edge := range payload.Edges {
		from := strings.TrimSpace(edge.From)
		to := strings.TrimSpace(edge.To)
		if from == "" || to == "" || !fileScope[from] {
			continue
		}
		edges = append(edges, nativeImportEdge(from, to, 0.94))
	}
	for _, edge := range payload.Types {
		from, okFrom := symbols.at(edge.From, edge.FromName, edge.FromLine)
		to, okTo := symbols.at(edge.To, edge.ToName, 0)
		if !okTo && edge.LocalImport {
			if candidates := importedTypes[edge.ToName]; len(candidates) == 1 {
				to, okTo = candidates[0], true
			}
		}
		if okFrom && okTo && from.ID != to.ID {
			edges = append(edges, symbolEdge(from, to, core.EdgeUsesType, 0.96))
		}
	}
	res := Result{
		Edges: edges,
		Diagnostics: []string{
			name + " resolved " + itoa(len(payload.Edges)) + " native import candidate(s)",
			name + " resolved " + itoa(len(payload.Calls)) + " native call candidate(s)",
			name + " resolved " + itoa(len(payload.Types)) + " native type-use candidate(s)",
		},
	}
	if len(payload.Skipped) > 0 {
		res.Diagnostics = append(res.Diagnostics, name+" could not follow "+itoa(len(payload.Skipped))+" file(s) nested too deeply: "+strings.Join(payload.Skipped, ", "))
	}
	if scopedDirs != nil {
		res.Partial = map[string][]string{"python": scopedDirs}
		res.Diagnostics = append(res.Diagnostics, "scoped to "+itoa(len(scopedDirs))+" affected dir(s); other dirs' native edges carried forward")
	}
	return res
}

// pythonScope picks the files an incremental run parses: every .py file in
// the changed files' directories. The pass is per-file (each file's facts
// come from its own syntax plus which files exist), so unchanged files'
// facts carry forward. nil = parse everything: a cold index, a rebaseline,
// a run that adds or removes files (module resolution of other files can
// change), or a change touching most of the project.
func pythonScope(req Request) (only []string, dirs []string) {
	if req.ChangedFiles == nil || req.FileSetChanged {
		return nil, nil
	}
	dirSet := map[string]bool{}
	for _, f := range req.ChangedFiles {
		if strings.HasSuffix(f, ".py") || strings.HasSuffix(f, ".pyi") {
			dirSet[packageDir(f)] = true
		}
	}
	if len(dirSet) == 0 {
		return nil, nil
	}
	for _, f := range req.Files {
		if dirSet[packageDir(f)] {
			only = append(only, f)
		}
	}
	if 2*len(only) > len(req.Files) {
		return nil, nil
	}
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return only, dirs
}
