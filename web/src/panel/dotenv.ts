// .env parsing and writing for the Variables tab's raw editor, following the
// dotenv conventions (https://github.com/motdotla/dotenv#rules): comments,
// `export` prefixes, single quotes literal, double quotes with \n escapes and
// multi-line values, inline comments after unquoted values.

const NAME = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** Why a variable name can't be used, or null. */
export function nameProblem(name: string, taken?: Set<string>): string | null {
  if (!name) return "Name it first";
  if (!NAME.test(name)) return "Use letters, digits and _, not starting with a digit";
  if (name.toUpperCase().startsWith("KILD_")) return "KILD_ is reserved for variables Kild adds";
  if (taken?.has(name)) return `${name} already exists`;
  return null;
}

export interface DotenvError {
  line: number;
  message: string;
}

export function parseDotenv(text: string): { vars: Record<string, string>; errors: DotenvError[] } {
  const vars: Record<string, string> = {};
  const errors: DotenvError[] = [];
  const seen = new Map<string, number>();
  const lines = text.split(/\r?\n/);
  for (let i = 0; i < lines.length; i++) {
    const n = i + 1;
    const raw = lines[i]!.trim();
    if (!raw || raw.startsWith("#")) continue;
    const body = raw.replace(/^export\s+/, "");
    const eq = body.indexOf("=");
    if (eq <= 0) {
      errors.push({ line: n, message: "Expected NAME=value" });
      continue;
    }
    const key = body.slice(0, eq).trim();
    let rest = body.slice(eq + 1).trim();
    let value: string;
    if (rest.startsWith('"')) {
      // Double quotes may span lines until the closing quote.
      let acc = rest.slice(1);
      let j = i;
      let close = findClose(acc);
      while (close < 0 && j + 1 < lines.length) {
        j++;
        acc += `\n${lines[j]}`;
        close = findClose(acc);
      }
      if (close < 0) {
        errors.push({ line: n, message: "Missing closing \"" });
        i = j;
        continue;
      }
      value = acc.slice(0, close).replace(/\\n/g, "\n").replace(/\\"/g, '"').replace(/\\\\/g, "\\");
      i = j;
    } else if (rest.startsWith("'")) {
      const close = rest.indexOf("'", 1);
      if (close < 0) {
        errors.push({ line: n, message: "Missing closing '" });
        continue;
      }
      value = rest.slice(1, close);
    } else {
      const hash = rest.search(/\s#/);
      if (hash >= 0) rest = rest.slice(0, hash);
      value = rest.trim();
    }
    const problem = nameProblem(key);
    if (problem) {
      errors.push({ line: n, message: `${key}: ${problem}` });
      continue;
    }
    const prev = seen.get(key);
    if (prev) errors.push({ line: n, message: `${key} is already set on line ${prev}` });
    seen.set(key, n);
    vars[key] = value;
  }
  return { vars, errors };
}

function findClose(s: string): number {
  for (let k = 0; k < s.length; k++) {
    if (s[k] === "\\") k++;
    else if (s[k] === '"') return k;
  }
  return -1;
}

export function toDotenv(vars: Record<string, string>): string {
  return Object.entries(vars)
    .map(([k, v]) => `${k}=${/^[^\s"'#\\]*$/.test(v) ? v : `"${v.replace(/\\/g, "\\\\").replace(/"/g, '\\"').replace(/\n/g, "\\n")}"`}`)
    .join("\n");
}

/** Edits that turn `from` into `to`: changed or new values, and null for removed names. */
export function diffVars(from: Record<string, string>, to: Record<string, string>): Record<string, string | null> {
  const out: Record<string, string | null> = {};
  for (const [k, v] of Object.entries(to)) if (from[k] !== v) out[k] = v;
  for (const k of Object.keys(from)) if (!(k in to)) out[k] = null;
  return out;
}

/** A staged variable value: a string, or the stored shape {value, sealed}. A sealed one's value is ciphertext: never shown. */
export function stagedValue(after: unknown): { value?: string; sealed: boolean } {
  if (after && typeof after === "object") {
    const o = after as { value?: unknown; sealed?: unknown };
    return o.sealed ? { sealed: true } : { value: o.value == null ? "" : String(o.value), sealed: false };
  }
  return { value: after == null ? "" : String(after), sealed: false };
}
