// The in-browser hub and Save as template backend (?mock=1), close enough to
// core/api/ops_templates_hub.go and ops_templates_export.go for the hub page
// and the wizard to feel real: the bundled cards come from the gallery mock,
// each workspace keeps its own templates in memory (one seeded, one broken),
// and an export writes Compose with x-kild from the environment's resources.
//
// More workspaces: sessionStorage["kild.mock.workspaces"] = a JSON list of
// {id, name, canEdit} (canEdit false: a viewer) instead of Personal alone.
//
// Try the failure paths: save past the limit (409 limit_reached), save an
// empty file (422 template_invalid), or export nothing (422 empty_selection).
import { ApiError } from "@/api/api";
import type { ID, Resource } from "@/api/types";
import { csv, looksSecret } from "@/templates/logic";
import { getSetting } from "@/settings/store";
import type { TemplateHubApi } from "@/templates/api";
import type { TemplateView } from "@/templates/types";
import type { ExportInput, ExportNote, ExportResult, HubEntry, PrivateTemplate, SecretChoice, SecretFinding } from "@/templates/hub/types";
import { mockServer } from "./index";
import { mockTemplates } from "./templates";

const fail = (status: number, code: string, what: string, detail: string) => new ApiError(status, what, detail, code);
const sleep = () => new Promise((r) => setTimeout(r, getSetting("ui.mock.latency_min")));
const MAX = 20;
const MAX_BYTES = 256 << 10;
const WS_NAMES: Record<string, string> = { wsp_personal: "Personal" };

/** A gallery view as a hub card (volumes are counted, not listed). */
function card(t: TemplateView): HubEntry {
  return {
    id: t.id,
    title: t.title,
    description: t.description,
    category: t.category ?? "starter",
    tags: t.tags,
    icon: t.icon,
    docs: t.docs,
    order: t.order,
    quickAdd: t.quickAdd,
    services: t.services.filter((s) => s.kind !== "volume").map((s, i, all) => ({ key: s.key, name: s.name, kind: s.kind, icon: s.icon, image: s.image, when: s.when, public: !!s.domains?.length, dependsOn: i > 0 && all[0]!.kind === "database" ? [all[0]!.key] : undefined })),
    volumes: t.services.filter((s) => s.kind === "volume").length || undefined,
    inputs: t.inputs.length || undefined,
    required: t.inputs.filter((i) => i.required).length || undefined,
    unavailable: t.unavailable,
  };
}

const SEED = `services:
  web:
    image: ghcr.io/acme/storefront:1.4
    environment:
      DATABASE_URL: \${{ db.DATABASE_URL }}
      SESSION_SECRET: \${{ secret(48) }}
    depends_on: [db]
  db:
    image: postgres:17
x-kild:
  id: storefront
  title: Storefront
  description: The shop app with its Postgres, as we run it.
  category: starter
  tags: [shop, postgres]
`;

/** The YAML's x-kild title and id, as the server reads them for a card. */
function parseHead(source: string): { id?: string; title?: string; description?: string; services: string[] } {
  const get = (k: string) => source.match(new RegExp(`^\\s+${k}:\\s*(.+)$`, "m"))?.[1]?.trim();
  const services = [...(source.split(/^x-kild:/m)[0] ?? "").matchAll(/^ {2}([\w-]+):\s*$/gm)].map((m) => m[1]!);
  return { id: get("id"), title: get("title"), description: get("description"), services };
}

function privateCard(ws: ID, id: string, source: string, title?: string): PrivateTemplate {
  const h = parseHead(source);
  const base = { id, private: true, workspaceId: ws, workspaceName: WS_NAMES[ws] ?? ws, createdByName: "You", updatedAt: new Date().toISOString(), size: source.length, source };
  if (!h.services.length)
    return { ...base, title: title || h.title || id, category: "private", services: [], broken: { what: `${title || id} doesn't load`, why: "it has no services: block", fix: "Open View source, add the services the template creates, and save it again; or delete it." } };
  return {
    ...base,
    title: title || h.title || id,
    description: h.description,
    category: "private",
    tags: ["mine"],
    icon: { kind: "lucide", value: "layout-template" },
    services: h.services.map((k, i) => ({ key: k, name: k, kind: /^(db|postgres|redis|mysql)/.test(k) ? "database" : "service", dependsOn: i === 0 && h.services.length > 1 ? h.services.slice(1) : undefined, public: i === 0 })),
  };
}

