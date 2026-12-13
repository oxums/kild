// The file browser in a wide side sheet, over whatever is open.
import { FolderOpen } from "lucide-react";
import { Sheet } from "@/ui/dialog";
import { FileBrowser } from "./FileBrowser";
import type { BrowserRequest } from "./store";

export function FileBrowserSheet({ req, open, onClose }: { req: BrowserRequest; open: boolean; onClose(): void }) {
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      className="w-[min(920px,calc(100vw-16px))]"
      title={
        <span className="flex items-center gap-2">
          <FolderOpen size={18} className="text-fg-muted" />
          Files of {req.name}
        </span>
      }
      description="Changes apply at once; nothing is staged."
    >
      <div className="h-full min-h-[420px]">
        <FileBrowser resourceId={req.resourceId} initialPath={req.path} label={req.name} />
      </div>
    </Sheet>
  );
}
