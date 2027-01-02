// KildApi in the browser, over MockServer. Every call waits a realistic
// latency (ui.mock.latency_min..max), can fail on purpose
// (ui.mock.api_failure_rate), checks the session like the server, and returns
// copies so callers can never mutate mock state.
import { ApiError, type KildApi, type ResourcePatch } from "@/api/api";
import type { ComponentCatalogItem, ComponentInstance, Icon, JsonSchema, Project, Resource, StagedChange, Volume } from "@/api/types";
import { asGpu, gpuChange } from "@/gpu/logic";
import { dnsLabelError } from "@/lib/dns";
import { compileQuery, inRange, levelOf, testLine, type Level } from "@/logs/filter";
import { passwordScene } from "@/password/mock";
import { fillGenerated } from "@/publishing/mock";
import { aiCatalogItems, aiMockDefs, aiTemplate } from "@/settings/ai/mock";
import { poolMockDefs } from "@/sandboxes/pool/mock";
import { buildMockDefs } from "./buildLimits";
import { mcpMockDefs } from "./mcp";
import { getSetting, settingDef } from "@/settings/store";
import { CUTS } from "@/ui/confirm-deletes";
import type { ResolvedSetting } from "@/settings/types";
import { componentUsageOf, handOverDefault, mockRecoveryKey, newRecoveryCode } from "./security";
import { buildCatalog } from "./catalog";
import { mockReport, mockRequirementItems } from "@/components/requirements-mock";
import { indexMockDefs, mockIndexCatalog } from "@/components/index/mock";
import { applyShared, checkFiles, contentOf, mountsOf, setMounts, sharedOf, type MockMount } from "./files";
import { platformVars, VOLUME_LIMIT, volumeSize, type MockServer } from "./server";
import { checkMockBindings, k8sChecks, mockBackends } from "./backends";
import { mergeBindings } from "@/panel/backend-logic";

const gibs = (n: number) => `${+(n / 2 ** 30).toFixed(2)} GiB`;

const clone = <T>(v: T): T => (v === undefined ? v : (JSON.parse(JSON.stringify(v)) as T));
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

const dnsSeen = new Map<string, number>();

/** As the plugins name them. */
const mockLogos: Record<string, string> = { "c/container": "box", "c/kubernetes": "svgl:kubernetes", "ingress/caddy": "globe", "net/bridge": "network", "src/github": "svgl:github", "b/buildkit": "svgl:docker" };

