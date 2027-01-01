// Node actions for the command palette (nav.nodes, nodes.add; D350). Imported
// once by shell/actions.ts; the page loads lazily.
import { Cpu, Hammer, MemoryStick, Plus, Server, Waypoints } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import type { Node, NodeList } from "./api";
import { nk } from "./queries";

/** The joined machine whose page is open. */
function openedNode(): Node | undefined {
  const { pathname, search } = router.state.location;
  const at = pathname === "/settings/nodes" ? search.node : undefined;
  return at ? queryClient.getQueryData<NodeList>(nk.list)?.nodes.find((n) => (n.id === at || n.name === at) && !n.server) : undefined;
}

/** The node whose page is open, where it could connect over Tailscale and does not (D463). */
function couldTailscale(): Node | undefined {
  const n = openedNode();
  return n && n.via !== "tailscale" && queryClient.getQueryData<NodeList>(nk.list)?.listener.ways.some((w) => w.via === "tailscale") ? n : undefined;
}

const adminsOnly = () => {
  const role = queryClient.getQueryData<Session | null>(qk.session)?.user.role;
  return role === "owner" || role === "admin" ? false : "Only instance admins can do this";
};

registerActions([
  {
    id: "nav.nodes",
    title: "Open nodes",
    group: "Navigate",
    icon: Server,
    keywords: ["machines", "servers", "cluster", "drain", "cordon", "agent", "second server"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/nodes" }),
  },
  {
    id: "nodes.add",
    title: "Add a node",
    group: "Nodes",
    icon: Plus,
    keywords: ["machine", "server", "join", "cluster", "second"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/nodes", search: { add: true } }),
  },
  {
    id: "nodes.tailscale",
    title: () => `Connect ${couldTailscale()?.name ?? "this node"} over Tailscale`,
    group: "Nodes",
    icon: Waypoints,
    keywords: ["tailnet", "vpn", "wireguard", "connection", "tcp", "http"],
    when: () => !!couldTailscale(),
    run: async () => {
      const n = couldTailscale();
      if (n) await (await import("./ops")).setVia(n, "tailscale").catch(() => {}); // it said why
    },
  },
  {
    id: "nodes.builds",
    title: "Choose which machines build images",
    group: "Nodes",
    icon: Hammer,
    keywords: ["build server", "builder", "build machine", "role", "builds only", "docker build", "railpack", "nixpacks", "slow build", "faster builds"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/nodes" }),
  },
  {
    id: "nodes.swap",
    title: () => `Manage swap of ${openedNode()?.name ?? "the server"}`,
    group: "Nodes",
    icon: MemoryStick,
    keywords: ["memory", "ram", "swapfile", "zram", "swappiness", "out of memory", "oom", "sleep"],
    disabled: adminsOnly,
    run: () => {
      const n = openedNode();
      void router.navigate({ to: "/settings/nodes", search: { ...(n && { node: n.id }), swap: n?.id ?? "server" } });
    },
  },
  {
    id: "nodes.emulation",
    title: "Run images of other processors",
    group: "Nodes",
    icon: Cpu,
    keywords: ["emulation", "emulator", "qemu", "binfmt", "arm64", "aarch64", "amd64", "x86-64", "riscv64", "architecture", "platform"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/nodes", search: { node: "server" } }),
  },
]);
