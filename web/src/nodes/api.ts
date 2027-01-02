// The nodes REST seam (core/api/ops_nodes.go, D350): the machines of this Kild,
// the commands that add one, and what an admin does to one. Instance admins
// only. Live: node.changed on the "nodes" topic says when to read again, and
// mesh.changed the same for the network between them (core/api/ops_mesh.go, D353).
// ?mock=1 uses ./mock.ts, loaded on first use.
import * as sdk from "@/gen/api/sdk.gen";
import type { Blocked, CarriedPort, Emulator, HostMemoryView, JoinToken, Listener, MachineEmulation, MeshMember, Move, Node, NodeJoin, NodeList, NodesCheck, NodesStep, NodesUsage, Option, Overview, OwnAddress, Path, Renumbering, SwapArea, SwapFileView, SwapService, SwapState, TailnetMachine, Work } from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { Blocked, CarriedPort, Emulator, HostMemoryView, JoinToken, Listener, MachineEmulation, MeshMember, Node, NodeJoin, NodeList, NodesCheck, NodesStep, NodesUsage, OwnAddress, Renumbering, SwapArea, SwapFileView, SwapService, SwapState, TailnetMachine, Work };
export type { Move as MeshMove, Overview as MeshOverview, Path as MeshPath };
export type NodeState = Node["state"];
/** How a machine connects (D426, D463). */
export type Via = Listener["via"];
/** What a machine is for (D413): running services, building images, or both. */
export type Role = NonNullable<JoinToken["role"]>;
type Arch = Emulator["architecture"];
/** A machine in a picker: also what people who are no admins see of it. */
export type NodeOption = Option;
/** The server's own machine: always first, never joined. */
export const SERVER = "server";

export interface WayTo {
  via: Via;
  /** For TCP: an address of this server that the machine reaches directly. */
  server: string;
  /** Use it for the next nodes too (cluster.advertise). */
  keep: boolean;
}

export interface NodesApi {
  list(): Promise<NodeList>;
  /** Makes a command that adds a machine; its token is only in this answer. via: missing, the way this Kild prefers. role: missing with replace, which keeps the old one. */
  join(body: { name?: string; replace?: string; role?: Role; /** For Tailscale: the command also brings the machine onto the tailnet (D464). */ signIn?: boolean } & Partial<WayTo>): Promise<NodeJoin>;
  /** How far a command got: nodeId once a machine used it. */
  joinToken(id: string): Promise<JoinToken>;
  revoke(id: string): Promise<void>;
  /** For a machine that ran it and does not get through: it goes on over HTTP, or waits for its own way again. */
  commandVia(id: string, via: Via): Promise<JoinToken>;
  /** confirm: the person was told that people connect to public ports there by a name that goes. */
  rename(id: string, name: string, confirm?: boolean): Promise<Node>;
  /** What placement and visitors need to know about it (D356), which ports may open there (D436), how it connects, and who manages its swap (D408). For the server's own machine only its region and its swap. confirm: the person was told which ports stop. */
  configure(id: string, to: { region?: string; addLabels?: string[]; removeLabels?: string[]; swap?: "kild" | "system" | "default"; public?: boolean; publicAddresses?: string[]; carriesPorts?: boolean; portName?: string; confirm?: boolean } & Partial<WayTo>): Promise<Node>;
  /** What it is for. confirm: the person was told what that means; without it the server refuses what somebody has to know first, and says it (428). */
  setRole(id: string, role: Role, confirm: boolean): Promise<Node>;
  /**
   * delete: its work first, which needs the node connected; leave: nothing there
   * is stopped. Always what the person confirmed. Answers what may still run there.
   */
  remove(id: string, name: string, work: "delete" | "leave"): Promise<string>;
  /** on: no new work there. Off also ends a drain. */
  cordon(id: string, on: boolean): Promise<Node>;
  drain(id: string, how: "start" | "force" | "cancel"): Promise<Node>;
  check(id: string): Promise<Node>;
  update(id: string): Promise<Node>;
  /** Which project and environment a sandbox is in: Work does not say, and its page needs both. */
  sandboxHome(id: string): Promise<{ projectId: string; environmentId: string }>;
  /** The network between the machines. node: only that one's paths. */
  mesh(node?: string): Promise<Overview>;
  /** Both ends try each other now. Answers when they hear each other, or after mesh.test.timeout. */
  testPath(a: string, b: string): Promise<Path>;
  /** relay: through the server, even when the direct way works. */
  relayPath(a: string, b: string, relay: boolean): Promise<Path>;
  /** New address ranges for environments whose own is no good. Always what the person confirmed. */
  renumber(): Promise<Renumbering>;
  /** Its memory and swap, who has how much there, and what Kild makes of it. */
  memory(id: string): Promise<HostMemoryView>;
  /** Starts making a swap file there, turns on one that is off, or keeps one that is being taken away (D475). */
  addSwapFile(id: string, sizeBytes?: number): Promise<SwapFileView>;
  /** Starts taking away the one that Kild made. */
  removeSwapFile(id: string): Promise<SwapFileView>;
  /** Which other processors' images each machine runs (core/api/ops_emulation.go, D391). */
  emulation(node?: string): Promise<MachineEmulation[]>;
  /** Starts turning it on: its state is installing until that is done. */
  emulate(node: string, architecture: string): Promise<void>;
  /** confirm: the person was shown the services that stop working. */
  stopEmulating(node: string, architecture: string, confirm: boolean): Promise<MachineEmulation>;
}

