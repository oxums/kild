import { RotateCw, Trash2, X } from "lucide-react";
import { runAction } from "@/actions/registry";
import { useEnvironmentView } from "@/api/queries";
import { Button, IconButton } from "@/ui/button";
import { StatusDot } from "@/ui/status";
import { ResourceIcon } from "@/panel/ResourceIcon";

/** Shown when several nodes are selected: what is selected and bulk actions. */
export function SelectionPanel({ envId, ids, onClear }: { envId: string; ids: string[]; onClear(): void }) {
  const { data } = useEnvironmentView(envId);
  const picked = data?.resources.filter((r) => ids.includes(r.id)) ?? [];
  return (
    <div className="flex h-full flex-col gap-4 pt-4">
      <div className="flex items-center justify-between">
        <h2 className="font-display text-2xl font-semibold">{ids.length} selected</h2>
        <IconButton icon={X} label="Clear selection" shortcut={["escape"]} variant="ghost" onClick={onClear} />
      </div>
      <ul className="flex flex-col gap-1">
        {picked.map((r) => (
          <li key={r.id} className="flex h-9 items-center gap-2.5 rounded-md bg-surface px-3">
            <ResourceIcon icon={r.icon} name={r.name} />
            <span className="min-w-0 flex-1 truncate">{r.name}</span>
            <StatusDot state={r.status?.state ?? "unknown"} />
          </li>
        ))}
      </ul>
      <div className="flex flex-wrap gap-2">
        <Button variant="secondary" icon={RotateCw} onClick={() => runAction("service.redeploy", { targets: ids })}>
          Redeploy all
        </Button>
        <Button variant="secondary" onClick={() => runAction("service.restart", { targets: ids })}>
          Restart all
        </Button>
        <Button variant="danger" icon={Trash2} onClick={() => runAction("service.delete", { targets: ids })}>
          Delete
        </Button>
      </div>
    </div>
  );
}
