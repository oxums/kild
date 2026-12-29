import { afterEach, describe, expect, it, vi } from "vitest";
import { iconMarkup, inRange } from "./export-assets";
import { route } from "./export-route";
import { layout, pngScale, roughly, toJson, toMermaid, toSvg as paint, wrap, type ExportModel, type ExportNode, type ExportOptions, type ExportPalette, type ExportAssets, type Picture } from "./export";
import type { Rect } from "./engine/math";

const model: ExportModel = {
  title: "Architecture: production",
  nodes: [
    { id: "res_web", name: "web", kind: "service", x: 0, y: 100, w: 216, h: 108, color: "#4d94f5", url: "https://shop.example.com", more: 2, tcp: ["tcp.example.com:7000"] },
    { id: "res_db", name: 'Postgres "main"', kind: "database", x: 400, y: 100, w: 216, h: 108, color: "#336791", internal: "db.internal:5432", volumes: [{ name: "pg-data", size: "3.0gb" }] },
  ],
  wires: [
    { a: "res_web", b: "res_db", refs: true, traffic: true, label: "DATABASE_URL" },
    { a: "res_db", b: "res_web", refs: false, traffic: true },
  ],
  notes: [{ id: "note_1", x: 0, y: 300, w: 220, h: 150, color: "blue", text: "# Cache\n- [x] warm <it>" }],
  groups: [{ id: "group_1", title: "Data & more", color: "#ff9f43", x: 360, y: 20, w: 400, h: 260 }],
};
const opts: ExportOptions = { notes: true, ports: true, volumes: true, privateWires: true, publicEntry: true, background: true, grid: false, padding: 48, font: "Inter" };
const pal: ExportPalette = { canvas: "#171718", surface: "#1f1f21", line: "#333333", fg: "#ffffff", muted: "#aaaaaa", gridDot: "#444444", noteFg: "#000000", notes: { blue: "#bbccdd", yellow: "#ffffdd" } };

const toSvg = (m: ExportModel, o: ExportOptions, p: ExportPalette, a?: ExportAssets) => paint(m, o, p, a, layout(m, o, a?.measure));

/** What must hold for every picture, whatever is on the canvas. */
function sound(p: Picture, padding = opts.padding) {
  const inBox = (r: Rect) => r.x >= p.box.x + padding - 1 && r.y >= p.box.y + padding - 1 && r.x + r.w <= p.box.x + p.box.w - padding + 1 && r.y + r.h <= p.box.y + p.box.h - padding + 1;
  for (const r of [...p.cards, ...p.groups, ...p.notes, ...(p.internet ? [p.internet] : [])]) expect(inBox(r), JSON.stringify(r)).toBe(true);
  // A wire touches a card only where it starts and where it ends.
  const own = (c: Rect, q: { x: number; y: number }) => q.x >= c.x - 1 && q.x <= c.x + c.w + 1 && q.y >= c.y - 1 && q.y <= c.y + c.h + 1;
  for (const w of p.wires)
    for (let i = 0; i + 1 < w.points.length; i++) {
      const [a, b] = [w.points[i]!, w.points[i + 1]!];
      expect(a.x === b.x || a.y === b.y, "right-angled").toBe(true);
      expect(inBox({ x: Math.min(a.x, b.x), y: Math.min(a.y, b.y), w: Math.abs(a.x - b.x), h: Math.abs(a.y - b.y) })).toBe(true);
      for (const c of p.cards) {
        // Its own cards too: it leaves outwards and comes in from outside.
        expect(own(c, w.points[0]!) && own(c, w.points.at(-1)!), "a wire that never leaves its card").toBe(false);
        const through = Math.max(a.x, b.x) > c.x && Math.min(a.x, b.x) < c.x + c.w && Math.max(a.y, b.y) > c.y && Math.min(a.y, b.y) < c.y + c.h;
        expect(through, `a wire crosses ${c.node.name}`).toBe(false);
      }
    }
  for (const [i, a] of p.cards.entries()) for (const b of p.cards.slice(i + 1)) expect(a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h, `${a.node.name} on ${b.node.name}`).toBe(false);
}

