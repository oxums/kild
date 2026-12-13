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
}

function substring(hay: string, needle: string): number[] | null {
  const i = hay.toLowerCase().indexOf(needle);
  return i < 0 ? null : Array.from({ length: needle.length }, (_, k) => i + k);
}

/** Characters of needle in order inside hay; null if not all found or too scattered. */
function subsequence(hay: string, needle: string): number[] | null {
  const h = hay.toLowerCase();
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

export function searchSetting(doc: SearchDoc, query: string): SearchHit | null {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return { score: 0, title: [], description: [], key: [], fuzzy: false };
  const hit: SearchHit = { score: 0, title: [], description: [], key: [], fuzzy: false };
  for (const w of words) {
    const t = substring(doc.title, w);
    if (t) {
      hit.title.push(...t);
      hit.score += t[0] === 0 || doc.title[t[0]! - 1] === " " ? 10 : 6;
      continue;
    }
    const k = substring(doc.key, w);
    if (k) {
      hit.key.push(...k);
      hit.score += 4;
      continue;
    }
    const d = substring(doc.description, w);
    if (d) {
      hit.description.push(...d);
      hit.score += 2;
      continue;
    }
    if (doc.group.toLowerCase().includes(w)) {
      hit.score += 1;
      continue;
    }
    const f = w.length >= 3 ? subsequence(doc.title, w) : null;
    if (f) {
      hit.title.push(...f);
      hit.score += 1;
      hit.fuzzy = true;
      continue;
    }
    return null;
  }
  return hit;
}
