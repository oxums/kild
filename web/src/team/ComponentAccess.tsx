// Component page seam: who may use this component instance. No grants means
// everyone; otherwise only the listed workspaces, projects and people may bind
// it (deploys that bind it elsewhere fail with component_not_granted).
import { useQuery } from "@tanstack/react-query";
import { Check, FolderKanban, Pencil, Search, User, Users } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { problemOf } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { SearchInput } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import type { ComponentGrant, Subject } from "./api";
import { matchesPerson } from "./logic";
import { saveGrants } from "./ops";
import { tm, useGrants, useTeamUsers, useWorkspaces } from "./queries";

type Kind = Subject["kind"];
const ICON = { workspace: Users, project: FolderKanban, user: User } as const;

/** Names for subjects, from the lists the screen already has. */
function useNames(enabled: boolean) {
  const ws = useWorkspaces().data ?? [];
  const projects = useQuery(projectsQuery).data?.projects ?? [];
  const users = useTeamUsers(enabled).data ?? [];
  const options: Record<Kind, { id: string; label: string; sub?: string }[]> = {
    workspace: ws.map((w) => ({ id: w.id, label: w.name, sub: w.personal ? "Personal" : undefined })),
    project: projects.map((p) => ({ id: p.id, label: p.name, sub: ws.find((w) => w.id === p.workspaceId)?.name })),
    user: users.map((u) => ({ id: u.id, label: u.name || u.email, sub: u.email })),
  };
  const name = (s: Subject) => options[s.kind].find((o) => o.id === s.id)?.label ?? s.id;
  return { options, name };
}

export function ComponentAccess({ id }: { id: string }) {
  const role = useQuery(sessionQuery).data?.user.role;
  const isAdmin = role === "owner" || role === "admin";
  const q = useGrants(id, isAdmin);
  const { name } = useNames(isAdmin);
  const [editing, setEditing] = useState(false);
  const [seq, setSeq] = useState(0);
  const spring = useSpring("snappy");
  useTopic(isAdmin ? `component.${id}` : null, (ev) => {
    if (ev.kind !== "component.grants") return;
    const list = ev.payload.case === "json" ? parseJsonBytes<ComponentGrant[]>(ev.payload.value) : undefined;
    if (list) queryClient.setQueryData(tm.grants(id), list);
    else void queryClient.invalidateQueries({ queryKey: tm.grants(id) });
  });
  const subjects: Subject[] = (q.data ?? []).map((g) => ({ kind: g.subjectKind as Kind, id: g.subjectId }));

  return (
    <section className="flex flex-col gap-2">
      <div className="flex items-center gap-2">
        <h2 className="text-xs font-medium text-fg-subtle">Access</h2>
        <span className="flex-1" />
        {isAdmin && (
          <Button
            size="xs"
            variant="ghost"
            icon={Pencil}
            disabled={!q.data}
            onClick={() => {
              setSeq((n) => n + 1);
              setEditing(true);
            }}
          >
            Edit
          </Button>
        )}
      </div>
      {!isAdmin ? (
        <p className="text-xs text-fg-subtle">Only instance admins see who may use it.</p>
      ) : q.isPending ? (
        <span className="h-6" />
      ) : q.isError ? (
        <p className="text-xs text-pretty text-crashed">
          {problemOf(q.error).what}. {problemOf(q.error).fix}
        </p>
      ) : (
        <div className="flex min-h-6 flex-wrap gap-1.5">
          <AnimatePresence initial={false} mode="popLayout">
            {!subjects.length ? (
              <motion.span key="everyone" initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.9 }} transition={spring} className="inline-flex h-6 items-center gap-1 rounded-full bg-live/12 px-2 text-[11px] text-live">
                Everyone
              </motion.span>
            ) : (
              subjects.map((s) => {
                const Icon = ICON[s.kind];
                return (
                  <motion.span key={`${s.kind}:${s.id}`} layout initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.9 }} transition={spring} className="inline-flex h-6 max-w-full items-center gap-1 rounded-full bg-white/[0.06] px-2 text-[11px] text-fg-muted" title={`${s.kind} ${s.id}`}>
                    <Icon size={11} aria-hidden className="shrink-0" />
                    <span className="truncate">{name(s)}</span>
                  </motion.span>
                );
              })
            )}
          </AnimatePresence>
        </div>
      )}
      {isAdmin && q.data && <AccessDialog key={seq} open={editing} onClose={() => setEditing(false)} id={id} initial={subjects} />}
    </section>
  );
}

