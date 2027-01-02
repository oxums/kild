// Canvas groups over REST (core/api/ops_groups.go, D152): list, create, edit,
// move several, delete. Groups belong to the project, like notes and node
// positions; live changes arrive as group.updated / group.deleted on
// env.<id>. ?mock=1 uses canvas/groups-mock.ts.
import type { Icon } from "@/api/types";
import * as sdk from "@/gen/api/sdk.gen";
import type { CreateGroupData, UpdateGroupData } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export interface Group {
  id: string;
  x: number;
  y: number;
  w: number;
  h: number;
  title: string;
  /** Empty kind: no icon. */
  icon?: Icon;
  /** "#rrggbb"; empty: the first colour of ui.canvas.group.colors. */
  color?: string;
  /** Closed to a small folder at x, y (folding.ts); w and h stay the size it opens to. */
  folded?: boolean;
  /** Closed only: the services, notes and groups in it. */
  members?: string[];
  createdBy?: string;
  updatedBy?: string;
  updatedAt?: string;
}

export type GroupRect = { x: number; y: number; w?: number; h?: number };
export type GroupInput = Pick<Group, "x" | "y" | "w" | "h"> & Partial<Pick<Group, "title" | "icon" | "color" | "folded" | "members">>;
/** `icon: {}` removes the icon. */
export type GroupPatch = Partial<Pick<Group, "x" | "y" | "w" | "h" | "title" | "color" | "folded" | "members">> & { icon?: Icon | Record<string, never> };

export interface GroupsApi {
  list(envId: string): Promise<Group[]>;
  create(envId: string, input: GroupInput): Promise<Group>;
  update(envId: string, id: string, patch: GroupPatch): Promise<Group>;
  /** Moves (and resizes) several groups in one transaction. */
  move(envId: string, rects: Record<string, GroupRect>): Promise<void>;
  remove(envId: string, id: string): Promise<void>;
}

const live: GroupsApi = {
  list: async (env) => arr((await sdk.listGroups({ ...o, path: { id: env } })).data.items as Group[] | null),
  create: async (env, body) => (await sdk.createGroup({ ...o, path: { id: env }, body: body as CreateGroupData["body"] })).data as Group,
  update: async (env, id, body) => (await sdk.updateGroup({ ...o, path: { id: env, groupId: id }, body: body as UpdateGroupData["body"] })).data as Group,
  move: async (env, groups) => void (await sdk.moveGroups({ ...o, path: { id: env }, body: { groups } })),
  remove: async (env, id) => void (await sdk.deleteGroup({ ...o, path: { id: env, groupId: id } })),
};

const b = backendOf<GroupsApi>(live, () => import("./groups-mock").then((m) => m.mockGroups()));
export const groupsApi = b.api;
/** Tests: replace the backend. */
export const setGroupsApi = b.setOverride;
