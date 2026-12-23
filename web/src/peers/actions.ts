// Instance actions for the command palette (nav.instances, instances.add;
// D377). Imported once by shell/actions.ts; the page loads lazily.
import { Layers, Plus } from "lucide-react";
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
    id: "nav.instances",
    title: "Open instances",
    group: "Navigate",
    icon: Layers,
    keywords: ["other kild", "servers", "peers", "all my kilds", "alerts everywhere", "update all", "fleet"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/instances" }),
  },
  {
    id: "instances.add",
    title: "Add an instance",
    group: "Instances",
    icon: Plus,
    keywords: ["peer", "another kild", "connect", "second", "watch"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/instances", search: { add: true } }),
  },
]);
