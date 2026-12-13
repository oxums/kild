// Fuzzy matching for the reference autocomplete, in the spirit of VS Code's
// suggest filter (https://code.visualstudio.com/docs/editing/intellisense):
// the query's characters must appear in order (case-insensitive); matches at
// the start, at word starts (after _ - . space, or a lower→upper change) and in
// runs score higher, gaps cost a little. Returns the matched indexes for
// highlighting.

export interface FuzzyMatch {
  score: number;
  hits: number[];
}

const isWordStart = (s: string, i: number) => {
  if (i === 0) return true;
  const p = s[i - 1]!;
  const c = s[i]!;
  return p === "_" || p === "-" || p === "." || p === " " || (p >= "a" && p <= "z" && c >= "A" && c <= "Z");
};

export function fuzzy(query: string, text: string): FuzzyMatch | null {
  const q = query.toLowerCase();
  if (!q) return { score: 0, hits: [] };
  const t = text.toLowerCase();
  // Exact prefix: best possible, and contiguous.
  if (t.startsWith(q)) return { score: 1000 + (q.length === t.length ? 100 : 0) - t.length, hits: [...Array(q.length).keys()] };
  // Greedy, preferring word starts: for each query char take the next word-start match if it comes before
  // the next plain match's run would, else the next plain match.
  const hits: number[] = [];
  let score = 0;
  let from = 0;
  for (let k = 0; k < q.length; k++) {
    const ch = q[k]!;
    let plain = t.indexOf(ch, from);
    if (plain < 0) return null;
    let i = plain;
    const prev = hits.at(-1);
    if (prev === undefined || plain !== prev + 1) {
      for (let j = plain; j < t.length; j++)
        if (t[j] === ch && isWordStart(text, j)) {
          i = j;
          break;
        }
      // A word start only wins when the rest of the query still fits after it.
      if (i !== plain && !fits(t, q, k + 1, i + 1)) i = plain;
    }
    plain = i;
    score += 1;
    if (prev !== undefined && i === prev + 1) score += 6;
    if (isWordStart(text, i)) score += 8;
    if (prev !== undefined) score -= Math.min(i - prev - 1, 6);
    else score -= Math.min(i, 8);
    hits.push(i);
    from = i + 1;
  }
  return { score, hits };
}

function fits(t: string, q: string, k: number, from: number): boolean {
  for (; k < q.length; k++) {
    const i = t.indexOf(q[k]!, from);
    if (i < 0) return false;
    from = i + 1;
  }
  return true;
}

/** Splits text into [plain, matched] runs for rendering highlights. */
export function highlightRuns(text: string, hits: number[]): { text: string; hit: boolean }[] {
  if (!hits.length) return [{ text, hit: false }];
  const set = new Set(hits);
  const out: { text: string; hit: boolean }[] = [];
  for (let i = 0; i < text.length; i++) {
    const hit = set.has(i);
    const last = out.at(-1);
    if (last && last.hit === hit) last.text += text[i];
    else out.push({ text: text[i]!, hit });
  }
  return out;
}
