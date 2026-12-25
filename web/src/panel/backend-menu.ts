// The service card's "Container backend ›" submenu (D136): Default and every
// container backend instance, the current one checked, unusable ones disabled
// with the reason. Picking stages the binding, as Settings › Deploy does.
// Built at open time from the cache; the first open fetches the choices and
// rebuilds the open menu when they arrive.
import { HardDrive, Layers, Settings, SquareTerminal } from "lucide-react";
import { backendsQuery, qk } from "@/api/queries";
import type { BackendChoices } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf } from "@/canvas/ops";
import { refreshContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { backendIcon, confirmBackend, confirmDriver } from "./BackendPicker";
import { backendRows, DEFAULT, driverRows, type BackendRow } from "./backend-logic";
import { copyText } from "./CopyButton";
import { stage } from "./ops";

export function backendMenu(envId: string, id: string): MenuEntry[] {
  const r = resourceOf(envId, id);
  if (!r || !(r.kind === "service" || r.kind === "database" || r.kind === "cron")) return [];
  const c = queryClient.getQueryData<BackendChoices>(qk.backends(id));
  if (!c) void queryClient.prefetchQuery(backendsQuery(id)).then(refreshContextMenu);
  const cur = r.bindings?.backend || DEFAULT;
  const pick = async (v: string) => {
    if (v === cur || !(await confirmBackend(c, v))) return;
    await stage(envId, id, { bindings: { backend: v === DEFAULT ? null : v } }, "container backend");
  };
  const settings: MenuEntry = { kind: "item", label: "More in Settings…", icon: Settings, onSelect: () => canvasHandle.get()?.openResource(id, "settings") };
  const cmd = c?.kubectl;
  const kubectl: MenuEntry[] = cmd
    ? [{ kind: "item", label: "Open in kubectl", icon: SquareTerminal, onSelect: () => void copyText(cmd, "the command").then((ok) => ok && toast({ title: "Command copied", description: cmd })) }]
    : [];
  const rows: MenuEntry[] = c
    ? backendRows(c, cur === DEFAULT ? "" : cur).map(
        (row): MenuEntry => ({
          kind: "item",
          label: row.label,
          icon: row.value === DEFAULT && !row.component ? Layers : backendIcon(row.component),
          checked: row.value === cur,
          disabled: row.disabled ? row.description : false,
          onSelect: () => void pick(row.value),
        }),
      )
    : [{ kind: "item", label: "Loading backends…", disabled: "Fetching the backends this can run on.", onSelect: () => {} }];
  const driver = r.bindings?.volumeDriver || DEFAULT;
  const drivers = c && r.volumes.length ? driverRows(c, cur, driver === DEFAULT ? "" : driver) : [];
  const pickDriver = async (row: BackendRow) => {
    if (row.value === driver || !(await confirmDriver(row))) return;
    await stage(envId, id, { bindings: { volumeDriver: row.value === DEFAULT ? null : row.value } }, "volume driver");
  };
  const volumes: MenuEntry[] =
    drivers.length > 1
      ? [
          {
            kind: "submenu",
            label: "Volume driver",
            icon: HardDrive,
            items: [
              ...drivers.map((row): MenuEntry => ({ kind: "item", label: row.label, icon: HardDrive, checked: row.value === driver, disabled: row.disabled ? row.description : false, onSelect: () => void pickDriver(row) })),
              { kind: "separator" },
              settings,
            ],
          },
        ]
      : [];
  return [{ kind: "submenu", label: "Container backend", icon: backendIcon(c?.options.find((o) => o.id === (cur === DEFAULT ? c.default.id : cur))?.component), items: [...rows, { kind: "separator" }, ...kubectl, settings] }, ...volumes];
}
