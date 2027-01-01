import { describe, expect, it } from "vitest";
import type { SecretFinding } from "../hub/types";
import { choiceOf, exportBody, initialWizard, setId, setTitle } from "./logic";

const RES = [
  { id: "r_web", kind: "service" },
  { id: "r_db", kind: "database" },
  { id: "r_fn", kind: "function" },
  { id: "r_vol", kind: "volume" },
  { id: "r_q", kind: "queue" },
];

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
});

describe("exportBody", () => {
  it("keeps hand-made secret choices of selected resources and shared variables only", () => {
    const st = { ...initialWizard(RES, "production", "Shop"), services: ["r_web"], secrets: { "r_web/API_KEY": "keep", "r_db/PASSWORD": "input", "shared/TOKEN": "input" } as const };
    expect(exportBody(st).secrets).toEqual({ "r_web/API_KEY": "keep", "shared/TOKEN": "input" });
    expect(exportBody({ ...st, secrets: { "r_db/PASSWORD": "input" } })).not.toHaveProperty("secrets");
  });
});

describe("choiceOf", () => {
  const f = (over: Partial<SecretFinding> = {}): SecretFinding => ({ key: "r_db/PASSWORD", name: "PASSWORD", why: "sealed", choice: "generate", choices: ["generate", "input"], ...over });
  it("takes a hand-made choice only when it is offered: keep is never offered for sealed values", () => {
    expect(choiceOf(f(), { "r_db/PASSWORD": "input" })).toBe("input");
    expect(choiceOf(f(), { "r_db/PASSWORD": "keep" })).toBe("generate");
    expect(choiceOf(f({ choice: "keep" }), {})).toBe("generate");
  });
});
