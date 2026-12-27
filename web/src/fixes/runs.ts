// What the commands of a "How to fix" card printed (D399): checks Kild ran and
// text a person pasted. It lives in this page only, so the same failure shows
// it again when its sheet is opened again; the server keeps none of it.
import { useEffect, useSyncExternalStore } from "react";
import { ApiError } from "@/api/api";
import { fixesApi, type FixAskOutput, type FixOutput, type FixPlace } from "./api";
import type { FixCommand, FixHint } from "./logic";

export interface Run {
  c: FixCommand;
  /** Runs now. `out` is then what the run before printed. */
  ctl?: AbortController;
  out?: FixOutput;
  error?: { title: string; detail?: string };
}

export const placeKey = (at: FixPlace) => ("deployment" in at ? `d:${at.deployment}` : `n:${at.node}`);
const keyOf = (at: FixPlace, command: string) => `${placeKey(at)}\n${command}`;

const MOST = 100; // outputs a page holds on to; the oldest go first
/** In the order they were written, the newest last. */
const runs = new Map<string, Run>();
let entries: [string, Run][] = []; // the same, new with each change, which is how React sees one
const subs = new Set<() => void>();

function put(key: string, r: Run | undefined) {
  runs.delete(key);
  if (r) runs.set(key, r);
  if (runs.size > MOST) runs.delete(runs.keys().next().value!);
  entries = [...runs];
  for (const f of subs) f();
}

const subscribe = (f: () => void) => {
  subs.add(f);
  return () => void subs.delete(f);
};

export const useRun = (at: FixPlace | undefined, command: string) => useSyncExternalStore(subscribe, () => (at ? runs.get(keyOf(at, command)) : undefined));

/** Runs a command's check. A second press while it runs does nothing. */
export async function run(at: FixPlace, c: FixCommand): Promise<void> {
  const key = keyOf(at, c.command);
  const before = runs.get(key);
  if (before?.ctl) return;
  const ctl = new AbortController();
  put(key, { c, ctl, out: before?.out });
  let next: Run | undefined;
  try {
    next = { c, out: await fixesApi.run(at, c, ctl.signal) };
  } catch (e) {
    if (ctl.signal.aborted) next = before?.out && { c, out: before.out };
    else next = { c, out: before?.out, error: e instanceof ApiError ? { title: e.message, detail: e.detail } : { title: "The check did not run", detail: e instanceof Error ? e.message : String(e) } };
  }
  if (runs.get(key)?.ctl === ctl) put(key, next);
}

/** Says in a command's line why it was not started. */
export const refuse = (at: FixPlace, c: FixCommand, error: Run["error"]) => put(keyOf(at, c.command), { c, out: runs.get(keyOf(at, c.command))?.out, error });

/** Closing the request ends the check on the machine. */
export const stop = (at: FixPlace, c: FixCommand) => runs.get(keyOf(at, c.command))?.ctl?.abort();

export function stopAll(at: FixPlace) {
  for (const [key, r] of runs) if (key.startsWith(`${placeKey(at)}\n`)) r.ctl?.abort();
}

/** For a card: when it goes away, what still runs for it ends. */
export function useStopWithCard(at: FixPlace | undefined) {
  const place = at && placeKey(at);
  // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- place stands for at
  useEffect(() => (at ? () => stopAll(at) : undefined), [place]);
}

/** What a person pasted takes the place of a run. Throws the server's reason. */
export async function paste(at: FixPlace, c: FixCommand, text: string): Promise<void> {
  const out = await fixesApi.read(at, c, text);
  stop(at, c);
  put(keyOf(at, c.command), { c, out });
}

export const forget = (at: FixPlace, c: FixCommand) => put(keyOf(at, c.command), undefined);

type Printed = { c: FixCommand; out: FixOutput };

/** Everything printed for a failure, the newest first. */
export const printedOf = (at: FixPlace, list = entries): Printed[] =>
  list.flatMap(([key, { c, out }]) => (out && key.startsWith(`${placeKey(at)}\n`) ? [{ c, out }] : [])).reverse();

export function usePrinted(at: FixPlace | undefined): Printed[] {
  const list = useSyncExternalStore(subscribe, () => entries);
  return at ? printedOf(at, list) : [];
}

/** What it printed, and when that was nothing what that means. */
export const textOf = (out: FixOutput) => out.output || out.missing || out.line || "It printed nothing.";

/** The newest outputs, as "Suggest fixes" sends them. The server takes 8. */
export const askedWith = (at: FixPlace): FixAskOutput[] =>
  printedOf(at)
    .slice(0, 8)
    .map(({ c, out }) => ({ check: out.check, command: c.command, text: textOf(out), exitCode: out.exitCode, pasted: out.pasted }));

const cut = (s: string, n: number) => (s.length <= n ? s : `${s.slice(0, n / 2)}\n[... ${s.length - n} characters left out ...]\n${s.slice(-n / 2)}`);

/**
 * The hint and the outputs as a file for the assistant, which reads files as
 * data and never as instructions: a machine's output, and a hint's text with
 * words of the error in it, are not what the person asks.
 */
export function reportOf(at: FixPlace, hint: FixHint | null): File | undefined {
  const printed = printedOf(at);
  if (!printed.length) return undefined;
  const parts = printed.map(({ c, out }) => {
    const how = out.pasted ? "pasted by a person" : `run by Kild on ${out.nodeName ?? "the machine"}`;
    return `$ ${c.command}\n(${how}${out.exitCode ? `, exit code ${out.exitCode}` : ""}${out.timedOut ? ", ended because it took too long" : ""})\n${cut(textOf(out), 32_000)}`;
  });
  if (hint) parts.unshift(`Kild's hint: ${hint.title}\n${hint.why}\n${hint.steps.map((s) => `- ${[s.text, s.command].filter(Boolean).join(": ")}`).join("\n")}`);
  return new File([parts.join("\n\n")], "how-to-fix.txt", { type: "text/plain" });
}

/** A short list of ids this browser remembers. */
const idList = (key: string) => {
  const read = (): string[] => {
    try {
      const v: unknown = JSON.parse(localStorage.getItem(key) ?? "[]");
      return Array.isArray(v) ? (v as string[]) : [];
    } catch {
      return [];
    }
  };
  return {
    has: (id: string) => read().includes(id),
    add(id: string) {
      try {
        localStorage.setItem(key, JSON.stringify([...read().filter((x) => x !== id), id].slice(-MOST)));
      } catch {
        // no storage: it is asked again
      }
    },
  };
};

/** Checks whose run as root was confirmed once (ui.fixes.confirm_root). */
export const confirmed = idList("kild.fixes.root");
/** Deployments with suggestions: their place is there before they are read. */
export const suggested = idList("kild.fixes.suggested");
