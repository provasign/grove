#!/usr/bin/env node
// Cryptography references in a TypeScript/JavaScript repository, from the
// TypeScript checker: every identifier in the repository's own files whose
// symbol Node declares in its crypto or tls module (@types/node), or the
// TypeScript library declares for WebCrypto (Crypto, SubtleCrypto,
// CryptoKey, the global crypto). Type positions and import specifiers are
// not references. A call's arguments are listed with each one's literal
// value where the checker knows it (a string or number literal type, or
// an object literal's `name`, as WebCrypto's algorithm parameters).
//
// Usage: node crypto_truth.mjs --repo DIR --out sites.json

import ts from "typescript";
import fs from "node:fs";
import path from "node:path";

const argv = process.argv.slice(2);
let repo = "", out = "";
for (let i = 0; i < argv.length; i++) {
  if (argv[i] === "--repo") repo = argv[++i];
  else if (argv[i] === "--out") out = argv[++i];
}
if (!repo || !out) {
  console.error("usage: crypto_truth.mjs --repo DIR --out sites.json");
  process.exit(2);
}
repo = fs.realpathSync(repo);

const SKIP_DIR = new Set(["node_modules", ".git", ".grove", "dist", "build", "coverage", "out"]);
const files = [];
(function walk(dir) {
  for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, e.name);
    if (e.isDirectory()) {
      if (!SKIP_DIR.has(e.name) && !e.name.startsWith(".")) walk(full);
    } else if (/\.(?:[cm]?[jt]s|[jt]sx)$/.test(e.name) && !e.name.endsWith(".d.ts")) {
      files.push(full);
    }
  }
})(repo);

let options = { allowJs: true, checkJs: false, noEmit: true, target: ts.ScriptTarget.ES2022,
  module: ts.ModuleKind.NodeNext, moduleResolution: ts.ModuleResolutionKind.NodeNext, skipLibCheck: true };
const configPath = path.join(repo, "tsconfig.json");
if (fs.existsSync(configPath)) {
  const cfg = ts.readConfigFile(configPath, ts.sys.readFile);
  const parsed = ts.parseJsonConfigFileContent(cfg.config, ts.sys, repo);
  options = { ...parsed.options, allowJs: true, noEmit: true, skipLibCheck: true };
}
// Resolve as much as can be: a tsconfig that narrows the types or the
// libraries (a browser build without @types/node) does not make the code
// that runs elsewhere call less.
delete options.types;
delete options.typeRoots;
options.lib = Array.from(new Set([...(options.lib || []).map((l) => l.replace(/^lib\./, "").replace(/\.d\.ts$/, "")), "lib.esnext.d.ts", "lib.dom.d.ts"]
  .map((l) => (l.startsWith("lib.") ? l : "lib." + l.toLowerCase() + ".d.ts"))));
// Type packages (@types/node) are found from the current directory: the
// repository's.
const host = ts.createCompilerHost(options);
host.getCurrentDirectory = () => repo;
const program = ts.createProgram(files, options, host);
const checker = program.getTypeChecker();

// scopeOf: "node:crypto" or "node:tls" for Node's modules, "webcrypto" for
// the TypeScript library's WebCrypto declarations, else undefined.
const WEB_OWNERS = new Set(["Crypto", "SubtleCrypto", "CryptoKey", "CryptoKeyPair"]);
function scopeOf(sym, decl) {
  const sf = decl.getSourceFile();
  const f = sf.fileName.replace(/\\/g, "/");
  if (f.includes("/@types/node/")) {
    for (let n = decl; n; n = n.parent) {
      if (ts.isModuleDeclaration(n) && n.name && ts.isStringLiteral(n.name)) {
        const m = "node:" + n.name.text.replace(/^node:/, "");
        return m === "node:crypto" || m === "node:tls" ? m : undefined;
      }
    }
    return undefined;
  }
  if (program.isSourceFileDefaultLibrary(sf) || /\/typescript\/lib\/lib\.[\w.]+\.d\.ts$/.test(f)) {
    const parent = sym.parent;
    if (parent && WEB_OWNERS.has(parent.getName())) return "webcrypto";
    if (sym.getName() === "crypto" && !parent) return "webcrypto";
  }
  return undefined;
}

function ownerName(sym) {
  const parent = sym.parent;
  if (!parent) return undefined;
  const ident = (n) => (n && /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(n) ? n : undefined);
  if (parent.flags & (ts.SymbolFlags.Class | ts.SymbolFlags.Interface)) return ident(parent.getName());
  if (parent.flags & (ts.SymbolFlags.ObjectLiteral | ts.SymbolFlags.TypeLiteral)) {
    const d = parent.declarations && parent.declarations[0];
    const holder = d && d.parent;
    if (holder && (ts.isVariableDeclaration(holder) || ts.isTypeAliasDeclaration(holder)) && holder.name && ts.isIdentifier(holder.name)) return ident(holder.name.text);
  }
  return undefined;
}

