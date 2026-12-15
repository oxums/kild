// The canvas service menu's Maintenance entries: switch it on or off, and open
// the service past the maintenance page as a team member (D66). Opening the
// menu refreshes the cached state, so the palette and the next menu know it.
import { Construction } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { resourceOf } from "@/canvas/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { routerApi } from "./api";
import { maintenanceKey } from "./teamLink";

/** A Maintenance submenu for a canvas service; empty for anything else. */
export function maintenanceMenu(envId: string, id: string): MenuEntry[] {
  if (resourceOf(envId, id)?.kind !== "service") return [];
  void queryClient.prefetchQuery({ queryKey: maintenanceKey(id), queryFn: () => routerApi.maintenance(id) });
  const t = { targets: [id], envId };
  return [{ kind: "submenu", label: "Maintenance", icon: Construction, items: [actionItem("service.maintenance", t), actionItem("service.maintenanceOpen", t)] }];
}
