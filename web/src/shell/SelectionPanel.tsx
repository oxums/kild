import { X } from "lucide-react";
import { useEnvironmentView } from "@/api/queries";
import { BulkBar } from "@/bulk/BulkBar";
import { nodeMenu, volumeMenu } from "@/canvas/menus";
import { IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { StatusDot } from "@/ui/status";
import { ResourceIcon } from "@/panel/ResourceIcon";

/** Shown when several nodes are selected: what is selected and bulk actions. */
export function SelectionPanel({ envId, ids, onClear }: { envId: string; ids: string[]; onClear(): void }) {
  const { data } = useEnvironmentView(envId);
  const picked = data?.resources.filter((r) => ids.includes(r.id)) ?? [];
  // Attached volumes are tabs under their service, not resources of the view (D46).
  const volumes = data?.resources.flatMap((r) => r.volumes.filter((v) => ids.includes(v.id)).map((v) => ({ v, owner: r.name }))) ?? [];
  return (
    <div className="flex h-full flex-col gap-4 pt-4">
      <div className="flex items-center justify-between">
        <h2 className="font-display text-2xl font-semibold">{ids.length} selected</h2>
        <IconButton icon={X} label="Clear selection" shortcut={["escape"]} variant="ghost" onClick={onClear} />
      </div>
      <ul className="flex flex-col gap-1">
        {picked.map((r) => (
          // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu is a shortcut: the same is on the canvas and in the palette
          <li key={r.id} onContextMenu={(e) => openContextMenu(e, () => nodeMenu(envId, r.id))} className="flex h-9 items-center gap-2.5 rounded-md bg-surface px-3">
            <ResourceIcon icon={r.icon} name={r.name} />
            <span className="min-w-0 flex-1 truncate">{r.name}</span>
            <StatusDot state={r.status?.state ?? "unknown"} />
          </li>
        ))}
        {volumes.map(({ v, owner }) => (
          // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu is a shortcut: the same is on the canvas and in the palette
          <li key={v.id} onContextMenu={(e) => openContextMenu(e, () => volumeMenu(v.id))} className="flex h-9 items-center gap-2.5 rounded-md bg-surface px-3">
            <ResourceIcon icon={{ kind: "lucide", value: "hard-drive" }} name={v.name} />
            <span className="min-w-0 flex-1 truncate">{v.name}</span>
            <span className="shrink-0 truncate text-xs text-fg-subtle">on {owner}</span>
          </li>
        ))}
      </ul>
      <BulkBar ids={ids} />
    </div>
  );
}
