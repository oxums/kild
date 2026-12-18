// Known failures and their fixes (D146, core/fixes). The server's catalog is
// bundled (catalog.gen.json, refreshed by core/fixes TestWebMirror), so a hint
// shows in the same frame as its error, with no request and no layout shift;
// the live catalog from GET /v1/fixes replaces it once loaded (it also has
// patterns plugins registered). Patterns use the syntax RE2 and JavaScript
// share and always match case-insensitively, exactly as on the server.
import { messageParts } from "@/sandboxes/logic";
import bundled from "./catalog.gen.json";

export type FixStep = { text?: string; command?: string };
export type FixHint = { code: string; title: string; why: string; steps: FixStep[]; docs?: string };
export type FixPattern = FixHint & { match: string };
export type Compiled = { p: FixPattern; re: RegExp }[];

/** Compiles a catalog; a pattern this browser can't read is skipped, not fatal. */
export function compile(ps: readonly FixPattern[]): Compiled {
  return ps.flatMap((p) => {
    try {
      return [{ p, re: new RegExp(p.match, "i") }];
    } catch {
      return [];
    }
  });
}

export const builtin: Compiled = compile(bundled as FixPattern[]);

/** The hint for the first pattern matching text, with {1}…{9} filled from its groups; null when none. */
export function explain(text: string | null | undefined, list: Compiled = builtin): FixHint | null {
  if (!text) return null;
  for (const { p, re } of list) {
    const m = re.exec(text);
    if (!m) continue;
    const fill = (s: string) => s.replace(/\{([1-9])\}/g, (all, i: string) => m[Number(i)] ?? all);
    return {
      code: p.code,
      title: fill(p.title),
      why: fill(p.why),
      steps: (p.steps ?? []).map((s) => ({ ...(s.text ? { text: fill(s.text) } : {}), ...(s.command ? { command: fill(s.command) } : {}) })),
      ...(p.docs ? { docs: p.docs } : {}),
    };
  }
  return null;
}

/** A message that quotes its own fix command already explains itself: the catalog's hint would repeat it. */
export function explainsItself(text: string | null | undefined): boolean {
  return messageParts(text ?? "").some((p) => p.command);
}

/** The hint to show under a message: none when the message explains itself or nothing matches. */
export function hintFor(text: string | null | undefined, list: Compiled = builtin): FixHint | null {
  return explainsItself(text) ? null : explain(text, list);
}

/** Every command of a hint, one per line, for "Copy all commands". */
export function allCommands(h: FixHint): string {
  return h.steps.flatMap((s) => (s.command ? [s.command] : [])).join("\n");
}

/** Steps as numbered items: a step with only a command belongs to the item before it. */
export function stepGroups(steps: readonly FixStep[]): { text?: string; commands: string[] }[] {
  const out: { text?: string; commands: string[] }[] = [];
  for (const s of steps) {
    const last = out[out.length - 1];
    if (!s.text && s.command && last) last.commands.push(s.command);
    else out.push({ ...(s.text ? { text: s.text } : {}), commands: s.command ? [s.command] : [] });
  }
  return out;
}

/** A short step text such as "Debian / Ubuntu" names who its command is for: shown as a caption, not a sentence. */
export const isLabel = (text: string) => text.length <= 24 && !/[.:,]/.test(text);
