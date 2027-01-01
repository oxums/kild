// The service node's observability entries (canvas/menus.ts nodeMenu).
import { actionItem } from "@/actions/registry";
import { getAppContext } from "@/app/context";
import type { MenuEntry } from "@/ui/menu-types";
import { hasWorkflows } from "@/workflows/actions";

export function obsMenu(id: string): MenuEntry[] {
  const t = { targets: [id] };
  return [actionItem("service.traces", t), ...(hasWorkflows(getAppContext().envId, id) ? [actionItem("service.workflows", t)] : []), actionItem("service.dashboard", t), actionItem("service.newMonitor", t), actionItem("service.copyOtel", t)];
}