const slug = (s: string) =>
  s
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 63) || "template";

export function mockTemplateHub(): TemplateHubApi {
  const server = mockServer();
  if (!server) throw new Error("mock server not running");
  const gallery = mockTemplates();
  const extra = sessionStorage.getItem("kild.mock.workspaces");
  const places = (extra ? (JSON.parse(extra) as { id: string; name: string; canEdit: boolean }[]) : [{ id: "wsp_personal", name: "Personal", canEdit: true }]).map((w) => ({ ...w, maxBytes: MAX_BYTES }));
  for (const w of places) WS_NAMES[w.id] = w.name;
  const store = new Map<ID, Map<string, PrivateTemplate>>([
    [
      "wsp_personal",
      new Map([
        ["storefront", privateCard("wsp_personal", "storefront", SEED)],
        ["old-worker", privateCard("wsp_personal", "old-worker", "x-kild:\n  title: Old worker\n", "Old worker")],
      ]),
    ],
  ]);
  const of = (ws: ID) => {
    let m = store.get(ws);
    if (!m) store.set(ws, (m = new Map()));
    return m;
  };
  const strip = (t: PrivateTemplate): PrivateTemplate => ({ ...t, source: undefined });

  return {
    hub: async (w) => {
      const bundled = (await gallery.list()).map(card).sort((a, b) => Number(!!a.unavailable) - Number(!!b.unavailable)); // sorted by the server
      const own = [...store.entries()].filter(([id]) => (w ? id === w : places.some((p) => p.id === id))).flatMap(([, m]) => [...m.values()].map(strip));
      return [...bundled, ...own];
    },
    workspaces: async () => {
      await sleep();
      return places;
    },
    privateList: async (w) => {
      await sleep();
      return { templates: [...of(w).values()].map(strip), max: MAX };
    },
    privateGet: async (w, id) => {
      await sleep();
      const t = of(w).get(id);
      if (!t) throw fail(404, "not_found", `Template ${id} not found`, `This workspace has no template ${id}. GET /v1/workspaces/${w}/templates lists them.`);
      return t;
    },
    privateSave: async (w, input) => {
      await sleep();
      const m = of(w);
      if (places.find((p) => p.id === w)?.canEdit === false) throw fail(403, "forbidden", "Not allowed", "You may not edit this workspace. Ask one of its admins for the role Member.");
      if (input.source.length > MAX_BYTES) throw fail(422, "template_too_big", "That template is too big", `It is ${input.source.length} bytes; a workspace template is at most ${MAX_BYTES} (templates.private.max_bytes). Leave some services out, or ask an admin to raise the limit.`);
      if (!input.source.trim() || !/^services:/m.test(input.source)) throw fail(422, "template_invalid", "That template doesn't load", "a template is a YAML mapping with a services: section. Fix it and save again.");
      const head = parseHead(input.source);
      const bundled = new Set((await gallery.list()).map((t) => t.id));
      let id = slug(input.slug || head.id || input.title || head.title || head.services[0] || "");
      if (bundled.has(id)) id = `my-${id}`;
      const named = !!(input.slug || head.id || input.title || head.title);
      const old = input.onTaken === "replace" || (input.onTaken === "refuse" && named) ? m.get(id) : undefined;
      if (old && input.onTaken === "refuse") {
        const err = fail(409, "template_exists", `“${old.title}” is there already`, `${WS_NAMES[w] ?? w} has a template with the id ${id}. Replace it (onTaken: replace), or give this file another x-kild.id.`);
        err.problem = { errors: [{ value: id }] };
        throw err;
      }
      if (!old && m.size >= MAX) throw fail(409, "limit_reached", "Too many workspace templates", `${WS_NAMES[w] ?? w} has ${m.size} templates, the most allowed (templates.private.max). Delete one in the hub (right-click › Delete), or ask an admin to raise the limit.`);
      for (let n = 2, base = id; !old && m.has(id); n++) id = `${base}-${n}`;
      // A title given when it was saved stays, unless the file's own title changed (as the server does).
      const kept = old && !old.broken && parseHead(old.source!).title === head.title ? old.title : undefined;
      const t = privateCard(w, id, input.source, input.title || kept);
      m.set(id, t);
      return t;
    },
    privateDelete: async (w, id) => {
      await sleep();
      if (!of(w).delete(id)) throw fail(404, "not_found", `Template ${id} not found`, "It may have been deleted already. Reload the hub.");
    },
    exportEnv: async (envId, input, signal) => {
      await sleep();
      if (signal?.aborted) throw new DOMException("Aborted", "AbortError");
      return exportMock(server.draftResources(envId), (rid) => server.draftVariables(rid), input);
    },
  };
}

