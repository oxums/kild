// The template condition language on the client, so `when` shows and hides
// inputs as you type. A port of core/templates/cond.go (keep in step):
// ${A} truthy, == != < <= > >= (numbers, then versions), ! && || ( ),
// quoted values, a bare name left of a comparison is that input, and
// ${COND ? a : b} in computed defaults.

type Lookup = (name: string) => string | undefined;

const NAME = /^[A-Za-z_][A-Za-z0-9_]*$/;
const OPS = ["&&", "||", "==", "!=", "<=", ">=", "<", ">", "!", "(", ")"];

/** How a value reads as a condition: anything but "", false, 0, no, off, null. */
export const truthy = (v: string) => !["", "false", "0", "no", "off", "null"].includes(v.trim().toLowerCase());

/** Index of the } closing a ${ whose body starts at `from`, or -1. */
function closing(s: string, from: number): number {
  let depth = 1;
  for (let i = from; i < s.length; i++) {
    if (s[i] === "$" && s[i + 1] === "{") {
      depth++;
      i++;
    } else if (s[i] === "}" && --depth === 0) return i;
  }
  return -1;
}

/** Index of c in s outside quotes and ${…}, or -1. */
function topLevel(s: string, c: string): number {
  let quote = "";
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]!;
    if (quote) {
      if (ch === quote) quote = "";
    } else if (ch === '"' || ch === "'") quote = ch;
    else if (ch === "$" && s[i + 1] === "{") {
      const end = closing(s, i + 2);
      if (end < 0) return -1;
      i = end;
    } else if (ch === c) return i;
  }
  return -1;
}

function isTernary(expr: string): boolean {
  const m = /^[A-Za-z0-9_]*/.exec(expr)![0];
  if (!m) return !!expr && `!("'`.includes(expr[0]!) && expr.includes("?");
  const rest = expr.slice(m.length);
  return !!rest && " \t=!<>&|".includes(rest[0]!) && rest.includes("?");
}

function ternary(expr: string, lookup: Lookup): string {
  const q = topLevel(expr, "?");
  if (q < 0) return "";
  const rest = expr.slice(q + 1);
  const c = topLevel(rest, ":");
  const [yes, no] = c < 0 ? [rest, ""] : [rest.slice(0, c), rest.slice(c + 1)];
  let pick = (evaluate(expr.slice(0, q), lookup) ? yes : no).trim();
  if (pick.length >= 2 && (pick[0] === '"' || pick[0] === "'") && pick.at(-1) === pick[0]) {
    if (pick[0] === "'") return pick.slice(1, -1);
    pick = pick.slice(1, -1);
  }
  return interpolate(pick, lookup);
}

/** `${NAME}`, `${NAME:-default}`, `${NAME-default}` and `${COND ? a : b}`; unset names are empty. */
export function interpolate(s: string, lookup: Lookup): string {
  let out = "";
  for (let i = 0; i < s.length; i++) {
    if (s[i] === "$" && s[i + 1] === "$") {
      out += "$";
      i++;
      continue;
    }
    if (s[i] !== "$" || s[i + 1] !== "{") {
      out += s[i];
      continue;
    }
    const end = closing(s, i + 2);
    if (end < 0) return out + s.slice(i);
    const body = s.slice(i + 2, end);
    i = end;
    if (body.startsWith("{")) {
      out += `\${${body}}`; // ${{ … }} is Kild's, resolved at deploy
      continue;
    }
    if (isTernary(body)) {
      out += ternary(body, lookup);
      continue;
    }
    const m = /^([A-Za-z_][A-Za-z0-9_]*)(:?-)?(.*)$/s.exec(body);
    if (!m) continue;
    const v = lookup(m[1]!);
    if (m[2] === ":-") out += v ? v : interpolate(m[3]!, lookup);
    else if (m[2] === "-") out += v ?? interpolate(m[3]!, lookup);
    else out += v ?? "";
  }
  return out;
}

interface Tok {
  op: string;
  text: string;
  lit?: boolean;
}

