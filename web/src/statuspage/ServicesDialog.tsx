// Settings › Status page › Choose services: which environments and services
// the public page lists. Grouped by project, then environment (production
// first), with search, a switch per environment and per service, live counts
// and context menus. Edits are a draft until Save, so a slip costs nothing.
//
// Patterns: Better Stack's "search to add resources" into sections,
// OpenStatus's per-component visibility toggle on the page's own list, and
// StatusGator's "unchecked monitors stay monitored, only hidden from the page"
// (https://betterstack.com/docs/uptime/getting-started-with-status-pages/,
// https://www.openstatus.dev/changelog/page-component-visibility,
// https://support.statusgator.com/support/solutions/articles/47001261033-hide-monitors-on-your-status-page).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Copy, Database, Eye, EyeOff, Focus, Layers, RotateCcw, Server } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { call } from "@/imports/http";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { changeCount, countShown, defaultsOf, draftOf, groupByProject, payloadOf, svcKey, type ChoiceEnv, type ChoiceService, type Choices, type Draft } from "./selection";

export const SERVICES_KEY = ["statuspage", "services"] as const;

export function useStatusServices(enabled = true) {
  return useQuery({ queryKey: SERVICES_KEY, queryFn: () => call<Choices>("/v1/status-page/services"), enabled, retry: false });
}

export function ServicesDialog({ open, onOpenChange }: { open: boolean; onOpenChange(open: boolean): void }) {
  const qc = useQueryClient();
  const q = useStatusServices(open);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [query, setQuery] = useState("");
  const search = useRef<HTMLInputElement>(null);
  // A fresh draft each time the dialog opens on loaded data (derived state, no effect).
  if (open && q.data && !draft) setDraft(draftOf(q.data));
  if (!open && draft) {
    setDraft(null);
    setQuery("");
  }
  const data = q.data;
  const counts = data && draft ? countShown(data, draft) : null;
  const changes = data && draft ? changeCount(data, draft) : 0;
  const groups = data ? groupByProject(data.environments, query) : [];

  const setEnv = (id: string, v: boolean) => setDraft((d) => d && { ...d, envs: { ...d.envs, [id]: v } });
  const setSvcs = (pairs: [string, boolean][]) => setDraft((d) => d && { ...d, services: { ...d.services, ...Object.fromEntries(pairs) } });
  const only = (env: ChoiceEnv) =>
    setDraft((d) => d && { ...d, envs: Object.fromEntries(Object.keys(d.envs).map((id) => [id, id === env.id])) });

  const save = async () => {
    if (!data || !draft) return;
    try {
      const next = await call<Choices>("/v1/status-page/services", { method: "PUT", json: payloadOf(data, draft) });
      qc.setQueryData(SERVICES_KEY, next);
      void qc.invalidateQueries({ queryKey: ["statuspage", "page"] });
      const c = countShown(next, draftOf(next));
      toast({ tone: "success", title: "Status page updated", description: `${c.services} ${c.services === 1 ? "service" : "services"} from ${c.envs} ${c.envs === 1 ? "environment" : "environments"} are on the page.` });
      onOpenChange(false);
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't save the service choices", description: `${errorText(e)} Your edits are still here: try Save again.` });
    }
  };
  const reset = async () => {
    if (!data) return;
    const ok = await confirm({
      title: "Reset to the defaults?",
      body: "Production environments are shown with every service; other environments are hidden. Nothing is saved until you press Save.",
      confirmLabel: "Reset",
    });
    if (ok) setDraft(defaultsOf(data));
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      size="lg"
      initialFocus={search}
      title="Choose services"
      description="Which environments and services the public status page lists. Visitors see names and health only, never URLs or domains."
      footer={
        <>
          <Button variant="ghost" icon={RotateCcw} disabled={!data} onClick={() => void reset()} className="mr-auto">
            Reset to defaults
          </Button>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!changes} onClick={save}>
            {changes ? `Save ${changes} ${changes === 1 ? "change" : "changes"}` : "Save"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <div className="flex items-center gap-3">
          <SearchInput value={query} onChange={setQuery} placeholder="Search projects, environments, services" aria-label="Search services" className="flex-1" ref={search} />
          <span className="w-40 shrink-0 text-right text-xs text-fg-subtle tabular">
            {counts ? `${counts.services} shown · ${counts.envs} ${counts.envs === 1 ? "environment" : "environments"}` : ""}
          </span>
        </div>
        {q.error ? (
          <p className="text-xs text-danger">
            Couldn't read the services: {errorText(q.error)} Close this dialog and open it again; if it keeps failing, check the server log for "status page".
          </p>
        ) : !data || !draft ? (
          <div className="flex flex-col gap-2">
            {[0, 1, 2, 3].map((i) => (
              <Skeleton key={i} className="h-9 w-full rounded-sm" />
            ))}
          </div>
        ) : groups.length === 0 ? (
          <EmptyState
            icon={Layers}
            title={query ? `Nothing matches “${query}”` : "No environments yet"}
            body={query ? "Try part of a project, environment or service name." : "Create a project; its production environment appears here, shown by default."}
          />
        ) : (
          groups.map((g) => (
            <section key={g.id} className="flex flex-col gap-1">
              <h3 className="px-1 text-[11px] font-medium tracking-wide text-fg-subtle uppercase">{g.name}</h3>
              <div className="overflow-hidden rounded-lg bg-surface-2/60 shadow-[0_0_0_1px_var(--color-line)]">
                {g.envs.map((e, i) => (
                  <EnvBlock
                    key={e.id}
                    env={e}
                    first={i === 0}
                    draft={draft}
                    searching={!!query.trim()}
                    newServices={data.newServices}
                    onEnv={(v) => setEnv(e.id, v)}
                    onServices={setSvcs}
                    onOnly={() => only(e)}
                  />
                ))}
              </div>
            </section>
          ))
        )}
        {data && (
          <p className="text-xs text-fg-subtle">
            {data.newServices
              ? "Services added later to a shown environment appear on the page by themselves."
              : "Services added later stay hidden until you switch them on here."}{" "}
            Change this with “Enable new services on status page by default”.
          </p>
        )}
      </div>
    </Dialog>
  );
}

function EnvBlock({
  env,
  first,
  draft,
  searching,
  newServices,
  onEnv,
  onServices,
  onOnly,
}: {
  env: ChoiceEnv;
  first: boolean;
  draft: Draft;
  searching: boolean;
  newServices: boolean;
  onEnv(v: boolean): void;
  onServices(pairs: [string, boolean][]): void;
  onOnly(): void;
}) {
  const spring = useSpring("gentle");
  const shown = draft.envs[env.id] ?? env.shown;
  const on = (s: ChoiceService) => draft.services[svcKey(env.id, s.id)] ?? s.shown;
  const count = env.services.filter(on).length;
  const all = (v: boolean) => onServices(env.services.map((s) => [svcKey(env.id, s.id), v]));
  const id = `env-${env.id}`;
  const menu = useContextMenu(() => [
    { kind: "item", label: shown ? "Hide this environment" : "Show this environment", icon: shown ? EyeOff : Eye, onSelect: () => onEnv(!shown) },
    { kind: "item", label: "Show only this environment", icon: Focus, onSelect: onOnly },
    { kind: "separator" },
    { kind: "item", label: "Switch every service on", icon: Eye, disabled: count === env.services.length ? "Every service is on" : false, onSelect: () => all(true) },
    { kind: "item", label: "Switch every service off", icon: EyeOff, disabled: count === 0 ? "Every service is off" : false, onSelect: () => all(false) },
  ]);
  // Services of a hidden environment fold away; a search shows its matches anyway.
  const open = shown || searching;
  return (
    <div className={cn(!first && "border-t border-line")}>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every action is also a switch */}
      <div onContextMenu={menu} className="flex h-11 items-center gap-2.5 px-3">
        <label htmlFor={id} className="flex min-w-0 flex-1 items-center gap-2 text-[13px] text-fg">
          <span className="truncate">{env.name}</span>
          {env.production && <span className="rounded-full bg-success/15 px-1.5 text-[10px] leading-4 font-medium text-success">production</span>}
        </label>
        <span className="w-20 text-right text-xs text-fg-subtle tabular">{env.services.length ? `${count} of ${env.services.length}` : "no services"}</span>
        <Switch id={id} checked={shown} onCheckedChange={onEnv} aria-label={`Show ${env.name} on the status page`} />
      </div>
      <AnimatePresence initial={false}>
        {open && env.services.length > 0 && (
          <motion.ul
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: shown ? 1 : 0.5 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden pb-1.5"
          >
            {env.services.map((s) => (
              <ServiceRow key={s.id} env={env} s={s} on={on(s)} newServices={newServices} onChange={(v) => onServices([[svcKey(env.id, s.id), v]])} onOnly={() => onServices(env.services.map((x) => [svcKey(env.id, x.id), x.id === s.id]))} />
            ))}
          </motion.ul>
        )}
      </AnimatePresence>
    </div>
  );
}

