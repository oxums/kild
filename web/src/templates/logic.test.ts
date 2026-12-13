import { describe, expect, it } from "vitest";
import type { Changeset, StagedChange } from "@/api/types";
import { emptyDraft, type Draft } from "@/canvas/add/plan";
import {
  categoryOrder,
  changedValues,
  connectKey,
  connectName,
  csv,
  envFileRefs,
  envPreview,
  filterGallery,
  guessConnectKey,
  looksSecret,
  newChanges,
  pickerPlan,
  placementItems,
  serviceCount,
  validateInputs,
  versionInput,
} from "./logic";
import { inputFor, quickAdds } from "./picker";
import type { TemplatePlan, TemplateView } from "./types";

const tpl = (p: Partial<TemplateView> & { id: string }): TemplateView => ({ version: 1, title: p.id, inputs: [], services: [{ key: p.id, name: p.id, kind: "service" }], ...p });

const gallery = [
  tpl({ id: "postgres", title: "PostgreSQL", category: "database", tags: ["sql"], quickAdd: true, order: 1, inputs: [{ name: "VERSION", setting: "ui.add.versions.postgres", options: ["17", "16"], default: "17" }] }),
  tpl({ id: "redis", title: "Redis", category: "database", quickAdd: true, order: 2 }),
  tpl({ id: "n8n", title: "n8n", description: "Workflow automation", category: "starter", tags: ["low-code"], order: 10 }),
  tpl({ id: "minio", title: "MinIO", category: "tool", order: 20 }),
  tpl({ id: "x", title: "Odd one", category: "zzz" }),
];

describe("gallery", () => {
  it("orders categories as configured, unknown ones after, alphabetically", () => {
    expect(categoryOrder(gallery, ["starter", "database", "missing"])).toEqual(["starter", "database", "tool", "zzz"]);
    expect(csv(" a, b ,, c ")).toEqual(["a", "b", "c"]);
  });

  it("filters by every word and the category, like the server", () => {
    expect(filterGallery(gallery, "work auto", "").map((t) => t.id)).toEqual(["n8n"]);
    expect(filterGallery(gallery, "low-code", "starter").map((t) => t.id)).toEqual(["n8n"]);
    expect(filterGallery(gallery, "n8n", "database")).toEqual([]);
    expect(filterGallery(gallery, "", "database").map((t) => t.id)).toEqual(["postgres", "redis"]);
  });

  it("counts services, not volumes; quick adds in order", () => {
    expect(serviceCount(tpl({ id: "a", services: [{ key: "a", name: "a", kind: "service" }, { key: "volume:data", name: "data", kind: "volume" }] }))).toBe("1 service");
    expect(quickAdds([...gallery].reverse()).map((t) => t.id)).toEqual(["postgres", "redis"]);
  });
});

describe("inputs", () => {
  const t = tpl({
    id: "pgweb",
    inputs: [
      { name: "DATABASE", title: "Postgres service", required: true },
      { name: "MODE", options: ["a", "b"], default: "a" },
      { name: "VERSION", setting: "s", options: ["1", "2"], default: "1" },
    ],
  });
  it("requires required inputs and keeps closed lists closed, but setting lists open", () => {
    expect(validateInputs(t, {})).toEqual({ DATABASE: "Postgres service is required" });
    expect(validateInputs(t, { DATABASE: "  " }).DATABASE).toBeTruthy();
    expect(validateInputs(t, { DATABASE: "pg", MODE: "c" })).toEqual({ MODE: "MODE must be one of a, b" });
    expect(validateInputs(t, { DATABASE: "pg", VERSION: "9" })).toEqual({});
  });
  it("sends only values that differ from the defaults", () => {
    expect(changedValues(t, { MODE: "a", VERSION: "2" })).toEqual({ VERSION: "2" });
    expect(changedValues(t, { MODE: "a" })).toBeUndefined();
  });
  it("finds the version input: VERSION, else the first with options", () => {
    expect(versionInput(t)?.name).toBe("VERSION");
    expect(versionInput(tpl({ id: "a", inputs: [{ name: "X" }, { name: "TAG", options: ["1"] }] }))?.name).toBe("TAG");
    expect(versionInput(undefined)).toBeUndefined();
  });
});

