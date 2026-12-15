// Settings search: every word of the query must match the title, description,
// key or group, as a substring or (titles only) as a fuzzy subsequence, the way
// VS Code's settings editor and Raycast forgive typos and partial words.
// Returns match positions for highlighting and a score for ordering.

export interface SearchDoc {
  key: string;
  title: string;
  description: string;
  group: string;
}

export interface SearchHit {
  score: number;
  /** Matched character indices per field. */
  title: number[];
  description: number[];
  key: number[];
  /** Some word only matched as a scattered subsequence (a typo forgiveness, not a real hit). */
  fuzzy: boolean;
  /** The query is this setting's key, whole: it ranks first and gets focus (VS Code's "@id:" search). */
  exact?: boolean;
}

/** A doc with its fields lowercased once, so a keystroke does no per-doc string work. */
export interface PreparedDoc extends SearchDoc {
  lower: SearchDoc;
}

export function prepareDoc(doc: SearchDoc): PreparedDoc {
  return {
    ...doc,
    lower: { key: doc.key.toLowerCase(), title: doc.title.toLowerCase(), description: doc.description.toLowerCase(), group: doc.group.toLowerCase() },
  };
}

/**
 * Lowercased words of a query; split once per keystroke, not once per doc.
 * A pasted key keeps working with VS Code's "@id:" prefix, quotes or backticks
 * around it, or a trailing full stop ("set `router.maintenance.max_bypass`.").
 */
export function splitQuery(query: string): string[] {
  return query
    .toLowerCase()
    .replace(/(^|\s)@id:/g, "$1")
    .split(/\s+/)
    .map((w) => w.replace(/^[`"'“‘(]+|[`"'”’),;:.]+$/g, ""))
    .filter(Boolean);
}

/** Shared so an empty query hands every row the same object and memoised rows skip re-rendering. */
const EMPTY: SearchHit = Object.freeze({ score: 0, title: [], description: [], key: [], fuzzy: false }) as SearchHit;

function substring(h: string, needle: string): number[] | null {
  const i = h.indexOf(needle);
  return i < 0 ? null : Array.from({ length: needle.length }, (_, k) => i + k);
}

/** Characters of needle in order inside h; null if not all found or too scattered. */
function subsequence(h: string, needle: string): number[] | null {
  const out: number[] = [];
  let from = 0;
  for (const ch of needle) {
    const i = h.indexOf(ch, from);
    if (i < 0) return null;
    out.push(i);
    from = i + 1;
  }
  const spread = out.at(-1)! - out[0]! + 1;
  return spread <= needle.length * 3 ? out : null;
}

export function matchWords(doc: PreparedDoc, words: string[]): SearchHit | null {
  if (!words.length) return EMPTY;
  const l = doc.lower;
  const hit: SearchHit = { score: 0, title: [], description: [], key: [], fuzzy: false };
  for (const w of words) {
    const t = substring(l.title, w);
    if (t) {
      hit.title.push(...t);
      hit.score += t[0] === 0 || doc.title[t[0]! - 1] === " " ? 10 : 6;
      continue;
    }
    const k = substring(l.key, w);
    if (k) {
      hit.key.push(...k);
      hit.score += 4;
      continue;
    }
    const d = substring(l.description, w);
    if (d) {
      hit.description.push(...d);
      hit.score += 2;
      continue;
    }
    if (l.group.includes(w)) {
      hit.score += 1;
      continue;
    }
    const f = w.length >= 3 ? subsequence(l.title, w) : null;
    if (f) {
      hit.title.push(...f);
      hit.score += 1;
      hit.fuzzy = true;
      continue;
    }
    return null;
  }
  if (words.length === 1 && l.key === words[0]) {
    hit.score += 1000;
    hit.exact = true;
  }
  return hit;
}

/** One-off convenience; the Settings screen prepares docs once and calls matchWords. */
export function searchSetting(doc: SearchDoc, query: string): SearchHit | null {
  return matchWords(prepareDoc(doc), splitQuery(query));
}
