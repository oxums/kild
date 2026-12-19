import { describe, expect, it } from "vitest";
import { cliLink, cliShell } from "./ssh";

describe("CLI commands", () => {
  it("names the instance by its address, so one line works for any CLI", () => {
    expect(cliShell("res_1", "https://kild.example.com")).toBe("kild https://kild.example.com shell res_1");
    expect(cliLink("https://kild.example.com")).toBe("kild link https://kild.example.com");
  });
});