// requireBinding: a name bound straight from require() (const { createHash }
// = require("crypto"), { createHash: h }), CommonJS's import: a nested
// pattern (constants: { RSA_NO_PADDING }) reads a member and is a use.
function requireBinding(node) {
  const el = node.parent;
  if (!el || !ts.isBindingElement(el) || (el.name !== node && el.propertyName !== node) || !ts.isIdentifier(el.name)) return false;
  const pattern = el.parent;
  const decl = pattern && pattern.parent;
  if (!pattern || !ts.isObjectBindingPattern(pattern) || !decl || !ts.isVariableDeclaration(decl) || !decl.initializer) return false;
  const init = decl.initializer;
  return ts.isCallExpression(init) && ts.isIdentifier(init.expression) && init.expression.text === "require";
}

function inTypeOrImport(node) {
  if (requireBinding(node)) return true;
  for (let n = node.parent; n; n = n.parent) {
    if (ts.isTypeNode(n) || ts.isImportDeclaration(n) || ts.isExportDeclaration(n) || ts.isImportEqualsDeclaration(n) ||
        ts.isExportAssignment(n) && ts.isIdentifier(n.expression) ||
        ts.isTypeAliasDeclaration(n) || ts.isInterfaceDeclaration(n) || ts.isHeritageClause(n)) return true;
    if (ts.isStatement(n) || ts.isSourceFile(n)) return false;
  }
  return false;
}

function argValue(arg) {
  const t = checker.getTypeAtLocation(arg);
  if (t && t.isStringLiteral && t.isStringLiteral()) return t.value;
  if (t && t.isNumberLiteral && t.isNumberLiteral()) return String(t.value);
  if (ts.isObjectLiteralExpression(arg)) {
    for (const p of arg.properties) {
      if (ts.isPropertyAssignment(p) && p.name && p.name.getText() === "name") return argValue(p.initializer);
    }
  }
  return "";
}

const sites = [];
const seen = new Set();
for (const sf of program.getSourceFiles()) {
  const fn = path.resolve(sf.fileName);
  const r = path.relative(repo, fn).replace(/\\/g, "/");
  if (r.startsWith("..") || path.isAbsolute(r) || r.split("/").some((s) => SKIP_DIR.has(s)) || sf.isDeclarationFile) continue;
  const visit = (node) => {
    if (ts.isIdentifier(node) && !inTypeOrImport(node)) {
      let sym = checker.getSymbolAtLocation(node);
      if (sym && sym.flags & ts.SymbolFlags.Alias) sym = checker.getAliasedSymbol(sym);
      const decl = sym && sym.declarations && sym.declarations[0];
      // A module (import * as crypto from "crypto") is not a reference to
      // anything in it; a function or constant Node merges with a
      // namespace (generateKeyPair, constants) is.
      const ambientModule = decl && ts.isModuleDeclaration(decl) && decl.name && ts.isStringLiteral(decl.name);
      if (decl && !ambientModule && !ts.isSourceFile(decl)) {
        const scope = scopeOf(sym, decl);
        if (scope) {
          const owner = ownerName(sym);
          const name = (owner ? owner + "." : "") + sym.getName();
          // WebCrypto, whether the TypeScript library or Node's types
          // declare it, is keyed as Node's: one API.
          const key = "npm:" + (scope === "webcrypto" ? "node:crypto" : scope) + "#" + name;
          const pos = sf.getLineAndCharacterOfPosition(node.getStart(sf));
          const site = { key, file: r, line: pos.line + 1, col: pos.character + 1 };
          let callee = node;
          if (ts.isPropertyAccessExpression(node.parent) && node.parent.name === node) callee = node.parent;
          if (ts.isCallExpression(callee.parent) && callee.parent.expression === callee || ts.isNewExpression(callee.parent) && callee.parent.expression === callee) {
            site.call = true;
            site.args = (callee.parent.arguments || []).map(argValue);
          }
          const id = `${key} ${r}:${site.line}:${site.col}`;
          if (!seen.has(id)) {
            seen.add(id);
            sites.push(site);
          }
        }
      }
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
}
sites.sort((a, b) => a.file.localeCompare(b.file) || a.line - b.line || a.col - b.col || a.key.localeCompare(b.key));
fs.writeFileSync(out, JSON.stringify(sites, null, 1) + "\n");
console.error(`${sites.length} site(s)`);
