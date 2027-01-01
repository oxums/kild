import { describe, expect, it } from "vitest";
import { parseCi } from "./logic";

describe("forgebuild", () => {
  it("parses the ci marker text", () => {
    expect(parseCi("job build of pipeline #7 · running · https://g.example/p/7 · https://g.example/j/9")).toEqual({
      label: "job build of pipeline #7",
      status: "running",
      url: "https://g.example/p/7",
      jobUrl: "https://g.example/j/9",
    });
    expect(parseCi("build run #3 · waiting · ")).toEqual({ label: "build run #3", status: "waiting", url: undefined, jobUrl: undefined });
    expect(parseCi("x · y · javascript:alert(1)")?.url).toBeUndefined();
    expect(parseCi("no parts")).toBeUndefined();
  });
});