const plan: TemplatePlan = {
  templateId: "n8n",
  version: 1,
  resources: [
    { key: "n8n", name: "n8n", kind: "service", image: "n8nio/n8n", variables: { KEY: "${{ secret(32) }}", HOST: "${{ postgres-2.PGHOST }}" }, dependsOn: ["postgres"], mounts: [{ volume: "volume:n8n", path: "/home/node/.n8n" }] },
    { key: "postgres", name: "postgres-2", kind: "database", icon: { kind: "svgl", value: "postgresql" }, image: "postgres:17", variables: { POSTGRES_PASSWORD: "${{ secret(32) }}" } },
    { key: "volume:n8n", name: "n8n-n8n", kind: "volume", config: { sizeBytes: 5 * 2 ** 30 }, dependsOn: ["n8n"] },
  ],
  notes: ["n8n listens on 5678: add a public domain"],
};

describe("pickerPlan", () => {
  it("lists services (not volumes) with names for dependencies, then secrets, volumes, connect and notes", () => {
    const p = pickerPlan(plan, { target: "api", names: ["DATABASE_URL"] });
    expect(p.items).toEqual([
      { name: "n8n", kind: "service", icon: { kind: "lucide", value: "box" }, source: { image: "n8nio/n8n" }, dependsOn: ["postgres-2"] },
      { name: "postgres-2", kind: "database", icon: { kind: "svgl", value: "postgresql" }, source: { image: "postgres:17" } },
    ]);
    expect(p.lines).toEqual([
      "Generates KEY and POSTGRES_PASSWORD when staged, never shown in the preview",
      "n8n keeps its data on n8n-n8n (5 GiB) at /home/node/.n8n",
      "api gets DATABASE_URL, which draws its wire",
      "n8n listens on 5678: add a public domain",
    ]);
  });
  it("places services by key with their dependencies", () => {
    expect(placementItems(plan).map((i) => [i.name, i.dependsOn])).toEqual([
      ["n8n", ["postgres"]],
      ["postgres", []],
    ]);
  });
});

describe("connect", () => {
  const keys = (...n: [string, "export" | "user" | "platform"][]) => ({ keys: n.map(([name, kind]) => ({ name, kind, sealed: false })) });
  it("prefers DATABASE_URL, skips public URLs and platform keys", () => {
    expect(connectKey(keys(["REDIS_URL", "export"], ["DATABASE_URL", "user"]))).toBe("DATABASE_URL");
    expect(connectKey(keys(["DATABASE_PUBLIC_URL", "export"], ["MONGO_URL", "export"]))).toBe("MONGO_URL");
    expect(connectKey(keys(["KILD_URL", "platform"]))).toBeUndefined();
    expect(connectKey(undefined)).toBeUndefined();
  });
  it("guesses from the image before the catalog loads", () => {
    expect(guessConnectKey({ source: { image: "valkey/valkey:8" } })).toBe("REDIS_URL");
    expect(guessConnectKey({ icon: { kind: "svgl", value: "mongodb" } })).toBe("MONGO_URL");
    expect(guessConnectKey({ source: { image: "postgres:17" } })).toBe("DATABASE_URL");
  });
  it("names the variable like the server: prefixed when the target uses the name for something else", () => {
    expect(connectName("Postgres", "DATABASE_URL", {})).toBe("DATABASE_URL");
    expect(connectName("Postgres", "DATABASE_URL", { DATABASE_URL: "${{ Postgres.DATABASE_URL }}" })).toBe("DATABASE_URL");
    expect(connectName("orders db", "DATABASE_URL", { DATABASE_URL: "postgres://elsewhere" })).toBe("ORDERS_DB_DATABASE_URL");
  });
});

describe("newChanges", () => {
  const ch = (id: string, op: StagedChange["op"] = "update"): StagedChange => ({ id, resourceId: id.split(":")[0]!, resourceName: "x", op, path: "", summary: "" });
  const cs = (...changes: StagedChange[]) => ({ id: "cs", environmentId: "e", baseRevision: 1, state: "draft", changes }) as Changeset;
  it("returns only what the operation added, edits before creates", () => {
    expect(newChanges(cs(ch("a:/x")), cs(ch("a:/x"), ch("b", "create"), ch("b:/variables/K"))).map((c) => c.id)).toEqual(["b:/variables/K", "b"]);
    expect(newChanges(null, null)).toEqual([]);
    expect(newChanges(undefined, cs(ch("a")))).toHaveLength(1);
  });
});