function AccessDialog({ open, onClose, id, initial }: { open: boolean; onClose(): void; id: string; initial: Subject[] }) {
  const { options } = useNames(open);
  const [picked, setPicked] = useState<Subject[]>(initial);
  const [kind, setKind] = useState<Kind>("workspace");
  const [query, setQuery] = useState("");
  const spring = useSpring("bouncy");
  const has = (s: Subject) => picked.some((p) => p.kind === s.kind && p.id === s.id);
  const toggle = (s: Subject) => setPicked((l) => (has(s) ? l.filter((p) => !(p.kind === s.kind && p.id === s.id)) : [...l, s]));
  const list = options[kind].filter((o) => matchesPerson({ name: o.label, email: o.sub ?? "" }, query));
  const count = (k: Kind) => picked.filter((p) => p.kind === k).length;

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Who may use this component"
      description="Nothing selected means everyone. Deployments binding it from anywhere else fail with the fix (“Settings → Components → Access”)."
      footer={
        <>
          {picked.length > 0 && (
            <Button variant="ghost" className="mr-auto" onClick={() => setPicked([])}>
              Allow everyone
            </Button>
          )}
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={async () => (await saveGrants(id, picked)) && onClose()}>
            Save
          </Button>
        </>
      }
    >
      <div className="mb-2 flex items-center gap-2">
        <Segmented
          size="sm"
          value={kind}
          onChange={setKind}
          aria-label="Subject kind"
          items={[
            { value: "workspace", label: `Workspaces${count("workspace") ? ` ${count("workspace")}` : ""}` },
            { value: "project", label: `Projects${count("project") ? ` ${count("project")}` : ""}` },
            { value: "user", label: `People${count("user") ? ` ${count("user")}` : ""}` },
          ]}
        />
        <span className="flex-1" />
        <SearchInput value={query} onChange={setQuery} placeholder="Filter" aria-label="Filter" className="w-44" />
      </div>
      <div className="h-64 overflow-y-auto rounded-md bg-bg/50 p-1 shadow-[0_0_0_1px_var(--color-line)]">
        {!list.length ? (
          <p className="grid h-full place-items-center text-xs text-fg-subtle">{query ? `Nothing matches “${query}”.` : <Search size={14} aria-label="Nothing here" />}</p>
        ) : (
          list.map((o) => {
            const s = { kind, id: o.id };
            const on = has(s);
            return (
              <button key={o.id} type="button" aria-pressed={on} onClick={() => toggle(s)} className={cn("k-ring flex h-10 w-full items-center gap-2.5 rounded-sm px-2 text-left transition-colors duration-150", on ? "bg-white/[0.07]" : "hover:bg-white/[0.04]")}>
                <span className={cn("grid size-4 shrink-0 place-items-center rounded-[5px] shadow-[0_0_0_1px_var(--color-line-strong)] transition-colors duration-150", on && "bg-fg text-bg shadow-none")}>
                  <AnimatePresence initial={false}>
                    {on && (
                      <motion.span initial={{ scale: 0 }} animate={{ scale: 1 }} exit={{ scale: 0 }} transition={spring} className="grid place-items-center">
                        <Check size={11} strokeWidth={3} />
                      </motion.span>
                    )}
                  </AnimatePresence>
                </span>
                <span className="min-w-0 flex-1 truncate text-[13px] text-fg">{o.label}</span>
                {o.sub && <span className="max-w-40 shrink-0 truncate text-2xs text-fg-subtle">{o.sub}</span>}
              </button>
            );
          })
        )}
      </div>
      <p className="mt-2 text-2xs text-fg-subtle tabular">{picked.length ? `${picked.length} selected: only these may use it.` : "Nothing selected: everyone may use it."}</p>
    </Dialog>
  );
}
