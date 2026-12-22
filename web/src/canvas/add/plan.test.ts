import { describe, expect, it } from "vitest";
import { detect } from "../detect";
import { cleanRootDir, emptyDraft, fromDetected, plan, score, strong, type Draft } from "./plan";

const o = { branch: "main", tag: "latest", version: (e: string) => ({ postgres: "17", redis: "8" })[e] ?? "1", maxCompose: 3 };
const d = (p: Partial<Draft>) => ({ ...emptyDraft(), ...p });

describe("plan", () => {
  it("GitHub: accepts owner/name, infers name, icon and branch", () => {
    const p = plan("repo", d({ repo: "acme/next-shop" }), o);
    expect(p.error).toBeUndefined();
    expect(p.items).toEqual([{ name: "next-shop", kind: "service", icon: { kind: "svgl", value: "nextjs" }, source: { repo: "https://github.com/acme/next-shop", branch: "main" } }]);
    expect(plan("repo", d({ repo: "https://github.com/a/b/tree/dev", name: "web" }), o).items[0]).toMatchObject({ name: "web", source: { branch: "dev" } });
    expect(plan("repo", d({ repo: "" }), o).error).toBeTruthy();
    expect(plan("repo", d({ repo: "not a url" }), o).error).toBeTruthy();
  });

  it("GitHub: root directory goes into config and the plan; .. is refused", () => {
    const p = plan("repo", d({ repo: "acme/mono", rootDir: " /apps/web/ " }), o);
    expect(p.items[0]!.config).toEqual({ rootDirectory: "apps/web" });
    expect(p.lines).toContain("Builds from /apps/web");
    expect(plan("repo", d({ repo: "acme/mono", rootDir: "/" }), o).items[0]!.config).toBeUndefined();
    expect(plan("repo", d({ repo: "acme/mono", rootDir: "apps/../../etc" }), o).error).toMatch(/inside the repository/);
    expect(plan("git", d({ repo: "https://git.acme.dev/team/api.git", rootDir: "svc" }), o).items[0]!.config).toEqual({ rootDirectory: "svc" });
  });

  it("no branch anywhere: left empty, so builds use the repository's default branch (HEAD)", () => {
    const p = plan("git", d({ repo: "https://git.acme.dev/team/api.git" }), { ...o, branch: "" });
    expect(p.items[0]!.source).toMatchObject({ branch: "" });
    expect(p.lines[0]).toBe("Builds git.acme.dev/team/api from its default branch");
  });

  it("GitHub: a picked repository's default branch beats the setting, a typed branch beats both", () => {
    expect(plan("repo", d({ repo: "github.com/acme/old", repoBranch: "master" }), o).items[0]!.source).toMatchObject({ branch: "master" });
    expect(plan("repo", d({ repo: "github.com/acme/old", repoBranch: "master", branch: "dev" }), o).items[0]!.source).toMatchObject({ branch: "dev" });
  });

  it("cleanRootDir normalises slashes and dots", () => {
    expect(cleanRootDir("")).toEqual({ dir: "" });
    expect(cleanRootDir("./apps//web/")).toEqual({ dir: "apps/web" });
    expect(cleanRootDir("apps\\api")).toEqual({ dir: "apps/api" });
    expect(cleanRootDir("a/./b")).toEqual({ dir: "a/b" });
    expect(cleanRootDir("../x").error).toBeTruthy();
  });

  it("Folder: named after the folder, icon from its marker files, no source until it uploads", () => {
    const file = (path: string) => ({ path, file: new Blob(["x"]) });
    expect(plan("folder", d({}), o).error).toBeTruthy();
    const p = plan("folder", d({ folder: { name: "shop", files: [file("Cargo.toml"), file("src/main.rs")] } }), o);
    expect(p.items).toEqual([{ name: "shop", kind: "service", icon: { kind: "svgl", value: "rust" } }]);
    const docker = plan("folder", d({ name: "web", folder: { name: "x", files: [file("Dockerfile"), file("package.json")] } }), o);
    expect(docker.items[0]).toMatchObject({ name: "web", icon: { value: "nodejs" } });
    expect(docker.lines.join(" ")).toContain("Dockerfile");
  });

  it("Git: any host, flags that private access comes later", () => {
    const p = plan("git", d({ repo: "https://git.acme.dev/team/api.git", branch: "prod" }), o);
    expect(p.items[0]).toMatchObject({ name: "api", source: { repo: "https://git.acme.dev/team/api.git", branch: "prod" } });
    expect(p.lines.join(" ")).toMatch(/P3/);
  });

  it("Image: tag field wins, then the ref's tag, then the default", () => {
    expect(plan("image", d({ image: "ghcr.io/acme/api" }), o).items[0]!.source).toEqual({ image: "ghcr.io/acme/api:latest" });
    expect(plan("image", d({ image: "redis:7" }), o).items[0]!.source).toEqual({ image: "redis:7" });
    expect(plan("image", d({ image: "redis:7", tag: "8" }), o).items[0]).toMatchObject({ name: "redis", source: { image: "redis:8" } });
    expect(plan("image", d({ image: "Not An Image" }), o).error).toBeTruthy();
  });

  it("Database and Template: the server renders them, so the client plan only waits", () => {
    expect(plan("database", d({ engine: "postgres" }), o)).toMatchObject({ items: [], loading: true });
    expect(plan("template", d({ template: "n8n" }), o).error).toMatch(/gallery/);
  });

  it("Compose: services, skips, wires, databases and the limit", () => {
    const text = "services:\n  web:\n    build: .\n    depends_on: [db]\n  db:\n    image: postgres:17\n  cache:\n    image: redis:7\n";
    const p = plan("compose", d({ text }), o);
    expect(p.items.map((i) => [i.name, i.kind, i.dependsOn])).toEqual([
      ["web", "service", ["db"]],
      ["db", "database", []],
      ["cache", "database", []],
    ]);
    expect(p.lines.join(" ")).toMatch(/give it a repository/);
    // Skipping db drops its wire too.
    expect(plan("compose", d({ text, skip: ["db"] }), o).items.map((i) => [i.name, i.dependsOn])).toEqual([
      ["web", []],
      ["cache", []],
    ]);
    expect(plan("compose", d({ text, skip: ["web", "db", "cache"] }), o).error).toMatch(/at least one/);
    expect(plan("compose", d({ text: text + "  a:\n    image: a\n" }), o).error).toMatch(/at most 3/);
  });

  it("docker run: one service with its variables", () => {
    const p = plan("compose", d({ text: "docker run -e A=1 -p 80:80 --name edge nginx" }), o);
    expect(p.items).toEqual([{ name: "edge", kind: "service", icon: { kind: "svgl", value: "nginx" }, source: { image: "nginx" }, variables: { A: "1" } }]);
    expect(p.lines.join(" ")).toMatch(/-p 80:80/);
  });

  it("Function on a runner of components: the starter, an upload or a reference", () => {
    const fn = { runner: "cmp_wasm", label: "WebAssembly", public: false, needsImage: false };
    const p = (x: Partial<NonNullable<Draft["fn"]>>) => plan("function", d({ name: "hello", fn: { ...fn, ...x } }), o);
    expect(p({ component: "starter" }).lines[0]).toMatch(/ready-made component/);
    expect(p({ component: "upload" }).error).toMatch(/Pick the \.wasm/);
    const file = new File(["x".repeat(2048)], "app.wasm");
    expect(p({ component: "upload", file }).lines[0]).toBe("Uploads app.wasm (2.0kb) and runs it");
    expect(p({ component: "upload", file, fileError: "app.wasm is text" }).error).toMatch(/app\.wasm can't run here/);
    expect(p({ component: "oci" }).error).toMatch(/reference/);
    expect(p({ component: "oci", ref: "ghcr.io/acme/hello:1" })).toMatchObject({ items: [{ name: "hello", kind: "function" }], lines: ["Pulls ghcr.io/acme/hello:1 at every deploy and runs it", expect.any(String)] });
    expect(p({}).lines[0]).toMatch(/starter that answers HTTP/);
  });

  it("Empty services always stage something", () => {
    expect(plan("empty", d({}), o).items[0]).toMatchObject({ name: "service", kind: "service" });
    expect(plan("function", d({}), o).error).toBeTruthy();
  });
});

describe("fromDetected", () => {
  const to = (s: string) => fromDetected(detect(s), s);
  it("sends each paste to its form, prefilled", () => {
    expect(to("https://github.com/acme/web/tree/dev")).toMatchObject({ type: "repo", patch: { repo: "https://github.com/acme/web", branch: "dev" } });
    expect(to("git@gitlab.com:acme/api.git")).toMatchObject({ type: "git" });
    expect(to("ghcr.io/acme/api:2")).toMatchObject({ type: "image", patch: { image: "ghcr.io/acme/api", tag: "2" } });
    expect(to("postgres:16")).toMatchObject({ type: "database", patch: { engine: "postgres", version: "16" } });
    expect(to("docker run redis")).toMatchObject({ type: "compose" });
    expect(to("services:\n  a:\n    image: x")).toMatchObject({ type: "compose", label: "Compose file · 1 service" });
    expect(to("hello world")).toBeNull();
  });

  it("keeps plain words as a search", () => {
    expect(strong(detect("redis"), "redis")).toBe(false);
    expect(strong(detect("redis:7"), "redis:7")).toBe(true);
    expect(strong(detect("github.com/a/b"), "github.com/a/b")).toBe(true);
  });
});

describe("score", () => {
  it("prefers label word starts, then keywords, then substrings", () => {
    expect(score("redis", "Redis", ["redis", "database"])).toBe(1);
    expect(score("redis", "Compose or docker run", ["compose", "docker run"])).toBe(0);
    expect(score("hub", "Docker image", ["docker", "hub"])).toBe(0.7);
    expect(score("ocker", "Docker image")).toBe(0.3);
    expect(score("git lab", "Git repository", ["gitlab"])).toBe(0.3);
    expect(score("", "Anything")).toBe(1);
  });
});

describe("volume plan", () => {
  const vo = { ...o, volumeSize: 5e9, service: (id: string) => (id === "s1" ? { name: "Redis Cache", cannot: false as const } : id === "full" ? { name: "API", cannot: "At the limit of 3 volumes" } : undefined) };
  it("stages a standalone volume of the default size", () => {
    const p = plan("volume", d({}), vo);
    expect(p.items[0]).toMatchObject({ name: "volume", kind: "volume", config: { sizeBytes: 5e9 } });
    expect(p.items[0]!.attachTo).toBeUndefined();
  });
  it("names an attached volume after its service and refuses one at the limit", () => {
    expect(plan("volume", d({ attachTo: "s1", size: 1e9 }), vo).items[0]).toMatchObject({ name: "redis-cache-data", attachTo: "s1", config: { sizeBytes: 1e9 } });
    expect(plan("volume", d({ attachTo: "full" }), vo).error).toMatch(/limit/);
    expect(plan("volume", d({ attachTo: "gone" }), vo).error).toBeTruthy();
  });
  const G = 2 ** 30;
  const vg = {
    ...vo,
    service: (id: string) => (id === "s1" ? { name: "web", cannot: false as const, mounts: ["/data"], freePath: "/data-2" } : undefined),
    group: (id: string) => (id === "g1" ? { name: "media", maxBytes: 50 * G, usedBytes: 12 * G, volumes: 3 } : undefined),
    groupMax: 20 * G,
  };
  it("mounts at the first free path unless one is typed, and checks the typed one", () => {
    expect(plan("volume", d({ attachTo: "s1" }), vg).items[0]?.mountPath).toBe("/data-2");
    expect(plan("volume", d({ attachTo: "s1", mountPath: "/srv/media/" }), vg).items[0]?.mountPath).toBe("/srv/media");
    expect(plan("volume", d({ attachTo: "s1", mountPath: "/data" }), vg).error).toMatch(/already mounts/);
    expect(plan("volume", d({ attachTo: "s1", mountPath: "/a/../b" }), vg).error).toMatch(/\.\./);
    expect(plan("volume", d({ attachTo: "s1" }), { ...vg, names: ["web", "web-data", "web-data-2"] }).items[0]?.name).toBe("web-data-3");
  });
  it("joins a size group with no size of its own, or makes a new one", () => {
    const join = plan("volume", d({ sizeMode: "group", group: "g1" }), vg);
    expect(join.items[0]?.group).toBe("g1");
    expect(join.items[0]?.config).toBeUndefined();
    expect(join.lines[0]).toMatch(/media's 50 GiB with 3 other volumes \(12 GiB used\)/);
    expect(plan("volume", d({ sizeMode: "group", group: "new", groupName: " photos " }), vg).items[0]?.newGroup).toEqual({ name: "photos", maxBytes: 20 * G });
    expect(plan("volume", d({ sizeMode: "group", group: "new" }), vg).error).toMatch(/Name the new size group/);
    expect(plan("volume", d({ sizeMode: "group", group: "new", groupName: "Media" }), { ...vg, groupNames: ["media"] }).error).toMatch(/already a size group/);
    expect(plan("volume", d({ sizeMode: "group" }), vg).error).toMatch(/Pick a size group/);
    expect(plan("volume", d({ sizeProblem: "At least 0.25 GiB" }), vg).error).toBe("At least 0.25 GiB");
  });
});
