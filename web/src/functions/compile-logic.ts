// Pure helpers of compiling from the editor (D363): where the problems are,
// what a language's toolchain row says, which key does what, and a component's
// imports in groups. Tested in compile.test.ts.
import { bytes } from "@/lib/format";
import type { Component, ComponentImport, Diagnostic } from "./compile-stream";

/** The languages f/wasm compiles, as people call them. The server's own label wins once it is known. */
export const wasmLanguages: Record<string, string> = { rust: "Rust", go: "Go", javascript: "JavaScript or TypeScript", python: "Python" };

/** A language's toolchain on the builder (GET /v1/function-toolchains). */
export interface Toolchain {
  language: string;
  label: string;
  /** "rust 1.100" */
  runtime: string;
  state: "missing" | "getting" | "ready" | "failed";
  /** About what Get downloads; ready: what it takes on the disk. */
  sizeBytes: number;
  doneBytes?: number;
  totalBytes?: number;
  error?: string;
  image?: string;
}

/** After the last bytes comes a phase of setting up, and no number moves in it. */
const SETTING_UP = 0.99;

/** How far a download is, 0 to 1; undefined while that is unknown. */
export function progressOf(done?: number, total?: number): number | undefined {
  if (!done || !total) return undefined;
  const part = done / total;
  return part >= SETTING_UP ? undefined : part;
}

export interface ToolchainLook {
  /** The line under the name. */
  status: string;
  /** What the button does; none while it is here or on its way. */
  action?: "Get" | "Retry";
  /** getting: 0 to 1, or undefined while it can't be known. */
  progress?: number;
  /** getting: the ring in words. */
  spoken?: string;
}

export function toolchainLook(t: Toolchain): ToolchainLook {
  const size = t.sizeBytes ? bytes(t.sizeBytes, 1) : "";
  switch (t.state) {
    case "missing":
      return { status: size ? `About ${size} to download, once` : "Not downloaded yet", action: "Get" };
    case "failed":
      return { status: "It didn't arrive", action: "Retry" };
    case "ready":
      return { status: size ? `Ready, ${size} on the disk` : "Ready" };
    case "getting": {
      const progress = progressOf(t.doneBytes, t.totalBytes);
      if (progress !== undefined) return { status: `${bytes(t.doneBytes!, 1)} of ${bytes(t.totalBytes!, 1)}`, progress, spoken: `${Math.round(progress * 100)} percent` };
      const last = !!t.doneBytes;
      return { status: last ? "Setting it up" : "Starting the download", spoken: last ? "Setting it up" : "Starting the download" };
    }
  }
}

/** What Ctrl+S does (Ctrl+Shift+S: shift). Only a function that is compiled, with ui.functions.compile_on_save on, has two actions. */
export const saveAction = (shift: boolean, compiled: boolean, compileOnSave: boolean): "compile" | "deploy" => (compiled && compileOnSave && !shift ? "compile" : "deploy");

// ---- problems ----

/** It can be shown at a place in one of the function's own files. */
export const hasPlace = (d: Diagnostic) => !!d.file && !d.generated;

export interface ProblemGroup {
  title: string;
  /** Set when a click can go there. */
  file?: string;
  items: Diagnostic[];
}

/** By file, in the order of the file list; then what has no place in them. */
export function groupProblems(ds: readonly Diagnostic[], paths: readonly string[]): ProblemGroup[] {
  const by = new Map<string, ProblemGroup>();
  for (const d of ds) {
    const file = hasPlace(d) ? d.file : undefined;
    const title = file ?? (d.generated ? "In generated code" : "The component");
    const g = by.get(title) ?? { title, file, items: [] };
    g.items.push(d);
    by.set(title, g);
  }
  const rank = (g: ProblemGroup) => (g.file ? (paths.includes(g.file) ? paths.indexOf(g.file) : paths.length) : paths.length + 1);
  return [...by.values()].sort((a, b) => rank(a) - rank(b));
}

export interface Counts {
  errors: number;
  warnings: number;
}
/** The badge of each file in the file list. */
export function countsByFile(ds: readonly Diagnostic[]): Map<string, Counts> {
  const out = new Map<string, Counts>();
  for (const d of ds) {
    if (!hasPlace(d)) continue;
    const c = out.get(d.file!) ?? { errors: 0, warnings: 0 };
    c[d.severity === "error" ? "errors" : "warnings"]++;
    out.set(d.file!, c);
  }
  return out;
}

/** Where a click on the result goes: the first error with a place, else the first warning with one. */
export const firstProblem = (ds: readonly Diagnostic[]) => ds.find((d) => d.severity === "error" && hasPlace(d)) ?? ds.find(hasPlace);

// ---- what a component uses ----

export interface ImportGroup {
  label: string;
  state: ComponentImport["state"];
  details: string[];
  /** The interfaces behind it. */
  names: string[];
  causes: string[];
  fixes: string[];
}

const RANK = { missing: 0, ok: 1, denied: 2 } as const;

/** One row per thing in plain words: what the runner lacks first, what it only refuses last. */
export function groupImports(c: Component): ImportGroup[] {
  const by = new Map<string, ImportGroup>();
  const add = (list: string[], v?: string) => void (v && !list.includes(v) && list.push(v));
  for (const i of c.imports) {
    const key = `${i.state} ${i.label}`;
    const g = by.get(key) ?? { label: i.label, state: i.state, details: [], names: [], causes: [], fixes: [] };
    add(g.details, i.detail);
    add(g.names, i.name);
    add(g.causes, i.cause);
    add(g.fixes, i.fix);
    by.set(key, g);
  }
  return [...by.values()].sort((a, b) => RANK[a.state] - RANK[b.state]);
}

/** The Exports chips (Exports.tsx) for what a component exports. */
export function exportKeys(c: Component): string[] {
  const used = c.exports.filter((e) => e.state === "ok").map((e) => e.name);
  return [
    ["http", "wasi:http/"],
    ["schedule", "kild:function/schedule"],
    ["queue", "kild:function/queue"],
  ].flatMap(([key, name]) => (used.some((u) => u.startsWith(name!)) ? [key!] : []));
}