describe(".env import", () => {
  const words = ["PASSWORD", "SECRET", "TOKEN", "KEY", "PASS"];
  it("spots secret-looking names by word, not by any substring", () => {
    expect(looksSecret("DB_PASSWORD", words)).toBe(true);
    expect(looksSecret("stripe_secret_key", words)).toBe(true);
    expect(looksSecret("APIKEY", words)).toBe(false); // KEY is short: whole parts only
    expect(looksSecret("GITHUB_TOKEN", words)).toBe(true);
    expect(looksSecret("PORT", words)).toBe(false);
    expect(looksSecret("BYPASS_CACHE", words)).toBe(false);
  });
  it("marks each row new, replaced or kept, and counts them", () => {
    const text = "# c\nexport A=1\nB='two'\nDB_PASSWORD=\"p w\"\nbroken line\n";
    const keep = envPreview(text, ["B"], false, words);
    expect(keep.rows.map((r) => [r.name, r.state, r.secret])).toEqual([
      ["A", "add", false],
      ["B", "skip", false],
      ["DB_PASSWORD", "add", true],
    ]);
    expect(keep.counts).toEqual({ add: 2, update: 0, skip: 1 });
    expect(keep.errors[0]?.line).toBe(5);
    expect(envPreview(text, ["B"], true, words).rows[1]).toMatchObject({ state: "update", exists: true, value: "two" });
  });
  it("finds env_file names in every Compose form", () => {
    const yaml = "services:\n  a:\n    env_file: ./a.env\n  b:\n    env_file: [b.env, 'c.env']\n  c:\n    env_file:\n      - d.env\n      - path: ./e.env\n        required: false\n    image: x\n";
    expect(envFileRefs(yaml)).toEqual(["./a.env", "b.env", "c.env", "d.env", "./e.env"]);
  });
});

describe("inputFor", () => {
  const d = (p: Partial<Draft>) => ({ ...emptyDraft(), ...p });
  it("quick add: the picked template, a changed version and the name", () => {
    expect(inputFor("database", d({ engine: "postgres", version: "16", name: " db " }), gallery)).toMatchObject({ input: { templateId: "postgres", values: { VERSION: "16" }, name: "db" } });
    expect(inputFor("database", d({ engine: "postgres", version: "17" }), gallery)).toMatchObject({ input: { templateId: "postgres" } });
    expect(inputFor("database", d({ engine: "nope" }), gallery)).toMatchObject({ input: { templateId: "postgres" } });
    expect(inputFor("database", d({}), undefined)).toMatchObject({ loading: true });
    expect(inputFor("database", d({}), [])).toMatchObject({ error: expect.stringMatching(/no quick-add/) });
  });
  it("template: needs a pick and valid inputs", () => {
    const list = [...gallery, tpl({ id: "pgweb", inputs: [{ name: "DATABASE", title: "Postgres service", required: true }] })];
    expect(inputFor("template", d({}), list)).toEqual({ error: "Pick a template from the gallery." });
    expect(inputFor("template", d({ template: "pgweb" }), list)).toEqual({ error: "Postgres service is required." });
    expect(inputFor("template", d({ template: "pgweb", values: { DATABASE: "pg" } }), list)).toMatchObject({ input: { templateId: "pgweb", values: { DATABASE: "pg" } } });
  });
  it("compose: YAML goes to the server with skips and env files; docker run stays local", () => {
    expect(inputFor("compose", d({ text: "services:\n  a:\n    image: x", skip: ["b"], envFiles: { ".env": "A=1" } }), gallery)).toEqual({ input: { source: "services:\n  a:\n    image: x", skip: ["b"], envFiles: { ".env": "A=1" } } });
    expect(inputFor("compose", d({ text: "docker run redis" }), gallery)).toBeNull();
    expect(inputFor("compose", d({ text: " " }), gallery)).toBeNull();
    expect(inputFor("repo", d({}), gallery)).toBeNull();
  });
});
