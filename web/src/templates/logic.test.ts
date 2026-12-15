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
  fullRows,
  guessConnectKey,
  looksSecret,
  newChanges,
  pickerPlan,
  placementItems,
  serviceCount,
  effectiveValues,
  inputDefault,
  templateDomains,
  segmentedInput,
  validateInputs,
  wideInput,
  versionInput,
} from "./logic";
import { inputFor, quickAdds } from "./picker";
import { segmentsFit } from "@/ui/segmented";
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
    expect(validateInputs(t, {})).toEqual({ DATABASE: "Postgres service is required: fill it in" });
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

describe("dynamic inputs", () => {
  const mc = tpl({
    id: "mc",
    inputs: [
      { name: "EULA", type: "boolean", required: true, title: "EULA" },
      { name: "TYPE", options: ["PAPER", "VANILLA"], labels: { PAPER: "Paper", VANILLA: "Vanilla" }, default: "PAPER" },
      { name: "VERSION", default: "latest", sources: [{ url: "https://x", depends: ["TYPE"] }], fallback: ["LATEST"] },
      { name: "MEMORY", type: "number", min: 1, max: 32, unit: "GiB", default: "4" },
      { name: "WL", type: "boolean" },
      { name: "PLAYERS", when: "${WL}", pattern: "[a-z,]*", title: "Players" },
      { name: "NAME", default: "srv-${TYPE == PAPER ? paper : vanilla}" },
    ],
    services: [
      { key: "mc", name: "mc", kind: "service", domains: [{ kind: "tcp", port: 25565 }, { kind: "http", port: 8100, when: "TYPE == PAPER" }] },
      { key: "map", name: "map", kind: "service", when: "${WL}", domains: [{ kind: "http", port: 8123 }] },
    ],
  });
  it("fills defaults in order: booleans false, latest the first option, computed defaults", () => {
    expect(effectiveValues(mc, {})).toMatchObject({ EULA: "false", TYPE: "PAPER", VERSION: "LATEST", MEMORY: "4", NAME: "srv-paper" });
    expect(effectiveValues(mc, { TYPE: "VANILLA" }, { VERSION: { options: ["1.21.4", "1.21"] } })).toMatchObject({ VERSION: "1.21.4", NAME: "srv-vanilla" });
    expect(inputDefault({ name: "X", default: "a" })).toBe("a");
  });
  it("checks a required boolean, numbers, patterns, and skips hidden inputs", () => {
    expect(validateInputs(mc, {})).toEqual({ EULA: "EULA must be turned on to continue" });
    expect(validateInputs(mc, { EULA: "true", MEMORY: "64" })).toEqual({ MEMORY: "MEMORY must be at most 32 GiB" });
    expect(validateInputs(mc, { EULA: "true", MEMORY: "x" }).MEMORY).toBe("MEMORY must be a number");
    expect(validateInputs(mc, { EULA: "true", PLAYERS: "NOT OK" })).toEqual({});
    expect(validateInputs(mc, { EULA: "true", WL: "true", PLAYERS: "NOT OK" }).PLAYERS).toMatch(/expected form/);
    expect(validateInputs(mc, { EULA: "true", VERSION: "1.7.10" })).toEqual({});
  });
  it("lists the domains of the services and domains whose conditions hold", () => {
    expect(templateDomains(mc, effectiveValues(mc, {}))).toEqual([
      { service: "mc", kind: "tcp", port: 25565 },
      { service: "mc", kind: "http", port: 8100 },
    ]);
    expect(templateDomains(mc, effectiveValues(mc, { TYPE: "VANILLA", WL: "true" })).map((d) => `${d.service}:${d.port}`)).toEqual(["mc:25565", "map:8123"]);
  });
  it("shows the hosts a plan's domains get, and why one is pending", () => {
    const p = pickerPlan({
      templateId: "mc",
      version: 1,
      notes: [],
      resources: [
        { key: "a", name: "ghost", kind: "service", domains: [{ kind: "http", port: 2368, host: "ghost-ab12.example.com" }] },
        { key: "b", name: "mc", kind: "service", domains: [{ kind: "tcp", port: 25565, host: "tcp.example.com", publicPort: 20001 }] },
        { key: "c", name: "kuma", kind: "service", domains: [{ kind: "http", port: 3001, pending: "Set ui.forms.domains.base." }] },
      ],
    });
    expect(p.lines).toEqual([
      "ghost gets https://ghost-ab12.example.com (port 2368)",
      "mc gets a TCP port on tcp.example.com:20001 (to 25565)",
      "kuma gets a public domain once this server has a domain base. Set ui.forms.domains.base.",
    ]);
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
    expect(guessConnectKey({ source: { image: "docker.dragonflydb.io/dragonflydb/dragonfly:v2.2.0" } })).toBe("REDIS_URL");
    expect(guessConnectKey({ source: { image: "couchdb:3.5" } })).toBe("COUCHDB_URL");
    expect(guessConnectKey({ source: { image: "qdrant/qdrant:v1.20.3" } })).toBe("QDRANT_URL");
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
    expect(inputFor("template", d({ template: "pgweb" }), list)).toEqual({ error: "Postgres service is required: fill it in." });
    expect(inputFor("template", d({ template: "pgweb", values: { DATABASE: "pg" } }), list)).toMatchObject({ input: { templateId: "pgweb", values: { DATABASE: "pg" } } });
  });
  it("compose: YAML goes to the server with skips and env files; docker run stays local", () => {
    expect(inputFor("compose", d({ text: "services:\n  a:\n    image: x", skip: ["b"], envFiles: { ".env": "A=1" } }), gallery)).toEqual({ input: { source: "services:\n  a:\n    image: x", skip: ["b"], envFiles: { ".env": "A=1" } } });
    expect(inputFor("compose", d({ text: "docker run redis" }), gallery)).toBeNull();
    expect(inputFor("compose", d({ text: " " }), gallery)).toBeNull();
    expect(inputFor("repo", d({}), gallery)).toBeNull();
  });
});

