// Settings, GPUs: which machines give GPUs to services and what is missing on
// the others, above the rows of gpu.*. Two switches have to be on, the one of a
// machine's container backend and gpu.allowed for the project, so both are one
// click from here.
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { FolderKanban, Gpu } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { projectsQuery } from "@/api/queries";
import { useSpring } from "@/lib/motion";
import { sentence } from "@/nodes/logic";
import { useIsAdmin } from "@/nodes/queries";
import { errorText } from "@/panel/ops";
import { parseScope } from "@/settings/links";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import type { GpuMachine } from "./api";
import { count, freeText } from "./logic";
import { openBackend } from "./ops";
import { Columns } from "./parts";
import { useGpus } from "./queries";

export function GpuSettingsCard({ scope }: { scope?: string }) {
  const at = parseScope(scope)?.scope;
  const admin = useIsAdmin() === true;
  const q = useGpus(admin);
  const navigate = useNavigate();
  const p = useQuery(projectsQuery).data;
  if (!admin || (at && at !== "instance")) return null;
  const projects: MenuEntry[] = (p?.projects ?? []).map((x) => ({ kind: "item", label: x.name, icon: FolderKanban, onSelect: () => void navigate({ to: "/settings", search: { scope: `project:${x.id}` }, hash: "gpu.allowed" }) }));
  return (
    <div className="flex flex-col pb-1">
      <div className="flex min-h-14 items-center gap-3 px-4 py-3">
        <span aria-hidden className="grid size-8 shrink-0 place-items-center rounded-[9px] bg-accent/12 text-accent">
          <Gpu size={16} strokeWidth={2} />
        </span>
        <p className="min-w-0 flex-1 text-xs text-pretty text-fg-subtle">A machine gives its GPUs once its container backend may. A service gets one once its project may.</p>
        <DropdownMenu
          align="end"
          entries={projects.length ? projects : [{ kind: "item", label: "No projects yet", disabled: "Create a project first", onSelect: () => {} }]}
          trigger={
            <Button size="xs" icon={FolderKanban} className="shrink-0">
              Allow one project…
            </Button>
          }
        />
      </div>
      {q.isError && !q.data ? (
        <p className="flex items-center gap-2 px-4 pb-3 text-xs text-danger">
          <span className="min-w-0 flex-1">Couldn't ask the machines for their GPUs. {errorText(q.error)}</span>
          <Button size="xs" onClick={() => q.refetch()}>
            Try again
          </Button>
        </p>
      ) : (
        <ul aria-label="Machines" className="flex flex-col px-2">
          {q.data ? (
            <AnimatePresence initial={false}>
              {q.data.map((m) => (
                <Machine key={m.node} m={m} />
              ))}
            </AnimatePresence>
          ) : (
            <li className="px-2 pb-2">
              <Skeleton className="h-9 rounded-md" />
            </li>
          )}
        </ul>
      )}
    </div>
  );
}

function Machine({ m }: { m: GpuMachine }) {
  const navigate = useNavigate();
  const spring = useSpring("snappy");
  const name = m.node === "server" ? "Server" : m.name;
  return (
    <motion.li initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring} className="flex min-h-10 items-center gap-3 rounded-md px-2 py-1.5">
      <span className="w-24 shrink-0 truncate text-[13px] text-fg">{name}</span>
      <span className="flex min-w-0 flex-1 items-center gap-2 text-xs text-fg-muted">
        {m.gpus.length > 0 && (
          <>
            <Columns gpus={m.gpus} /> <span className="tabular shrink-0">{freeText(count(m.gpus))}</span>
          </>
        )}
        {!m.on ? (
          <span className="text-fg-subtle">Off</span>
        ) : (
          m.reason && (
            <span className="min-w-0 text-2xs leading-4 text-pretty text-warning select-text">
              <SettingText text={sentence(m.reason)} />
            </span>
          )
        )}
      </span>
      {m.gpus.length > 0 ? (
        <Button size="xs" variant="ghost" onClick={() => void navigate({ to: "/settings/nodes", search: { node: m.node } })}>
          Show
        </Button>
      ) : (
        <Button size="xs" variant="ghost" onClick={() => void openBackend(m)}>
          {m.on ? "Settings" : "Turn on…"}
        </Button>
      )}
    </motion.li>
  );
}
