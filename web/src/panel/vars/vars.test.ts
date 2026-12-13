import { describe, expect, it } from "vitest";
import type { CatalogResource, VariableCatalog } from "@/api/types";
import { insertInto, signatureAt, spliceText, triggerAt } from "./caret";
import { fuzzy, highlightRuns } from "./fuzzy";
import { analyze, findCycle, indexCatalog, problemsOf, referencedIds, resolveNode, resolveRef, tokenize, withOwnVars } from "./refs";
import { groupForNs, groupItems, rootItems, SELF, SHARED } from "./suggest";
import { FUNCTIONS } from "./platform";
import { connections } from "./connect";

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
  it("leaves an unclosed ${{ as text", () => {
    expect(tokenize("a ${{ b")).toEqual([{ kind: "text", start: 0, end: 7, text: "a ${{ b" }]);
  });
});

describe("resolveRef", () => {
  it("finds services by name in any case or by hostname", () => {
    expect(resolveRef(idx, "res_api", { ns: "postgres", key: "POSTGRES_USER" })).toMatchObject({ ok: true, node: "res_pg/POSTGRES_USER" });
    expect(resolveRef(idx, "res_api", { ns: "web-app", key: "PORT" })).toMatchObject({ ok: true, node: "res_web/PORT" });
  });
  it("resolves shared, own, exports and Railway aliases", () => {
    expect(resolveRef(idx, "res_api", { ns: "shared", key: "SENTRY_DSN" })).toMatchObject({ ok: true, node: "shared/SENTRY_DSN" });
    expect(resolveRef(idx, "res_api", { key: "RAILWAY_PRIVATE_DOMAIN" })).toMatchObject({ ok: true, node: "res_api/KILD_PRIVATE_DOMAIN" });
    expect(resolveRef(idx, "res_api", { ns: "Postgres", key: "DATABASE_URL" })).toMatchObject({ ok: true, key: { kind: "export" } });
  });
  it("explains unknown references", () => {
    expect(resolveRef(idx, "res_api", { ns: "Redis", key: "X" })).toEqual({ ok: false, problem: "No service named “Redis” in this environment" });
    expect(resolveRef(idx, "res_api", { ns: "Postgres", key: "NOPE" })).toMatchObject({ ok: false });
  });
});

describe("previews", () => {
  it("resolves nested references and masks sealed values", () => {
    expect(resolveNode(idx, "res_api/DATABASE_URL")).toBe("postgresql://kild:••••••@postgres.internal:5432");
  });
});

describe("cycles", () => {
  it("finds no cycle in a healthy catalog", () => {
    expect(findCycle(idx, "res_api/DATABASE_URL")).toBeNull();
  });
  it("flags a reference back to the edited variable, with its path", () => {
    const c = withOwnVars(catalog, "res_web", { PORT: "3000", A: "${{ API.B }}" });
    const c2 = withOwnVars(c, "res_api", { B: "${{ Web app.A }}", DATABASE_URL: "x" });
    const a = analyze(indexCatalog(c2), "res_web", "${{ API.B }}", "A");
    expect(problemsOf(a)).toEqual(["Cycle: Web app.A → API.B → Web app.A"]);
  });
  it("flags a self-reference while typing", () => {
    expect(problemsOf(analyze(idx, "res_web", "${{ PORT }}", "PORT"))[0]).toMatch(/^Cycle/);
  });
  it("goes through shared variables", () => {
    const c = { ...catalog, shared: [{ name: "S", kind: "shared" as const, value: "${{ Web app.PORT }}", sealed: false }] };
    expect(problemsOf(analyze(indexCatalog(c), "res_web", "${{ shared.S }}", "PORT"))[0]).toBe("Cycle: Web app.PORT → shared.S → Web app.PORT");
  });
  it("reports unknown functions", () => {
    expect(problemsOf(analyze(idx, "res_web", "${{ uuid() }}"))[0]).toMatch(/Unknown function uuid/);
  });
});

describe("referencedIds", () => {
  it("lists other services only", () => {
    expect([...referencedIds(idx, "res_api", ["${{ Postgres.X }} ${{ API.Y }} ${{ shared.S }}", undefined, "${{ web-app.PORT }}"])].sort()).toEqual(["res_pg", "res_web"]);
  });
});

describe("fuzzy", () => {
  it("prefers prefixes, then word starts", () => {
    const prefix = fuzzy("dat", "DATABASE_URL")!;
    const word = fuzzy("du", "DATABASE_URL")!;
    expect(prefix.score).toBeGreaterThan(word.score);
    expect(word.hits).toEqual([0, 9]);
    expect(fuzzy("pw", "POSTGRES_PASSWORD")!.hits).toEqual([0, 13]);
    expect(fuzzy("xyz", "DATABASE_URL")).toBeNull();
  });
  it("matches case-insensitively and splits highlight runs", () => {
    expect(fuzzy("red", "Redis")!.hits).toEqual([0, 1, 2]);
    expect(highlightRuns("Redis", [0, 1, 2])).toEqual([
      { text: "Red", hit: true },
      { text: "is", hit: false },
    ]);
  });
});

