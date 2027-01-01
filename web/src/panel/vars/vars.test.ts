import { describe, expect, it } from "vitest";
import type { CatalogResource, VariableCatalog } from "@/api/types";
import { insertInto } from "./caret";
import { indexCatalog, resolveNode, tokenize } from "./refs";
import { FUNCTIONS } from "./platform";

const res = (id: string, name: string, keys: CatalogResource["keys"], hostname = name.toLowerCase()): CatalogResource => ({
  id,
  name,
  ref: /^[\w-]+$/.test(name) ? name : hostname,
  kind: "service",
  icon: { kind: "lucide", value: "box" },
  hostname,
  keys,
});

const catalog: VariableCatalog = {
  environmentId: "env_1",
  resources: [
    res("res_api", "API", [
      { name: "DATABASE_URL", kind: "user", value: "${{ Postgres.DATABASE_URL }}", sealed: false },
      { name: "JWT", kind: "user", sealed: true },
      { name: "KILD_PRIVATE_DOMAIN", kind: "platform", value: "api.internal", sealed: false, alias: "RAILWAY_PRIVATE_DOMAIN" },
    ]),
    res("res_pg", "Postgres", [
      { name: "POSTGRES_PASSWORD", kind: "user", sealed: true },
      { name: "POSTGRES_USER", kind: "user", value: "kild", sealed: false },
      { name: "DATABASE_URL", kind: "export", value: "postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:5432", sealed: false },
      { name: "KILD_PRIVATE_DOMAIN", kind: "platform", value: "postgres.internal", sealed: false },
    ]),
    res("res_web", "Web app", [{ name: "PORT", kind: "user", value: "3000", sealed: false }], "web-app"),
  ],
  shared: [{ name: "SENTRY_DSN", kind: "shared", value: "https://sentry", sealed: false }],
  functions: FUNCTIONS,
};
const idx = indexCatalog(catalog);

describe("tokenize", () => {
  it("splits literals, references and functions", () => {
    const t = tokenize("redis://${{ Redis.HOST }}:${{PORT}} ${{ secret(32, abc) }} ${{ Web app.X }}");
    expect(t.map((x) => x.kind)).toEqual(["text", "ref", "text", "ref", "text", "fn", "text", "ref"]);
    expect(t[1]).toMatchObject({ ns: "Redis", key: "HOST", start: 8 });
    expect(t[3]).toMatchObject({ key: "PORT" });
    expect(t[3]).not.toHaveProperty("ns");
    expect(t[5]).toMatchObject({ name: "secret", args: ["32", "abc"] });
    expect(t[7]).toMatchObject({ ns: "Web app", key: "X" });
  });
});

describe("previews", () => {
  it("resolves nested references and masks sealed values", () => {
    expect(resolveNode(idx, "res_api/DATABASE_URL")).toBe("postgresql://kild:••••••@postgres.internal:5432");
  });
});

describe("caret", () => {
  it("inserts into a field through its input event", () => {
    const el = document.createElement("input");
    document.body.appendChild(el);
    el.value = "url=${{ pos";
    let seen = "";
    el.addEventListener("input", () => (seen = el.value));
    insertInto(el, 4, 11, "${{ Postgres.DATABASE_URL }}");
    expect(el.value).toBe("url=${{ Postgres.DATABASE_URL }}");
    expect(seen).toBe(el.value);
    expect(el.selectionStart).toBe(el.value.length);
    el.remove();
  });
});

describe("wires from references (D42)", () => {
  it("patches the cached view at once", async () => {
    const { queryClient } = await import("@/app/queryClient");
    const { qk } = await import("@/api/queries");
    const { syncReferenceWires } = await import("./wires");
    const view = { resources: [{ id: "a", references: [] }, { id: "b", references: [] }, { id: "c", references: ["a"] }], wires: [{ a: "a", b: "c", sources: ["vars"] }] };
    queryClient.setQueryData(qk.env("e"), view);
    syncReferenceWires("e", "a", new Set(), new Set(["b"]));
    expect(queryClient.getQueryData<typeof view>(qk.env("e"))!.wires).toEqual([{ a: "a", b: "b", sources: ["vars"] }, { a: "a", b: "c", sources: ["vars"] }]);
    syncReferenceWires("e", "a", new Set(["b"]), new Set());
    // c still references a, so that wire stays.
    expect(queryClient.getQueryData<typeof view>(qk.env("e"))!.wires).toEqual([{ a: "a", b: "c", sources: ["vars"] }]);
  });
});
