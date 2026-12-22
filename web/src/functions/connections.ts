// What a function reaches with its own token (D358), without React: the words
// of a row, which language comes first, and what is still only staged.
import type { FunctionConnectionView, FunctionLanguageView } from "./api";
import { langOf, type Lang } from "./logic";

/** What the function may do there, or what to use instead. byHand: the code would not work, its variables do. */
export function accessText(c: FunctionConnectionView, byHand: boolean): string {
  if (byHand) return "Use its variables";
  if (c.state === "sql_off") return "SQL is off";
  return `Can ${c.access.join(" and ")}`;
}

const byPreset: Record<string, string> = { node: "javascript", bun: "javascript", python: "python", go: "go", rust: "rust" };
const byFile: Partial<Record<Lang, string>> = { ts: "javascript", js: "javascript", py: "python", go: "go", rs: "rust" };
/** A file name in each language, for the colours. */
export const fileIn: Record<string, string> = { rust: "app.rs", go: "app.go", javascript: "app.js", python: "app.py" };

/** The language picked last, else the function's own, else the first. */
export function pickLanguage(languages: readonly FunctionLanguageView[], last: string | null, fn: { preset?: string; entry?: string }): string {
  const own = byPreset[fn.preset ?? ""] ?? byFile[langOf(fn.entry ?? "")];
  return [last, own].find((id) => languages.some((l) => l.id === id)) ?? languages[0]?.id ?? "";
}

/** How many resources the draft refers to that the applied connections lack. */
export const stagedCount = (references: readonly string[], connections: readonly FunctionConnectionView[]) => references.filter((id) => !connections.some((c) => c.id === id)).length;

export const stagedText = (n: number) => (n === 1 ? "1 connection is staged. It works once you apply the changes." : `${n} connections are staged. They work once you apply the changes.`);

// ---- the language, remembered in this browser for every function ----

const LAST = "kild.functions.language";

export function lastLanguage(): string | null {
  try {
    return localStorage.getItem(LAST);
  } catch {
    return null;
  }
}

export function keepLanguage(id: string) {
  try {
    localStorage.setItem(LAST, id);
  } catch {
    // storage full or off: the language just isn't kept
  }
}