/** The same numbers on every run. */
const random = (seed: number) => () => ((seed = (seed * 1103515245 + 12345) % 2 ** 31) / 2 ** 31);
function made(n: number, seed: number): ExportModel {
  const r = random(seed);
  const cols = Math.ceil(Math.sqrt(n * 1.6));
  const nodes = Array.from({ length: n }, (_, i): ExportNode => ({
    id: `s${i}`,
    name: ["api", "A very long service name that nobody should ever cut", "🚀 launch 👩‍👩‍👧", "x".repeat(70), "worker"][Math.floor(r() * 5)]!,
    kind: "service",
    color: "#4d94f5",
    x: (i % cols) * 280 + Math.floor(r() * 3) * 20,
    y: Math.floor(i / cols) * 200 + Math.floor(r() * 3) * 20,
    w: 216,
    h: 108 + (i % 4 === 0 ? 26 : 0),
    ...(r() < 0.3 && { url: `https://${"long-".repeat(Math.floor(r() * 12))}s${i}.example.com` }),
    internal: `s${i}.internal:8080`,
    volumes: i % 4 === 0 ? [{ name: "data", size: "3.0gb" }] : [],
  }));
  const wires = Array.from({ length: n * 2 }, () => ({ a: `s${Math.floor(r() * n)}`, b: `s${Math.floor(r() * n)}`, refs: r() < 0.8, traffic: true }));
  // Every third one has groups around neighbours, one group around two of those, and notes in and beside them.
  const at = (i: number) => nodes[Math.min(i, n - 1)]!;
  const some = seed % 3 === 0;
  const groups = !some
    ? []
    : [
        { id: "g1", title: "Inner " + "long ".repeat(12), color: "#ff9f43", x: at(0).x - 20, y: at(0).y - 48, w: 256, h: 210 },
        { id: "g2", title: "Around", color: "#4cc2ff", x: at(0).x - 60, y: at(0).y - 120, w: 900, h: 700 },
        { id: "g3", title: "", color: "#4ade80", x: -900, y: -300, w: 300, h: 160 },
      ];
  const notes = !some
    ? []
    : [
        { id: "n1", x: -860, y: -240, w: 220, h: 90, color: "yellow", text: "In an empty group" },
        { id: "n2", x: -500, y: 900, w: 260, h: 200, color: "blue", text: "- a\n  - b\n\n" + "word ".repeat(200) },
      ];
  return { title: "Architecture: made", nodes, wires, notes, groups };
}

describe("the picture", () => {
  it("holds everything, with a margin, and puts the Internet above", () => {
    const p = layout(model, opts);
    sound(p);
    expect(p.internet!.y + p.internet!.h).toBeLessThan(Math.min(...p.cards.map((c) => c.y), ...p.groups.map((g) => g.y)));
    expect(p.cards.find((c) => c.node.id === "res_web")!.addresses).toEqual(["shop.example.com +2", "tcp.example.com:7000"]);
  });

  it.each([1, 2, 5, 12, 25, 50])("%i services: nothing outside, no wire through another card", (n) => {
    for (let seed = 1; seed <= (n > 20 ? 3 : 12); seed++) sound(layout(made(n, seed * 97), opts));
  });

  it("very wide and very tall", () => {
    const row = made(30, 5);
    sound(layout({ ...row, nodes: row.nodes.map((c, i) => ({ ...c, x: i * 900, y: 0 })) }, opts));
    sound(layout({ ...row, nodes: row.nodes.map((c, i) => ({ ...c, x: 0, y: i * 700 })) }, opts));
  });

  it("closes groups in on their cards, never past their own box", () => {
    const g = layout(model, opts).groups[0]!;
    const card = layout(model, opts).cards.find((c) => c.node.id === "res_db")!;
    expect([card.x - g.x, g.x + g.w - card.x - card.w, g.y + g.h - card.y - card.h]).toEqual([20, 20, 20]);
    expect(g.label).toBe("Data & more");
    const empty = layout({ ...model, nodes: [], wires: [], notes: [] }, opts);
    expect(empty.groups).toHaveLength(1);
    sound(empty);
  });

  it("keeps a note inside its group", () => {
    const p = layout({ ...model, notes: [{ ...model.notes[0]!, x: 380, y: 60, w: 100, h: 40 }] }, opts);
    const [g, n] = [p.groups[0]!, p.notes[0]!];
    expect(n.x >= g.x && n.y >= g.y && n.x + n.w <= g.x + g.w && n.y + n.h <= g.y + g.h).toBe(true);
  });

  it("finds a way between cards that nearly touch", () => {
    const near = { ...model, notes: [], groups: [], nodes: [{ ...model.nodes[0]!, x: 0, y: 0 }, { ...model.nodes[1]!, x: 222, y: 112 }] };
    const p = layout(near, { ...opts, publicEntry: false, volumes: false, ports: false });
    for (const w of p.wires) for (let i = 0; i + 1 < w.points.length; i++) expect(w.points[i]!.x === w.points[i + 1]!.x || w.points[i]!.y === w.points[i + 1]!.y).toBe(true);
  });

  it("is there without services", () => {
    const p = layout({ title: "", nodes: [], wires: [], notes: [], groups: [] }, opts);
    expect(p.box).toEqual({ x: 0, y: 0, w: 1, h: 1 });
    expect(p.internet).toBeNull();
  });

  it("puts a wire to itself aside", () => expect(layout({ ...model, wires: [{ a: "res_web", b: "res_web", refs: true, traffic: false }] }, { ...opts, publicEntry: false }).wires).toHaveLength(0));
});