const EXPORTABLE = new Set(["service", "database", "bucket", "volume"]);

function exportMock(all: Resource[], vars: (rid: ID) => { name: string; value?: string; sealed: boolean; platform?: boolean; shared?: boolean }[], input: ExportInput): ExportResult {
  const picked = all.filter((r) => input.services.includes(r.id));
  if (!picked.length) throw fail(422, "empty_selection", "Nothing to export", "Pick at least one service, database, bucket or volume.");
  const omitted: ExportNote[] = all
    .filter((r) => !EXPORTABLE.has(r.kind))
    .map((r) => ({ kind: "kind_unsupported", resourceId: r.id, resource: r.name, detail: `${r.name} is a ${r.kind}, which templates can't describe yet, so it is left out. Recreate it by hand after deploying.` }));
  const warnings: ExportNote[] = [];
  const secrets: SecretFinding[] = [];
  const keys: Record<string, string> = {};
  const words = csv(getSetting("ui.templates.secret_names"));
  const lines = ["services:"];
  for (const r of picked.filter((x) => EXPORTABLE.has(x.kind))) {
    const key = slug(r.name);
    keys[r.id] = key;
    if (r.kind === "volume" || r.kind === "bucket") continue;
    const image = r.source?.image ?? "";
    lines.push(`  ${key}:`);
    if (image) lines.push(`    image: ${input.pin === "digest" ? `${image.split(":")[0]}@sha256:${"0".repeat(12)}…` : image}`);
    else warnings.push({ kind: "no_source", resourceId: r.id, resource: r.name, detail: `${r.name} is built from a repository, so the template builds it from source. Check the repository is public, or deploy it from an image instead.` });
    if (input.pin === "digest" && image) warnings.push({ kind: "digest_unknown", resourceId: r.id, resource: r.name, key: image, detail: `${r.name} has never been deployed, so its digest is unknown and its tag stays. Deploy it once, then export again to pin it.` });
    const env = vars(r.id).filter((v) => !v.platform && !v.shared);
    if (env.length) lines.push("    environment:");
    for (const v of env) {
      const why = v.sealed ? "sealed" : looksSecret(v.name, words) ? "name" : v.value && /^[A-Za-z0-9+/_-]{24,}$/.test(v.value) ? "entropy" : null;
      if (!why) {
        lines.push(`      ${v.name}: ${JSON.stringify(v.value ?? "")}`);
        continue;
      }
      const fk = `${r.id}/${v.name}`;
      const choices: SecretChoice[] = why === "sealed" ? ["generate", "input"] : ["generate", "input", "keep"];
      const want = input.secrets?.[fk];
      const choice: SecretChoice = want && choices.includes(want) ? want : "generate";
      const inputName = `${key.toUpperCase().replace(/-/g, "_")}_${v.name}`;
      secrets.push({ key: fk, resourceId: r.id, resource: r.name, name: v.name, why, choice, choices, ...(choice === "input" && { input: inputName }), ...(v.value && { length: v.value.length }) });
      lines.push(`      ${v.name}: ${choice === "generate" ? "${{ secret(32) }}" : choice === "input" ? `\${${inputName}}` : JSON.stringify(v.value ?? "")}`);
      if (choice === "keep") warnings.push({ kind: "secret_kept", resourceId: r.id, resource: r.name, key: v.name, detail: `${v.name} of ${r.name} is written into the file as it is. Anyone with the template can read it; choose Generate or Ask the installer to keep it out.` });
    }
  }
  const title = input.title || picked[0]!.name;
  lines.push("x-kild:", `  id: ${input.id || slug(title)}`, `  title: ${title}`);
  if (input.description) lines.push(`  description: ${input.description}`);
  lines.push(`  category: ${input.category || "starter"}`);
  const inputs = secrets.filter((s) => s.choice === "input");
  if (inputs.length) lines.push("  inputs:", ...inputs.flatMap((s) => [`    - name: ${s.input}`, "      type: secret", "      required: true"]));
  return { source: `${lines.join("\n")}\n`, keys, warnings, omitted, secrets, pin: input.pin ?? "tag" };
}