describe("caret", () => {
  it("finds the open reference and what it replaces", () => {
    expect(triggerAt("x ${{ red", 9)).toEqual({ start: 2, end: 9, q: "red" });
    expect(triggerAt("x ${{ red }} y", 9)).toEqual({ start: 2, end: 12, q: "red" });
    expect(triggerAt("${{ a }} b", 10)).toBeNull();
    expect(triggerAt("${{ a ${{ b }}", 6)).toEqual({ start: 0, end: 6, q: "a " });
  });
  it("knows the argument under the caret", () => {
    expect(signatureAt("${{ secret(32, ", 15)).toEqual({ name: "secret", arg: 1 });
    expect(signatureAt("${{ secret(32) }}", 14)).toBeNull();
  });
  it("splices completions and places the caret", () => {
    expect(spliceText("a ${{ red", 2, 9, "${{ Redis.URL }}")).toEqual({ text: "a ${{ Redis.URL }}", caret: 18 });
    expect(spliceText("${{ sec", 0, 7, "${{ secret() }}", 4)).toEqual({ text: "${{ secret() }}", caret: 11 });
  });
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

describe("suggest", () => {
  const o = { previews: true, depth: 8, deep: 6 };
  it("lists other services, This service, Shared, Kild values and functions", () => {
    const items = rootItems(idx, "res_api", "", o);
    expect(items.filter((i) => i.kind === "group").map((i) => i.label)).toEqual(["Postgres", "Web app", "This service", "Shared"]);
    expect(items.some((i) => i.kind === "key" && i.label === "KILD_PRIVATE_DOMAIN" && i.insert === "${{ KILD_PRIVATE_DOMAIN }}")).toBe(true);
    expect(items.filter((i) => i.kind === "fn").map((i) => i.label)).toEqual(["secret", "randomInt"]);
  });
  it("filters across levels", () => {
    const items = rootItems(idx, "res_api", "pos", o);
    expect(items[0]).toMatchObject({ kind: "group", label: "Postgres" });
    expect(items.some((i) => i.kind === "key" && i.label === "POSTGRES_USER" && i.path === "Postgres")).toBe(true);
  });
  it("opens a group from a typed namespace and builds full references", () => {
    expect(groupForNs(idx, "res_api", "postgres")).toBe("res_pg");
    expect(groupForNs(idx, "res_api", "SHARED")).toBe(SHARED);
    expect(groupForNs(idx, "res_api", "api")).toBe(SELF);
    const sub = groupItems(idx, "res_api", "res_pg", "DA", o);
    expect(sub[0]).toMatchObject({ label: "DATABASE_URL", insert: "${{ Postgres.DATABASE_URL }}", tone: "export" });
    expect(groupItems(idx, "res_api", "res_web", "", o)[0]).toMatchObject({ insert: "${{ web-app.PORT }}" });
    expect(groupItems(idx, "res_api", SHARED, "", o)[0]).toMatchObject({ insert: "${{ shared.SENTRY_DSN }}", preview: "https://sentry" });
    expect(groupItems(idx, "res_pg", SELF, "", o).find((i) => i.label === "POSTGRES_PASSWORD")).toMatchObject({ insert: "${{ POSTGRES_PASSWORD }}", preview: "••••••" });
  });
});

describe("wires from references (D42)", () => {
  it("mock derives references from variable values", async () => {
    const { variableReferences } = await import("@/mock/catalog");
    const r = (id: string, name: string) => ({ id, name, hostname: "", internalHost: `${name.toLowerCase()}.internal`, references: [] }) as never;
    const refs = variableReferences([r("res_a", "A"), r("res_b", "B")], (id) => (id === "res_a" ? [{ name: "X", value: "${{ b.Y }} ${{ A.Z }}", sealed: false, scope: "both" }] : []));
    expect(refs.get("res_a")).toEqual(["res_b"]);
    expect(refs.get("res_b")).toEqual([]);
  });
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

describe("connections (one-click database wiring)", () => {
  const db = (id: string, name: string, key: string): CatalogResource => ({ ...res(id, name, [{ name: key, kind: "export", value: "x", sealed: false }]), kind: "database" });
  const cat: VariableCatalog = { ...catalog, resources: [...catalog.resources.map((r) => (r.id === "res_pg" ? { ...r, kind: "database" } : r)), db("res_redis", "Redis", "REDIS_URL"), db("res_pg2", "Analytics DB", "DATABASE_URL")] };
  const ix = indexCatalog(cat);

  it("suggests every database the service doesn't reference yet, by its URL export", () => {
    const got = connections(cat, ix, "res_web", ["3000"], new Set(["PORT"]));
    expect(got.map((c) => [c.name, c.value])).toEqual([
      ["DATABASE_URL", "${{ Postgres.DATABASE_URL }}"],
      ["REDIS_URL", "${{ Redis.REDIS_URL }}"],
      ["ANALYTICS_DB_DATABASE_URL", "${{ analytics db.DATABASE_URL }}"],
    ]);
  });

  it("skips databases already referenced and never suggests a taken name twice", () => {
    const got = connections(cat, ix, "res_api", ["${{ Postgres.DATABASE_URL }}"], new Set(["DATABASE_URL", "JWT"]));
    expect(got.map((c) => c.name)).toEqual(["REDIS_URL", "ANALYTICS_DB_DATABASE_URL"]);
  });

  it("wires a template database by its own URL variables, DATABASE_URL before the unpooled one", () => {
    const tpl: CatalogResource = {
      ...res("res_tpl", "Orders", [
        { name: "DATABASE_UNPOOLED_URL", kind: "user", value: "x", sealed: false },
        { name: "DATABASE_URL", kind: "user", value: "x", sealed: false },
      ]),
      kind: "database",
    };
    const got = connections({ ...catalog, resources: [tpl] }, indexCatalog({ ...catalog, resources: [tpl] }), "res_web", [], new Set());
    expect(got.map((c) => [c.name, c.key])).toEqual([["DATABASE_URL", "DATABASE_URL"]]);
  });
});