describe("route", () => {
  const box = (x: number, y: number): Rect => ({ x, y, w: 200, h: 100 });
  it("runs straight between two cards side by side", () => {
    expect(route([], [{ from: box(0, 0), to: box(400, 0), net: "a" }])).toEqual([[{ x: 200, y: 50 }, { x: 400, y: 50 }]]);
  });
  it("lays wires of different nets side by side", () => {
    const [a, b] = route([], [
      { from: box(0, 0), to: box(400, 0), net: "a" },
      { from: box(400, 0), to: box(0, 0), net: "b" },
    ]);
    expect(a![0]!.y).not.toBe(b![0]!.y);
  });
  it("says so when there is no way", () => {
    const wall = [box(-200, 0), box(200, 0), box(0, -100), box(0, 100)];
    expect(route(wall, [{ from: box(0, 0), to: box(900, 0), net: "a" }])).toEqual([null]);
  });
});

describe("architecture export", () => {
  it("SVG escapes text, draws traffic-only wires dashed and leaves out what is off", () => {
    const { svg, width, height } = toSvg(model, opts, pal);
    const { box } = layout(model, opts);
    expect(svg).toContain(`width="${width}" height="${height}" viewBox="${box.x} ${box.y} ${width} ${height}"`);
    expect(svg).toContain("Postgres &quot;main&quot;");
    expect(svg).toContain("Data &amp; more");
    expect(svg).toContain("warm &lt;it&gt;");
    expect(svg).toContain('stroke-dasharray="5 5"');
    expect(svg).toContain(">Internet<");
    expect(svg).toContain("shop.example.com +2");
    expect(svg).toContain("pg-data");
    expect(svg).not.toMatch(/var\(--|url\((?!#)|href=/); // stands on its own
    const bare = toSvg(model, { ...opts, notes: false, ports: false, volumes: false, privateWires: false, publicEntry: false, background: false }, pal).svg;
    for (const gone of ["Cache", "shop.example.com", "pg-data", "stroke-dasharray", ">Internet<", `fill="${pal.canvas}"`]) expect(bare).not.toContain(gone);
  });

  it("SVG keeps characters XML forbids out", () => expect(toSvg({ ...model, nodes: [{ ...model.nodes[0]!, name: "a\u0001b" }] }, opts, pal).svg).toContain(">ab<"));

  it("Mermaid: shapes per kind, labelled references, dashed traffic, notes, Internet", () => {
    const m = toMermaid(model, opts, pal);
    expect(m).toContain('n_res_db[("Postgres #quot;main#quot;<br/>db.internal:5432")]');
    expect(m).toContain('n_res_web -->|"DATABASE_URL"| n_res_db');
    expect(m).toContain("n_res_db -.-> n_res_web");
    expect(m).toContain("internet --> n_res_web");
    expect(m).toContain('n_note_1>"Cache<br/>warm #lt;it#gt;"]:::note_blue');
    expect(m).toContain("classDef note_blue fill:#bbccdd,color:#000000,stroke-width:0");
  });

  it("JSON drops addresses without ports and volumes without volumes", () => {
    const j = JSON.parse(toJson(model, { ...opts, ports: false, volumes: false }));
    expect(j.kildArchitecture).toBe(1);
    expect(Object.keys(j.nodes[0])).not.toEqual(expect.arrayContaining(["url"]));
    expect(j.nodes[0].tcp).toBeUndefined();
    expect(j.nodes[1].internal).toBeUndefined();
    expect(j.nodes[1].volumes).toBeUndefined();
    expect(j.groups[0].title).toBe("Data & more");
  });

  it("wraps long words and lines, and ends in … when there is no more room", () => {
    const w = (t: string, chars: number, max?: number) => wrap(t, 13 * 0.56 * chars + 0.01, 13, false, roughly, max);
    expect(w("a b c", 100)).toEqual(["a b c"]);
    expect(w("x".repeat(30), 10)).toEqual(["x".repeat(10), "x".repeat(10), "x".repeat(10)]);
    expect(w("one two three four", 9, 2)).toEqual(["one two", "three fo…"]);
    expect(w("x".repeat(30), 10, 2)).toEqual(["x".repeat(10), "x".repeat(9) + "…"]);
  });

  it("breaks one endless word without measuring it letter by letter", () => {
    let measured = 0;
    const count = (t: string, size: number, bold: boolean) => (measured++, roughly(t, size, bold));
    const text = "漢".repeat(20000);
    expect(wrap(text, 13 * 20.5, 13, false, count).join("")).toBe(text);
    expect(measured).toBeLessThan(20000);
    measured = 0;
    toSvg({ ...model, notes: [{ ...model.notes[0]!, text }] }, opts, pal, { icons: new Map(), fontCss: "", measure: count });
    expect(measured).toBeLessThan(2000); // no more lines than the paper has
  });

  it("Mermaid: a service that is public only by TCP", () => {
    const m = toMermaid({ ...model, nodes: [{ ...model.nodes[0]!, url: undefined }] }, opts);
    expect(m).toContain("internet --> n_res_web");
    expect(m).toContain("tcp.example.com:7000");
  });

  it("keeps a PNG inside what a browser draws", () => {
    expect(pngScale(1000, 800, 2)).toBe(2);
    expect(20000 * pngScale(20000, 100, 6)).toBeLessThanOrEqual(16384);
    const s = pngScale(12000, 12000, 6);
    expect(12000 * s * 12000 * s).toBeLessThanOrEqual(16384 * 16384 + 1);
  });

  it("embeds only the fonts a text needs", () => {
    const chars = new Set([..."Café"].map((c) => c.codePointAt(0)!));
    expect(inRange("U+0-FF, U+131", chars)).toBe(true);
    expect(inRange("U+400-45F", chars)).toBe(false);
    expect(inRange("U+E?", chars)).toBe(true);
    expect(inRange("", chars)).toBe(true);
  });
});

describe("icons in the picture", () => {
  afterEach(() => vi.unstubAllGlobals());
  const upload = (type: string) => {
    vi.stubGlobal("fetch", async () => ({ ok: true, blob: async () => ({ type, size: 3, slice: (_a: number, _b: number, t: string) => new Blob(["abc"], { type: t }) }) }));
    return iconMarkup({ kind: "upload", value: "https://icons.example.com/a" }, "\u0001<web>", false, "#aaaaaa");
  };
  it("takes a picture in", async () => expect(await upload("image/png")).toContain('href="data:image/png;base64,'));
  it("takes nothing over from a type somebody made up", async () => {
    const svg = await upload('image/png;x="/><script>alert(1)</script><image a="');
    expect(svg).toContain('href="data:image/png;base64,');
    expect(svg).not.toContain("script");
  });
  it.each(["application/json", "text/html", "", 'image/"><script>'])("draws a tile for %j", async (type) => {
    const svg = await upload(type);
    expect(svg).not.toContain("href");
    expect(svg).toContain(">&lt;<"); // the first letter, without the control character
  });
});
