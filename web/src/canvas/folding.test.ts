// Closing hides cards, and opening moves others: a mistake here loses somebody's layout, and it is stored for everybody.
// A server that answers late, and a canvas without a screen, stand behind the real steps.
import { beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { redo, resetUndo, undo } from "@/lib/undo";
import { closeGroup, dissolve, openGroup, putInClosed, seenGroups } from "./folding";
import { flushGroupMoves, gk, groupOf, groupsOf, receive, saveGroup } from "./groups";
import { setGroupsApi, type Group, type GroupPatch, type GroupRect, type GroupsApi } from "./groups-api";
import { insideClosed } from "./groups-geom";
import { canvasHandle, type CanvasApi } from "./handle";
import * as ops from "./ops";

vi.mock("@/ui/toast", async () => {
  const { pushUndo } = await import("@/lib/undo");
  return { toast: vi.fn((t: { title: string; undo?(): void; redo?(): void }) => t.undo && pushUndo({ label: t.title, undo: t.undo, redo: t.redo })) };
});

const E = "env_t";
const CARD = { w: 200, h: 100 };
type Pt = { x: number; y: number };
let log: string[] = [];
let server: Map<string, Group>;
let clock = 0;
const stamp = (g: Group): Group => ({ ...g, updatedAt: String(++clock).padStart(6, "0") });
const update = vi.fn<GroupsApi["update"]>();

const where = (): Record<string, Pt> => Object.fromEntries(ops.view(E)!.resources.map((r) => [r.id, r.position]));
const seen = () => ops.view(E)!.resources.map((r) => r.id).filter((id) => !insideClosed(groupsOf(E)).has(id));
const boxes = () => Object.fromEntries(groupsOf(E).map((g) => [g.id, [g.x, g.y, g.w, g.h, !!g.folded, [...(g.members ?? [])].sort().join()]]));
const all = () => JSON.stringify([where(), boxes()]);
/** Until nothing is on its way. */
const settle = async () => {
  flushGroupMoves();
  for (let i = 0; i < 40; i++) await Promise.resolve();
};

function scene(cards: Record<string, Pt>, groups: Record<string, [number, number, number, number]>) {
  queryClient.setQueryData(qk.env(E), { resources: Object.entries(cards).map(([id, position]) => ({ id, name: id, kind: "service", position, volumes: [] })) });
  const list = Object.entries(groups).map(([id, [x, y, w, h]]): Group => ({ id, title: id, x, y, w, h }));
  server = new Map(list.map((g) => [g.id, g]));
  queryClient.setQueryData<Group[]>(gk(E), list);
}

beforeEach(() => {
  resetUndo();
  log = [];
  update.mockReset().mockImplementation(async (_, id, p) => {
    const g = server.get(id);
    if (!g) throw new ApiError(404, "Group not found");
    log.push(p.folded === false ? "open" : p.folded ? "close" : "edit");
    server.set(id, stamp({ ...g, ...p } as Group));
    return server.get(id)!;
  });
  setGroupsApi({
    list: async () => [...server.values()],
    update,
    create: async (_, g) => {
      const made = stamp({ title: "", ...g, id: `new${++clock}` });
      server.set(made.id, made);
      return made;
    },
    move: async (_, rects) => {
      for (const id of Object.keys(rects)) if (!server.has(id)) throw new ApiError(404, "Group not found");
      for (const [id, r] of Object.entries(rects)) server.set(id, stamp({ ...server.get(id)!, ...r } as Group));
    },
    remove: async (_, id) => {
      if (!server.delete(id)) throw new ApiError(404, "Group not found");
    },
  });
  setApi({ savePositions: async () => void log.push("places") } as unknown as KildApi);
  canvasHandle.set({
    envId: E,
    size: () => CARD,
    cards: () => seen().map((id) => ({ id, rect: { ...where()[id]!, ...CARD } })),
    moveCards: (to: Record<string, Pt>) => ops.savePositions(E, to),
  } as unknown as CanvasApi);
});

/** a is in the inner group, a and b in the outer one, x is somewhere else. */
const nested = () => scene({ a: { x: 0, y: 0 }, b: { x: 400, y: 0 }, x: { x: 2000, y: 0 } }, { inner: [-12, -42, 224, 154], outer: [-24, -84, 636, 208] });

it("gives every card its exact place back, nested and with another card on it by now, and every step can be taken back and made again", async () => {
  nested();
  const states = [all()];
  const step = async (f: () => void) => {
    f();
    await settle();
    states.push(all());
  };
  await step(() => closeGroup(E, "inner"));
  await step(() => closeGroup(E, "outer"));
  expect(seen()).toEqual(["x"]);
  ops.savePositions(E, { x: { x: 400, y: 0 } }); // right on b, which nobody sees
  await settle();
  states[2] = all();
  log = [];
  await step(() => openGroup(E, "outer"));
  expect(log).toEqual(["places", "open"]); // x is out of the way before anyone else sees b
  await step(() => openGroup(E, "inner"));

  expect(where()).toMatchObject({ a: { x: 0, y: 0 }, b: { x: 400, y: 0 } });
  const x = where().x!;
  expect(x.x >= 400 + CARD.w || x.y >= CARD.h).toBe(true);
  for (let i = states.length - 2; i >= 2; i--) {
    await undo();
    await settle();
    expect(all()).toBe(states[i]);
  }
  for (let i = 3; i < states.length; i++) {
    await redo();
    await settle();
    expect(all()).toBe(states[i]);
  }
  expect([...server.values()].map((g) => !!g.folded)).toEqual([false, false]);
});

it("leaves alone a card that only reached over the edge before the group closed", async () => {
  scene({ a: { x: 0, y: 0 }, x: { x: 290, y: 0 } }, { g: [-12, -42, 380, 400] });
  const before = where();
  closeGroup(E, "g");
  openGroup(E, "g");
  await settle();
  expect(where()).toEqual(before);
});

it("moves what is hidden along when its closed group has to make way", async () => {
  scene({ a: { x: 0, y: 0 }, h: { x: 5000, y: 0 } }, { g: [-12, -42, 224, 154], c: [4988, -42, 224, 154] });
  closeGroup(E, "g");
  closeGroup(E, "c");
  await settle();
  // The closed c is carried to where a is hidden.
  receive(E, { ...stamp(server.get("c")!), x: 0, y: 0 });
  ops.savePositions(E, { h: { x: 12, y: 42 } });
  openGroup(E, "g");
  await settle();
  const c = groupOf(E, "c")!;
  expect(c.x > 0 || c.y > 0).toBe(true);
  expect(where().h).toEqual({ x: c.x + 12, y: c.y + 42 });
});

it("takes back closing where someone else has carried the closed group to since", async () => {
  scene({ a: { x: 0, y: 0 } }, { g: [-12, -42, 224, 154] });
  closeGroup(E, "g");
  await settle();
  receive(E, stamp({ ...groupOf(E, "g")!, x: 988, y: -42 }));
  ops.savePositions(E, { a: { x: 1000, y: 0 } });
  await undo();
  await settle();
  expect(groupOf(E, "g")).toMatchObject({ x: 988, y: -42, folded: false });
  expect(where().a).toEqual({ x: 1000, y: 0 });
});

it("takes out only its own card when a drop on a closed group is undone", async () => {
  scene({ a: { x: 0, y: 0 }, mine: { x: 900, y: 0 }, theirs: { x: 1500, y: 0 } }, { g: [-12, -42, 224, 154] });
  closeGroup(E, "g");
  await settle();
  putInClosed(E, "g", { mine: { x: 900, y: 0 } });
  await settle();
  expect(seen()).toEqual(["theirs"]);
  receive(E, stamp({ ...groupOf(E, "g")!, members: ["a", "mine", "theirs"] }));
  await undo();
  await settle();
  expect(where().mine).toEqual({ x: 900, y: 0 });
  expect(server.get("g")!.members!.toSorted()).toEqual(["a", "theirs"]);
});

it("still undoes the steps from before a group was deleted and brought back", async () => {
  scene({ a: { x: 0, y: 0 }, b: { x: 400, y: 0 } }, { old: [-12, -42, 224, 154] }); // an id of its own: what came after it is remembered
  closeGroup(E, "old");
  await settle();
  void dissolve(E, "old");
  await settle();
  expect(server.size).toBe(0);
  await undo(); // back, with a new id, and closed
  await settle();
  expect(seen()).toEqual(["b"]);
  await undo();
  await settle();
  expect(seen()).toEqual(["a", "b"]);
  expect([...server.values()].map((g) => g.folded)).toEqual([false]);
});

it("neither misses what someone else saved while a save was on its way, nor lets an older answer win", async () => {
  nested();
  let answer!: (g: Group) => void;
  update.mockImplementationOnce(() => new Promise((r) => (answer = r)));
  const saved = saveGroup(E, "inner", { color: "#111111" });
  await settle();
  const ours = stamp({ ...groupOf(E, "inner")! });
  receive(E, stamp({ ...ours, title: "Theirs" }));
  expect(groupOf(E, "inner")!.title).toBe("inner"); // not under the hands of who is editing
  answer(ours);
  await saved;
  expect(groupOf(E, "inner")).toMatchObject({ title: "Theirs", color: "#111111" });
});

it("does not bring back a group that was deleted while it was being saved", async () => {
  nested();
  closeGroup(E, "inner");
  void dissolve(E, "inner");
  await settle();
  expect(groupOf(E, "inner")).toBeUndefined();
  expect([...server.keys()]).toEqual(["outer"]);
});

it("shows the cards again when closing could not be saved, and for whoever may only look it stays closed", async () => {
  const refuse = (status: number) => update.mockImplementation(async () => Promise.reject(new ApiError(status, "No")));
  nested();
  refuse(500);
  closeGroup(E, "inner");
  void saveGroup(E, "inner", { color: "#111111" } satisfies GroupPatch); // the second one fails too, and must not keep the first
  await settle();
  expect(groupOf(E, "inner")!.folded).toBeFalsy();
  expect(groupOf(E, "inner")!.color).toBeUndefined();
  refuse(403);
  closeGroup(E, "inner");
  await settle();
  expect(seen()).toEqual(["b", "x"]);
});

it("sends the other groups' places also when one of them is gone", async () => {
  nested();
  const { moveGroups } = await import("./groups");
  const to: Record<string, GroupRect> = { inner: { x: 1, y: 1, w: 224, h: 154 }, outer: { x: 2, y: 2, w: 636, h: 208 } };
  moveGroups(E, to);
  void dissolve(E, "inner");
  await settle();
  moveGroups(E, to); // as an undo of a step from before would
  await settle();
  expect(server.get("outer")).toMatchObject({ x: 2, y: 2 });
});

it("never hides two groups in each other, as two people closing them at once could make it", () => {
  const box = (id: string, members: string[]): Group => ({ id, title: "", x: 0, y: 0, w: 10, h: 10, folded: true, members });
  scene({ a: { x: 0, y: 0 } }, {});
  queryClient.setQueryData<Group[]>(gk(E), [box("g1", ["g2", "a"]), box("g2", ["g1", "a"]), box("g3", ["g1"])]);
  expect(seenGroups(E).length).toBeGreaterThan(0);
  expect(seen()).toEqual([]);
});