const live: NodesApi = {
  list: async () => (await sdk.listNodes(o)).data,
  join: async (body) => (await sdk.createNodeJoinToken({ ...o, body })).data,
  joinToken: async (id) => (await sdk.getNodeJoinToken({ ...o, path: { id } })).data,
  revoke: async (id) => void (await sdk.revokeNodeJoinToken({ ...o, path: { id } })),
  commandVia: async (id, via) => (await sdk.updateNodeJoinToken({ ...o, path: { id }, body: { via } })).data,
  rename: async (id, name, confirm) => (await sdk.updateNodeSettings({ ...o, path: { id }, body: { name, confirm: confirm || undefined } })).data,
  configure: async (id, body) => (await sdk.updateNodeSettings({ ...o, path: { id }, body })).data,
  setRole: async (id, role, confirm) => (await sdk.setNodeRole({ ...o, path: { id }, body: { role }, query: { confirm: confirm || undefined } })).data,
  remove: async (id, name, work) => {
    const query = { confirm: name, work };
    return (await sdk.removeNode({ ...o, path: { id }, query })).data.left ?? "";
  },
  cordon: async (id, on) => (await (on ? sdk.cordonNode : sdk.uncordonNode)({ ...o, path: { id } })).data,
  drain: async (id, how) => (await sdk.drainNode({ ...o, path: { id }, query: how === "cancel" ? { cancel: true } : { confirm: true, force: how === "force" || undefined } })).data,
  check: async (id) => (await sdk.checkNode({ ...o, path: { id } })).data,
  update: async (id) => (await sdk.updateNode({ ...o, path: { id } })).data,
  sandboxHome: async (id) => (await sdk.getSandbox({ ...o, path: { id } })).data,
  mesh: async (node) => (await sdk.getMesh({ ...o, query: { node } })).data,
  testPath: async (a, b) => (await sdk.testMeshPath({ ...o, body: { a, b } })).data,
  relayPath: async (a, b, relay) => (await sdk.setMeshRelay({ ...o, body: { a, b, relay } })).data,
  renumber: async () => (await sdk.renumberNetwork({ ...o, query: { confirm: true } })).data,
  memory: async (id) => (await sdk.getHostMemory({ ...o, query: { node: id } })).data,
  addSwapFile: async (id, sizeBytes) => (await sdk.addSwapFile({ ...o, path: { id }, body: { sizeBytes } })).data,
  removeSwapFile: async (id) => (await sdk.removeSwapFile({ ...o, path: { id } })).data,
  emulation: async (node) => (await sdk.listEmulation({ ...o, query: { node } })).data.machines,
  emulate: async (id, architecture) => void (await sdk.turnOnEmulation({ ...o, path: { id, architecture: architecture as Arch } })),
  stopEmulating: async (id, architecture, confirm) => (await sdk.turnOffEmulation({ ...o, path: { id, architecture: architecture as Arch }, query: { confirm: confirm || undefined } })).data,
};

const b = backendOf<NodesApi>(live, () => import("./mock").then((m) => m.mockNodes()));
/** Use this, never `live` or the mock directly. */
export const nodesApi = b.api;
/** Tests: replace the backend. */
export const setNodesApi = b.setOverride;
