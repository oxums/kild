// The in-browser build cache backend (?mock=1), faithful to web/src/cache/types.ts:
// usage per project and service derived from the mock's resources (sizes and
// hit rates stable per id), a pull-through cache with a few upstreams, and
// image updates for every service deployed from an image (Deploy runs
// deploying → soaking → up to date on timers). State is in memory.
//
// Try the failure paths: checking "quay.io" reports it unreachable; an image
// whose name contains "flaky" rolls back after Deploy; a project whose name
// contains "legacy" has no build cache component that keeps tool caches.
// Tool caches: figures stable per project and tool, switches and clears kept
// in memory, tokens minted like the server's (ktc1.…, a fake signature).
import { ApiError } from "@/api/api";
import type { CacheApi } from "@/cache/api";
import type { CacheProjectUsage, ImagePruneProgress, MirrorUpstream, NodeImage, ToolCachesView, ToolCacheView, ToolId, ToolSetup, UpdateEvent, UpdateState } from "@/cache/types";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "./index";

const MB = 2 ** 20;
const H = 3_600_000;
const iso = (t: number) => new Date(t).toISOString();
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
/** A stable 0..1 number per string. */
function rnd(s: string) {
  let h = 2166136261;
  for (const c of s) h = Math.imul(h ^ c.charCodeAt(0), 16777619);
  return ((h >>> 0) % 10_000) / 10_000;
}
const digest = (s: string) => `sha256:${Array.from({ length: 8 }, (_, i) => Math.floor(rnd(`${s}${i}`) * 0xffffffff).toString(16).padStart(8, "0")).join("")}`;
const fail = (status: number, what: string, detail: string, code?: string) => new ApiError(status, what, detail, code);

interface State {
  cleared: Record<string, true>;
  /** project/tool → off, or emptied. */
  toolOff: Record<string, true>;
  toolCleared: Record<string, true>;
  /** Those that are off by default, turned on. */
  toolOn: Record<string, true>;
  upstreams: MirrorUpstream[];
  updates: Record<string, UpdateState>;
  images: NodeImage[];
}

let instance: CacheApi | null = null;

const isUnused = (i: NodeImage) => !i.inUse && !i.neededBy?.length;

export function mockCache(): CacheApi {
  return (instance ??= createMockCache());
}

