// The component index in the command palette (nav.componentIndex, D362).
// Imported once by shell/actions.ts; the page loads lazily.
import { PackageSearch } from "lucide-react";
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
    id: "nav.componentIndex",
    title: "Browse components",
    group: "Navigate",
    icon: PackageSearch,
    keywords: ["index", "marketplace", "store", "plugins", "extensions", "install", "packages", "catalog", "ingress", "egress", "dns"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/components/browse" }),
  },
  {
    id: "components.updates",
    title: "Show component updates",
    group: "Components",
    icon: PackageSearch,
    keywords: ["index", "upgrade", "new version"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/components/browse", search: { view: "updates" } }),
  },
]);
