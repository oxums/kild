// Settings › Service access (D313): the default access policies of this
// instance, its workspaces and their projects, top down, each row with its own
// policy or what it follows from above. Set, Edit and Remove are in the row and
// its context menu; the dialog is the service tab's policy editor with a
// "PR previews only" switch. At a scope (?scope=workspace:… or project:…) only
// that one and the scopes above it show, since those decide with it.
// References (read for D313): Google Cloud's resource hierarchy (policies are
// set on a node and inherited below it), Vercel Deployment Protection (a team
// default that a project overrides), GitHub's organization and repository
// Actions settings (each level says what it follows), NN/g on confirmation
// dialogs (only for serious consequences, and naming them).
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { Boxes, Building2, ChevronDown, Filter, Folder, Globe, Link2, LockKeyhole, Pencil, SearchX, Trash2, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { projectsQuery } from "@/api/queries";
import { ErrorNote } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { parseScope } from "@/settings/links";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { accessApi, accessKey, useDefaultsLive, useDurationSetting, type AccessDefaults, type AccessDefaultScope, type AccessPolicy, type ProjectDflt } from "./api";
import { changeEffect, defaultLine, policyErrors, PUBLIC, scopeName, scopeText, scopeTree, type ScopeAt } from "./logic";
import { PolicyEditor } from "./PolicyEditor";

const ICONS: Record<AccessDefaultScope["kind"], LucideIcon> = { instance: Building2, workspace: Boxes, project: Folder };
const ROW = "h-13";

export function DefaultsCard({ scope, onScopeChange }: { scope?: string; onScopeChange: (scope: string | undefined) => void }) {
  const ref = parseScope(scope);
  // An environment has no default of its own: its project's row is the one that counts.
  const env = useQuery({ ...projectsQuery, enabled: ref?.scope === "environment", select: (d) => d.environments.find((e) => e.id === ref?.id)?.projectId });
  if (ref?.scope === "environment" && env.isPending) return <Loading rows={3} />;
  const only: ScopeAt | undefined =
    ref?.id && (ref.scope === "workspace" || ref.scope === "project") ? { kind: ref.scope, id: ref.id } : ref?.scope === "environment" && env.data ? { kind: "project", id: env.data } : undefined;
  return <Defaults key={only ? scopeText(only) : ""} only={only} onScopeChange={onScopeChange} />;
}

function Loading({ rows }: { rows: number }) {
  return (
    <div aria-busy aria-label="Loading the default policies" className="flex flex-col py-1">
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className={cn("flex items-center gap-3 px-4", ROW)}>
          <Skeleton className="size-7 rounded-md" />
          <span className="flex flex-1 flex-col gap-1.5">
            <Skeleton className="h-3 w-32" />
            <Skeleton className="h-2.5 w-56" />
          </span>
          <Skeleton className="h-6 w-12" />
        </div>
      ))}
    </div>
  );
}

function Defaults({ only, onScopeChange }: { only?: ScopeAt; onScopeChange: (scope: string | undefined) => void }) {
  const q = useInfiniteQuery({
    queryKey: accessKey.defaults(only),
    queryFn: ({ pageParam }) => accessApi.defaults(only, pageParam),
    initialPageParam: "",
    getNextPageParam: (last: AccessDefaults) => last.next || undefined,
  });
  useDefaultsLive(only?.kind === "project" ? only.id : undefined, only?.kind === "workspace" ? only.id : undefined);
  const max = useSetting("ui.access.defaults_rows");
  const [filter, setFilter] = useState("");
  const [all, setAll] = useState(false);
  const [editing, setEditing] = useState<string | null>(null);

  if (!q.data)
    return q.isError ? (
      <div className="flex flex-col items-start gap-2 px-4 py-3">
        <ErrorNote text={`Couldn't load the default policies. ${errorText(q.error)}`} />
        <Button size="xs" onClick={() => q.refetch()}>
          Try again
        </Button>
      </div>
    ) : (
      <Loading rows={3} />
    );

  const scopes = scopeTree(q.data.pages.flatMap((p) => p.scopes));
  const word = filter.trim().toLowerCase();
  const found = word ? scopes.filter((s) => s.name.toLowerCase().includes(word)) : scopes;
  const rows = all || word ? found : found.slice(0, max);
  const long = scopes.length > max || q.hasNextPage;
  const edited = scopes.find((s) => scopeText(s) === editing);
  return (
    <div className="flex flex-col">
      {long && (
        <div className="px-4 pt-3 pb-1.5">
          <SearchInput value={filter} onChange={setFilter} placeholder="Filter workspaces and projects" aria-label="Filter workspaces and projects" />
        </div>
      )}
      {!rows.length ? (
        <EmptyState
          icon={SearchX}
          title={word ? `Nothing here is called “${filter.trim()}”` : "Nothing to set a default on"}
          body={word ? (q.hasNextPage ? "Only the projects loaded so far were searched. Load more below." : "Check the spelling, or clear the filter.") : "Your credential sees no workspace or project."}
        />
      ) : (
        <ul aria-label="Default access policies" className="flex flex-col py-1">
          {rows.map((s) => (
            <Row key={scopeText(s)} scope={s} all={scopes} filtered={!!only} current={!!only && scopeText(only) === scopeText(s)} onEdit={() => setEditing(scopeText(s))} onScopeChange={onScopeChange} />
          ))}
        </ul>
      )}
      {(rows.length < found.length || q.hasNextPage) && (
        <div className="flex items-center gap-2 border-t border-line px-4 py-2">
          <span className="min-w-0 flex-1 text-2xs text-fg-subtle tabular">
            {rows.length} of {found.length}
            {q.hasNextPage ? "+" : ""}
          </span>
          {rows.length < found.length ? (
            <Button size="xs" variant="ghost" icon={ChevronDown} onClick={() => setAll(true)}>
              Show all
            </Button>
          ) : (
            <Button size="xs" variant="ghost" icon={ChevronDown} onClick={() => q.fetchNextPage()}>
              Load more projects
            </Button>
          )}
        </div>
      )}
      {edited && <DefaultDialog key={editing} at={edited} all={scopes} info={q.data.pages[0]!} onClose={() => setEditing(null)} />}
    </div>
  );
}