describe("form layout", () => {
  const gameMode = { name: "GAMEMODE", options: ["survival", "creative", "adventure", "spectator"], labels: { survival: "Survival", creative: "Creative", adventure: "Adventure", spectator: "Spectator" } };
  const difficulty = { name: "DIFFICULTY", options: ["peaceful", "easy", "normal", "hard"] };

  it("shows short closed lists as segmented controls, the rest as selects", () => {
    expect(segmentedInput(difficulty)).toBe(true);
    expect(segmentedInput({ name: "X", options: ["a", "b", "c", "d", "e"] })).toBe(false);
    expect(segmentedInput({ name: "X", options: ["a", "a very long option label"] })).toBe(false);
    expect(segmentedInput({ name: "X", options: ["a", "b"], setting: "templates.x" })).toBe(false);
    expect(segmentedInput({ name: "X", options: ["a"], sources: [{ url: "https://x" }] } as never)).toBe(false);
  });

  it("gives toggles, wide segmented controls and long hints the full width", () => {
    expect(wideInput({ name: "EULA", type: "boolean" })).toBe(true);
    expect(wideInput(gameMode)).toBe(true);
    expect(wideInput(difficulty)).toBe(false);
    expect(wideInput({ name: "MOTD", description: "Shown under the server's name in the server list." })).toBe(false);
    expect(wideInput({ name: "T", description: "Paper and Purpur run Bukkit plugins; Fabric runs mods; Vanilla is Mojang's own." })).toBe(true);
  });

  it("pairs narrow neighbours and never leaves a hole", () => {
    expect(fullRows([])).toEqual([]);
    expect(fullRows([false])).toEqual([true]);
    expect(fullRows([false, false])).toEqual([false, false]);
    expect(fullRows([false, false, false])).toEqual([false, false, true]);
    expect(fullRows([true, false, false, true, false])).toEqual([true, false, false, true, true]);
    expect(fullRows([false, true, false, false])).toEqual([true, true, false, false]);
  });

  it("falls back from segments to a select only once they are measured wider than their room", () => {
    expect(segmentsFit(0, 0)).toBe(true); // not measured yet: render the segments to measure them
    expect(segmentsFit(240, 276)).toBe(true);
    expect(segmentsFit(276, 276)).toBe(true);
    expect(segmentsFit(290, 276)).toBe(false);
  });
});
