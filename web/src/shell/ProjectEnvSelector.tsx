import { useNavigate } from "@tanstack/react-router";
import { Copy, Lock, Plus } from "lucide-react";
import { useState } from "react";
import { actionCtx, actionItem, getAction } from "@/actions/registry";
import { useAppContext } from "@/app/context";
import { useProjects } from "@/api/queries";
import { environmentMention, mentionItem, projectMention } from "@/assistant/mention-menu";
import { ExportCodeDialog } from "@/iac/ExportCodeDialog";
import { IconPicker } from "@/panel/IconPicker";
import { copy } from "@/panel/ops";
import { useOnSignal } from "@/panel/panel-store";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useContextMenu } from "@/ui/context-menu";
import { Select } from "@/ui/select";
import { patchProject } from "./actions";
import { SwitcherList } from "./SwitcherList";
import { envOfProject, useSwitch } from "./switcher";

/** Project and environment, two dropdowns in one pill (docs/18-ui-design.md "Top bar"). */
export function ProjectEnvSelector() {
  const { data } = useProjects();
  const app = useAppContext();
  // While the keyboard moves through them, the one it will open.
  const ctx = useSwitch()?.to ?? app;
  const navigate = useNavigate();
  const projects = data?.projects ?? [];
  const envs = (data?.environments ?? []).filter(
    (e) => e.projectId === ctx.projectId,
  );
  const project = projects.find((p) => p.id === ctx.projectId);
  const env = envs.find((e) => e.id === ctx.envId);
  const [renaming, setRenaming] = useState<string | null>(null);
  const [picking, setPicking] = useState(false);
  useOnSignal("project.rename", () => project && setRenaming(project.name));
  useOnSignal("project.icon", () => project && setPicking(true));
  const [exporting, setExporting] = useState<{ id: string; name: string } | null>(null);
  useOnSignal("project.exportCode", () => project && setExporting({ id: project.id, name: project.name }));

  const commitRename = () => {
    const name = renaming?.trim();
    setRenaming(null);
    if (project && name && name !== project.name)
      void patchProject(project.id, { name });
  };

  const openProject = (projectId: string) => {
    if (projectId === "__new") return void navigate({ to: "/new" });
    const envId = envOfProject(data?.environments ?? [], projectId);
    if (envId)
      void navigate({
        to: "/p/$projectId/e/$envId",
        params: { projectId, envId },
      });
  };

  // Right-click fast paths, split by what was clicked: the project half or the environment
  // half. Every entry is also in the command palette.
  const menu = useContextMenu(() => [
    actionItem("project.new"),
    ...(project ? [mentionItem(projectMention(project.id, project.name))] : []),
    {
      kind: "item",
      label: "Copy project id",
      icon: Copy,
      disabled: ctx.projectId ? false : "Open a project first",
      onSelect: () => void copy(ctx.projectId!, "project id"),
    },
    actionItem("project.rename"),
    actionItem("project.icon"),
    actionItem("project.branching"),
    actionItem("project.exportCode"),
    { kind: "separator" },
    actionItem("project.delete"),
  ]);
  // Environment actions (src/envs/actions.ts).
  const envMenu = useContextMenu(() => [
    actionItem("env.new"),
    ...(env ? [mentionItem(environmentMention(env.id, env.name, env.projectId))] : []),
    actionItem("env.duplicate"),
    actionItem("env.sync"),
    actionItem("env.branch"),
    actionItem("previews.open"),
    actionItem("env.saveTemplate"),
    {
      kind: "item",
      label: "Copy environment id",
      icon: Copy,
      disabled: ctx.envId ? false : "Open an environment first",
      onSelect: () => void copy(ctx.envId!, "environment id"),
    },
    { kind: "separator" },
    actionItem("env.rename"),
    actionItem("env.protection"),
    actionItem("connect.open"),
    actionItem("env.requests"),
    actionItem("gates.open"),
    actionItem("gates.schedule"),
    { kind: "separator" },
    actionItem("env.history"),
    actionItem("env.points"),
    actionItem("env.point"),
    ...(getAction("env.undoTravel")?.when?.(actionCtx()) ? [actionItem("env.undoTravel")] : []),
    actionItem("env.lifetime"),
    actionItem("env.sleepSchedule"),
    actionItem("env.sleepNow"),
    actionItem("env.wakeNow"),
    { kind: "separator" },
    actionItem("env.delete"),
  ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is in the palette
    <div
      onContextMenu={menu}
      className="relative flex h-9 w-[400px] items-center rounded-xl bg-surface p-[3px] shadow-[0_0_0_1px_var(--color-line)]"
    >
      <SwitcherList projects={projects} environments={data?.environments ?? []} />
      <ExportCodeDialog project={exporting} onClose={() => setExporting(null)} />
      <IconPicker
        value={project?.icon}
        open={picking}
        onOpenChange={setPicking}
        nativeButton={false}
        onChange={(icon) =>
          project && icon && void patchProject(project.id, { icon })
        }
      >
        {/* The picker hangs from the project's icon; it opens from the menu or the palette. */}
        <span
          aria-hidden
          className="pointer-events-none absolute top-full left-3 size-0"
        />
      </IconPicker>
      {renaming !== null ? (
        <input
          // oxlint-disable-next-line jsx-a11y/no-autofocus -- opened on purpose by "Rename project"
          autoFocus
          aria-label="Project name"
          value={renaming}
          maxLength={100}
          spellCheck={false}
          onFocus={(e) => e.currentTarget.select()}
          onChange={(e) => setRenaming(e.target.value)}
          onBlur={commitRename}
          onKeyDown={(e) => {
            if (e.key === "Enter") e.currentTarget.blur();
            if (e.key === "Escape") setRenaming(null);
          }}
          className="k-ring h-full min-w-0 flex-1 rounded-lg bg-surface-2 px-3 text-sm text-fg outline-none"
        />
      ) : (
        <Select
          variant="bare"
          className="min-w-0 flex-1"
          value={ctx.projectId ?? ""}
          onChange={openProject}
          placeholder="Choose a project"
          items={[
            ...projects.map((p) => ({
              value: p.id,
              label: p.name,
              icon: <ResourceIcon icon={p.icon} name={p.name} />,
            })),
            { value: "__new", label: "New project…", icon: <Plus size={14} /> },
          ]}
        />
      )}
      <span className="mx-1 h-5 w-px shrink-0 bg-line-strong" aria-hidden />
      {/* The innermost menu wins, so this half shows environment actions only. */}
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is in the palette */}
      <div onContextMenu={envMenu} className="flex h-full min-w-0 flex-1">
      <Select
        variant="bare"
        className="min-w-0 flex-1"
        value={ctx.envId ?? ""}
        onChange={(envId: string) =>
          ctx.projectId &&
          void navigate({
            to: "/p/$projectId/e/$envId",
            params: { projectId: ctx.projectId, envId },
          })
        }
        placeholder="Environment"
        items={envs.map((e) => ({
          value: e.id,
          label: e.name,
          icon: e.protected ? (
            <Lock size={12} className="text-fg-subtle" />
          ) : undefined,
          hint: e.protected ? "Protected" : undefined,
        }))}
      />
      </div>
    </div>
  );
}
