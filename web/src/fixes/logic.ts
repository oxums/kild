// Known failures and their fixes (D146, core/fixes). The server's catalog is
// bundled (catalog.gen.json, refreshed by core/fixes TestWebMirror), so a hint
// shows in the same frame as its error, with no request and no layout shift;
// the live catalog from GET /v1/fixes replaces it once loaded (it also has
// patterns plugins registered). Patterns use the syntax RE2 and JavaScript
// share and always match case-insensitively, exactly as on the server.
import type { ResourcePatch } from "@/api/api";
import type { JsonSchema, StagedChange } from "@/api/types";
import { messageParts } from "@/sandboxes/logic";
import { fieldDoc } from "@/screens/diff";
import bundled from "./catalog.gen.json";

/** Every message of the card, what it means and what to do. */
export const FIX_HELP = "../site/src/content/docs/guides/how-to-fix.mdx#troubleshooting";

/** `check`: Kild can run the command itself, as root when `root` is set; its `port` is a number or absent. `manual`: why it can't. */
export type FixStep = { text?: string; command?: string; check?: string; root?: boolean; port?: string; manual?: string };
export type FixCommand = Omit<FixStep, "text"> & { command: string };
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

/** Checks take a port from the error's text, which is not to be trusted: 1 to 65535 and nothing else (core/fixes validPort). */
export const validPort = (s: string) => /^[1-9]\d{0,4}$/.test(s) && Number(s) <= 65535;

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
      steps: (p.steps ?? []).map(({ text: words, command, port, ...s }) => {
        const step: FixStep = { ...(words && { text: fill(words) }), ...(command && { command: fill(command) }), ...s };
        if (!port) return step;
        const at = fill(port);
        if (validPort(at)) return { ...step, port: at };
        const { check: _, root: __, ...plain } = step;
        return plain;
      }),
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
export function stepGroups(steps: readonly FixStep[]): { text?: string; commands: FixCommand[] }[] {
  const out: { text?: string; commands: FixCommand[] }[] = [];
  for (const { text, ...s } of steps) {
    const last = out[out.length - 1];
    const own = s.command ? [s as FixCommand] : [];
    if (!text && own.length && last) last.commands.push(...own);
    else out.push({ ...(text ? { text } : {}), commands: own });
  }
  return out;
}

/** A short step text such as "Debian / Ubuntu" names who its command is for: shown as a caption, not a sentence. */
export const isLabel = (text: string) => text.length <= 24 && !/[.:,]/.test(text);

/** What a suggestion without a change asks for, in a few words. */
export function stepWords(steps: readonly FixStep[]): string {
  const n = steps.filter((s) => s.command).length;
  const runs = steps.filter((s) => s.command && s.check).length;
  if (!n) return "Something to do by hand";
  if (!runs) return n === 1 ? "One command to run yourself" : `${n} commands to run yourself`;
  if (runs < n) return `${n} commands, and Kild can run ${runs === 1 ? "one" : runs} of them`;
  return n === 1 ? "A check that Kild can run" : `${n} checks that Kild can run`;
}

/**
 * The patch that takes a staged suggestion back: each field as it was in the
 * draft before, which may be an edit of its own. Discarding the change would
 * bring back what is live instead.
 */
export function undoPatch(changes: readonly Pick<StagedChange, "path" | "before">[]): ResourcePatch {
  const out: ResourcePatch = {};
  for (const { path, before } of changes) {
    const at = path.indexOf(".");
    const key = path.slice(at + 1);
    if (path === "source") out.source = before as ResourcePatch["source"];
    else if (path.startsWith("config.")) (out.config ??= {})[key] = before ?? null;
    else if (path.startsWith("variables.")) (out.variables ??= {})[key] = (before as string | undefined) ?? null;
  }
  return out;
}

const imageParts = (source: unknown) => /^(.*?)(?::([^:/@]+))?$/.exec((source as { image?: string } | undefined)?.image ?? "") ?? [];

/**
 * What a suggested change sets: "Memory limit: 1gb, LOG_LEVEL: debug". A
 * suggestion's title and reason are the model's words, and a log can put words
 * into its mouth: what one press stages is said by Kild, before it is pressed.
 */
export function changeWords(changes: readonly Pick<StagedChange, "path" | "before" | "after">[], schema?: JsonSchema): string {
  const words = changes.map(({ path, before, after }) => {
    const key = path.slice(path.indexOf(".") + 1);
    if (path === "source") {
      const [image, repo, tag] = imageParts(after);
      return tag && repo === imageParts(before)[1] ? `Image tag: ${tag}` : `Image: ${image || "none"}`; // a narrow line cuts off the end, which is what changes
    }
    const setting = path.startsWith("config.");
    const name = (setting && schema?.properties?.[key]?.title) || key;
    if (after === undefined || after === null) return setting ? `${name}: as by default` : `${name}: removed`;
    return `${name}: ${typeof after === "string" ? after || '""' : fieldDoc(path, after, schema, { reveal: true, human: true }).slice(key.length + 2)}`;
  });
  return words.join(", ") || "Changes nothing any more";
}