export function createMockApi(server: MockServer, settings: { latency: () => [number, number]; failureRate: () => number }): KildApi {
  const s = () => server.state;

  async function call<T>(fn: () => T, o: { auth?: boolean; extra?: number } = { auth: true }): Promise<T> {
    const [lo, hi] = settings.latency();
    await sleep(lo + Math.random() * Math.max(0, hi - lo) + (o.extra ?? 0));
    if (Math.random() < settings.failureRate()) throw new ApiError(503, "The server is busy", "Simulated failure (ui.mock.api_failure_rate). Try again.");
    if (o.auth !== false && !(s().signedIn && s().setupComplete)) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    return clone(fn());
  }

  const session = () =>
    s().signedIn && s().setupComplete ? { user: s().user, setupComplete: true, recoveryKeyPending: s().user.role === "owner" && !!s().recoveryKeyPending, ...passwordScene.session(s().user.role) } : null;
  const ownerOnly = () => {
    if (s().user.role !== "owner") throw new ApiError(403, "Only the owner can do this", "The master key belongs to the instance owner.", "owner_only");
  };
  // shortcut: like signIn, any password of 4+ characters is right; one containing "wrong" fails, to try that path.
  const checkPassword = (password: string) => {
    if (password.length < 4 || /wrong/i.test(password))
      throw new ApiError(403, "Wrong password", "In demo mode any password of 4 or more characters works, except one containing “wrong”.", "wrong_password");
  };
  const recoveryKey = () => mockRecoveryKey((s().recoveryCode ??= newRecoveryCode()));
  const publicInstance = (c: ComponentInstance): ComponentInstance => c; // secrets never live in `config`

  /** path.Clean for mount paths: no empty, "." or trailing segments; ".." climbs. */
  const cleanPath = (p: string) => {
    const out: string[] = [];
    for (const seg of p.trim().split("/")) {
      if (seg === "" || seg === ".") continue;
      if (seg === "..") out.pop();
      else out.push(seg);
    }
    return p.trim().startsWith("/") ? `/${out.join("/")}` : out.join("/");
  };

  /** Like core/api checkVolumes (D46): the mounts a service may have, as the tabs it shows. */
  function checkVolumes(envId: string, target: Resource, mounts: { volume: string; mountPath: string }[]): Volume[] {
    if (target.kind === "volume" || target.kind === "bucket") throw new ApiError(422, `A ${target.kind} can't have volumes`, undefined, "volumes_unsupported");
    if (target.kind === "vm" && mounts.length) throw new ApiError(422, "A machine takes no volumes", "It has a disk of its own: make that bigger in Settings › Resources.", "vm_volumes");
    if (mounts.length > VOLUME_LIMIT)
      throw new ApiError(422, "Too many volumes", `A service can have at most ${VOLUME_LIMIT} volumes (limits.service.volumes).`, "volume_limit");
    const draft = server.draftResources(envId);
    const paths = new Set<string>();
    return mounts.map((m, i) => {
      const v = draft.find((r) => r.id === m.volume);
      if (!v || v.kind !== "volume") throw new ApiError(422, "Not a volume", `${m.volume} is not a volume in this environment.`);
      if (mounts.findIndex((x) => x.volume === m.volume) !== i) throw new ApiError(422, "Volume listed twice", `${v.name} is attached once.`);
      const owner = draft.find((r) => r.id !== target.id && r.volumes.some((x) => x.id === v.id));
      if (owner) throw new ApiError(409, "Volume in use", `${v.name} is attached to “${owner.name}”. Detach it there first.`, "volume_attached");
      const p = cleanPath(m.mountPath);
      if (!p.startsWith("/")) throw new ApiError(422, "Use an absolute mount path", `“${m.mountPath}” must start with /.`);
      if (p === "/") throw new ApiError(422, "A volume can't be mounted at /");
      if (paths.has(p)) throw new ApiError(409, "Mount path taken", `${target.name} already mounts a volume at ${p}.`, "mount_path_taken");
      paths.add(p);
      return { id: v.id, name: v.name, usedBytes: v.usedBytes ?? 0, sizeBytes: volumeSize(v), mountPath: p };
    });
  }

  /** Joining or leaving a size group (D48): the group exists and has room; leaving needs a size that holds the data. */
  function checkGroupMove(envId: string, rid: string, config: Record<string, unknown>) {
    const v = server.draftResources(envId).find((r) => r.id === rid);
    if (!v) return;
    const used = v.usedBytes ?? 0;
    const to = config.sizeGroup;
    if (typeof to === "string" && to) {
      const g = server.sizeGroups(envId).find((x) => x.id === to);
      if (!g) throw new ApiError(404, "No such size group", "It was deleted. Pick another group, or make a new one.", "not_found");
      const others = g.usedBytes - (g.volumes.includes(rid) ? used : 0);
      if (others + used > g.maxBytes)
        throw new ApiError(
          422,
          `${g.name} is too small`,
          `${v.name} uses ${gibs(used)} and ${g.name} has ${gibs(Math.max(0, g.maxBytes - others))} free. Raise ${g.name}'s max to at least ${gibs(others + used)} first.`,
          "group_full",
        );
    } else if (typeof config.sizeBytes !== "number" || config.sizeBytes < used) {
      throw new ApiError(422, "Give it a size", `Out of a group, ${v.name} needs a size of its own of at least ${gibs(used)} (what it uses now).`, "volume_too_small");
    }
  }

  function updateChanges(envId: string, rid: string, input: ResourcePatch) {
    // The server's patch.volumeGroup is kept as config.sizeGroup here; leaving without a size keeps the group's max.
    const { volumeGroup, ...patch } = input;
    if (patch.config) patch.config = JSON.parse(JSON.stringify(patch.config)) as Record<string, unknown>; // as it is sent: undefined changes nothing, null takes a setting away
    if (volumeGroup !== undefined) {
      const from = server.sizeGroups(envId).find((g) => g.volumes.includes(rid));
      patch.config = { ...patch.config, sizeGroup: volumeGroup || null };
      if (!volumeGroup && patch.config.sizeBytes === undefined && from) patch.config.sizeBytes = from.maxBytes;
    }
    const created = server.stagedCreate(envId, rid);
    const { resource } = server.findResource(rid);
    const head = server.state.resources[envId]?.find((r) => r.id === rid);
    const name = resource.name;
    // Generated domains staged with no host get a name under their publisher's base (D126), or the server's refusal.
    if (patch.config && "domains" in patch.config) patch.config = { ...patch.config, domains: fillGenerated(patch.config.domains, patch.name ?? name) };

    let hostname: string | undefined;
    if (patch.hostname !== undefined) {
      hostname = patch.hostname.trim(); // "" = automatic again: derived from the name (server.deriveHostnames)
      if (hostname) {
        const bad = dnsLabelError(hostname);
        if (bad) throw new ApiError(422, "Invalid hostname", `${bad}.`);
        // Like the server, only an explicit hostname clashes; automatic ones step aside (-2, -3…).
        const clash = server.draftResources(envId).find((r) => r.id !== rid && r.hostname === hostname && !r.hostnameAuto);
        if (clash) throw new ApiError(409, "Hostname taken", `${hostname}.internal is used by “${clash.name}”.`, "hostname_taken");
      }
    }

    if (patch.bindings) checkMockBindings(s().components, resource, patch.bindings);
    const volumes = patch.volumes && checkVolumes(envId, resource, patch.volumes);
    const files = patch.files && checkFiles(s(), envId, resource, patch.files, (volumes ?? resource.volumes).map((v) => v.mountPath), () => server.newId("file"));
    if (patch.config?.sizeBytes !== undefined && resource.kind === "volume" && Number(patch.config.sizeBytes) < volumeSize(resource))
      throw new ApiError(422, "Volumes only grow", "Shrinking a volume could lose data. Pick a size at least as big as it is now.", "volume_shrink");
    if (resource.kind === "volume" && patch.config && "sizeGroup" in patch.config) checkGroupMove(envId, rid, patch.config);

    if (created) {
      // Edits to a staged new service fold into its create.
      const after = created.after as Resource;
      if (hostname !== undefined) Object.assign(after, { hostname, internalHost: hostname ? `${hostname}.internal` : "" });
      if (patch.name !== undefined) after.name = patch.name;
      if (patch.icon !== undefined) after.icon = patch.icon;
      if (patch.source !== undefined) after.source = patch.source ?? undefined;
      if (volumes) after.volumes = volumes;
      if (files) setMounts(after, files);
      if (patch.config) after.config = Object.fromEntries(Object.entries({ ...after.config, ...patch.config }).filter(([, v]) => v !== null));
      if (patch.dependsOn !== undefined) after.dependsOn = patch.dependsOn;
      if (patch.bindings) after.bindings = mergeBindings(after.bindings, patch.bindings);
      created.resourceName = after.name;
      created.summary = `Add ${after.kind} “${after.name}”`;
    } else {
      if (!head) throw new ApiError(404, "Service not found");
      const up = (path: string, before: unknown, after: unknown, summary: string) =>
        server.stage(envId, { resourceId: rid, resourceName: name, op: "update", path, before, after, summary });
      if (patch.name !== undefined) up("name", head.name, patch.name, `Rename “${head.name}” to “${patch.name}”`);
      if (hostname !== undefined) up("hostname", head.hostname, hostname, hostname ? `Change hostname to ${hostname}` : `Derive the hostname of ${name} from its name`);
      if (patch.icon !== undefined) up("icon", head.icon, patch.icon, `Change the icon of ${name}`);
      if (patch.source !== undefined) up("source", head.source, patch.source ?? undefined, patch.source?.image ? `Switch ${name} to ${patch.source.image}` : `Change the source of ${name}`);
      if (patch.dependsOn !== undefined) up("dependsOn", head.dependsOn ?? [], patch.dependsOn, `Change what ${name} starts after`);
      for (const [k, v] of Object.entries(patch.bindings ?? {}))
        up(`bindings.${k}`, head.bindings?.[k], v || undefined, v ? `Run on container backend ${v}` : "Container backend back to the default");
      if (volumes) {
        const ids = (vs: Volume[]) => vs.map((v) => v.id);
        const added = volumes.filter((v) => !ids(head.volumes).includes(v.id));
        const removed = head.volumes.filter((v) => !ids(volumes).includes(v.id));
        const names = (vs: Volume[]) => vs.map((v) => v.name).join(", ");
        const summary =
          added.length && !removed.length
            ? `Attach ${names(added)} to ${name}`
            : removed.length && !added.length
              ? `Detach ${names(removed)} from ${name}`
              : `Change attached volumes of ${name}`;
        up("volumes", head.volumes, volumes, summary);
      }
      if (files) {
        const before = mountsOf(head);
        const base = (m: MockMount) => m.path.split("/").pop();
        const added = files.filter((f) => !before.some((b) => b.id === f.id)).map(base);
        const removed = before.filter((b) => !files.some((f) => f.id === b.id)).map(base);
        const summary =
          added.length && !removed.length ? `Mount ${added.join(", ")} on ${name}` : removed.length && !added.length ? `Unmount ${removed.join(", ")} from ${name}` : `Change mounted files of ${name}`;
        up("files", before, files, summary);
      }
      for (const [k, sent] of Object.entries(patch.config ?? {})) {
        const v = sent ?? undefined;
        if (k === "sizeGroup") {
          const g = typeof v === "string" ? server.sizeGroups(envId).find((x) => x.id === v) : undefined;
          up("config.sizeGroup", head.config?.sizeGroup, v, g ? `Move ${name} into size group “${g.name}”` : `Give ${name} a size of its own`);
          continue;
        }
        if (k === "gpu") {
          up("config.gpu", head.config?.gpu, v, gpuChange(asGpu(v)));
          continue;
        }
        const title = head.configSchema?.properties?.[k]?.title ?? k;
        up(`config.${k}`, head.config?.[k], v, `Set ${title} to ${fmt(v)} on ${name}`);
      }
    }
    const vars = server.state.variables[rid] ?? [];
    for (const k of Object.keys(patch.sealedVariables ?? {}))
      if (patch.variables && k in patch.variables) throw new ApiError(422, `${k} is in both variables and sealedVariables`, "Send it in one of them.");
    const edits: [string, string | null, boolean][] = [
      ...Object.entries(patch.variables ?? {}).map(([k, v]): [string, string | null, boolean] => [k, v, false]),
      ...Object.entries(patch.sealedVariables ?? {}).map(([k, v]): [string, string | null, boolean] => [k, v, true]),
    ];
    for (const [k, v, seal] of edits) {
      const before = vars.find((x) => x.name === k);
      if (before?.platform) throw new ApiError(422, `${k} is set by Kild`, "Variables starting with KILD_ are provided by the platform and are read-only.");
      if (k.startsWith("KILD_")) throw new ApiError(422, "Reserved name", "Names starting with KILD_ are reserved for platform variables.");
      if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(k)) throw new ApiError(422, "Invalid variable name", "Use letters, digits and underscores, not starting with a digit.");
      const summary = v === null ? `Remove ${k} from ${name}` : seal ? `${before ? "Seal" : "Add sealed"} ${k} on ${name}` : before ? `Change ${k} on ${name}` : `Add ${k} to ${name}`;
      server.stage(envId, {
        resourceId: rid,
        resourceName: name,
        op: "update",
        path: `variables.${k}`,
        // Like the server: a sealed value is stored (and staged) as ciphertext; a plain edit unseals.
        before: before ? (before.sealed ? { value: "kild:sealed:v1:3q2+7w==", sealed: true } : before.value) : undefined,
        after: v === null ? undefined : seal ? { value: `kild:sealed:v1:${btoa(v).slice(0, 12)}`, sealed: true } : v,
        summary,
      });
    }
  }


  return {
    // ---- auth ----
    session: () => call(session, { auth: false }),
    signIn: (email, password) =>
      call(
        () => {
          if (!s().setupComplete) throw new ApiError(409, "Finish setup first", "This instance has no owner yet. Open the setup link.");
          if (!/^\S+@\S+\.\S+$/.test(email)) throw new ApiError(422, "Check the email address", `“${email}” doesn't look like an email address.`);
          if (password.length < 4) throw new ApiError(401, "Wrong email or password", "In demo mode any password of 4 or more characters works.");
          s().signedIn = true;
          s().user = { ...s().user, email };
          server.persist();
          return session()!;
        },
        { auth: false },
      ),
    signOut: () =>
      call(() => {
        s().signedIn = false;
        server.persist();
        server.goodbye("auth_expired", 0);
      }),
    setup: (input) =>
      call(
        () => {
          if (s().setupComplete) throw new ApiError(409, "Already set up", "This instance already has an owner. Sign in instead.");
          if (input.token.trim() !== "kild-setup-demo")
            throw new ApiError(403, "That setup token isn't valid", "Use the link `kild serve` printed when it first started. In demo mode the token is kild-setup-demo.");
          if (!input.name.trim()) throw new ApiError(422, "Add your name");
          if (!/^\S+@\S+\.\S+$/.test(input.email)) throw new ApiError(422, "Check the email address");
          if (input.password.length < 4) throw new ApiError(422, "Choose a longer password", "Use at least 4 characters (the real server asks for more).");
          Object.assign(s(), {
            setupComplete: true,
            signedIn: true,
            user: { ...s().user, name: input.name.trim(), email: input.email, role: "owner" },
            recoveryCode: newRecoveryCode(),
            recoveryKeyPending: true,
          });
          server.persist();
          return session()!;
        },
        { auth: false },
      ),
    setupStatus: () => call(() => ({ setupComplete: s().setupComplete }), { auth: false }),
    checkSetupToken: (token) => call(() => !s().setupComplete && token.trim() === "kild-setup-demo", { auth: false }),
    users: () => call(() => [s().user, ...s().teammates]),
    // The demo server's ports listen and the app answers, unless its seed says otherwise; UDP can't be tested without its protocol.
    testPort: (id, kind, port) =>
      call(() => {
        const seen = server.headResource(id)?.routePorts?.find((p) => p.kind === kind && p.port === port);
        if (seen && seen.state !== "listening")
          return {
            kind,
            port,
            state: seen.state,
            message: seen.message,
            checks: [
              ...(seen.state === "proxied" ? [{ name: "voice.example.com leads past Cloudflare's proxy", result: "failed" as const, detail: "It leads to Cloudflare's proxy (the orange cloud) or a tunnel, which carry websites only." }] : []),
              ...(kind === "tcp" ? [{ name: `The router answers on 127.0.0.1:${port}`, result: seen.state === "error" ? ("failed" as const) : ("ok" as const) }] : []),
              { name: "The app answers", result: kind === "udp" || seen.state === "error" ? ("skipped" as const) : seen.state === "proxied" ? ("ok" as const) : ("failed" as const) },
            ],
            at: new Date().toISOString(),
          };
        return {
          kind,
          port,
          state: "listening" as const,
          message: `Open: the router listens on ${kind.toUpperCase()} port ${port} (0.0.0.0:${port}, [::]:${port}) and the app accepted its last connection.`,
          checks:
            kind === "tcp"
              ? [
                  { name: `The router answers on 127.0.0.1:${port}`, result: "ok" as const },
                  { name: `The router answers on [::1]:${port}`, result: "ok" as const },
                  { name: "The app answers at 10.89.0.2:25565", result: "ok" as const },
                ]
              : [{ name: "The app answers", result: "skipped" as const, detail: "UDP has no handshake, so Kild can't tell whether the app listens without speaking its protocol." }],
          hints: [`From another machine: the host's firewall must let ${kind.toUpperCase()} port ${port} in (ufw: \`sudo ufw allow ${port}/${kind}\`).`],
          at: new Date().toISOString(),
        };
      }),
    // Every web host of every environment (heads and this environment's draft) but the resource's own; the mock has no sandbox ports or Kild names to count.
    checkDomainAvailable: (raw, q = {}) =>
      call(() => {
        const host = raw.trim().toLowerCase().replace(/\.$/, "");
        const valid = host.length <= 253 && host.includes(".") && host.replace(/^\*\./, "").split(".").every((l) => !dnsLabelError(l));
        if (!valid) return { host, available: false, code: "invalid" as const, message: "Not a domain name: each label is letters, digits and dashes (not at either end), up to 63 characters, 253 in all, like web.apps.example.com." };
        for (const env of Object.keys(s().resources)) {
          const list = env === q.environmentId ? server.draftResources(env) : (s().resources[env] ?? []);
          for (const r of list) {
            if (r.id === q.resourceId) continue;
            const ds = Array.isArray(r.config?.domains) ? (r.config.domains as { kind?: string; host?: string }[]) : [];
            if (ds.some((d) => d.kind !== "tcp" && d.kind !== "udp" && d.host?.toLowerCase() === host)) {
              const who = env === q.environmentId ? `“${r.name}” in this environment` : `“${r.name}” in another environment`;
              return { host, available: false, code: "taken" as const, message: `${host} already belongs to ${who}, and a domain goes to one place only. Pick another name, or remove it there first.` };
            }
          }
        }
        return { host, available: true };
      }),
    // A custom domain "propagates" 20 s after its first check, so the row can be seen turning to Serving.
    checkDomainDns: (host, target) =>
      call(() => {
        const first = dnsSeen.get(host) ?? Date.now();
        dnsSeen.set(host, first);
        if (Date.now() - first > 20_000) return { ready: true, found: [target] };
        const apex = host.replace(/^\*\./, "").split(".").length === 2;
        return {
          ready: false,
          message: `${host} has no DNS record yet: add a CNAME record ${host} → ${target}${apex ? " (at a zone apex, use ALIAS or ANAME, or CNAME flattening)" : ""}. It can take a few minutes to spread.`,
        };
      }),

    // ---- master key recovery ----
    setupRecoveryKey: () =>
      call(() => {
        ownerOnly();
        if (!s().recoveryKeyPending) throw new ApiError(409, "Already saved", "Download it again from Settings › Security with your password.", "recovery_key_saved");
        return recoveryKey();
      }),
    confirmRecoveryKeySaved: () =>
      call(() => {
        ownerOnly();
        s().recoveryKeyPending = false;
        server.persist();
      }),
    revealRecoveryKey: (password) =>
      call(() => {
        ownerOnly();
        checkPassword(password);
        return recoveryKey();
      }),
    rotateMasterKey: (password) =>
      call(
        () => {
          ownerOnly();
          checkPassword(password);
          const old = recoveryKey();
          s().recoveryCode = newRecoveryCode();
          server.persist();
          return { ...recoveryKey(), oldKeyId: old.keyId, rewrapped: s().projects.length };
        },
        { extra: 600 },
      ),

    // ---- projects ----
    projects: () => call(() => ({ projects: s().projects, environments: s().environments })),
    createProject: (input) =>
      call(() => {
        const name = input.name.trim();
        if (!name) throw new ApiError(422, "Name the project");
        if (s().projects.some((p) => p.name.toLowerCase() === name.toLowerCase()))
          throw new ApiError(409, "That name is taken", `A project named “${name}” already exists.`);
        const project: Project = {
          id: server.newId("prj"),
          workspaceId: s().workspaceId,
          name,
          icon: input.icon ?? ({ kind: "emoji", value: "✨" } satisfies Icon),
          createdAt: new Date().toISOString(),
        };
        const environment = { id: server.newId("env"), projectId: project.id, name: "production", protected: false, headRevision: 0, createdAt: project.createdAt };
        s().projects.push(project);
        s().environments.push(environment);
        s().resources[environment.id] = [];
        s().changesets[environment.id] = null;
        server.persist();
        server.publish(`workspace.${s().workspaceId}`, "project.created", project.id, { case: "json", value: new TextEncoder().encode(JSON.stringify(project)) });
        return { project, environment };
      }),
    updateProject: (id, patch) =>
      call(() => {
        const project = s().projects.find((p) => p.id === id);
        if (!project) throw new ApiError(404, "Project not found");
        if (patch.name !== undefined) {
          const name = patch.name.trim();
          if (!name) throw new ApiError(422, "Name required", "A project needs a name.");
          if (s().projects.some((p) => p.id !== id && p.name.toLowerCase() === name.toLowerCase()))
            throw new ApiError(409, "That name is taken", `A project named “${name}” already exists.`);
          project.name = name;
        }
        if (patch.icon) project.icon = patch.icon;
        server.persist();
        return { ...project };
      }),
    deleteProject: (id, confirmName) =>
      call(() => {
        const project = s().projects.find((p) => p.id === id);
        if (!project) throw new ApiError(404, "Project not found");
        if (confirmName !== project.name)
          throw new ApiError(428, "Confirmation required", `Type the project name, “${project.name}”, to delete it and everything inside.`, "confirmation_required");
        const envs = s().environments.filter((e) => e.projectId === id).map((e) => e.id);
        const rids = new Set(envs.flatMap((e) => (s().resources[e] ?? []).map((r) => r.id)));
        for (const e of envs) {
          delete s().resources[e];
          delete s().changesets[e];
          delete s().otherDrafts[e];
        }
        for (const r of rids) delete s().variables[r];
        s().deployments = s().deployments.filter((d) => !rids.has(d.resourceId));
        s().environments = s().environments.filter((e) => e.projectId !== id);
        s().projects = s().projects.filter((p) => p.id !== id);
        server.persist();
        server.publish(`workspace.${s().workspaceId}`, "project.deleted", id, { case: "json", value: new TextEncoder().encode("null") });
      }),

    // ---- canvas ----
    environmentView: (envId) => call(() => server.view(envId)),
    savePositions: (envId, positions) =>
      call(() =>
        server.mutateEnv(envId, () => {
          for (const [id, pos] of Object.entries(positions)) {
            const head = s().resources[envId]?.find((r) => r.id === id);
            if (head) head.position = { x: Math.round(pos.x), y: Math.round(pos.y) };
            const created = server.stagedCreate(envId, id);
            if (created) (created.after as Resource).position = { x: Math.round(pos.x), y: Math.round(pos.y) };
          }
        }),
      ),

    // ---- staged changes ----
    stageCreate: (input) =>
      call(() => {
        const envId = input.environmentId;
        const name = input.name.trim();
        if (!name) throw new ApiError(422, "Name the service");
        if (server.draftResources(envId).some((r) => r.name.toLowerCase() === name.toLowerCase()))
          throw new ApiError(409, "That name is taken", `“${name}” already exists in this environment.`);
        const id = server.newId("res");
        const hostname = input.hostname?.trim() ?? ""; // "" = automatic (derived in the view)
        const schema = server.state.resources.env_prod?.find((r) => r.kind === input.kind)?.configSchema ?? genericSchema;
        const resource: Resource = {
          id,
          environmentId: envId,
          kind: input.kind,
          name,
          icon: input.icon,
          source: input.source,
          hostname,
          internalHost: hostname ? `${hostname}.internal` : "",
          position: input.position,
          references: [],
          volumes: [],
          configSchema: schema,
          config: {
            ...Object.fromEntries(Object.entries(schema.properties ?? {}).filter(([, p]) => p.default !== undefined).map(([k, p]) => [k, p.default])),
            ...(input.source?.repo && schema.properties?.repo ? { repo: input.source.repo, branch: input.source.branch ?? "main" } : {}),
            ...input.config,
          },
        };
        if (input.kind === "volume") Object.assign(resource, { usedBytes: 0, sizeBytes: volumeSize(resource) });
        return server.mutateEnv(envId, () => {
          server.stage(envId, { resourceId: id, resourceName: name, op: "create", path: "", after: resource, summary: `Add ${input.kind} “${name}”` });
          return server.finish(envId)!;
        });
      }),
    stageUpdate: (envId, rid, patch) =>
      call(() =>
        server.mutateEnv(envId, () => {
          updateChanges(envId, rid, patch);
          server.applyInstant(envId, rid); // D74: what needs nothing applies at once
          return server.finish(envId) ?? emptyChangeset(envId, server);
        }),
      ),
    // shortcut: the mock applies group changes to its state at once; the server stages them like any change.
    stageGroup: (envId, g) =>
      call(() =>
        server.mutateEnv(envId, () => {
          if (!g.id) server.createSizeGroup(envId, { name: g.name ?? "", maxBytes: g.maxBytes ?? 0 });
          else if (g.delete) {
            const cur = server.sizeGroups(envId).find((x) => x.id === g.id);
            if (cur?.volumes.length && !g.confirm) throw new ApiError(409, `${cur.name} still has volumes`, "Confirm to give each its group's max as its own size.", "group_has_volumes");
            for (const m of cur?.volumes ?? []) updateChanges(envId, m, { volumeGroup: "" });
            server.deleteSizeGroup(envId, g.id);
          } else server.updateSizeGroup(envId, g.id, { name: g.name, maxBytes: g.maxBytes });
          return server.finish(envId) ?? emptyChangeset(envId, server);
        }),
      ),
    stageDelete: (envId, rid, o) =>
      call(() =>
        server.mutateEnv(envId, () => {
          // Like core/api dependentPatches: others that wait for it refuse the delete, or lose the dependency with it.
          const draft = server.draftResources(envId);
          const waiting = draft.filter((r) => r.id !== rid && r.dependsOn?.some((d) => d.service === rid));
          if (waiting.length && !o?.removeDependencies) {
            const gone = draft.find((r) => r.id === rid)?.name ?? rid;
            throw new ApiError(409, `Other services wait for “${gone}”`, `${waiting.map((r) => `“${r.name}”`).join(", ")} start after it. Remove the dependency from them too ("removeDependencies": true), or delete them first.`, "has_dependents");
          }
          for (const r of waiting) updateChanges(envId, r.id, { dependsOn: r.dependsOn!.filter((d) => d.service !== rid) });
          // Deleting a volume detaches it, in the same draft (like core/api detachPatches).
          const owner = server.draftResources(envId).find((r) => r.volumes.some((v) => v.id === rid));
          if (owner) updateChanges(envId, owner.id, { volumes: owner.volumes.filter((v) => v.id !== rid).map((v) => ({ volume: v.id, mountPath: v.mountPath })) });
          const created = server.stagedCreate(envId, rid);
          if (created) {
            server.discard(envId, created.id);
            return server.finish(envId) ?? emptyChangeset(envId, server);
          }
          const head = s().resources[envId]?.find((r) => r.id === rid);
          if (!head) throw new ApiError(404, "Service not found");
          const cs = s().changesets[envId];
          if (cs) cs.changes = cs.changes.filter((c: StagedChange) => c.resourceId !== rid);
          server.stage(envId, { resourceId: rid, resourceName: head.name, op: "delete", path: "", before: head, summary: `Delete “${head.name}”` });
          return server.finish(envId)!;
        }),
      ),
    // shortcut: shared files apply at once in the mock (like size groups); removing one unmounts it everywhere in the draft, staged.
    stageSharedFiles: (envId, files) =>
      call(() =>
        server.mutateEnv(envId, () => {
          const removed = applyShared(s(), envId, files);
          for (const r of server.draftResources(envId)) {
            const mounts = mountsOf(r);
            if (!mounts.some((m) => m.shared && removed.includes(m.shared))) continue;
            const keep = mounts.filter((m) => !(m.shared && removed.includes(m.shared)));
            updateChanges(envId, r.id, { files: keep.map((m) => ({ id: m.id, path: m.path, mode: m.mode, template: m.template, sealed: m.sealed, variable: m.variable, shared: m.shared })) });
          }
          return server.finish(envId) ?? emptyChangeset(envId, server);
        }),
      ),
    discardChange: (envId, changeId) => call(() => server.mutateEnv(envId, () => server.discard(envId, changeId))),
    discardAll: (envId) => call(() => server.mutateEnv(envId, () => server.discardAll(envId))),
    applyChangeset: (envId, input) =>
      call(
        () => {
          if (!input.confirmDestructive && s().changesets[envId]?.changes.some((c) => c.op === "delete" && (!input.resources || input.resources.includes(c.resourceId))))
            throw new ApiError(428, "Confirmation required", 'Deleting resources cannot be undone. Repeat the request with "confirmDestructive": true to confirm.', "confirmation_required");
          return server.apply(envId, input.message, input.deploy, input.resources);
        },
        { extra: 300 },
      ),

    // ---- resources ----
    deployments: (rid) =>
      call(() => {
        server.findResource(rid);
        return s().deployments.filter((d) => d.resourceId === rid);
      }),
    // A plan guessed from the repository's name: Dockerfile-ish names build with b/dockerfile, the rest with Railpack.
    detectBuildPlan: ({ repo }) =>
      call(() => {
        const n = repo.toLowerCase();
        if (/does-?not-?exist|missing/.test(n)) throw new ApiError(422, "Couldn't clone the repository", `${repo} doesn't exist or this server can't read it. Check the URL, or connect GitHub in Settings → GitHub for private repositories.`, "source_unreachable");
        if (/docker/.test(n))
          return { matched: true, builder: "b/dockerfile", notes: [], attempts: [{ builder: "b/dockerfile", matched: true }], plan: { builder: "b/dockerfile", dockerfilePath: "Dockerfile", ports: [8080], steps: [], warnings: [] } };
        const py = /py|django|flask|fastapi/.test(n);
        return {
          matched: true,
          builder: "b/railpack",
          notes: [],
          attempts: [
            { builder: "b/dockerfile", matched: false, error: "No Dockerfile at the root" },
            { builder: "b/railpack", matched: true },
          ],
          plan: py
            ? { builder: "b/railpack", language: "Python", languageVersion: "3.13", framework: "fastapi", install: "pip install -r requirements.txt", start: "uvicorn main:app --host 0.0.0.0 --port $PORT", ports: [8000], steps: [], warnings: [] }
            : {
                builder: "b/railpack",
                language: "Node.js",
                languageVersion: "22",
                framework: "next",
                install: "npm ci",
                build: "npm run build",
                start: "npm run start",
                ports: [3000],
                steps: [],
                warnings: ["No \"engines.node\" in package.json: building with Node.js 22. Set it to pin a version."],
              },
        };
      }),
    activity: (pid, before, limit) => call(() => server.activity(pid, before, limit)),
    deploymentSpec: (depId) => call(() => structuredClone(server.snapshots.get(depId) ?? null)),
    deploymentPull: (depId) => call(() => structuredClone(server.pulls.get(depId) ?? null)),
    variables: (rid) =>
      call(() => {
        const { envId, resource } = server.findResource(rid);
        const vars = server.draftVariables(rid);
        const env = server.env(envId);
        if (!vars.some((v) => v.platform)) vars.push(...platformVars(resource, env, s().projects.find((p) => p.id === env.projectId)?.name ?? ""));
        return vars;
      }),
    variableCatalog: (envId) =>
      call(() => {
        const env = server.env(envId);
        const project = s().projects.find((p) => p.id === env.projectId);
        return buildCatalog(envId, server.draftResources(envId), (rid) => server.draftVariables(rid), s().shared?.[envId] ?? [], {
          env: env.name,
          project: project?.name ?? "",
          projectId: env.projectId,
        });
      }),
    redeploy: async (rid, noCache, on) => {
      const builtOn = on?.buildOn ? (await import("@/buildlists/mock")).mockBuildOn(rid, on.buildOn, !!on.confirm) : undefined;
      if (noCache) (await import("./layers")).mockOwnCache(rid, false);
      return call(() => {
        const latest = s().deployments.find((d) => d.resourceId === rid && (d.state === "active" || d.state === "sleeping")) ?? s().deployments.find((d) => d.resourceId === rid);
        const d = server.createDeployment(rid, { title: latest?.title ?? "Redeploy", commitSha: latest?.commitSha });
        if (builtOn) server.sent.set(d.id, builtOn);
        return d;
      });
    },
    uploadSource: (rid, archive, message) =>
      call(() => {
        if (!server.headResource(rid)) throw new ApiError(404, "Service not found", "Deploy the staged changes first: a folder uploads to a service that exists.", "not_found");
        if (!archive.size) throw new ApiError(422, "The archive is empty", "Every file in the folder is ignored (.gitignore, .kildignore, .git, node_modules).", "invalid");
        return server.createDeployment(rid, { title: message || "Uploaded folder", commitSha: crypto.randomUUID().replace(/-/g, "").slice(0, 40) });
      }),
    restart: (rid) => call(() => server.restart(rid)),
    rollback: (depId) =>
      call(() => {
        const target = s().deployments.find((d) => d.id === depId);
        if (!target) throw new ApiError(404, "Deployment not found");
        return server.createDeployment(target.resourceId, { title: target.title, rollbackOf: target.id, skipBuild: true, commitSha: target.commitSha });
      }),
    abort: (depId) => call(() => server.abort(depId)),
    metrics: (rid, range) => call(() => server.metrics(rid, range)),
    logs: (rid, q) =>
      call(() => {
        const query = compileQuery(q.q ?? "", !!q.regex, !!q.case);
        if (query.error) throw new ApiError(422, "Invalid regular expression", query.error, "invalid_regex");
        const levels = (q.levels ?? []) as Level[];
        const out = server.logLines(rid).filter(
          (l) =>
            (!q.deploymentId || l.deploymentId === q.deploymentId) &&
            (!q.beforeSeq || l.seq < q.beforeSeq) &&
            inRange(l.timeMs, { from: q.since, until: q.until }) &&
            (!levels.length || levels.includes(levelOf(l, getSetting("ui.logs.stderr_level")))) &&
            (!query.re || testLine(query.re, l.text)),
        );
        return q.limit ? out.slice(-q.limit) : out;
      }),
    fileContent: (rid, fid, o) =>
      call(() => {
        const { envId } = server.findResource(rid);
        const r = o?.head ? server.headResource(rid) : server.draftResources(envId).find((x) => x.id === rid);
        const m = r && mountsOf(r).find((x) => x.id === fid);
        if (!m) throw new ApiError(404, "File not found", `file ${fid}: not found in this service${o?.head ? " (deployed revision)" : ""}.`, "not_found");
        const draft = server.draftResources(envId);
        const vars = (ns?: string) => {
          const target = ns ? draft.find((x) => x.name === ns || x.hostname === ns) : r;
          return target && server.draftVariables(target.id);
        };
        return contentOf(m, sharedOf(s(), envId), { rendered: !!o?.rendered, vars });
      }).then((c) => new Blob([c.base64 ? Uint8Array.from(atob(c.data), (ch) => ch.charCodeAt(0)) : c.data], { type: c.base64 ? "application/octet-stream" : "text/plain; charset=utf-8" })),
    shareProviders: () =>
      call(() => [
        { id: "paste.rs", name: "paste.rs", enabled: true, expiry: "Kept until deleted (paste.rs has no expiry)", maxBytes: 1_000_000 },
        { id: "pastebin", name: "Pastebin", enabled: false, reason: "Needs a Pastebin developer key (setting logs.share.pastebin.dev_key).", expiry: "1 week", maxBytes: 512_000 },
        { id: "shockbin", name: "shockbin", enabled: true, expiry: "Kept until deleted (shockbin has no expiry)", maxBytes: 1_000_000 },
      ]),
    shareLogs: (_rid, input) =>
      call(() => {
        const result = { provider: input.provider, lines: input.text ? input.text.replace(/\n$/, "").split("\n").length : 0, bytes: new TextEncoder().encode(input.text).length, redactions: 0, expiry: "" };
        if (input.dryRun) return result;
        throw new ApiError(503, "Uploads need a Kild server", "The in-browser demo data can't publish to paste services. Copy or download the log instead.", "unavailable");
      }),

    backends: (rid) => call(() => mockBackends(s().components, server.findResource(rid).resource)),

    // ---- components ----
    components: () => call(() => s().components.map(publicInstance)),
    component: (id) =>
      call(() => {
        const instance = s().components.find((c) => c.id === id);
        if (!instance) throw new ApiError(404, "Component not found");
        return { instance: { ...publicInstance(instance), requirements: mockReport(instance.component) }, transitions: s().transitions[id] ?? [] };
      }),
    configureComponent: (id, config, confirm) =>
      call(() => {
        const c = s().components.find((x) => x.id === id);
        if (!c) throw new ApiError(404, "Component not found");
        // core/api dnsFreeConfirm (D137): the server asks only when names outside the wildcard would stop; the mock always asks.
        if (c.component === "n/cf" && config.dnsFree === true && c.config.dnsFree !== true && !confirm)
          throw new ApiError(
            428,
            "Confirmation required",
            `Turning DNS-free on for ${c.name} stops publishing the names its wildcard doesn't cover. Kild publishes only names one label under the wildcard in DNS-free mode. Repeat the request with ?confirm=true to go ahead.`,
            "confirmation_required",
          );
        const { plain, secrets } = splitSecrets(c.configSchema, config);
        const missing = (c.configSchema.required ?? []).filter((k) => plain[k] === undefined || plain[k] === "");
        if (missing.length) throw new ApiError(422, "Some fields are required", `Fill in ${missing.join(", ")}.`);
        s().secrets[id] = { ...s().secrets[id], ...secrets };
        if (!same(c.config, plain)) {
          c.config = plain;
          server.reconfigure(id);
        }
        server.persist();
        return publicInstance(c);
      }),
    testComponent: (id, config) =>
      call(
        () => {
          const c = s().components.find((x) => x.id === id);
          if (!c) throw new ApiError(404, "Component not found");
          const bad = Object.entries(config).find(([, v]) => typeof v === "string" && /fail|bad|nope/i.test(v));
          if (bad) return { ok: false, message: `Connection refused: dial ${String(bad[1])}: no such file or directory` };
          const ok: Record<string, string> = {
            "c/container": "Connected to Docker Engine 27.3.1 (API 1.47), 12 containers running.",
            "c/kubernetes": "Kubernetes v1.37.0 with 3 nodes",
            "b/buildkit": "Connected to buildkitd v0.17.2, 4 workers, 18.2 GB cache.",
            "ingress/caddy": "Caddy v2.9.1 admin API reachable. ACME account ok.",
            "src/github": "Authenticated as the GitHub App “kild-example”, installed on 3 repositories.",
          };
          return { ok: true, message: ok[c.component] ?? "Connection ok.", ...(c.component === "c/kubernetes" ? { steps: k8sChecks } : {}) };
        },
        { auth: true, extra: 500 + Math.random() * 700 },
      ),

    setComponentEnabled: (id, enabled, opts) =>
      call(() => {
        if (!enabled) handOverDefault(server, id, opts?.newDefault);
        server.setEnabled(id, enabled);
        return publicInstance(s().components.find((x) => x.id === id)!);
      }),
    componentUsage: (id) =>
      call(() => {
        const c = s().components.find((x) => x.id === id);
        if (!c) throw new ApiError(404, "Component not found");
        return componentUsageOf(server, c);
      }),
    controlComponent: (id, action) =>
      call(() => {
        const c = s().components.find((x) => x.id === id);
        if (!c) throw new ApiError(404, "Component not found");
        if (action === "crash") server.crash(id);
        else server.restartComponent(id);
        return publicInstance(c);
      }),
    componentCatalog: () =>
      call(() => [
        ...new Map(
          s()
            .components.filter((c) => !c.agent)
            .map((c) => [c.component, { component: c.component, displayName: c.name, icon: mockLogos[c.component], schema: c.configSchema, defaults: { ...c.config }, requirements: mockReport(c.component) } as ComponentCatalogItem]),
        ).values(),
      ]
        .filter((c) => !c.component.startsWith("ai/"))
        .concat(aiCatalogItems)
        .concat(mockRequirementItems)
        .concat(mockIndexCatalog())),
    createComponent: (input) =>
      call(() => {
        const item = mockRequirementItems.find((c) => c.component === input.component);
        const like =
          s().components.find((c) => c.component === input.component) ??
          aiTemplate(input.component) ??
          (item && ({ component: item.component, version: "0.1.0", configSchema: item.schema } as unknown as ComponentInstance));
        if (!like) throw new ApiError(404, "Unknown component", `${input.component} isn't in this demo's catalog. Pick one from Components › Add.`);
        const kind = input.component.split("/")[0]!;
        const c: ComponentInstance = {
          ...like,
          id: server.newId("cmp"),
          kind,
          name: input.name || input.component,
          icon: input.icon,
          isDefault: false,
          enabled: false,
          state: "created",
          restarts: 0,
          config: input.config ?? {},
          updatedAt: new Date().toISOString(),
        };
        if (input.isDefault) for (const o of s().components) if (o.kind === kind) o.isDefault = false;
        c.isDefault = !!input.isDefault;
        s().components.push(c);
        s().transitions[c.id] = [];
        server.setEnabled(c.id, true); // boots it, as the server starts a new instance
        const missing = mockReport(c.component)?.requirements?.find((r) => !r.met && !r.optional);
        if (missing) server.setComponentState(c.id, "backoff", missing.problem); // it starts once that is there
        return publicInstance(c);
      }),
    // The demo ships every component it shows already.
    addMissingComponents: () => call(() => []),
    setDefaultComponent: (id) =>
      call(() => {
        const c = s().components.find((x) => x.id === id);
        if (!c) throw new ApiError(404, "Component not found");
        for (const o of s().components) if (o.kind === c.kind) o.isDefault = o.id === id;
        server.persist();
        return publicInstance(c);
      }),
    renameComponent: (id, name) =>
      call(() => {
        const c = s().components.find((x) => x.id === id);
        if (!c) throw new ApiError(404, "Component not found");
        if (!name.trim()) throw new ApiError(422, "The name is empty", "Give the instance a name, e.g. “OpenAI 2”.");
        if (s().components.some((x) => x.id !== id && x.name.toLowerCase() === name.trim().toLowerCase()))
          throw new ApiError(409, "That name is taken", `Another component is called “${name.trim()}”. Pick another name.`, "name_taken");
        c.name = name.trim();
        server.persist();
        return publicInstance(c);
      }),
    setComponentIcon: (id, icon) =>
      call(() => {
        const c = s().components.find((x) => x.id === id);
        if (!c) throw new ApiError(404, "Component not found", `No component ${id}: it was deleted. Reload the page.`);
        c.icon = icon ?? undefined;
        server.persist();
        return publicInstance(c);
      }),
    deleteComponent: (id, confirmName) =>
      call(() => {
        const c = s().components.find((x) => x.id === id);
        if (!c) throw new ApiError(404, "Component not found");
        if (confirmName !== c.name) throw new ApiError(409, "Confirmation required", `Deleting component “${c.name}” needs ?confirm=${c.name} (the instance name).`, "confirmation_required");
        s().components = s().components.filter((x) => x.id !== id);
        delete s().transitions[id];
        delete s().secrets[id];
        server.persist();
      }),

    // ---- settings ----
    settings: async (o) => {
      const own = [...aiMockDefs, ...poolMockDefs, ...buildMockDefs, ...mcpMockDefs, ...indexMockDefs];
      const defs = o?.all ? (await import("@/settings/server-defs.gen")).serverDefs.filter((d) => d.client || s().user.role !== "user") : own;
      return call(
        () => ({
          defs: [...defs],
          values: s().signedIn
            ? [
                ...own.map((d): ResolvedSetting => ({ key: d.key, value: d.default, source: "default" })), // the demo's own, where they differ from the server's
                ...Object.entries(s().settings).map(([key, value]): ResolvedSetting => ({ key, value, source: "override", ref: { scope: "user" } })),
              ]
            : [],
        }),
        { auth: false },
      );
    },
    // The demo keeps one layer: every scope's override is stored as yours.
    setSetting: async (key, value, ref = { scope: "user" }, confirmed = false) => {
      const def = settingDef(key) ?? (await import("@/settings/server-defs.gen")).serverDefs.find((d) => d.key === key);
      return call(() => {
        if (key === "cluster.listen" && value === "tailscale" && !confirmed) throw new ApiError(428, CUTS, `3 nodes connect over TCP and not at this server's Tailscale address: ampere-1, attic, edge. They stay until their connection ends and cannot come back after that. What runs there keeps running, and Kild does not reach it. Move them first: kild nodes set ampere-1 --via tailscale, or --via http. Repeat the request with "confirm": true to confirm.`, "confirmation_required");
        if (!def) throw new ApiError(404, "Unknown setting", key);
        if (typeof value === "number" && ((def.min !== undefined && value < def.min) || (def.max !== undefined && value > def.max)))
          throw new ApiError(422, "Out of range", `${def.title} must be between ${def.min} and ${def.max}.`);
        s().settings[key] = value;
        server.persist();
        const r: ResolvedSetting = { key, value, source: "override", ref };
        server.publish(ref.scope === "instance" ? "config.instance" : "config.user", "config.changed", key, { case: "json", value: new TextEncoder().encode(JSON.stringify(r)) });
        return r;
      });
    },
    resetSetting: (key, ref) =>
      call(() => {
        delete s().settings[key];
        server.persist();
        const r: ResolvedSetting = { key, value: settingDef(key)?.default, source: "default" };
        server.publish(ref?.scope === "instance" ? "config.instance" : "config.user", "config.changed", key, { case: "json", value: new TextEncoder().encode(JSON.stringify(r)) });
        return r;
      }),
  };
}

function emptyChangeset(envId: string, server: MockServer) {
  return { id: "", environmentId: envId, baseRevision: server.env(envId).headRevision, state: "draft" as const, changes: [] };
}

function splitSecrets(schema: JsonSchema, config: Record<string, unknown>) {
  const plain: Record<string, unknown> = {};
  const secrets: Record<string, string> = {};
  for (const [k, v] of Object.entries(config)) {
    if (schema.properties?.[k]?.["x-secret"]) {
      if (typeof v === "string" && v) secrets[k] = v; // empty = keep the stored value
    } else plain[k] = v;
  }
  return { plain, secrets };
}

function fmt(v: unknown): string {
  if (typeof v === "boolean") return v ? "on" : "off";
  if (typeof v === "string") return `“${v}”`;
  return JSON.stringify(v);
}

const genericSchema: JsonSchema = { type: "object", properties: {} };
