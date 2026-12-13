import { describe, expect, it, vi } from "vitest";

vi.mock("./ops", () => ({ resourceOf: () => undefined, setIcon: () => undefined }));
const { NEUTRAL, brandColor, clampLch, dominantColor, parseColor, parsePresets, svgColor } = await import("./brand");
const { lucideName } = await import("./NodeIcon");

/** RGBA pixels: [r, g, b, a, count] runs. */
const px = (...runs: [number, number, number, number, number][]) => runs.flatMap(([r, g, b, a, n]) => Array.from({ length: n }, () => [r, g, b, a]).flat());
const hueNear = (h: number, target: number, tol = 20) => Math.min(Math.abs(h - target), 360 - Math.abs(h - target)) <= tol;

describe("dominantColor", () => {
  it("picks the vivid colour over a larger white, black and grey area", () => {
    const red = parseColor("#e0242f")!;
    const c = dominantColor(px([255, 255, 255, 255, 400], [10, 10, 10, 255, 300], [128, 128, 128, 255, 200], [224, 36, 47, 255, 60]))!;
    expect(hueNear(c.h, red.h, 5)).toBe(true);
    expect(c.c).toBeGreaterThan(0.15);
  });

  it("ignores transparent pixels", () => {
    const c = dominantColor(px([0, 0, 255, 0, 900], [40, 180, 60, 255, 50]))!;
    expect(hueNear(c.h, parseColor("#28b43c")!.h, 5)).toBe(true);
  });

  it("weights by chroma: a vivid minority beats a dull majority of another hue", () => {
    const c = dominantColor(px([180, 140, 100, 255, 100], [30, 120, 255, 255, 45]))!;
    expect(hueNear(c.h, parseColor("#1e78ff")!.h)).toBe(true);
  });

  it("falls back to the average for greyscale input", () => {
    const c = dominantColor(px([0, 0, 0, 255, 50], [255, 255, 255, 255, 50]))!;
    expect(c.c).toBeLessThan(0.01);
    expect(c.l).toBeGreaterThan(0.4);
    expect(c.l).toBeLessThan(0.6);
  });

  it("treats a speck of colour in a grey image as grey", () => {
    expect(dominantColor(px([120, 120, 120, 255, 1000], [255, 0, 0, 255, 5]))!.c).toBeLessThan(0.05);
  });

  it("returns null when everything is transparent", () => {
    expect(dominantColor(px([255, 0, 0, 0, 10]))).toBeNull();
    expect(dominantColor([])).toBeNull();
  });
});

describe("svgColor", () => {
  it("returns the most-used non-neutral fill", () => {
    const svg = `<svg><path fill="#000"/><path fill="#000"/><path fill="#000"/><path fill="#DC382D"/><path style="fill:#dc382d"/><path fill="#4169E1"/><stop stop-color="#fff"/></svg>`;
    expect(hueNear(svgColor(svg)!.h, parseColor("#DC382D")!.h, 1)).toBe(true);
  });
  it("reads stop-color and rgb()", () => {
    expect(hueNear(svgColor(`<stop stop-color="rgb(0, 150, 57)"/>`)!.h, parseColor("#009639")!.h, 1)).toBe(true);
  });
  it("is null for a monochrome logo", () => {
    expect(svgColor(`<svg><path fill="#181717"/><path fill="white"/></svg>`)).toBeNull();
  });
});

describe("helpers", () => {
  it("parses hex forms", () => {
    expect(parseColor("#fff")!.l).toBeCloseTo(1, 3);
    expect(parseColor("#00000080")!.l).toBeCloseTo(0, 3);
    expect(parseColor("nope")).toBeUndefined();
  });
  it("clamps lightness and chroma, keeping hue", () => {
    expect(clampLch({ l: 0.1, c: 0.3, h: 200 }, 0.6, 0.85, 0.2)).toEqual({ l: 0.6, c: 0.2, h: 200 });
    expect(clampLch({ l: 0.99, c: 0.01, h: 10 }, 0.6, 0.85, 0.2)).toEqual({ l: 0.85, c: 0.01, h: 10 });
  });
  it("parses presets and skips malformed parts", () => {
    expect(parsePresets("Red #FF0000, junk, #00ff00")).toEqual([
      { name: "Red", color: "#FF0000" },
      { name: "#00ff00", color: "#00ff00" },
    ]);
  });
});

describe("brandColor", () => {
  it("lets the user override win", () => {
    expect(brandColor({ kind: "svgl", value: "redis", color: "#123456" }, "x")).toBe("#123456");
  });
  it("uses the brand table for svgl, clamped into oklch", () => {
    expect(brandColor({ kind: "svgl", value: "redis" }, "x")).toMatch(/^oklch\(/);
  });
  it("lifts a near-black brand so it reads on the dark canvas", () => {
    const l = Number(/oklch\(([\d.]+)/.exec(brandColor({ kind: "svgl", value: "kafka" }, "x"))![1]);
    expect(l).toBeGreaterThanOrEqual(0.6);
  });
  it("is neutral for lucide and unknown logos", () => {
    expect(brandColor({ kind: "lucide", value: "box" }, "x")).toBe(NEUTRAL);
    expect(brandColor({ kind: "svgl", value: "nope" }, "x")).toBe(NEUTRAL);
  });
});

describe("lucideName", () => {
  it("maps the picker's export names to DynamicIcon names", () => {
    expect(lucideName("ChartLine")).toBe("chart-line");
    expect(lucideName("Gamepad2")).toBe("gamepad-2");
    expect(lucideName("cog")).toBe("cog");
  });
});
