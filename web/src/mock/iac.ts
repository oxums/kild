// Mock of a project as code (?mock=1): the demo project's applied resources in
// both formats, and Terraform managing the Web app, its Redis and the bucket.
// Forgetting one lasts until the page reloads.
import { ApiError } from "@/api/api";
import type { Environment, Project, Resource } from "@/api/types";
import type { IacApi, Managed } from "@/iac/api";
import { slugLabel } from "@/lib/dns";
import { mockServer } from "@/mock/index";
import { getSetting } from "@/settings/store";

const lag = async () => {
  const lo = getSetting("ui.mock.latency_min");
  await new Promise((r) => setTimeout(r, lo + Math.random() * Math.max(0, getSetting("ui.mock.latency_max") - lo)));
  if (Math.random() < getSetting("ui.mock.api_failure_rate")) throw new ApiError(503, "The server is busy", "Simulated failure (ui.mock.api_failure_rate). Try again.");
};

type Env = Environment & { resources: Resource[] };
const keyOf = (r: Resource) => r.hostname || slugLabel(r.name);

/** Every environment in full; the real export writes the others as what differs from the first. */
function yaml(p: Project, envs: Env[]): string {
  const block = (list: Resource[], pad: string) =>
    list.length === 0
      ? [`${pad}resources: {}`]
      : [
          `${pad}resources:`,
          ...list.flatMap((r) => [
            `${pad}  ${keyOf(r)}:`,
            `${pad}    kind: ${r.kind}`,
            `${pad}    name: ${r.name}`,
            ...(r.source ? [`${pad}    spec:`, `${pad}      source:`, ...Object.entries(r.source).map(([k, v]) => `${pad}        ${k}: ${v}`)] : []),
            ...(r.volumes.length ? [`${pad}    volumes:`, ...r.volumes.flatMap((v) => [`${pad}      - volume: ${slugLabel(v.name)}`, `${pad}        mountPath: ${v.mountPath}`])] : []),
          ]),
        ];
  const [first, ...rest] = envs;
  return [
    "# yaml-language-server: $schema=https://kild.example.com/v1/schemas/project-file.json",
    "version: 1",
    `project: ${p.name}`,
    ...block(first?.resources ?? [], ""),
    "environments:",
    ...(first ? [`  ${first.name}: {}`] : []),
    ...rest.flatMap((e) => [`  ${e.name}:`, ...block(e.resources, "    ")]),
    "",
  ].join("\n");
}

function terraform(p: Project, envs: Env[]): string {
  const id = (s: string) => slugLabel(s).replaceAll("-", "_");
  const q = JSON.stringify;
  const out = [
    `# ${p.name} from Kild, for Terraform or OpenTofu 1.11 and newer.
# The import blocks take over what is there: nothing is made anew. Delete them after the first apply.
# The values of secrets are not in here. null keeps the one Kild has.

terraform {
  required_version = ">= 1.11"

  required_providers {
    kild = { source = "oxums/kild" }
  }
}

provider "kild" {
  url = "https://kild.example.com"
  # The token comes from the environment variable KILD_TOKEN.
}
`,
  ];
  const add = (type: string, name: string, importId: string, attrs: string[][]) => {
    const width = Math.max(...attrs.map(([k]) => k!.length));
    out.push(`import {\n  to = ${type}.${name}\n  id = ${q(importId)}\n}\n`, `resource "${type}" "${name}" {\n${attrs.map(([k, v]) => `  ${k!.padEnd(width)} = ${v}`).join("\n")}\n}\n`);
  };
  const project = `kild_project.${id(p.name)}`;
  for (const [i, e] of envs.entries()) {
    const guarded = e.protected ? [["protected", "true"]] : [];
    if (i === 0) add("kild_project", id(p.name), p.id, [["name", q(p.name)], ["environment", q(e.name)], ...guarded]);
    else add("kild_environment", id(e.name), e.id, [["project", `${project}.id`], ["name", q(e.name)], ...guarded]);
    for (const r of e.resources)
      add(`kild_${r.kind}`, (i ? `${id(e.name)}_` : "") + id(keyOf(r)), `${e.id}/${keyOf(r)}`, [
        ["environment", i ? `kild_environment.${id(e.name)}.id` : `${project}.environment_id`],
        ["key", q(keyOf(r))],
        ["name", q(r.name)],
        ...Object.entries(r.source ?? {}).map(([k, v]) => [k, q(v)]),
        ...(r.volumes.length ? [["volumes", `[${r.volumes.map((v) => `{ volume = ${q(slugLabel(v.name))}, mount_path = ${q(v.mountPath)} }`).join(", ")}]`]] : []),
      ]);
  }
  return out.join("\n");
}

export function mockIac(): IacApi {
  const since = new Date(Date.now() - 6 * 86_400_000).toISOString();
  const managed: Record<string, Managed[]> = { env_prod: ["res_web", "res_redis", "vol_redis", "bkt_media"].map((id) => ({ id, by: "terraform", since })) };
  return {
    code: async (projectId, format) => {
      await lag();
      const state = mockServer()?.state;
      const project = state?.projects.find((p) => p.id === projectId);
      if (!state || !project) throw new ApiError(404, "No such project", "It was deleted, or you no longer have access to it.", "not_found");
      const envs = state.environments.filter((e) => e.projectId === projectId).map((e) => ({ ...e, resources: state.resources[e.id] ?? [] }));
      return { content: (format === "terraform" ? terraform : yaml)(project, envs), environments: envs.map((e) => e.name) };
    },
    managed: async (envId) => {
      await lag();
      return managed[envId] ?? [];
    },
    forget: async (envId, id) => {
      await lag();
      if (!managed[envId]?.some((m) => m.id === id)) throw new ApiError(404, "Nothing manages this", "It was forgotten already.", "not_found");
      managed[envId] = managed[envId].filter((m) => m.id !== id);
    },
  };
}
