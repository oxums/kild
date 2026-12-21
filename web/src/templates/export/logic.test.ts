import { describe, expect, it } from "vitest";
import type { SecretFinding } from "../hub/types";
import { choiceOf, exportBody, fileName, idProblem, initialWizard, setId, setTitle, slugify, stepBlocked, toggleService, unsupportedWhy } from "./logic";

const RES = [
  { id: "r_web", kind: "service" },
  { id: "r_db", kind: "database" },
  { id: "r_fn", kind: "function" },
  { id: "r_vol", kind: "volume" },
  { id: "r_q", kind: "queue" },
];

describe("initialWizard", () => {
  it("selects every exportable resource and names it after the project", () => {
    const st = initialWizard(RES, "production", "Shop");
    expect(st.services).toEqual(["r_web", "r_db", "r_vol"]);
    expect(st).toMatchObject({ title: "Shop", id: "shop", secrets: {}, idEdited: false, category: "" });
    expect(initialWizard(RES, "staging", "Shop").title).toBe("Shop staging");
    expect(initialWizard([], "staging").title).toBe("staging");
  });
});

describe("title and id", () => {
  it("the id follows the title until edited", () => {
    let st = initialWizard(RES, "production", "Shop");
    st = setTitle(st, "My Shop!");
    expect(st.id).toBe("my-shop");
    st = setId(st, "custom");
    st = setTitle(st, "Other");
    expect(st.id).toBe("custom");
    // Clearing the id hands it back to the title.
    st = setTitle(setId(st, ""), "Again");
    expect(st.id).toBe("again");
  });
  it("slugify makes a DNS label", () => {
    expect(slugify("  Crème brûlée -- API ")).toBe("creme-brulee-api");
    expect(slugify("x".repeat(70) + "-y")).toHaveLength(63);
    expect(slugify("a".repeat(62) + " b")).toBe("a".repeat(62));
  });
  it("idProblem allows empty and slugs only", () => {
    expect(idProblem("")).toBeNull();
    expect(idProblem("ok-1")).toBeNull();
    expect(idProblem("-bad")).toMatch(/lowercase/);
    expect(idProblem("Bad")).toMatch(/lowercase/);
    expect(idProblem("a".repeat(64))).toMatch(/63/);
  });
});

describe("exportBody", () => {
  it("sends the selection, the pin and only filled texts", () => {
    const st = { ...initialWizard(RES, "production", "Shop"), description: "  ", category: "" };
    expect(exportBody(st)).toEqual({ services: ["r_web", "r_db", "r_vol"], id: "shop", title: "Shop" });
    expect(exportBody({ ...st, pin: "digest" }).pin).toBe("digest");
  });
  it("keeps hand-made secret choices of selected resources and shared variables only", () => {
    const st = { ...initialWizard(RES, "production", "Shop"), services: ["r_web"], secrets: { "r_web/API_KEY": "keep", "r_db/PASSWORD": "input", "shared/TOKEN": "input" } as const };
    expect(exportBody(st).secrets).toEqual({ "r_web/API_KEY": "keep", "shared/TOKEN": "input" });
    expect(exportBody({ ...st, secrets: { "r_db/PASSWORD": "input" } })).not.toHaveProperty("secrets");
  });
  it("keeps the environment's order when toggling", () => {
    const order = RES.map((r) => r.id);
    let st = initialWizard(RES, "production", "Shop");
    st = toggleService(st, "r_web", order);
    expect(st.services).toEqual(["r_db", "r_vol"]);
    st = toggleService(st, "r_web", order);
    expect(st.services).toEqual(["r_web", "r_db", "r_vol"]);
  });
});

describe("choiceOf", () => {
  const f = (over: Partial<SecretFinding> = {}): SecretFinding => ({ key: "r_db/PASSWORD", name: "PASSWORD", why: "sealed", choice: "generate", choices: ["generate", "input"], ...over });
  it("pre-selects the server's choice", () => {
    expect(choiceOf(f({ choice: "input" }), {})).toBe("input");
  });
  it("takes a hand-made choice only when it is offered: keep is never offered for sealed values", () => {
    expect(choiceOf(f(), { "r_db/PASSWORD": "input" })).toBe("input");
    expect(choiceOf(f(), { "r_db/PASSWORD": "keep" })).toBe("generate");
    expect(choiceOf(f({ choice: "keep" }), {})).toBe("generate");
  });
});

describe("steps and notes", () => {
  it("blocks the later steps without a selection or with a bad id", () => {
    const st = initialWizard(RES, "production", "Shop");
    expect(stepBlocked("preview", st)).toBe(false);
    expect(stepBlocked("services", { ...st, services: [] })).toBe(false);
    expect(stepBlocked("secrets", { ...st, services: [] })).toMatch(/at least one/);
    expect(stepBlocked("images", { ...st, id: "Bad id" })).toMatch(/id/);
  });
  it("says why a kind is left out, preferring the server's note", () => {
    const fn = { id: "r_fn", kind: "function", name: "resize" };
    expect(unsupportedWhy(fn, [])).toMatch(/resize is a function/);
    expect(unsupportedWhy(fn, [{ kind: "kind_unsupported", resourceId: "r_fn", detail: "From the server." }])).toBe("From the server.");
  });
  it("names the download after the id", () => {
    expect(fileName({ id: "shop", title: "Shop" })).toBe("shop.yaml");
    expect(fileName({ id: "", title: "" })).toBe("template.yaml");
  });
});
