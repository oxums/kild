// Node actions for the command palette (nav.nodes, nodes.add; D350). Imported
// once by shell/actions.ts; the page loads lazily.
import { Plus, Server } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";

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
]);
