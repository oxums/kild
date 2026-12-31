// One build cache for all projects of a workspace (cache.share_projects, D471): the
// switch of the whole server, or of one project, with what it means in one line.
import { MoreHorizontal, Users } from "lucide-react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { Switch } from "@/ui/switch";
import { IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Tip } from "@/ui/tooltip";
import { useResolvedSetting } from "@/settings/store";
import { shareMenu } from "./menus";
import { SHARE, setSharing } from "./ops";
import { useToolCaches } from "./queries";
import type { ToolCachesView } from "./types";

export const shareCost = "Who can deploy in one of them can read and change what the others' builds cached.";

export function ShareRow({ project, v, className }: { project: string; v: Pick<ToolCachesView, "sharing" | "sharingOff" | "sharedBytes" | "sharedQuotaBytes">; className?: string }) {
  const above = v.sharingOff && v.sharingOff !== "project" ? v.sharingOff : false;
  const menu = useContextMenu(() => shareMenu(project, v));
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; the switch is the same action
    <div className={cn("group flex min-h-13 items-center gap-3 px-4 py-2", className)} onContextMenu={menu}>
      <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
        <Users size={15} strokeWidth={2} />
      </span>
      <div className="min-w-0 flex-1">
        <div className="text-[13px] text-fg">Share with other projects</div>
        <div className="text-2xs text-pretty text-fg-subtle">
          {above ? `Off for the whole ${above}, so no project shares.` : v.sharing || v.sharingOff ? shareCost : "This project keeps its cache in another place than the workspace, so it shares nothing."}
        </div>
      </div>
      {v.sharing && v.sharedBytes > 0 && (
        <Tip content={`All projects together${v.sharedQuotaBytes ? `, of at most ${bytes(v.sharedQuotaBytes)} (cache.share_max_bytes)` : ""}. It counts against no project.`}>
          <span className="w-20 shrink-0 max-[500px]:hidden text-right font-mono text-xs text-fg-muted tabular">{bytes(v.sharedBytes)}</span>
        </Tip>
      )}
      <Switch checked={v.sharing} disabled={!!above || (!v.sharing && !v.sharingOff)} onCheckedChange={(on) => void setSharing(project, on)} aria-label="Share with other projects" />
      <span className="flex w-7 justify-end opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100 max-[800px]:opacity-100">
        <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, shareMenu(project, v))} />
      </span>
    </div>
  );
}

/** Under Rules: the server's switch, or the project's when one is picked. */
export function ShareCard({ project, editable, className }: { project: string; editable: boolean; className?: string }) {
  const v = useToolCaches(project).data;
  const r = useResolvedSetting(SHARE);
  const on = r?.value !== false;
  if (project) return v?.enabled && v.available ? <section className={className} aria-label="Sharing"><ShareRow project={project} v={v} /></section> : null;
  return (
    <section className={cn("flex items-center gap-3 px-4 py-3", className)} aria-label="Sharing">
      <div className="min-w-0 flex-1">
        <h2 className="text-[13px] text-fg">One tool cache for all projects of a workspace</h2>
        <p className="text-2xs text-pretty text-fg-subtle">
          {shareCost}
        </p>
      </div>
      <Switch checked={on} disabled={!editable || !!r?.locked} onCheckedChange={(x) => void setSharing("", x)} aria-label="One tool cache for all projects of a workspace" />
    </section>
  );
}
