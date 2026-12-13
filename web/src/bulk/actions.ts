// Bulk actions (bulk.*) on the canvas selection: one request for all of them
// (POST /v1/environments/{id}/bulk) with per-resource results. Used by the
// multi-select context menu and the selection panel; palette too.
import { Power, RefreshCw, RotateCcw, Trash2 } from "lucide-react";
import { registerActions, type Action, type ActionCtx } from "@/actions/registry";
import type { BulkAction } from "./logic";
import { runBulk } from "./ops";

const need = (c: ActionCtx) => (!c.envId ? "Open a project first" : c.targets.length < 2 ? "Select two or more services" : false);

const make = (action: BulkAction, title: string, icon: Action["icon"], danger = false): Action => ({
  id: `bulk.${action}`,
  title: (c) => title.replace("#", String(c.targets.length)),
  group: "Selection",
  icon,
  danger,
  keywords: ["bulk", "all", "selected", "selection"],
  when: (c) => c.targets.length > 1,
  disabled: need,
  run: (c) => runBulk(c.envId ?? "", action, c.targets),
});

registerActions([
  make("redeploy", "Redeploy all #", RefreshCw),
  make("restart", "Restart all #", RotateCcw),
  make("stop", "Stop all #…", Power, true),
  make("delete", "Delete #…", Trash2, true),
]);
