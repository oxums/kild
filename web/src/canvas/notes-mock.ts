// The in-browser notes backend (?mock=1), faithful to core/api/ops_notes.go:
// notes per project, the same validation (palette colours, length and count
// limits) and note.updated / note.deleted on every env topic of the project.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { NOTE_COLORS, type Note, type NotesApi } from "./notes-api";

const MAX_NOTES = 500; // limits.canvas.notes default
const MAX_CHARS = 20000; // limits.canvas.note_chars default
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

let instance: NotesApi | null = null;
export function mockNotes(): NotesApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockNotes(server));
}

export function createMockNotes(server: MockServer, opts: { latency?: number } = {}): NotesApi {
  const holder = server.state as typeof server.state & { notes?: (Note & { projectId: string })[] };
  const st = () => (holder.notes ??= []);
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
  const invalid = (detail: string) => new ApiError(422, "Invalid note", detail, "invalid");
  const check = (n: Note) => {
    if (!(NOTE_COLORS as readonly string[]).includes(n.color)) throw invalid(`Note colour "${n.color}" is not one of ${NOTE_COLORS.join(", ")}.`);
    if ([...n.text].length > MAX_CHARS) throw invalid(`The note is ${[...n.text].length} characters long, the limit is ${MAX_CHARS} (setting limits.canvas.note_chars). Split it into two notes or raise the limit.`);
    if (!(n.w >= 1 && n.h >= 1 && n.w <= 10000 && n.h <= 10000)) throw invalid(`Note size ${n.w}×${n.h} is outside 1–10000.`);
  };
  const find = (projectId: string, id: string) => {
    const n = st().find((x) => x.id === id && x.projectId === projectId);
    if (!n) throw new ApiError(404, "Note not found", `No note ${id} in this project: it was deleted already, or belongs to another project.`, "not_found");
    return n;
  };
  const view = (n: Note & { projectId: string }): Note => {
    const { projectId: _, ...rest } = n;
    return clone(rest);
  };
  const me = () => server.state.user.id;
  return {
    async list(envId) {
      await wait();
      const p = projectOf(envId);
      return st().filter((n) => n.projectId === p).map(view);
    },
    async create(envId, input) {
      await wait();
      const p = projectOf(envId);
      if (st().filter((n) => n.projectId === p).length >= MAX_NOTES)
        throw new ApiError(409, "Too many notes", `This project already has ${MAX_NOTES} notes, the limit (setting limits.canvas.notes). Delete some or raise the limit.`, "conflict");
      const n = { id: server.newId("note"), projectId: p, x: input.x, y: input.y, w: input.w || 220, h: input.h || 150, color: input.color ?? "yellow", text: input.text ?? "", createdBy: me(), updatedBy: me(), updatedAt: new Date().toISOString() };
      check(n);
      st().push(n);
      emit(p, "note.updated", n.id, view(n));
      return view(n);
    },
    async update(envId, id, patch) {
      await wait();
      const p = projectOf(envId);
      const n = find(p, id);
      const next = { ...n, ...patch, updatedBy: me(), updatedAt: new Date().toISOString() };
      check(next);
      Object.assign(n, next);
      emit(p, "note.updated", id, view(n));
      return view(n);
    },
    async move(envId, rects) {
      await wait();
      const p = projectOf(envId);
      const ns = Object.keys(rects).map((id) => find(p, id)); // all or nothing
      for (const n of ns) {
        const r = rects[n.id]!;
        Object.assign(n, { x: r.x, y: r.y, ...(r.w && { w: r.w }), ...(r.h && { h: r.h }), updatedBy: me(), updatedAt: new Date().toISOString() });
        emit(p, "note.updated", n.id, view(n));
      }
    },
    async remove(envId, id) {
      await wait();
      const p = projectOf(envId);
      find(p, id);
      holder.notes = st().filter((n) => n.id !== id);
      emit(p, "note.deleted", id, null);
    },
  };
}
