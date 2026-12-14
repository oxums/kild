import { describe, expect, it } from "vitest";
import { bounds, toJson, toMermaid, toSvg, wrap, type ExportModel, type ExportOptions, type ExportPalette } from "./export";

const model: ExportModel = {
  title: "Architecture: production",
  nodes: [
    { id: "res_web", name: "web", kind: "service", x: 0, y: 100, w: 216, h: 108, color: "#4d94f5", url: "https://shop.example.com" },
    { id: "res_db", name: 'Postgres "main"', kind: "database", x: 400, y: 100, w: 216, h: 108, color: "#336791", internal: "db.internal:5432" },
  ],
  wires: [
    { a: "res_web", b: "res_db", refs: true, traffic: true, label: "DATABASE_URL" },
    { a: "res_db", b: "res_web", refs: false, traffic: true },
  ],
  notes: [{ id: "note_1", x: 0, y: 300, w: 220, h: 150, color: "blue", text: "# Cache\n- [x] warm <it>" }],
};
const opts: ExportOptions = { notes: true, ports: true, privateWires: true, publicEntry: true, background: true, grid: false, padding: 48, font: "Inter" };
const pal: ExportPalette = { canvas: "#171718", surface: "#1f1f21", line: "#333", fg: "#fff", muted: "#aaa", gridDot: "#444", accent: "#4d94f5", noteFg: "#000", notes: { blue: "#bcd", yellow: "#ffd" } };

describe("architecture export", () => {
  it("bounds cover nodes, notes and the Internet node, plus padding", () => {
    const b = bounds(model, opts);
    expect(b.x).toBe(-48);
    expect(b.w).toBe(616 + 96);
    expect(b.internet).not.toBeNull();
    expect(b.y).toBeLessThan(100 - 48 - 96); // the Internet node sits above
    expect(bounds({ ...model, nodes: [] , notes: [] }, opts).w).toBe(1);
  });

  it("SVG escapes text, draws dashed traffic-only wires and leaves out what is off", () => {
    const { svg } = toSvg(model, opts, pal);
    expect(svg).toContain("Postgres &quot;main&quot;");
    expect(svg).toContain("warm &lt;it&gt;");
    expect(svg).toContain('stroke-dasharray="6 5"');
    expect(svg).toContain(">Internet<");
    expect(svg).toContain("https://shop.example.com");
    const bare = toSvg(model, { ...opts, notes: false, ports: false, privateWires: false, publicEntry: false, background: false }, pal).svg;
    expect(bare).not.toContain("Cache");
    expect(bare).not.toContain("shop.example.com");
    expect(bare).not.toContain("url(#k-w");
    expect(bare).not.toContain(">Internet<");
    expect(bare).not.toContain(`fill="${pal.canvas}"`);
  });

  it("Mermaid: shapes per kind, labelled references, dashed traffic, notes, Internet", () => {
    const m = toMermaid(model, opts, pal);
    expect(m).toContain('n_res_db[("Postgres #quot;main#quot;<br/>db.internal:5432")]');
    expect(m).toContain('n_res_web -->|"DATABASE_URL"| n_res_db');
    expect(m).toContain("n_res_db -.-> n_res_web");
    expect(m).toContain("internet --> n_res_web");
    expect(m).toContain('n_note_1>"Cache<br/>warm #lt;it#gt;"]:::note_blue');
    expect(m).toContain("classDef note_blue fill:#bcd,color:#000,stroke-width:0");
  });

  it("JSON drops addresses without ports", () => {
    const j = JSON.parse(toJson(model, { ...opts, ports: false }));
    expect(j.kildArchitecture).toBe(1);
    expect(j.nodes[0].url).toBeUndefined();
  });

  it("wraps long words and lines", () => {
    expect(wrap("a b c", 1000, 13)).toEqual(["a b c"]);
    expect(wrap("x".repeat(30), 13 * 0.56 * 10, 13)).toEqual(["x".repeat(10), "x".repeat(10), "x".repeat(10)]);
  });
});
