// Bulk actions (bulk.*) on the canvas selection: one request for all of them
// (POST /v1/environments/{id}/bulk) with per-resource results. Used by the
// multi-select context menu and the selection panel; palette too.
import { Power, RefreshCw, RotateCcw, Trash2 } from "lucide-react";
import { registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { heldByGroup, isPart } from "@/data/ha/parts";
import type { BulkAction } from "./logic";
import { runBulk } from "./ops";

const need = (c: ActionCtx) => (!c.envId ? "Open a project first" : c.targets.length < 2 ? "Select two or more services" : false);

/** What a high-availability group refuses (D360): stopping any of it, and deleting a part without its database. */
const held = (c: ActionCtx, action: BulkAction) => {
  if (action !== "stop" && action !== "delete") return false;
  const all = queryClient.getQueryData<EnvironmentView>(qk.env(c.envId ?? ""))?.resources ?? [];
  const r = all.find((x) => c.targets.includes(x.id) && (action === "delete" ? isPart(x) && !c.targets.includes(x.ha!.of) : x.ha));
  return r ? `${r.name}: ${heldByGroup(r, all)}` : false;
};

const make = (action: BulkAction, title: string, icon: Action["icon"], danger = false): Action => ({
  id: `bulk.${action}`,
  title: (c) => title.replace("#", String(c.targets.length)),
  group: "Selection",
  icon,
  danger,
  keywords: ["bulk", "all", "selected", "selection"],
  when: (c) => c.targets.length > 1,
  disabled: (c) => need(c) || held(c, action),
  run: (c) => runBulk(c.envId ?? "", action, c.targets),
});

registerActions([
  make("redeploy", "Redeploy all #", RefreshCw),
  make("restart", "Restart all #", RotateCcw),
  make("stop", "Stop all #…", Power, true),
  make("delete", "Delete #…", Trash2, true),
]);
