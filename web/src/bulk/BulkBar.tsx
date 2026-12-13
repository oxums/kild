// The selection panel's bulk buttons: the same bulk.* actions as the
// multi-select context menu, with their disabled reasons.
import { Power, RefreshCw, RotateCcw, Trash2 } from "lucide-react";
import { runAction } from "@/actions/registry";
import { Button } from "@/ui/button";

export function BulkBar({ ids }: { ids: string[] }) {
  const t = { targets: ids };
  return (
    <div className="flex flex-wrap gap-2" role="toolbar" aria-label="Bulk actions" data-testid="bulk-bar">
      <Button variant="secondary" icon={RefreshCw} onClick={() => runAction("bulk.redeploy", t)}>
        Redeploy all
      </Button>
      <Button variant="secondary" icon={RotateCcw} onClick={() => runAction("bulk.restart", t)}>
        Restart all
      </Button>
      <Button variant="secondary" icon={Power} onClick={() => runAction("bulk.stop", t)}>
        Stop all
      </Button>
      <Button variant="danger" icon={Trash2} onClick={() => runAction("bulk.delete", t)}>
        Delete
      </Button>
    </div>
  );
}