function lex(s: string): Tok[] {
  const out: Tok[] = [];
  for (let i = 0; i < s.length; ) {
    const c = s[i]!;
    if (c === " " || c === "\t") {
      i++;
      continue;
    }
    const op = OPS.find((o) => s.startsWith(o, i));
    if (op) {
      out.push({ op, text: op });
      i += op.length;
      continue;
    }
    if (c === '"' || c === "'") {
      const end = s.indexOf(c, i + 1);
      if (end < 0) throw new Error(`unclosed ${c}`);
      out.push({ op: "", text: s.slice(i + 1, end), lit: c === "'" });
      i = end + 1;
      continue;
    }
    let j = i;
    while (j < s.length) {
      if (s[j] === "$" && s[j + 1] === "{") {
        const end = closing(s, j + 2);
        if (end < 0) throw new Error("unclosed ${");
        j = end + 1;
        continue;
      }
      if (" \t&|=!<>()".includes(s[j]!)) break;
      j++;
    }
    out.push({ op: "", text: s.slice(i, j) });
    i = j;
  }
  if (!out.length) throw new Error("empty condition");
  return out;
}

const num = (s: string) => (/^[+-]?(\d+\.?\d*|\.\d+)(e[+-]?\d+)?$/i.test(s) ? Number(s) : NaN);
const bool = (s: string) => (/^(1|t|true)$/i.test(s) ? true : /^(0|f|false)$/i.test(s) ? false : undefined);

function runs(s: string): string[] {
  return (s.toLowerCase().replace(/^v/, "").match(/\d+|[^\d.\-_+ ]+/g) ?? []) as string[];
}

/** Orders version strings: 1.9 < 1.20 < 1.20.1, and 26.4-rc-1 < 26.4. */
export function compareVersions(a: string, b: string): number {
  const ra = runs(a);
  const rb = runs(b);
  const isNum = (r: string) => /^\d+$/.test(r);
  for (let i = 0; i < ra.length && i < rb.length; i++) {
    const x = ra[i]!;
    const y = rb[i]!;
    if (isNum(x) && isNum(y)) {
      const d = BigInt(x) - BigInt(y);
      if (d) return d < 0n ? -1 : 1;
    } else if (isNum(x)) return 1;
    else if (isNum(y)) return -1;
    else if (x !== y) return x < y ? -1 : 1;
  }
  if (ra.length === rb.length) return 0;
  if (ra.length > rb.length) return isNum(ra[rb.length]!) ? 1 : -1;
  return isNum(rb[ra.length]!) ? -1 : 1;
}

function compare(a: string, b: string): number {
  a = a.trim();
  b = b.trim();
  const x = num(a);
  const y = num(b);
  if (!Number.isNaN(x) && !Number.isNaN(y)) return Math.sign(x - y);
  const p = bool(a);
  const q = bool(b);
  if (p !== undefined && p === q) return 0;
  if (a === b) return 0;
  return compareVersions(a, b) || (a < b ? -1 : 1);
}

function evaluate(expr: string, lookup: Lookup): boolean {
  const toks = lex(expr);
  let i = 0;
  const peek = (op: string) => toks[i]?.op === op;
  const b = (x: boolean) => String(x);
  const or = (): string => {
    let l = and();
    while (peek("||")) {
      i++;
      const r = and();
      l = b(truthy(l) || truthy(r));
    }
    return l;
  };
  const and = (): string => {
    let l = not();
    while (peek("&&")) {
      i++;
      const r = not();
      l = b(truthy(l) && truthy(r));
    }
    return l;
  };
  const not = (): string => {
    if (peek("!")) {
      i++;
      return b(!truthy(not()));
    }
    return cmp();
  };
  const cmp = (): string => {
    const l = primary(true);
    const op = toks[i]?.op ?? "";
    if (!["==", "!=", "<", "<=", ">", ">="].includes(op)) return l;
    i++;
    const c = compare(l, primary(false));
    return b(op === "==" ? c === 0 : op === "!=" ? c !== 0 : op === "<" ? c < 0 : op === "<=" ? c <= 0 : op === ">" ? c > 0 : c >= 0);
  };
  const primary = (varPos: boolean): string => {
    const t = toks[i++];
    if (!t) throw new Error("the condition ends too early");
    if (t.op === "(") {
      const v = or();
      if (!peek(")")) throw new Error("missing )");
      i++;
      return v;
    }
    if (t.op) throw new Error(`unexpected ${t.text}`);
    if (t.lit) return t.text;
    if (varPos && NAME.test(t.text)) {
      const v = lookup(t.text);
      if (v !== undefined) return v;
    }
    return interpolate(t.text, lookup);
  };
  const v = or();
  if (i < toks.length) throw new Error(`unexpected ${toks[i]!.text}`);
  return truthy(v);
}

/** Whether `expr` holds for these values. "" holds; so does one that can't be parsed (the server refuses those). */
export function holds(expr: string | undefined, values: Record<string, string>): boolean {
  if (!expr?.trim()) return true;
  try {
    return evaluate(expr, (n) => values[n]);
  } catch {
    return true;
  }
}
