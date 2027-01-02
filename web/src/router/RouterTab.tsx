// The Router tab of a service: maintenance mode, the ordered router rules as
// a flow (Railway's edge-rules layout: "Incoming request" at the top, the
// rules as cards, "No match: continues to your service" at the bottom),
// Try a request, and the service's own error pages.
//
// Rules are service config (config.routerRules): edits build a local draft,
// checked against the server while you type (POST …/router/try validates as
// staging does), and "Stage" puts them in the environment's draft changeset
// like every other setting. Rules need no restart (D74): where such changes
// apply at once (view.instantApply), the button says "Apply". Drag a card by its grip to reorder (motion
// Reorder); every card's context menu has the fast actions (edit, duplicate,
// move, switch, copy as JSON, delete) and each one also has a button.
// References: Railway edge rules, Cloudflare Rules' "trace" tool, Vercel and
// Netlify redirect/header recipes, Apple's Shortcuts action cards.
import { useQuery } from "@tanstack/react-query";
import { ArrowDown, ArrowDownToLine, ArrowUp, ArrowUpToLine, Braces, ChevronDown, Copy, CopyPlus, GripVertical, LayoutList, Pencil, Plus, Power, Route, Trash2, Undo2 } from "lucide-react";
import { AnimatePresence, motion, Reorder, useDragControls } from "motion/react";
import { useEffect, useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import type { Resource } from "@/api/types";
import { useEnvironmentView } from "@/api/queries";
import { whole } from "@/data/ha/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, stage } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { SwapLabel } from "@/ui/swap-label";
import { routerApi, type Rule, type TryResult } from "./api";
import { describeAction, describeWhen, errorsFor, move, newId, templates, terminal, actionLabel } from "./logic";
import { MaintenanceCard } from "./MaintenanceCard";
import { PagesEditor } from "./PagesEditor";
import { RuleEditor } from "./RuleEditor";
import { FirewallSection } from "./FirewallSection";
import { TryPanel } from "./TryPanel";
import { SettingLink, SettingText } from "@/settings/SettingLink";

const rulesOf = (r: Resource): Rule[] => (Array.isArray(r.config?.routerRules) ? (r.config!.routerRules as Rule[]) : []);
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export function RouterTab({ envId, resource }: { envId: string; resource: Resource }) {
  const saved = rulesOf(resource);
  const [draft, setDraft] = useState<Rule[]>(saved);
  const [open, setOpen] = useState<string | null>(null);
  const [view, setView] = useState<"cards" | "json">("cards");
  const dirty = !same(draft, saved);
  // A change staged elsewhere (another tab, the IaC file) lands here unless you are editing.
  const savedKey = JSON.stringify(saved);
  const [seenKey, setSeenKey] = useState(savedKey);
  if (savedKey !== seenKey) {
    setSeenKey(savedKey);
    if (JSON.stringify(draft) === seenKey) setDraft(saved);
  }

  const env = useEnvironmentView(envId).data;
  const projectId = env?.environment.projectId;
  const services = useMemo(() => whole(env?.resources ?? []).filter((r) => (r.kind === "service" || r.kind === "function") && r.id !== resource.id), [env, resource.id]);
  const hitsHours = useSetting("ui.router.hits_hours");
  const hitsRefresh = useSetting("ui.router.hits_refresh");
  const hits = useQuery({
    queryKey: ["router.hits", resource.id, hitsHours],
    queryFn: () => routerApi.hits(resource.id, hitsHours),
    enabled: !!resource.status && saved.length > 0,
    refetchInterval: hitsRefresh,
  });
  const format = useQuery({ queryKey: ["router.format", projectId], queryFn: () => routerApi.format(projectId), staleTime: 60_000 });
  const [check, setCheck] = useState<TryResult | null>(null);
  const max = format.data?.limits.maxRules;

  const ids = draft.map((r) => r.id);
  const update = (i: number, r: Rule) => setDraft((d) => d.map((x, j) => (j === i ? r : x)));
  const remove = async (i: number) => {
    const r = draft[i]!;
    if (!(await confirm({ title: `Delete rule “${r.name || r.id}”?`, body: "It leaves the draft now and the router when you apply the staged change.", confirmLabel: "Delete", danger: true }))) return;
    setDraft((d) => d.filter((_, j) => j !== i));
  };
  const add = (rule: Omit<Rule, "id">, at = draft.length) => {
    const r = { ...rule, id: newId(ids, rule.name) } as Rule;
    setDraft((d) => [...d.slice(0, at), r, ...d.slice(at)]);
    setOpen(r.id);
  };
  const addMenu = (e: MouseEvent) =>
    openContextMenu(e, [
      { kind: "item", label: "Empty rule", icon: Plus, onSelect: () => add({ name: "New rule", then: { type: "block", status: 403 } }) },
      { kind: "separator" },
      { kind: "label", label: "Start from" },
      ...templates.map((t) => ({
        kind: "item" as const,
        label: t.label,
        onSelect: () => {
          const at = t.top ? 0 : draft.length;
          add(structuredClone(t.rule), at);
          if (t.next) add(structuredClone(t.next), at + 1);
        },
      })),
    ]);

  const save = () =>
    stage(envId, resource.id, { config: { ...resource.config, routerRules: draft } }, "router rules").then(() => setOpen(null));

  return (
    <div className="flex flex-col gap-5 pb-24">
      <MaintenanceCard envId={envId} resource={resource} />

      <section aria-labelledby="rules-h" className="flex flex-col gap-3">
        <header className="flex items-center justify-between gap-3">
          <h3 id="rules-h" className="text-sm font-semibold">
            Router rules
          </h3>
          <Segmented
            size="sm"
            aria-label="Rules view"
            value={view}
            onChange={setView}
            items={[
              { value: "cards", label: "Cards", icon: LayoutList },
              { value: "json", label: "JSON", icon: Braces },
            ]}
          />
        </header>

        {view === "json" ? (
          <JsonEditor rules={draft} onChange={setDraft} />
        ) : (
          <Flow
            rules={draft}
            open={open}
            setOpen={setOpen}
            onReorder={setDraft}
            update={update}
            remove={remove}
            duplicate={(i) => add({ ...structuredClone(draft[i]!), name: `${draft[i]!.name || draft[i]!.id} copy` }, i + 1)}
            hits={hits.data?.hits}
            errors={check?.errors}
            services={services}
            serviceName={resource.name}
            envId={envId}
            projectId={projectId}
          />
        )}

        <div className="flex items-center gap-2">
          <Button size="sm" icon={Plus} onClick={addMenu} disabled={max !== undefined && draft.length >= max}>
            Add rule
          </Button>
          {max !== undefined && (
            <span className="text-2xs text-fg-subtle tabular-nums">
              {draft.length} of {max}
            </span>
          )}
          {hits.data?.note && <span className="text-2xs text-fg-subtle">{hits.data.note}</span>}
        </div>
      </section>

      <FirewallSection
        projectId={projectId}
        rules={draft}
        onAdd={(rs) => rs.forEach((r, k) => add(r, k))}
        bodyLimit={typeof resource.config?.maxBodyBytes === "number" ? resource.config.maxBodyBytes : undefined}
        onBodyLimit={(n) => void stage(envId, resource.id, { config: { ...resource.config, maxBodyBytes: n } }, "request size limit")}
        waf={resource.kind === "service"}
      />

      <TryPanel resourceId={resource.id} rules={draft} onResult={setCheck} />

      <FollowCard envId={envId} resource={resource} projectId={projectId} field="buildingPage" setting="router.pages.building" title="Building page" project={format.data?.building.enabled}>
        {(on) => (on === false ? "Off: while nothing serves, visitors get the error page." : `A page that refreshes every ${format.data?.building.retryAfter ?? 5} s while a deploy is on its way.`)}
      </FollowCard>

      <FollowCard envId={envId} resource={resource} projectId={projectId} field="tracing" setting="router.tracing.enabled" title="Request tracing" project={format.data?.tracing}>
        {(on) => (on ? "Every request shows up in Traces." : "A trace for every request, with no change to your code.")}
      </FollowCard>

      <PagesEditor
        title="Error pages"
        description="Shown while this service can't answer."
        pages={(resource.config?.errorPages as Record<string, string> | undefined) ?? {}}
        builtin={format.data?.builtinPages}
        maxBytes={format.data?.limits.maxPageBytes}
        building={format.data?.building}
        onSave={(p) => stage(envId, resource.id, { config: { ...resource.config, errorPages: p } }, "error pages")}
      />

      {/* The stage bar is always rendered and slides, so the tab never shifts when the draft becomes dirty. */}
      <StageBar dirty={dirty} invalid={check?.valid === false} instant={!!env?.instantApply} count={draft.length} onStage={save} onDiscard={() => setDraft(saved)} />
    </div>
  );
}

/**
 * A yes or no the service takes from its project until it picks one here
 * (config[field], staged like every setting, applied without a deploy).
 */
function FollowCard({ envId, resource, projectId, field, setting, title, project, children }: {
  envId: string;
  resource: Resource;
  projectId?: string;
  field: "buildingPage" | "tracing";
  /** The project's setting, linked below the title. */
  setting: string;
  title: string;
  /** What the project's setting says; undefined while it loads. */
  project?: boolean;
  /** One line on what is in effect. */
  children(on: boolean | undefined): ReactNode;
}) {
  const own = resource.config?.[field];
  const value = own === true ? "on" : own === false ? "off" : "project";
  const set = (v: "project" | "on" | "off") => {
    if (v === value) return;
    void stage(envId, resource.id, { config: { ...resource.config, [field]: v === "project" ? null : v === "on" } }, title.toLowerCase());
  };
  const def = project === undefined ? "…" : project ? "on" : "off";
  const menu = useContextMenu(() => [
    { kind: "item", label: `Follow the project (${def})`, icon: Undo2, disabled: value === "project" && "Already following it", onSelect: () => set("project") },
    { kind: "item", label: "Always on", icon: Power, disabled: value === "on" && "Already on", onSelect: () => set("on") },
    { kind: "item", label: "Always off", icon: Power, disabled: value === "off" && "Already off", onSelect: () => set("off") },
  ]);
  return (
    <div onContextMenu={menu} className="flex items-center justify-between gap-3 rounded-[12px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="min-w-0">
        <h3 className="text-sm font-semibold">{title}</h3>
        <p className="text-xs text-fg-muted">
          {children(value === "project" ? project : value === "on")} <SettingLink k={setting} scope={projectId ? `project:${projectId}` : undefined} />
        </p>
      </div>
      <Segmented
        size="sm"
        aria-label={title}
        value={value}
        onChange={set}
        items={[
          { value: "project", label: `Project (${def})` },
          { value: "on", label: "On" },
          { value: "off", label: "Off" },
        ]}
      />
    </div>
  );
}

function StageBar({
  dirty,
  invalid,
  instant,
  count,
  onStage,
  onDiscard,
}: {
  dirty: boolean;
  invalid: boolean;
  /** Router rules need no restart: staged, they apply at once (D74). */
  instant: boolean;
  count: number;
  onStage(): Promise<unknown>;
  onDiscard(): void;
}) {
  const spring = useSpring("bouncy");
  return (
    <motion.div
      initial={false}
      animate={{ y: dirty ? 0 : 80, opacity: dirty ? 1 : 0 }}
      transition={spring}
      aria-hidden={!dirty}
      className="pointer-events-none sticky bottom-3 z-10 flex justify-center"
    >
      <div className={cn("flex items-center gap-2 rounded-full bg-surface-2 py-1.5 pr-1.5 pl-4 shadow-pop", dirty && "pointer-events-auto")}>
        <span className="text-xs text-fg-muted">
          {invalid ? `Fix the marked rules to ${instant ? "apply" : "stage"} them` : `${count} rule${count === 1 ? "" : "s"}, not ${instant ? "applied" : "staged"} yet`}
        </span>
        <Button size="sm" variant="ghost" className="rounded-full" icon={Undo2} onClick={onDiscard} tabIndex={dirty ? 0 : -1}>
          Discard
        </Button>
        <Button size="sm" variant="primary" className="rounded-full" onClick={onStage} disabled={invalid} tabIndex={dirty ? 0 : -1}>
          <SwapLabel active={instant ? "apply" : "stage"} items={{ stage: "Stage", apply: "Apply" }} />
        </Button>
      </div>
    </motion.div>
  );
}

function Pill({ children, icon: Icon }: { children: ReactNode; icon: typeof Route }) {
  return (
    <div className="flex items-center gap-2 self-start rounded-full bg-surface-2 px-3 py-1 text-xs text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
      <Icon size={13} strokeWidth={1.75} />
      {children}
    </div>
  );
}

function Connector() {
  return <div aria-hidden className="ml-5 h-3 w-px bg-line-strong" />;
}

interface FlowProps {
  rules: Rule[];
  open: string | null;
  setOpen(id: string | null): void;
  onReorder(r: Rule[]): void;
  update(i: number, r: Rule): void;
  remove(i: number): void;
  duplicate(i: number): void;
  hits?: Record<string, number>;
  errors?: { path: string; message: string }[];
  services: Resource[];
  serviceName: string;
  envId?: string;
  projectId?: string;
}

function Flow(p: FlowProps) {
  return (
    <div className="flex flex-col">
      <Pill icon={ArrowDownToLine}>Incoming request</Pill>
      <Connector />
      {p.rules.length === 0 ? (
        <div className="rounded-[12px] border border-dashed border-line px-4 py-5 text-center text-xs text-fg-muted">
          No rules yet. Add one to block, redirect, rewrite, change headers or caching, or send requests to another service.
        </div>
      ) : (
        <Reorder.Group axis="y" values={p.rules} onReorder={p.onReorder} className="flex flex-col">
          {p.rules.map((r, i) => (
            <RuleCard key={r.id} i={i} rule={r} {...p} />
          ))}
        </Reorder.Group>
      )}
      <Connector />
      <Pill icon={Route}>No match: the request continues to {p.serviceName}</Pill>
    </div>
  );
}

function RuleCard({ i, rule, rules, open, setOpen, onReorder, update, remove, duplicate, hits, errors, services, envId, projectId }: FlowProps & { i: number; rule: Rule }) {
  const controls = useDragControls();
  const reduce = useReduce();
  const spring = useSpring("snappy");
  const isOpen = open === rule.id;
  const errs = errorsFor(errors, i);
  const n = rules.length;
  const to = (j: number) => onReorder(move(rules, i, j));
  const menu = useContextMenu(() => [
    { kind: "item", label: isOpen ? "Close" : "Edit", icon: Pencil, onSelect: () => setOpen(isOpen ? null : rule.id) },
    { kind: "item", label: "Duplicate", icon: CopyPlus, onSelect: () => duplicate(i) },
    { kind: "item", label: rule.disabled ? "Turn on" : "Turn off", icon: Power, onSelect: () => update(i, { ...rule, disabled: !rule.disabled }) },
    { kind: "separator" },
    { kind: "item", label: "Move to top", icon: ArrowUpToLine, disabled: i === 0 && "Already first", onSelect: () => to(0) },
    { kind: "item", label: "Move up", icon: ArrowUp, disabled: i === 0 && "Already first", onSelect: () => to(i - 1) },
    { kind: "item", label: "Move down", icon: ArrowDown, disabled: i === n - 1 && "Already last", onSelect: () => to(i + 1) },
    { kind: "separator" },
    { kind: "item", label: "Copy as JSON", icon: Copy, onSelect: () => void copy(JSON.stringify(rule, null, 2), "Rule") },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => remove(i) },
  ]);
  const t = rule.then.type;
  const count = hits?.[rule.id];
  return (
    <Reorder.Item value={rule} dragListener={false} dragControls={controls} transition={spring} className="relative" whileDrag={reduce ? undefined : { scale: 1.02, zIndex: 5 }}>
      {i > 0 && <Connector />}
      <div
        onContextMenu={menu}
        className={cn(
          "rounded-[12px] bg-surface-2 shadow-[0_0_0_1px_var(--color-line)] transition-[box-shadow,opacity] duration-150",
          errs.length > 0 && "shadow-[0_0_0_1px_var(--color-danger)]",
          rule.disabled && "opacity-60",
        )}
      >
        <div className="flex items-center gap-2 px-2 py-2">
          <button
            type="button"
            aria-label={`Drag to reorder ${rule.name || rule.id}`}
            onPointerDown={(e) => controls.start(e)}
            className="grid h-7 w-5 cursor-grab touch-none place-items-center text-fg-subtle active:cursor-grabbing"
          >
            <GripVertical size={14} />
          </button>
          <span
            className={cn(
              "shrink-0 rounded-full px-2 text-2xs leading-5 font-medium",
              terminal(t) ? (t === "block" ? "bg-danger/14 text-danger" : "bg-accent/14 text-accent") : "bg-tint/[0.07] text-fg-muted",
            )}
            title={terminal(t) ? "Answers the request: later rules don't run" : "Changes the request or response; later rules still run"}
          >
            {actionLabel[t]}
          </span>
          <button type="button" onClick={() => setOpen(isOpen ? null : rule.id)} className="min-w-0 flex-1 text-left">
            <div className="truncate text-[13px] font-medium">{rule.name || rule.id}</div>
            <div className="truncate text-2xs text-fg-muted">
              {describeWhen(rule.when)} → {describeAction(rule.then)}
            </div>
          </button>
          <span className="w-14 shrink-0 text-right text-2xs text-fg-subtle tabular-nums" title="Requests this rule answered recently (ui.router.hits_hours)">
            {terminal(t) && count !== undefined ? `${count.toLocaleString()} hits` : ""}
          </span>
          <Switch checked={!rule.disabled} onCheckedChange={(v) => update(i, { ...rule, disabled: !v })} aria-label={rule.disabled ? "Turn on" : "Turn off"} />
          <Button size="icon-sm" variant="ghost" aria-label={isOpen ? "Close editor" : "Edit rule"} aria-expanded={isOpen} onClick={() => setOpen(isOpen ? null : rule.id)}>
            <motion.span animate={{ rotate: isOpen ? 180 : 0 }} transition={spring} className="grid place-items-center">
              <ChevronDown size={14} />
            </motion.span>
          </Button>
        </div>
        {errs.length > 0 && (
          <ul className="px-4 pb-2 text-2xs text-danger">
            {errs.map((e) => (
              <li key={e.path + e.message}>
                <SettingText text={e.message} />
              </li>
            ))}
          </ul>
        )}
        <AnimatePresence initial={false}>
          {isOpen && (
            <motion.div
              key="editor"
              initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
              animate={reduce ? { opacity: 1 } : { height: "auto", opacity: 1 }}
              exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
              transition={spring}
              className="overflow-hidden"
            >
              <RuleEditor rule={rule} onChange={(r) => update(i, r)} services={services} onDelete={() => remove(i)} envId={envId} projectId={projectId} />
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </Reorder.Item>
  );
}

function JsonEditor({ rules, onChange }: { rules: Rule[]; onChange(r: Rule[]): void }) {
  const [text, setText] = useState(() => JSON.stringify(rules, null, 2));
  const [err, setErr] = useState<string | null>(null);
  const last = useRef(rules);
  useEffect(() => {
    if (!same(last.current, rules)) {
      last.current = rules;
      setText(JSON.stringify(rules, null, 2));
    }
  }, [rules]);
  return (
    <div className="flex flex-col gap-1.5">
      <textarea
        aria-label="Rules as JSON"
        spellCheck={false}
        value={text}
        onChange={(e) => {
          setText(e.target.value);
          try {
            const v = JSON.parse(e.target.value) as unknown;
            if (!Array.isArray(v)) throw new Error("The rules are a JSON array: [ {…}, {…} ]");
            last.current = v as Rule[];
            onChange(v as Rule[]);
            setErr(null);
          } catch (x) {
            setErr(x instanceof Error ? x.message : String(x));
          }
        }}
        className="field-sizing-content min-h-48 resize-y rounded-[10px] bg-surface-2 p-3 font-mono text-xs leading-5 shadow-[0_0_0_1px_var(--color-line)] outline-none focus-visible:shadow-[0_0_0_2px_var(--color-accent)]"
      />
      <p className={cn("h-4 text-2xs", err ? "text-danger" : "text-fg-subtle")}>{err ? <SettingText text={err} /> : null}</p>
    </div>
  );
}
