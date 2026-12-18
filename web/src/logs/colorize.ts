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

// Request lines Kild writes itself, parsed whole: the method as a tinted pill
// (Swagger UI's palette: GET blue, POST green, PUT/PATCH amber, DELETE red),
// the status by class, the timing muted. Class strings stay literal for Tailwind.
const PILL = "rounded-[3px] px-[3px] font-medium ";
const METHOD: Record<string, string> = {
  GET: PILL + "bg-[color-mix(in_oklab,var(--color-accent)_18%,transparent)] text-accent",
  POST: PILL + "bg-[color-mix(in_oklab,var(--color-live)_18%,transparent)] text-live",
  PUT: PILL + "bg-[color-mix(in_oklab,var(--color-warning)_18%,transparent)] text-warning",
  PATCH: PILL + "bg-[color-mix(in_oklab,var(--color-warning)_18%,transparent)] text-warning",
  DELETE: PILL + "bg-[color-mix(in_oklab,var(--color-crashed)_18%,transparent)] text-crashed",
};
const OTHER_METHOD = PILL + "bg-tint/[0.08] text-fg-muted"; // HEAD, OPTIONS and the rest
const MUTED = "text-fg-subtle tabular";
const method = (m: string) => METHOD[m] ?? OTHER_METHOD;
function status(s: string): string {
  const n = Number(s);
  if (n >= 500 || n < 100) return "text-crashed font-medium tabular"; // 0: the target never answered
  if (n >= 400) return "text-warning tabular";
  if (n >= 300 || n < 200) return "text-accent tabular";
  return "text-live tabular";
}

/** One anchored regex per format (`d` flag for group offsets); parts[i] colours group i+1. */
const SHAPES: { re: RegExp; parts: (string | ((g: string) => string))[] }[] = [
  // Function runner: `HTTP GET /api?x=1 → 200 in 17 ms` plus an optional `: error`.
  { re: /^(HTTP|TEST) ([A-Z]+) ([^\s?]+)(\?\S*)? (→) (\d{1,3}) (in \d+ ms)(?=:|$)/d, parts: ["text-fg-subtle", method, "text-fg", "text-fg-muted", "text-fg-subtle", status, MUTED] },
  // Function runner, other triggers: `schedule */5 * * * * → 204 in 3 ms`, `queue orders (3 messages) → 200 in 4 ms`.
  { re: /^([a-z]+) (.+?) (→) (\d{1,3}) (in \d+ ms)(?=:|$)/d, parts: ["text-fg-subtle", "text-fg", "text-fg-subtle", status, MUTED] },
  // Router access log: `GET app.kild.localhost/x 200 67ms 1.2 kB`.
  { re: /^([A-Z]+) ([^\s?]+)(\?\S*)? (\d{1,3}) (\d+ms) (\d+(?:\.\d+)? [kM]?B)$/d, parts: [method, "text-fg", "text-fg-muted", status, MUTED, MUTED] },
];

function request(text: string): Span[] | null {
  for (const { re, parts } of SHAPES) {
    const m = re.exec(text);
    if (!m?.indices) continue;
    const out: Span[] = [];
    parts.forEach((p, i) => {
      const at = m.indices![i + 1];
      if (at) out.push([at[0], at[1], typeof p === "string" ? p : p(m[i + 1]!)]);
    });
    return out;
  }
  return null;
}

/** Non-overlapping coloured spans of text, sorted by start. */
export function colorize(text: string, stream: string): Span[] {
  const req = request(text);
  if (req) return req;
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