function ServiceRow({ env, s, on, newServices, onChange, onOnly }: { env: ChoiceEnv; s: ChoiceService; on: boolean; newServices: boolean; onChange(v: boolean): void; onOnly(): void }) {
  const Icon = s.kind === "database" ? Database : Server;
  const id = `svc-${env.id}-${s.id}`;
  const menu = useContextMenu(() => [
    { kind: "item", label: on ? "Hide from the status page" : "Show on the status page", icon: on ? EyeOff : Eye, onSelect: () => onChange(!on) },
    { kind: "item", label: `Show only this one in ${env.name}`, icon: Focus, onSelect: onOnly },
    { kind: "separator" },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void copy(s.name, "name") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; the switch does the same
    <li onContextMenu={menu} className="flex h-9 items-center gap-2.5 rounded-sm pr-3 pl-6 transition-colors duration-150 hover:bg-tint/[0.04]">
      <Icon size={13} className="shrink-0 text-fg-subtle" aria-hidden />
      <label htmlFor={id} className={cn("min-w-0 flex-1 truncate text-[13px] transition-colors duration-150", on ? "text-fg" : "text-fg-muted")}>
        {s.name}
      </label>
      {!s.chosen && <span className="text-[10px] text-fg-faint">{newServices ? "new · on by default" : "new · off by default"}</span>}
      <Switch id={id} checked={on} onCheckedChange={onChange} aria-label={`Show ${s.name} on the status page`} />
    </li>
  );
}
