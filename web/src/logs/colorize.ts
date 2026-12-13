// Terminal-style tints for log lines: level words, HTTP status codes and, on
// build output, BuildKit steps, cache hits, DONE/ERROR, durations and hashes.
// Rules are tried in order; an earlier match wins where two overlap. Colours
// come from the theme tokens, so a custom theme re-tints them.

export type Span = [start: number, end: number, cls: string];

interface Rule {
  re: RegExp;
  cls: string;
  /** Only on these streams (default: all). */
  streams?: string[];
  /** Colour only this capture group, not the whole match. */
  group?: number;
}

const LEVEL = [
  { re: /^\s*\[?(INFO|NOTICE)\]?(?=[\s:])/g, cls: "text-accent", group: 1 },
  { re: /^\s*\[?(WARN|WARNING)\]?(?=[\s:])/g, cls: "text-warning font-medium", group: 1 },
  { re: /^\s*\[?(ERROR|ERR|FATAL|PANIC|CRITICAL)\]?(?=[\s:])/g, cls: "text-crashed font-medium", group: 1 },
  { re: /^\s*\[?(DEBUG|TRACE)\]?(?=[\s:])/g, cls: "text-fg-subtle", group: 1 },
  { re: /^(LOG|STATEMENT):/g, cls: "text-accent", group: 1 },
] satisfies Rule[];

const BUILD: Rule[] = [
  // The leading verb of cargo, mise and Railpack lines (theme tokens: purple is --color-ram, orange --color-net-out).
  { re: /^\s*(Compiling)\b/g, cls: "text-accent font-medium", group: 1 },
  { re: /^\s*(Finished)\b/g, cls: "text-live font-medium", group: 1 },
  { re: /^\s*(Downloading)\b/g, cls: "text-warning font-medium", group: 1 },
  { re: /^\s*(Downloaded)\b/g, cls: "text-ram font-medium", group: 1 },
  { re: /^\s*(mise)\b/g, cls: "text-net-out font-medium", group: 1 },
  { re: /^\s*(wiring)\b/g, cls: "text-accent font-medium", group: 1 },
  { re: /^#\d+/g, cls: "text-building" },
  { re: /\[(?:[\w-]+ )?\d+\/\d+\]/g, cls: "text-building" },
  { re: /\bCACHED\b/g, cls: "text-accent font-medium" },
  { re: /\bDONE\b/g, cls: "text-live font-medium" },
  { re: /(?:✓|✔)[^\n]*|\bSuccessfully\b[^\n]*|\b(?:Build finished|built in)\b/g, cls: "text-live" },
  { re: /\b(?:ERROR|error(?: TS\d+)?|failed|FAILED)\b:?/g, cls: "text-crashed font-medium" },
  { re: /\b(?:warning|WARN(?:ING)?|deprecated)\b:?/g, cls: "text-warning" },
  { re: /^\s*(?:RUN|FROM|COPY|ADD|WORKDIR|ENV|ARG|EXPOSE|CMD|ENTRYPOINT|USER)\b/g, cls: "text-fg font-medium" },
  { re: /\b(?:load metadata|transferring|exporting|writing image|pushing (?:layer|manifest)|resolve|extracting|naming to)\b/g, cls: "text-fg" },
].map((r) => ({ ...r, streams: ["build"] }));

const COMMON: Rule[] = [
  // HTTP access log: method and status (`"GET /x HTTP/1.1" 404`).
  { re: /"(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) /g, cls: "text-fg font-medium", group: 1 },
  { re: /HTTP\/[\d.]+" (2\d\d)\b/g, cls: "text-live", group: 1 },
  { re: /HTTP\/[\d.]+" (3\d\d)\b/g, cls: "text-accent", group: 1 },
  { re: /HTTP\/[\d.]+" (4\d\d)\b/g, cls: "text-warning", group: 1 },
  { re: /HTTP\/[\d.]+" (5\d\d)\b/g, cls: "text-crashed font-medium", group: 1 },
  { re: /\bsha256:[0-9a-f]{6,}\b/g, cls: "text-fg-subtle" },
  { re: /(?<![\w.:/-])\d+(?:\.\d+)?(?:ms|µs|s|m)\b/g, cls: "text-fg-subtle" },
];

const RULES: Rule[] = [...LEVEL, ...BUILD, ...COMMON];

/** Non-overlapping coloured spans of text, sorted by start. */
export function colorize(text: string, stream: string): Span[] {
  const taken: Span[] = [];
  for (const r of RULES) {
    if (r.streams && !r.streams.includes(stream)) continue;
    r.re.lastIndex = 0;
    for (let m = r.re.exec(text); m; m = r.re.exec(text)) {
      if (m[0] === "") {
        r.re.lastIndex++;
        continue;
      }
      let s = m.index;
      let e = s + m[0].length;
      if (r.group) {
        const g = m[r.group];
        if (!g) continue;
        s += m[0].indexOf(g);
        e = s + g.length;
      }
      if (taken.some(([ts, te]) => s < te && e > ts)) continue;
      taken.push([s, e, r.cls]);
    }
  }
  return taken.sort((a, b) => a[0] - b[0]);
}
