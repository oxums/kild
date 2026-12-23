// Settings › Imports: the way into the import dialog (also reachable from the API).
import { Download } from "lucide-react";
import { useState } from "react";
import { Button } from "@/ui/button";
import { ImportDialog } from "./ImportDialog";

export function ImportsCard() {
  const [open, setOpen] = useState(false);
  return (
    <div className="flex items-center justify-between gap-3 px-4 py-3.5">
      <p className="text-xs text-fg-muted">Bring a Railway, Heroku or CapRover project or a Spin app over: preview what it becomes and what can't be mapped, then stage it in a draft.</p>
      <Button size="sm" icon={Download} onClick={() => setOpen(true)}>
        Import a project…
      </Button>
      <ImportDialog open={open} onOpenChange={setOpen} />
    </div>
  );
}
