// Update actions for the command palette. Imported once by shell/actions.ts.
import { Download, RefreshCw, Undo2 } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { toast } from "@/ui/toast";
import { updates } from "./api";
import type { UpdateStatus } from "./types";

const admin = () => {
  const role = queryClient.getQueryData<Session | null>(qk.session)?.user.role;
  return role === "owner" || role === "admin" ? false : "Only instance admins can update Kild";
};
const open = () => void router.navigate({ to: "/settings", search: { section: "update" } });

registerActions([
  {
    id: "update.check",
    title: "Check for Kild updates",
    group: "Kild",
    icon: RefreshCw,
    keywords: ["update", "upgrade", "version", "release", "new"],
    disabled: admin,
    run: async () => {
      const s = await updates.check().catch((e: unknown) => {
        toast({ tone: "danger", title: "Couldn't check for updates", description: e instanceof Error ? e.message : String(e) });
        return undefined;
      });
      if (!s) return;
      queryClient.setQueryData<UpdateStatus>(["update"], s);
      if (s.available && s.latest) toast({ title: `Kild ${s.latest.version} is available`, tone: "info", action: { label: "Review", onClick: open } });
      else toast({ title: `Kild ${s.current} is up to date`, tone: "success" });
    },
  },
  { id: "update.open", title: "Install a Kild update…", group: "Kild", icon: Download, keywords: ["update", "upgrade", "install"], disabled: admin, run: open },
  { id: "update.rollback", title: "Roll back the last Kild update…", group: "Kild", icon: Undo2, keywords: ["update", "downgrade", "revert"], disabled: admin, run: open },
]);