const INDENT = { instance: "", workspace: "", project: "pl-5" } as const;

function Row({ scope: s, all, filtered, current, onEdit, onScopeChange }: { scope: AccessDefaultScope; all: AccessDefaultScope[]; filtered: boolean; current: boolean; onEdit(): void; onScopeChange: (scope: string | undefined) => void }) {
  const qc = useQueryClient();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const denied = s.canManage ? false : `Only people who manage ${scopeName(s)} can change its default`;
  const on = !!s.default?.policy.protected;
  const line = defaultLine(s, all);
  const verb = s.set ? "Edit…" : "Set…";
  const Icon = ICONS[s.kind];

  const remove = async () => {
    const opens = changeEffect(s, null, all) === "opens";
    const body = `Services in ${scopeName(s)} without a policy of their own ${opens ? "become public at once, unless a nearer default protects them." : "follow the next scope up at once."}`;
    if (!(await confirm({ title: `Remove the default of ${scopeName(s)}?`, body, confirmLabel: "Remove default", danger: true }))) return;
    try {
      await accessApi.removeDefault(s);
      await qc.invalidateQueries({ queryKey: accessKey.all });
      toast({ tone: "success", title: "Default removed", description: `Services in ${scopeName(s)} without their own policy follow the next scope up now.` });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't remove the default", description: errorText(e) });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: s.set ? "Edit default…" : "Set a default…", icon: Pencil, disabled: denied, onSelect: onEdit },
    { kind: "separator" },
    {
      kind: "item",
      label: s.kind === "instance" ? "Show every scope" : `Show only this ${s.kind}`,
      icon: Filter,
      disabled: s.kind === "instance" ? !filtered && "Already showing every scope" : current && "Already showing only this one",
      onSelect: () => onScopeChange(s.kind === "instance" ? undefined : scopeText(s)),
    },
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => void copy(`${location.origin}/settings?section=Access&scope=${encodeURIComponent(scopeText(s))}`, "link") },
    { kind: "separator" },
    { kind: "item", label: "Remove default…", icon: Trash2, danger: true, disabled: denied || (s.set ? false : "It sets none"), onSelect: () => void remove() },
  ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: Edit and Remove are buttons
    <li onContextMenu={menu} className={cn("group/scope flex items-center gap-3 px-4 transition-colors duration-150 hover:bg-tint/[0.03]", ROW, current && "bg-accent/[0.05]")}>
      <div className={cn("flex min-w-0 flex-1 items-center gap-3", INDENT[s.kind])}>
        <span className={cn("grid size-7 shrink-0 place-items-center rounded-md transition-colors duration-200", on ? "bg-accent/15 text-accent" : "bg-surface-3 text-fg-muted")}>
          <motion.span
            key={on ? "lock" : s.set ? "globe" : "none"}
            initial={{ scale: reduce ? 1 : 0.7, opacity: 0 }}
            animate={{ scale: 1, opacity: 1 }}
            transition={spring}
          >
            {on ? <LockKeyhole size={14} /> : s.set && s.default ? <Globe size={14} /> : <Icon size={14} strokeWidth={1.75} />}
          </motion.span>
        </span>
        <span className="flex min-w-0 flex-1 flex-col">
          <span className="flex min-w-0 items-baseline gap-1.5">
            <span className="truncate text-[13px] text-fg">{s.name}</span>
            {s.kind !== "instance" && <span className="shrink-0 text-2xs text-fg-faint">{s.kind}</span>}
          </span>
          {/* Old and new line share one cell, so a change crossfades and the row keeps its height. */}
          <span className="grid text-xs text-fg-muted">
            <AnimatePresence initial={false}>
              <motion.span
                key={line}
                title={line}
                initial={{ opacity: 0, y: reduce ? 0 : 4 }}
                animate={{ opacity: 1, y: 0 }}
                exit={{ opacity: 0, transition: { duration: 0.12 } }}
                transition={spring}
                className={cn("truncate [grid-area:1/1]", !s.set && "text-fg-subtle")}
              >
                {line}
              </motion.span>
            </AnimatePresence>
          </span>
        </span>
      </div>
      {s.set && (
        <Button size="xs" variant="ghost" disabled={!!denied} title={denied || undefined} aria-label={`Remove the default of ${scopeName(s)}`} onClick={remove} className="hover:not-disabled:text-danger">
          Remove…
        </Button>
      )}
      <Button size="xs" disabled={!!denied} title={denied || undefined} aria-label={`${s.set ? "Edit" : "Set"} the default of ${scopeName(s)}`} onClick={onEdit}>
        {verb}
      </Button>
    </li>
  );
}

