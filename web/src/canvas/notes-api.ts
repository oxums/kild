// Canvas notes over REST (core/api/ops_notes.go): list, create, edit, move
// several, delete. Notes belong to the project, so every environment of it
// shows the same ones; live changes arrive as note.updated / note.deleted on
// env.<id>. ?mock=1 uses canvas/notes-mock.ts.
import * as sdk from "@/gen/api/sdk.gen";
import { arr, backendOf, o } from "@/traces/http";

export const NOTE_COLORS = ["yellow", "orange", "pink", "violet", "blue", "green", "grey"] as const;
export type NoteColor = (typeof NOTE_COLORS)[number];

export interface Note {
  id: string;
  x: number;
  y: number;
  w: number;
  h: number;
  color: NoteColor;
  /** Markdown (canvas/notes-md.ts). */
  text: string;
  createdBy?: string;
  updatedBy?: string;
  updatedAt?: string;
}

export type NoteInput = Pick<Note, "x" | "y"> & Partial<Pick<Note, "w" | "h" | "color" | "text">>;
export type NotePatch = Partial<Pick<Note, "x" | "y" | "w" | "h" | "color" | "text">>;
export type NoteRect = { x: number; y: number; w?: number; h?: number };

export interface NotesApi {
  list(envId: string): Promise<Note[]>;
  create(envId: string, input: NoteInput): Promise<Note>;
  update(envId: string, id: string, patch: NotePatch): Promise<Note>;
  /** Moves (and resizes) several notes in one transaction. */
  move(envId: string, rects: Record<string, NoteRect>): Promise<void>;
  remove(envId: string, id: string): Promise<void>;
}

const fix = (n: Note): Note => ({ ...n, color: (NOTE_COLORS as readonly string[]).includes(n.color) ? n.color : "yellow", text: n.text ?? "" });

const live: NotesApi = {
  list: async (env) => arr((await sdk.listNotes({ ...o, path: { id: env } })).data.items as Note[] | null).map(fix),
  create: async (env, body) => fix((await sdk.createNote({ ...o, path: { id: env }, body })).data as Note),
  update: async (env, id, body) => fix((await sdk.updateNote({ ...o, path: { id: env, noteId: id }, body })).data as Note),
  move: async (env, notes) => void (await sdk.moveNotes({ ...o, path: { id: env }, body: { notes } })),
  remove: async (env, id) => void (await sdk.deleteNote({ ...o, path: { id: env, noteId: id } })),
};

const b = backendOf<NotesApi>(live, () => import("./notes-mock").then((m) => m.mockNotes()));
export const notesApi = b.api;
/** Tests: replace the backend. */
export const setNotesApi = b.setOverride;
