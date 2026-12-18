// Finds render-time reads of mutable module stores (settings, theme, icon packs,
// UI stores, the query cache) in web/src. The React Compiler memoizes a plain
// call in a component body by its arguments, so `getSetting("ui.x")` or
// `placeOf(key)` (a helper that reads the store) keeps its first value until the
// component remounts. Render code reads through a subscribing hook (useSetting,
// useSettingDef, useAllDefs, useTheme…), or passes what a hook returned to the
// helper: a value (`label(d, override)`), a query's data (`cannotAttach(env, id,
// view)`) or a getter whose identity changes with the store (useSettingReader,
// useBrandColors, useThemedColor), so the call's arguments change with it.
//
// A read counts as render-time when it runs synchronously while a component or
// hook renders: in its body, or in a callback run during render (array methods,
// useMemo, an IIFE, a function child in JSX, a callback handed to any call but
// a hook, timer, listener or menu builder). Reads in event handlers, effects and
// other callbacks kept for later are fine. Helpers are followed across imports:
// a named function that reads a store is itself a read, and one that reads only
// in a parameter's default (`v = view(envId)`, `get = getSetting`) is a read
// only for calls that leave that argument out. A read with
// `store-read-ok: <why>` on its line, or the line before, is accepted.
//
// What it can't see: getters (`get shortcut()`), methods of objects it isn't
// told about (MEMBER_SEEDS), stores missing from SEEDS, helpers reached through
// a value (`const f = cond ? a : b; f()`), a getter passed in as a value, and
// whether a component re-renders at all when the store changes. It names
// components by their capitalised name and hooks by `use…`.
//
// Run `bun tools/store-reads/scan.ts` from web/ to list them;
// src/store-reads.test.ts fails on any.
import { readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { parseSync, traverse, types as t, type NodePath } from "@babel/core";

/** Plain getters of mutable stores, by the file (under src/) that defines them. */
export const SEEDS: Record<string, string[]> = {
  "settings/store.ts": ["getSetting", "settingDef", "resolvedSetting", "allDefs", "settingSource"],
  "theme/theme.ts": ["currentTheme"],
  "panel/icons.ts": ["lucideSvg", "svglList", "svglText", "svglReady"],
  "app/context.ts": ["getAppContext"],
  "assistant/store.ts": ["getAssistant"],
  "backups/store.ts": ["getBackupsUi"],
  "notify/webhooks/store.ts": ["getHookUi"],
  "logs/store.ts": ["getLogFilter"],
  "panel/panel-store.ts": ["getPanel", "iconRequested", "variableFilter", "superuserRequested"],
  "canvas/handle.ts": ["getCopied"],
  "canvas/notes.ts": ["editingNote", "selectedNotes"],
};
/** Store methods read as `obj.method(…)`; `*` matches any object. */
export const MEMBER_SEEDS: [obj: string, prop: string][] = [
  ["pullStore", "get"],
  ["logStore", "snapshot"],
  ["logStore", "buffer"],
  ["canvasHandle", "get"],
  ["*", "getQueryData"],
  ["*", "getQueryState"],
];

/** Callees that keep a callback for later (hooks, timers, listeners, promises, subscriptions). */
const DEFERS = /^(use[A-Z0-9].*|set(Timeout|Interval)|request(AnimationFrame|IdleCallback)|queueMicrotask|startTransition|then|catch|finally|addEventListener|subscribe.*|on[A-Z].*|openContextMenu|toast|confirm|debounce|throttle|memo|forwardRef|lazy|createRoot|.+(Entries|Menu|Items))$/;
const OK = /store-read-ok\b/;

export interface Read {
  file: string;
  line: number;
  /** The component or hook it renders in. */
  fn: string;
  /** What was called (a store getter, or a helper that reads one). */
  callee: string;
}

type Key = string; // "rel/file.ts#name", or "rel/file.ts#name@pos" for a function declared inside another
interface Mod {
  rel: string;
  ast: t.File;
  lines: string[];
  /** Local import name → source key. */
  imports: Map<string, Key>;
  /** Re-exports: exported name → source key. */
  reexports: Map<string, Key>;
  /** `import * as ns`: ns → source file. */
  namespaces: Map<string, string>;
}

function walk(dir: string, out: string[]) {
  for (const n of readdirSync(dir)) {
    const p = join(dir, n);
    if (statSync(p).isDirectory()) {
      if (n !== "gen" && n !== "node_modules") walk(p, out);
    } else if (/\.tsx?$/.test(n) && !/\.(test|d)\.tsx?$/.test(n) && !n.endsWith(".gen.ts")) out.push(p);
  }
}

function resolveImport(src: string, fromRel: string, files: Set<string>): string | undefined {
  let base: string;
  if (src.startsWith("@/")) base = src.slice(2);
  else if (src.startsWith(".")) base = join(dirname(fromRel), src).replaceAll("\\", "/");
  else return undefined;
  for (const c of [base, `${base}.ts`, `${base}.tsx`, `${base}/index.ts`, `${base}/index.tsx`]) if (files.has(c)) return c;
  return undefined;
}

/** The identifier a function is known by: its own name, its variable, or the variable it is wrapped for (memo(…)). */
function fnId(p: NodePath<t.Function>): t.Identifier | undefined {
  const n = p.node;
  if (t.isFunctionDeclaration(n) && n.id) return n.id;
  let up: NodePath = p.parentPath!;
  if (up.isCallExpression() && t.isIdentifier(up.node.callee) && /^(memo|forwardRef)$/.test(up.node.callee.name)) up = up.parentPath!;
  if (up.isVariableDeclarator() && t.isIdentifier(up.node.id)) return up.node.id;
  return undefined;
}

const isRender = (name: string) => /^[A-Z]/.test(name) || /^use[A-Z0-9]/.test(name);
/** A function's key: file#name at module level, file#name@position for one declared inside another function. */
const keyOf = (rel: string, id: t.Identifier, top: boolean): Key => (top ? `${rel}#${id.name}` : `${rel}#${id.name}@${id.start}`);

/** A function the caller runs synchronously during the enclosing function's own run. */
function runsInline(p: NodePath<t.Function>): boolean {
  const par = p.parentPath;
  if (par?.isCallExpression() && par.node.callee === p.node) return true; // (() => …)()
  if (par?.isCallExpression() && par.node.arguments.includes(p.node as t.Expression)) {
    // A callback argument runs during the call, unless the callee is one that keeps it for later
    // or the call makes an event handler (onClick={wrap(() => …)}).
    const attr = par.parentPath?.isJSXExpressionContainer() && par.parentPath.parentPath;
    if (attr && attr.isJSXAttribute() && /^on[A-Z]/.test(String(attr.node.name.name))) return false;
    const c = par.node.callee;
    const name = t.isIdentifier(c) ? c.name : t.isMemberExpression(c) && t.isIdentifier(c.property) ? c.property.name : "";
    return name === "useMemo" || !DEFERS.test(name);
  }
  return !!par?.isJSXExpressionContainer() && !!par.parentPath?.isJSXElement(); // {(x) => …} as a child
}

/**
 * Where a read runs: the named function it makes a store read (a helper; `below`: calls with fewer
 * arguments read, so a read in the default of parameter i spares calls that pass it), or the
 * component/hook it is a render read in.
 */
function context(rel: string, p: NodePath): { helper?: Key; below?: number; render?: string } {
  let f = p.getFunctionParent();
  while (f && runsInline(f)) f = f.parentPath!.getFunctionParent();
  if (!f) return {}; // module level: runs once at import, not in render
  const id = fnId(f);
  if (!id) return {}; // an anonymous callback: an effect, a handler, a timer
  if (isRender(id.name)) return { render: id.name };
  const param = p.findParent((a) => a.parentPath === f && a.listKey === "params");
  const below = param?.isAssignmentPattern() ? Number(param.key) + 1 : Infinity;
  return { helper: keyOf(rel, id, !!f.scope.parent?.path.isProgram()), below };
}

export function scan(srcDir: string): Read[] {
  const abs: string[] = [];
  walk(srcDir, abs);
  const rels = abs.map((a) => relative(srcDir, a).replaceAll("\\", "/"));
  const files = new Set(rels);
  const mods: Mod[] = [];
  for (const [i, rel] of rels.entries()) {
    const code = readFileSync(abs[i]!, "utf8");
    const ast = parseSync(code, { filename: rel, configFile: false, babelrc: false, sourceType: "module", parserOpts: { plugins: rel.endsWith(".tsx") ? ["typescript", "jsx"] : ["typescript"] } });
    if (!ast) continue;
    const m: Mod = { rel, ast, lines: code.split("\n"), imports: new Map(), reexports: new Map(), namespaces: new Map() };
    for (const s of ast.program.body) {
      if (t.isImportDeclaration(s)) {
        const from = resolveImport(s.source.value, rel, files);
        if (!from) continue;
        for (const sp of s.specifiers) if (t.isImportNamespaceSpecifier(sp)) m.namespaces.set(sp.local.name, from);
        for (const sp of s.specifiers) if (t.isImportSpecifier(sp)) m.imports.set(sp.local.name, `${from}#${t.isIdentifier(sp.imported) ? sp.imported.name : sp.imported.value}`);
      } else if (t.isExportNamedDeclaration(s) && s.source) {
        const from = resolveImport(s.source.value, rel, files);
        if (!from) continue;
        for (const sp of s.specifiers) if (t.isExportSpecifier(sp) && t.isIdentifier(sp.exported) && t.isIdentifier(sp.local)) m.reexports.set(sp.exported.name, `${from}#${sp.local.name}`);
      }
    }
    mods.push(m);
  }
  const byRel = new Map(mods.map((m) => [m.rel, m]));
  // Store reads: key → calls with fewer arguments than this read the store.
  const reads = new Map<Key, number>(Object.entries(SEEDS).flatMap(([f, ns]) => ns.map((n) => [`${f}#${n}`, Infinity] as const)));
  const isRead = (k: Key, p: NodePath<t.CallExpression>) => (p.node.arguments.length < (reads.get(k) ?? 0) ? k : undefined);
  const follow = (k: Key): Key => {
    for (let i = 0; i < 10; i++) {
      const [f, n] = k.split("#") as [string, string];
      const r = byRel.get(f)?.reexports.get(n);
      if (!r) break;
      k = r;
    }
    return k;
  };
  /** The key of the function a name refers to here (an import, or a function of this file). */
  const nameKey = (m: Mod, p: NodePath, name: string): Key | undefined => {
    const b = p.scope.getBinding(name);
    if (!b) return undefined;
    if (b.kind !== "module") return keyOf(m.rel, b.identifier, b.scope.path.isProgram());
    const k = m.imports.get(name);
    return k && follow(k);
  };
  /** The store-read key a call resolves to, if it is one. */
  const calleeKey = (m: Mod, p: NodePath<t.CallExpression>): Key | undefined => {
    const c = p.node.callee;
    if (t.isIdentifier(c)) {
      const k = nameKey(m, p, c.name);
      return k && isRead(k, p);
    }
    if (t.isMemberExpression(c) && t.isIdentifier(c.property) && !c.computed) {
      const obj = t.isIdentifier(c.object) ? c.object.name : "";
      const prop = c.property.name;
      const ns = m.namespaces.get(obj);
      if (ns && p.scope.getBinding(obj)?.kind === "module") return isRead(follow(`${ns}#${prop}`), p);
      if (MEMBER_SEEDS.some(([o, q]) => q === prop && (o === "*" || o === obj))) return `${obj || "?"}.${prop}`;
    }
    return undefined;
  };
  // Grow the set of helpers that read a store until it settles; the last pass collects the render reads.
  let found: Read[] = [];
  const taint = (helper: Key, below: number) => {
    if ((reads.get(helper) ?? 0) >= below) return false;
    reads.set(helper, below);
    return true;
  };
  for (let grew = true; grew; ) {
    grew = false;
    found = [];
    for (const m of mods) {
      traverse(m.ast, {
        // `get = getSetting`: a getter as a parameter's default; calls that leave it out read the store.
        AssignmentPattern(p) {
          const f = p.parentPath;
          if (!f?.isFunction() || p.listKey !== "params" || !t.isIdentifier(p.node.right)) return;
          const k = nameKey(m, p, p.node.right.name);
          const id = k && reads.get(k) === Infinity && fnId(f);
          if (id && !isRender(id.name) && taint(keyOf(m.rel, id, !!f.scope.parent?.path.isProgram()), Number(p.key) + 1)) grew = true;
        },
        CallExpression(p) {
          const k = calleeKey(m, p);
          if (!k) return;
          const line = p.node.loc!.start.line;
          if (OK.test(m.lines[line - 1] ?? "") || OK.test(m.lines[line - 2] ?? "")) return;
          const ctx = context(m.rel, p);
          if (ctx.helper) {
            if (taint(ctx.helper, ctx.below!)) grew = true;
          } else if (ctx.render) found.push({ file: m.rel, line, fn: ctx.render, callee: k.split("#").pop()!.split("@")[0]! });
        },
      });
    }
  }
  return found.sort((a, b) => a.file.localeCompare(b.file) || a.line - b.line);
}

if (import.meta.main) {
  for (const r of scan(resolve(import.meta.dirname, "../../src"))) console.log(`src/${r.file}:${r.line}  ${r.fn} → ${r.callee}()`);
}