function DefaultDialog({ at, all, info, onClose }: { at: AccessDefaultScope; all: AccessDefaultScope[]; info: AccessDefaults; onClose(): void }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const defaultSession = useDurationSetting("access.session.max_age", 86_400);
  const start = at.default;
  const [policy, setPolicy] = useState<AccessPolicy>(() => start?.policy ?? { ...PUBLIC, protected: true, methods: { kild: {} } });
  const [previewsOnly, setPreviewsOnly] = useState(start?.previewsOnly ?? true);
  const [open, setOpen] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const invalid = Object.keys(policyErrors(policy)).length > 0;
  const where = scopeName(at);
  // Unmount after the close transition, so it animates out.
  const close = () => {
    setOpen(false);
    setTimeout(onClose, 200);
  };

  const save = async () => {
    setError(null);
    const next: ProjectDflt = { policy, previewsOnly };
    const effect = changeEffect(at, next, all);
    if (
      effect &&
      !(await confirm(
        effect === "opens"
          ? {
              title: `Open services in ${where} to everyone?`,
              body: "Services it protects now become public at once, unless they set a policy of their own or a nearer default does.",
              confirmLabel: "Make them public",
              danger: true,
            }
          : {
              title: `Protect every service in ${where}?`,
              body: "Production included: visitors of every service without its own policy or a nearer default must sign in from now on. Health checks and webhooks need a path under “Never ask on”.",
              confirmLabel: "Protect them",
              danger: true,
            },
      ))
    )
      return;
    try {
      await accessApi.setDefault(at, next);
      void qc.invalidateQueries({ queryKey: accessKey.all });
      toast({ tone: "success", title: "Default saved", description: `Services in ${where} without their own policy or a nearer default follow it now.` });
      close();
    } catch (e) {
      setError(errorText(e));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      title={`Default for ${where}`}
      description="Applies to every service here that sets no policy of its own, unless a nearer scope sets a default. Shared passwords and machine tokens are per service."
      size="md"
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" disabled={invalid} onClick={save}>
            Save default
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <div className="flex items-center justify-between gap-3">
          <Segmented
            size="sm"
            aria-label="Who can open"
            value={policy.protected ? "protected" : "public"}
            onChange={(v) => setPolicy({ ...policy, protected: v === "protected" })}
            items={[
              { value: "public", label: "Public", icon: Globe },
              { value: "protected", label: "Protected", icon: LockKeyhole },
            ]}
          />
          <div className="flex items-center gap-2 text-xs text-fg-muted">
            <span aria-hidden>PR previews only</span>
            <Switch checked={previewsOnly} onCheckedChange={setPreviewsOnly} aria-label="PR previews only" />
          </div>
        </div>
        <AnimatePresence initial={false}>
          {policy.protected ? (
            <motion.div key="editor" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
              <PolicyEditor value={policy} onChange={setPolicy} ready={info.ready} suggest={info.suggest} defaultSession={defaultSession} />
            </motion.div>
          ) : (
            <motion.p key="public" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring} className="text-xs text-pretty text-fg-muted">
              Services here stay open to anyone{at.kind === "instance" ? "" : ", even where a scope above protects them"}.
            </motion.p>
          )}
        </AnimatePresence>
        <ErrorNote text={error} />
      </div>
    </Dialog>
  );
}
