// The parts of a high-availability group among the resources (D360). A group is
// one database to people, and up to a dozen resources to the server: members,
// voters, addresses and volumes. Lists and the canvas show the database alone,
// and its parts where someone asks for them. Imports nothing heavy: every list
// uses this.
import type { ID, Resource, Volume, WireRef } from "@/api/types";
import { writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";

type Row = Pick<Resource, "id" | "ha">;

/** The database of a group: what people see of it. */
export const isGroup = (r: Pick<Resource, "ha"> | undefined): boolean => r?.ha?.part === "database";
/** Anything else of a group: made, changed and deleted with its database. */
export const isPart = (r: Pick<Resource, "ha"> | undefined): boolean => !!r?.ha && r.ha.part !== "database";
/** Whose group: the database's id, also for a part. */
export const groupOf = (r: Row): ID => r.ha?.of ?? r.id;

/** Without the parts of groups. One whose database is not in the list stays: it would be nowhere otherwise. The same list when nothing is left out. */
export function whole<T extends Row>(rs: T[]): T[] {
  if (!rs.some(isPart)) return rs;
  const ids = new Set(rs.map((r) => r.id));
  return rs.filter((r) => !isPart(r) || !ids.has(r.ha!.of));
}

/** What the canvas draws. */
export const onCanvas = <T extends Row>(rs: T[], parts: boolean): T[] => (parts ? rs : whole(rs));

/** Which hidden parts each card stands for: what flows to them is said on the wire of their database. */
let behind = new Map<ID, ID[]>();
export const standsFor = (id: ID): ID[] => behind.get(id) ?? [id];
/** `closed`: what is hidden in a closed canvas group → that group, which stands for all of it. */
export function setStandsFor(rs: Row[], parts: boolean, closed: ReadonlyMap<ID, ID> = new Map()) {
  behind = new Map();
  const shown = new Set((parts ? rs : whole(rs)).map((r) => r.id));
  for (const r of rs) if (!shown.has(r.id)) behind.set(r.ha!.of, [...(behind.get(r.ha!.of) ?? [r.ha!.of]), r.id]);
  for (const r of rs) {
    const g = shown.has(r.id) && closed.get(r.id);
    if (g) behind.set(g, [...(behind.get(g) ?? []), ...standsFor(r.id)]);
  }
}

/** The wires while parts are hidden: an end at a part is at its database, what stays inside a group is left out, and wires that fall together are one. */
export function foldWires(wires: WireRef[], rs: Row[]): WireRef[] {
  const shown = new Set(whole(rs).map((r) => r.id));
  return joinWires(wires, new Map(rs.filter((r) => !shown.has(r.id)).map((r) => [r.id, r.ha!.of])));
}

/** Wires whose end moved to another card (`at`): what stays inside one is left out, and wires that fall together are one. */
export function joinWires(wires: WireRef[], at: ReadonlyMap<ID, ID>): WireRef[] {
  if (!at.size) return wires;
  const to = (id: ID) => at.get(id) ?? id;
  const out = new Map<string, WireRef>();
  for (const w of wires) {
    const [a, b] = [to(w.a), to(w.b)];
    if (a === b) continue;
    const key = [a, b].sort().join("|");
    const refs = w.refs?.map((r) => ({ ...r, from: to(r.from) }));
    const had = out.get(key);
    out.set(key, had ? { ...had, sources: [...new Set([...had.sources, ...w.sources])], refs: had.refs || refs ? [...(had.refs ?? []), ...(refs ?? [])] : undefined, lastSeen: [had.lastSeen, w.lastSeen].filter((x) => x !== undefined).sort().at(-1) } : { ...w, a, b, refs });
  }
  return [...out.values()];
}

const WORD: Record<NonNullable<Resource["ha"]>["part"], (db: string) => string> = {
  database: (db) => db,
  member: (db) => `A copy of ${db} that can take its place`,
  voter: (db) => `Has a vote on who the primary of ${db} is`,
  proxy: (db) => `The write address of ${db}`,
  reader: (db) => `The read-only address of ${db}`,
  volume: (db) => `The data of a copy of ${db}`,
};
/** What a part is for, in a few words. */
export const partWord = (r: Pick<Resource, "ha">, db: string): string => (r.ha ? WORD[r.ha.part](db) : "");

/** Why a part can't be changed by itself. The server answers part_of_group. */
export const partReason = (db: string) => `Part of ${db}'s group, which changes as a whole`;
/** The settings of a group's database that its group decides (core/domain HAConfig). */
export const HELD_CONFIG = ["startCommand", "healthcheckCommand", "healthcheckTimeout", "restartPolicy", "sleepWhenIdle", "pauseWhenSleeping", "replicas", "placement"];
/** Why they are fixed. */
export const SET_BY_GROUP = "Its high-availability group sets this for all its machines";
/** Why a resource of a group can't be stopped, moved or given another volume; false for any other. */
export const heldByGroup = (r: Pick<Resource, "ha"> | undefined, all: Pick<Resource, "id" | "name">[] = []): string | false =>
  !r?.ha ? false : isGroup(r) ? "It is a high-availability group: go back to a single Postgres first" : partReason(all.find((x) => x.id === r.ha!.of)?.name ?? "a database");

// ---------------------------------------------------------------- deleting

export interface GroupDeletion {
  name: string;
  members: string[];
  voters: string[];
  /** Volumes that go. The database's own stays, with what the last primary had. */
  volumes: string[];
  /** The volume that stays. */
  keeps?: string;
}

/** What goes with the databases in ids that are groups. */
export function groupDeletion(rs: (Pick<Resource, "id" | "name" | "ha"> & { volumes: Pick<Volume, "id" | "name">[] })[], ids: ID[]): GroupDeletion[] {
  return rs
    .filter((r) => isGroup(r) && ids.includes(r.id))
    .map((db) => {
      const parts = rs.filter((r) => isPart(r) && r.ha!.of === db.id);
      const named = (part: string) => parts.filter((r) => r.ha!.part === part);
      const own = db.volumes[0];
      // An attached volume is listed under its service, and mostly as a resource too.
      const volumes = new Map([...parts.flatMap((r) => r.volumes), ...named("volume")].filter((v) => v.id !== own?.id).map((v) => [v.id, v.name]));
      return { name: db.name, members: named("member").map((r) => r.name), voters: named("voter").map((r) => r.name), volumes: [...volumes.values()], keeps: own?.name };
    });
}

// ---------------------------------------------------------------- "Show parts of groups"

export const groupPartsShown = () => getSetting("ui.canvas.group_parts");
export const showGroupParts = (on: boolean) => void writeSetting("ui.canvas.group_parts", on);
export const useGroupParts = () => useSetting("ui.canvas.group_parts");