function createMockCache(): CacheApi {
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  const now = Date.now();
  const up = (name: string, url: string, images: number, hits: number, misses: number, stale = 0): MirrorUpstream => ({
    name,
    url,
    enabled: true,
    path: `localhost:5000/mirror/${name}`,
    images,
    bytes: images * 87 * MB,
    stats: { hits, misses, revalidations: Math.round(hits / 3), stale, errors: stale ? 2 : 0, bytesServed: hits * 31 * MB, bytesFetched: misses * 29 * MB, lastUsed: images ? iso(now - 7 * 60_000) : undefined, ...(stale ? { lastError: "Docker Hub didn't answer within 30s (registry.mirror.upstream_timeout)", lastErrorAt: iso(now - 2 * H) } : {}) },
  });
  const st: State = {
    cleared: {},
    toolOff: {},
    toolCleared: {},
    toolOn: {},
    upstreams: [up("docker.io", "https://registry-1.docker.io", 14, 412, 61, 3), up("ghcr.io", "https://ghcr.io", 4, 88, 12), up("quay.io", "https://quay.io", 0, 0, 0)],
    updates: {},
    images: [
      ["docker.io/library/postgres:17", 438, true],
      ["docker.io/library/redis:7-alpine", 41, true],
      ["ghcr.io/acme/web:main", 212, true],
      ["docker.io/library/node:22", 1130, false],
      ["docker.io/library/nginx:1.27", 192, false],
      ["ghcr.io/acme/web:old-3f2a", 208, false],
    ].map(([ref, mb, inUse]) => ({ ref: ref as string, digest: digest(ref as string), sizeBytes: (mb as number) * MB, createdAt: iso(now - rnd(ref as string) * 30 * 24 * H), inUse: inUse as boolean })),
  };
  // Sandbox images live in c/gvisor's namespace: one a sandbox runs, one left behind by a deleted sandbox.
  const env0 = server.state.environments[0];
  st.images.push(
    { ref: "cr.hf.co/lu2000luk/boxes:base-alpine", digest: digest("box-alpine"), sizeBytes: 96 * MB, createdAt: iso(now - 3 * H), inUse: true, namespace: "kild-gvisor", sandboxes: env0 ? [{ id: "sandbox_mock1", name: "scratch", projectId: env0.projectId, environmentId: env0.id }] : [] },
    // A sleeping service's image: nothing runs from it, and a prune keeps it (D373).
    { ref: "docker.io/grafana/grafana:12.3.1", digest: digest("grafana"), sizeBytes: 612 * MB, createdAt: iso(now - 9 * 24 * H), inUse: false, neededBy: env0 ? [{ resourceId: "res_api", name: "api", projectId: env0.projectId, environmentId: env0.id, state: "sleeping" }] : [] },
    { ref: "docker.io/library/python:3.13", digest: digest("box-python"), sizeBytes: 1020 * MB, createdAt: iso(now - 5 * 24 * H), inUse: false, namespace: "kild-gvisor" },
  );

  // What a node (D350) pulled: only sandbox images, its own list per node.
  const onNode: Record<string, NodeImage[]> = {};
  const at = (node?: string) => (node ? (onNode[node] ??= st.images.filter((i) => i.namespace).map((i) => ({ ...i, sandboxes: [] }))) : st.images);
  const drop = (im: NodeImage, node?: string) => {
    const left = at(node).filter((i) => i !== im);
    if (node) onNode[node] = left;
    else st.images = left;
  };

  const s = () => server.state;
  const services = (projectId: string) =>
    s()
      .environments.filter((e) => e.projectId === projectId)
      .flatMap((e) => (s().resources[e.id] ?? []).filter((r) => r.kind === "service" || r.kind === "function" || r.kind === "cron"));

  function usageOf(projectId: string): CacheProjectUsage {
    const p = s().projects.find((x) => x.id === projectId)!;
    const svcs = services(projectId)
      .filter((r) => !r.source?.image || r.source.repo)
      .map((r) => {
        const empty = st.cleared[r.id];
        const builds = empty ? 0 : 3 + Math.floor(rnd(r.id) * 20);
        const steps = builds * (8 + Math.floor(rnd(`${r.id}s`) * 10));
        const cachedSteps = Math.round(steps * (0.15 + rnd(`${r.id}h`) * 0.8));
        return { id: r.id, name: r.name, bytes: empty ? 0 : Math.round((80 + rnd(`${r.id}b`) * 1400) * MB), entries: empty ? 0 : 1 + Math.floor(rnd(`${r.id}e`) * 4), builds, steps, cachedSteps, hitRate: steps ? cachedSteps / steps : 0, avgBuildMs: Math.round((20 + rnd(`${r.id}t`) * 200) * 1000), lastBuildAt: builds ? iso(now - rnd(`${r.id}l`) * 48 * H) : undefined, lastHitMs: builds ? now - rnd(`${r.id}l`) * 48 * H : undefined };
      });
    const steps = svcs.reduce((n, x) => n + x.steps, 0);
    const cached = svcs.reduce((n, x) => n + x.cachedSteps, 0);
    return { id: p.id, name: p.name, bytes: svcs.reduce((n, x) => n + x.bytes, 0), entries: svcs.reduce((n, x) => n + x.entries, 0), hitRate: steps ? cached / steps : 0, builds: svcs.reduce((n, x) => n + x.builds, 0), maxBytes: 20 * 2 ** 30, services: svcs };
  }

  function updatesOf(projectId: string): UpdateState[] {
    return services(projectId)
      .filter((r) => r.source?.image && !r.source.repo)
      .map((r) => {
        st.updates[r.id] ??= (() => {
          const cur = digest(`${r.id}cur`);
          const newer = rnd(r.id) > 0.4;
          const latest = newer ? digest(`${r.id}new`) : cur;
          return {
            environmentId: r.environmentId,
            resourceId: r.id,
            projectId,
            name: r.name,
            image: r.source!.image!,
            mode: newer ? "notify" : "auto",
            status: newer ? "available" : "up-to-date",
            current: cur,
            latest,
            checkedAt: iso(now - 40 * 60_000),
            nextCheck: iso(now + 5 * H),
            foundAt: newer ? iso(now - 40 * 60_000) : undefined,
            skipped: [],
            history: [...(newer ? [{ at: iso(now - 40 * 60_000), action: "found" as const, from: cur, to: latest, message: `${r.source!.image} now points to ${latest.slice(7, 19)}.` }] : []), { at: iso(now - 9 * 24 * H), action: "following" as const, to: cur, message: `Following ${r.source!.image}.` }],
          } satisfies UpdateState;
        })();
        return clone(st.updates[r.id]!);
      });
  }

  // id, name, language, what is kept, its folders (none: a remote cache alone), the Dockerfile line. As core/toolcache has them.
  const TOOLS: [ToolId, string, string, string, string?, string?][] = [
    ["turbo", "Turborepo", "JavaScript", "Task results"],
    ["nx", "Nx", "JavaScript", "Task results"],
    ["moon", "moon", "JavaScript", "Task results"],
    ["npm", "npm", "JavaScript", "Downloads", "~/.npm", "RUN --mount=type=cache,target=/root/.npm npm ci"],
    ["pnpm", "pnpm", "JavaScript", "Downloads", "~/.local/share/pnpm/store", "RUN --mount=type=cache,target=/root/.local/share/pnpm/store pnpm install --frozen-lockfile"],
    ["yarn", "Yarn", "JavaScript", "Downloads", "~/.cache/yarn", "RUN --mount=type=cache,target=/usr/local/share/.cache/yarn yarn install --frozen-lockfile"],
    ["bun", "Bun", "JavaScript", "Downloads", "~/.bun/install/cache", "RUN --mount=type=cache,target=/root/.bun/install/cache bun install --frozen-lockfile"],
    ["deno", "Deno", "JavaScript", "Downloads", "~/.cache/deno", "RUN --mount=type=cache,target=/root/.cache/deno deno task build"],
    ["next", "Next.js", "JavaScript", "Build output", ".next/cache", "RUN --mount=type=cache,target=/app/.next/cache npm run build"],
    ["webpack", "webpack", "JavaScript", "Build output", "node_modules/.cache", "RUN --mount=type=cache,target=/app/node_modules/.cache npm run build"],
    ["cargo", "Cargo", "Rust", "Downloads and compiled dependencies", "~/.cargo/registry", "RUN --mount=type=cache,target=/usr/local/cargo/registry --mount=type=cache,target=/app/target cargo build --release --locked && cp target/release/app /app/bin"],
    ["sccache", "sccache", "Rust", "Task results"],
    ["uv", "uv", "Python", "Downloads", "~/.cache/uv", "RUN --mount=type=cache,target=/root/.cache/uv uv sync --locked --no-dev --link-mode=copy"],
    ["pip", "pip", "Python", "Downloads", "~/.cache/pip", "RUN --mount=type=cache,target=/root/.cache/pip pip install -r requirements.txt"],
    ["poetry", "Poetry", "Python", "Downloads", "~/.cache/pypoetry", "RUN --mount=type=cache,target=/root/.cache/pypoetry poetry install --only main"],
    ["go", "Go", "Go", "Results and downloads", "~/go/pkg/mod", "RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build go build -o /app ."],
    ["gradle", "Gradle", "Java", "Results and downloads", "~/.gradle", "RUN --mount=type=cache,target=/root/.gradle ./gradlew build"],
    ["maven", "Maven", "Java", "Results and downloads", "~/.m2/repository", "RUN --mount=type=cache,target=/root/.m2/repository mvn package"],
    ["sbt", "sbt", "Java", "Downloads", "~/.cache/coursier", "RUN --mount=type=cache,target=/root/.cache/coursier sbt stage"],
    ["nuget", "NuGet", ".NET", "Downloads", "~/.nuget/packages", "RUN --mount=type=cache,target=/root/.nuget/packages dotnet publish -c Release -o /app"],
    ["composer", "Composer", "PHP", "Downloads", "~/.cache/composer", "RUN --mount=type=cache,target=/tmp/cache composer install --no-dev"],
    ["bundler", "Bundler", "Ruby", "Downloads", "~/.bundle/cache", "RUN --mount=type=cache,target=/usr/local/bundle/cache bundle install"],
    ["hex", "Mix and Hex", "Elixir and Erlang", "Downloads and compiled dependencies", "~/.hex/packages", "RUN --mount=type=cache,target=/root/.hex/packages --mount=type=cache,target=/app/deps --mount=type=cache,target=/app/_build mix do deps.get --only prod + release --path /app/rel"],
    ["rebar3", "rebar3", "Elixir and Erlang", "Downloads and compiled dependencies", "~/.cache/rebar3", "RUN --mount=type=cache,target=/root/.cache/rebar3 --mount=type=cache,target=/app/_build rebar3 as prod release -o /app/rel"],
    ["dart", "Dart and Flutter", "Dart", "Downloads", "~/.pub-cache", "RUN --mount=type=cache,target=/root/.pub-cache dart pub get"],
    ["bazel", "Bazel", "Any language", "Task results"],
    ["ccache", "ccache", "C and C++", "Task results"],
  ];
  const IN_USE = ["turbo", "npm", "next", "cargo", "go", "hex", "gradle", "pip"];
  // The demo keeps one layer of settings, so off is off for every project.
  const shares = () => server.state.settings["cache.share_projects"] !== false;
  const base = `${location.origin}/v1/cache`;
  function toolsOf(projectId: string): ToolCachesView {
    const p = s().projects.find((x) => x.id === projectId);
    if (!p) throw fail(404, "Project not found", "It may have been deleted. Refresh the page.");
    const legacy = /legacy/i.test(p.name);
    const sharing = shares();
    const tools = TOOLS.map(([id, name, group, keeps, folder, dockerfile]): ToolCacheView => {
      const k = `${projectId}/${id}`;
      const used = IN_USE.includes(id) && rnd(k) > 0.25 && !st.toolCleared[k];
      const pool = sharing && keeps !== "Build output" && IN_USE.includes(id) && !st.toolCleared[`_shared/${id}`];
      const hits = used ? Math.floor(40 + rnd(`${k}h`) * 900) : 0;
      const misses = used ? Math.floor(5 + rnd(`${k}m`) * 300) : 0;
      return {
        id, name, group, keeps, remote: !dockerfile || ["go", "gradle", "maven"].includes(id), folders: folder ? [folder] : [], dockerfile,
        command: dockerfile && `kild cache run ${id} -- ${dockerfile.replace(/^RUN (--mount=\S+ )+/, "").split(" && ")[0]}`,
        inBuilds: id !== "go", savesTime: id === "turbo", enabled: !st.toolOff[k],
        sharedBytes: pool ? Math.round((200 + rnd(`${id}s`) * 2400) * MB) : 0, sharedEntries: pool ? Math.floor(3 + rnd(`${id}t`) * 900) : 0,
        bytes: used ? Math.round((20 + rnd(`${k}b`) * (sharing ? 180 : 1800)) * MB) : 0, entries: used ? Math.floor(30 + rnd(`${k}e`) * 4000) : 0,
        lastUsedMs: used ? now - rnd(`${k}l`) * 30 * H : undefined, hits, misses, uploads: misses, refused: used && rnd(`${k}r`) > 0.7 ? Math.floor(rnd(`${k}r`) * 12) : 0,
        hitRate: hits + misses ? hits / (hits + misses) : 0, savedMs: id === "turbo" && used ? hits * 4200 : undefined,
        quotaHitAt: used && rnd(`${k}q`) > 0.8 ? now - 3 * H : undefined, url: `${base}/${id}`,
      };
    });
    return {
      enabled: true, available: !legacy, reason: legacy ? "no running build cache component keeps tool caches: bc/none and bc/registry cannot, and a component built before tool caches existed does not. Add bc/local (one node) or bc/s3 (shared) in Settings > Components, or set toolcache.instance" : undefined,
      instanceId: legacy ? undefined : "bc-local-1", component: legacy ? undefined : "bc/local", bytes: tools.reduce((n, t) => n + t.bytes, 0), quotaBytes: 20 * 2 ** 30,
      maxAgeMs: 14 * 24 * H, maxBlobBytes: 2 * 2 ** 30, sharedWrite: "environments", tools,
      sharing: sharing && !legacy, sharingOff: sharing ? undefined : "project", sharedManage: true, sharedBytes: tools.reduce((n, t) => n + t.sharedBytes, 0), sharedQuotaBytes: 20 * 2 ** 30,
    };
  }
  function setupOf(id: ToolId, name: string, token: string, writes: boolean, projectId: string): ToolSetup {
    const u = `${base}/${id}`;
    const v: Record<string, Omit<ToolSetup, "tool" | "name" | "url">> = {
      moon: { vars: { MOON_REMOTE_HOST: u, MOON_REMOTE_API: "http", MOON_REMOTE_AUTH_TOKEN: "KILD_CACHE_TOKEN", KILD_CACHE_TOKEN: token } },
      turbo: { vars: { TURBO_API: u, TURBO_TOKEN: token, TURBO_TEAM: projectId } },
      nx: { vars: { NX_SELF_HOSTED_REMOTE_CACHE_SERVER: u, NX_SELF_HOSTED_REMOTE_CACHE_ACCESS_TOKEN: token } },
      bazel: { files: [{ id: "kild_bazelrc", path: "/etc/bazel.bazelrc (or add the lines to .bazelrc)", content: `build --remote_cache=${u}\nbuild --remote_header=Authorization=Bearer ${token}\nbuild --remote_local_fallback\n${writes ? "" : "build --remote_upload_local_results=false\n"}` }], notes: ["Bazel prints a warning and builds locally when the cache cannot be reached."] },
      gradle: { files: [{ id: "kild_gradle_init", path: "~/.gradle/init.d/kild-cache.gradle", content: `gradle.settingsEvaluated { settings ->\n    settings.buildCache {\n        remote(HttpBuildCache) {\n            url = '${u}/'\n            push = ${writes}\n            credentials {\n                username = 'kild'\n                password = '${token}'\n            }\n        }\n    }\n}\n` }], notes: ["Turn on caching with org.gradle.caching=true in gradle.properties (or --build-cache)."] },
      maven: { vars: { MAVEN_OPTS: `-Dmaven.build.cache.remote.enabled=true -Dmaven.build.cache.remote.url=${u} -Dmaven.build.cache.remote.server.id=kild-cache -Dmaven.build.cache.remote.save.enabled=${writes}` }, files: [{ id: "kild_maven_settings", path: "~/.m2/settings.xml (merge the <server> entry)", content: `<settings>\n  <servers>\n    <server>\n      <id>kild-cache</id>\n      <username>kild</username>\n      <password>${token}</password>\n    </server>\n  </servers>\n</settings>\n` }], notes: ["Needs the maven-build-cache-extension in .mvn/extensions.xml."] },
      ccache: { vars: { CCACHE_REMOTE_STORAGE: `${u}|bearer-token=${token}` }, notes: [...(u.startsWith("https:") ? ["ccache's HTTP storage does not speak HTTPS: set toolcache.endpoint to an http:// address of this server that the build reaches (a private network), or use a ccache remote storage helper."] : []), "ccache 4.4 or newer."] },
      sccache: { vars: { SCCACHE_WEBDAV_ENDPOINT: u, SCCACHE_WEBDAV_TOKEN: token, SCCACHE_WEBDAV_DISABLE_CREATE_DIR: "true", ...(writes ? {} : { SCCACHE_WEBDAV_RW_MODE: "READ_ONLY" }) } },
      go: { vars: { GOCACHEPROG: "kild cacheprog", KILD_CACHE_URL: u, KILD_CACHE_TOKEN: token }, notes: ["Go 1.24 or newer, with the kild CLI on the PATH. Entries are kept in a local directory too, so a cache that cannot be reached only slows the first build."] },
    };
    return { tool: id, name, url: u, ...v[id] };
  }

  const event = (u: UpdateState, action: UpdateEvent["action"], message: string) => {
    u.history = [{ at: iso(Date.now()), action, from: u.current, to: u.latest, message }, ...(u.history ?? [])].slice(0, 20);
  };
  const find = (id: string) => {
    const u = st.updates[id];
    if (!u) throw fail(409, "Image updates are off", "This service doesn't follow an image tag. Turn it on in the service's Settings › Updates.", "not_followed");
    return u;
  };

  return {
    async usage(projectId) {
      await sleep(200);
      const ps = (projectId ? s().projects.filter((p) => p.id === projectId) : s().projects).map((p) => usageOf(p.id));
      const total = ps.reduce((n, p) => n + p.bytes, 0);
      return {
        instances: [
          { id: "bc-local", component: "bc/local", name: "Local cache", shared: false, none: false, bytes: total, entries: ps.reduce((n, p) => n + p.entries, 0), lastHitMs: now - 12 * 60_000 },
          { id: "bc-registry", component: "bc/registry", name: "Registry cache", shared: true, none: false, bytes: Math.round(total * 0.6), entries: 6, lastHitMs: now - 3 * H },
        ],
        projects: ps,
        maxAgeMs: 30 * 24 * H,
        nextPrune: iso(now + 9 * H),
      };
    },
    async prune(input) {
      await sleep(500);
      const u = usageOf(input.projectId);
      return { freedBytes: Math.round(u.bytes * 0.12), removedEntries: u.entries ? 1 : 0 };
    },
    async purge(input) {
      await sleep(400);
      const u = usageOf(input.projectId);
      const target = input.serviceId ? u.services?.find((x) => x.id === input.serviceId) : u;
      if (!target) throw fail(404, "Service not found", "It may have been deleted. Refresh the page.");
      if (input.confirm !== target.name) throw fail(422, "Name doesn't match", `Type ${target.name} exactly to confirm.`, "confirm_mismatch");
      for (const x of input.serviceId ? [{ id: input.serviceId }] : (u.services ?? [])) st.cleared[x.id] = true;
      return { freedBytes: target.bytes, removedEntries: target.entries };
    },

    async mirrors(items) {
      await sleep(150);
      return { enabled: true, registry: "localhost:5000", prefix: "mirror", upstreams: clone(st.upstreams).map((u) => (items ? u : { ...u, items: undefined })) };
    },
    async pruneMirrors() {
      await sleep(400);
      return { removed: 2, freedBytes: 174 * MB };
    },
    async purgeMirror(name, confirm) {
      await sleep(400);
      const u = st.upstreams.find((x) => x.name === name);
      if (!u) throw fail(404, "Unknown upstream", `${name} isn't in registry.mirror.upstreams.`);
      if (confirm !== name) throw fail(422, "Name doesn't match", `Type ${name} exactly to confirm.`, "confirm_mismatch");
      const out = { removed: u.images, freedBytes: u.bytes };
      Object.assign(u, { images: 0, bytes: 0 });
      return out;
    },
    async checkMirror(name) {
      await sleep(300);
      if (name === "quay.io") return { reachable: false, latencyMs: 30_000, error: "dial tcp: lookup quay.io: i/o timeout" };
      return { reachable: true, status: 401, latencyMs: 40 + Math.round(rnd(name) * 120) };
    },
    async images(node) {
      await sleep(250);
      const images = [...at(node)].sort((a, b) => b.sizeBytes - a.sizeBytes);
      const sum = (xs: NodeImage[]) => xs.reduce((n, x) => n + x.sizeBytes, 0);
      const unused = images.filter(isUnused);
      return clone({ images, totalBytes: sum(images), inUseBytes: sum(images) - sum(unused), unusedBytes: sum(unused), unused: unused.length, ...(node && { stale: node === "node_attic" }) });
    },
    async pruneImages(node) {
      // As the server: count what goes, then remove one by one, sending images.prune progress (bigger images take longer).
      await sleep(500);
      const gone = at(node).filter(isUnused);
      const p: ImagePruneProgress = { id: `imgprune_${Date.now().toString(36)}`, state: "running", total: gone.length, done: 0, totalBytes: gone.reduce((n, x) => n + x.sizeBytes, 0), doneBytes: 0, node };
      const emit = () => server.publish("instance", "images.prune", p.id, { case: "json", value: jsonBytes(p) }, false);
      for (const im of gone) {
        p.current = im.ref;
        emit();
        await sleep(300 + im.sizeBytes / MB);
        drop(im, node);
        p.done++;
        p.doneBytes += im.sizeBytes;
      }
      if (gone.length) {
        Object.assign(p, { state: "done", current: undefined });
        emit();
      }
      return { removed: gone.map((i) => i.ref), reclaimedBytes: p.doneBytes };
    },
    async removeImage(ref, namespace, node) {
      await sleep(250);
      const im = at(node).find((i) => i.ref === ref && (i.namespace ?? "") === (namespace ?? ""));
      if (!im) throw fail(404, "Image not found", "It was already removed; refresh the list.", "image_not_found");
      if (im.neededBy?.length)
        throw fail(409, "A service still needs this image", `${im.neededBy[0]!.name} is ${im.neededBy[0]!.state} and starts from it again; without it, that start would first pull it. Delete that service or deploy it with another image first, or run kild agent images rm ${ref} on the machine to remove it all the same.`, "image_needed");
      if (im.inUse)
        throw fail(409, "Image in use", "A service or sandbox still runs from this image, and removing it would break that. Redeploy the service onto another image or delete the sandbox, then remove the image. Prune unused skips images in use.", "image_in_use");
      drop(im, node);
    },
    async mirrorHosts() {
      await sleep(150);
      return st.upstreams.map((u) => ({
        upstream: u.name,
        mirror: u.path,
        hostsToml: `# Written by Kild: pull ${u.name} images through its pull-through cache.\nserver = "${u.url}"\n\n[host."http://localhost:5000/v2/mirror/${u.name}"]\n  capabilities = ["pull", "resolve"]\n  override_path = true\n`,
        buildkitToml: `[registry."${u.name}"]\n  mirrors = ["${u.path}"]\n`,
      }));
    },

    async toolCaches(projectId) {
      await sleep(180);
      return toolsOf(projectId);
    },
    async setToolCache(projectId, tool, enabled) {
      await sleep(250);
      const k = `${projectId}/${tool}`;
      delete st[enabled ? "toolOff" : "toolOn"][k];
      st[enabled ? "toolOn" : "toolOff"][k] = true;
      return toolsOf(projectId);
    },
    async clearToolCache(projectId, tool, confirm, shared) {
      await sleep(400);
      if (confirm !== tool) throw fail(422, "Name does not match", `Type "${tool}" exactly to clear its cache.`, "confirm_mismatch");
      const v = toolsOf(projectId);
      if (!v.available) throw fail(503, "Tool cache unavailable", v.reason ?? "", "tool_cache_unavailable");
      const t = v.tools!.find((x) => x.id === tool)!;
      st.toolCleared[`${shared ? "_shared" : projectId}/${tool}`] = true;
      return shared ? { freedBytes: t.sharedBytes, removedEntries: t.sharedEntries } : { freedBytes: t.bytes, removedEntries: t.entries };
    },
    async toolToken(input) {
      await sleep(300);
      const v = toolsOf(input.projectId);
      if (!v.available) throw fail(503, "No tool cache store", v.reason ?? "", "tool_cache_unavailable");
      const me = "user_mock";
      const read = input.writeShared ? ["shared"] : [`user-${me}`, "shared"];
      const write = input.readOnly ? "" : input.writeShared ? "shared" : `user-${me}`;
      const exp = Date.now() + (input.ttlMs || 12 * H);
      const token = `ktc1.${btoa(JSON.stringify({ p: input.projectId, x: Math.floor(exp / 1000) })).replace(/=+$/, "")}.mock-signature`;
      const tools = TOOLS.filter(([id]) => !input.tools?.length || input.tools.includes(id));
      return { token, expiresAt: new Date(exp).toISOString(), read, write: write || undefined, setups: tools.map(([id, name]) => setupOf(id, name, token, !!write, input.projectId)) };
    },

    async updates(projectId) {
      await sleep(150);
      return updatesOf(projectId);
    },
    async update(id) {
      return st.updates[id] ? clone(st.updates[id]) : null;
    },
    async checkUpdate(id) {
      await sleep(500);
      const u = find(id);
      u.checkedAt = iso(Date.now());
      u.nextCheck = iso(Date.now() + 6 * H);
      if (u.status === "up-to-date" && rnd(`${id}${Math.floor(Date.now() / 60_000)}`) > 0.5) {
        u.latest = digest(`${id}${Date.now()}`);
        u.status = "available";
        u.foundAt = u.checkedAt;
        event(u, "found", `${u.image} now points to ${u.latest.slice(7, 19)}.`);
      }
      return clone(u);
    },
    async applyUpdate(id) {
      await sleep(300);
      const u = find(id);
      if (u.status === "deploying" || u.status === "soaking") throw fail(409, "Update in progress", "Wait for it to finish; it takes the soak period.", "update_busy");
      if (!u.latest || u.latest === u.current) throw fail(409, "Already up to date", "The tag still points to the running image.", "no_update");
      u.status = "deploying";
      u.target = u.latest;
      event(u, "deploying", `Deploying ${u.image}@${u.latest.slice(7, 19)}.`);
      setTimeout(() => {
        u.status = "soaking";
        u.liveAt = iso(Date.now());
      }, 4000);
      setTimeout(() => {
        if (u.image.includes("flaky")) {
          u.status = "rolled-back";
          u.skipped = [...(u.skipped ?? []), u.latest!];
          event(u, "rolled-back", "It crashed 3 times while being watched, so the previous deployment is back. This image won't be applied again automatically.");
        } else {
          u.status = "up-to-date";
          u.current = u.latest;
          event(u, "updated", "Healthy through the soak period.");
        }
        u.target = undefined;
      }, 12_000);
      return clone(u);
    },
    async skipUpdate(id, d) {
      await sleep(200);
      const u = find(id);
      const dg = d ?? u.latest;
      if (!dg || dg === u.current) throw fail(409, "Already up to date", "There is no newer image to skip.", "no_update");
      u.skipped = [...(u.skipped ?? []), dg];
      u.status = "skipped";
      event(u, "skipped", `Skipped ${dg.slice(7, 19)} by hand.`);
      return clone(u);
    },
  };
}
