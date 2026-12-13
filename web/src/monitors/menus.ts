// The service node's observability entries (canvas/menus.ts nodeMenu).
import { actionItem } from "@/actions/registry";
import type { MenuEntry } from "@/ui/menu-types";

export function obsMenu(id: string): MenuEntry[] {
  const t = { targets: [id] };
  return [actionItem("service.traces", t), actionItem("service.dashboard", t), actionItem("service.newMonitor", t), actionItem("service.copyOtel", t)];
}
