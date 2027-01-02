// The in-browser groups backend (?mock=1), faithful to core/api/ops_groups.go:
// groups per project, the same validation and group.updated / group.deleted
// on every env topic of the project.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import type { Group, GroupsApi } from "./groups-api";

const MAX_GROUPS = 200; // limits.canvas.groups default
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

let instance: GroupsApi | null = null;
export function mockGroups(): GroupsApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockGroups(server));
}

type Row = Group & { projectId: string };

export function createMockGroups(server: MockServer, opts: { latency?: number } = {}): GroupsApi {
  const holder = server.state as typeof server.state & { groups?: Row[] };
  const st = () => (holder.groups ??= []);
  const wait = () => sleep(opts.latency ?? 60 + Math.random() * 80);
  const projectOf = (envId: string) => {
    const e = server.state.environments.find((x) => x.id === envId);
    if (!e) throw new ApiError(404, "Environment not found", `No environment ${envId}. It may have been deleted.`, "not_found");
    return e.projectId;
  };
  const emit = (projectId: string, kind: string, id: string, body: unknown) => {
    for (const e of server.state.environments.filter((x) => x.projectId === projectId))
      server.publish(`env.${e.id}`, kind, id, body === null ? { case: undefined } : { case: "json", value: jsonBytes(body) });
  };
  const invalid = (detail: string) => new ApiError(422, "Invalid group", detail, "invalid");
  const check = (g: Group) => {
    if (g.color && !/^#[0-9a-f]{6}$/i.test(g.color)) throw invalid(`Group colour "${g.color}" is not #rrggbb. Pick one from the Colour menu.`);
    if (g.icon?.kind && !g.icon.value) throw invalid("A group icon needs a value. Pick another icon, or remove it.");
    if ([...g.title].length > 80) throw invalid(`The group title is ${[...g.title].length} characters long, the limit is 80. Shorten it.`);
    if (!g.folded) delete g.members;
    for (const id of g.members ?? []) if (!/^(res|bkt|vol|note|group)_/.test(id)) throw invalid(`Member "${id}" is not the id of a service, a note or a group.`);
    if (!(g.w >= 1 && g.h >= 1 && g.w <= 100000 && g.h <= 100000)) throw invalid(`Group size ${g.w}x${g.h} is outside 1 to 100000.`);
  };
  const find = (projectId: string, id: string) => {
    const g = st().find((x) => x.id === id && x.projectId === projectId);
    if (!g) throw new ApiError(404, "Group not found", `No group ${id} in this project: it was deleted already, or belongs to another project.`, "not_found");
    return g;
  };
  const view = (row: Row): Group => {
    const { projectId: _, ...g } = row;
    return clone({ ...g, icon: g.icon?.kind ? g.icon : undefined });
  };
  const stamp = () => ({ updatedBy: server.state.user.id, updatedAt: new Date().toISOString() });
  return {
    async list(envId) {
      await wait();
      const p = projectOf(envId);
      return st().filter((g) => g.projectId === p).map(view);
    },
    async create(envId, input) {
      await wait();
      const p = projectOf(envId);
      if (st().filter((g) => g.projectId === p).length >= MAX_GROUPS)
        throw new ApiError(409, "Too many groups", `This project already has ${MAX_GROUPS} groups, the limit (setting limits.canvas.groups). Delete some or raise the limit.`, "conflict");
      const g: Row = { ...input, title: input.title || "Group", id: server.newId("group"), projectId: p, createdBy: server.state.user.id, ...stamp() };
      check(g);
      st().push(g);
      emit(p, "group.updated", g.id, view(g));
      return view(g);
    },
    async update(envId, id, patch) {
      await wait();
      const p = projectOf(envId);
      const g = find(p, id);
      const next = { ...g, ...patch, ...stamp() } as Row;
      check(next);
      if (!next.folded) delete g.members;
      Object.assign(g, next);
      emit(p, "group.updated", id, view(g));
      return view(g);
    },
    async move(envId, rects) {
      await wait();
      const p = projectOf(envId);
      const gs = Object.keys(rects).map((id) => find(p, id)); // all or nothing
      for (const g of gs) {
        const r = rects[g.id]!;
        Object.assign(g, { x: r.x, y: r.y, ...(r.w && { w: r.w }), ...(r.h && { h: r.h }), ...stamp() });
        emit(p, "group.updated", g.id, view(g));
      }
    },
    async remove(envId, id) {
      await wait();
      const p = projectOf(envId);
      find(p, id);
      holder.groups = st().filter((g) => g.id !== id);
      emit(p, "group.deleted", id, null);
    },
  };
}
