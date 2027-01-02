// Settings › Components: one component per type, the first few types
// (ui.components.settings_rows), and the way to the Components page, which has
// them all. A row leads into its generated configuration. Rows open the component page
// with Configure already open (/components/<id>#configure) rather than embedding
// the form here: that page has the lifecycle, Test connection and the
// "reconfigure while in use" confirmation the form needs, and one place to
// configure a component is easier to trust than two. Search finds every config
// field too (ComponentFieldRow), as "<instance>:<field>". The components the kild
// agent runs (container backend, network, volumes) are listed too, marked
// "agent" (D76); "Add missing" creates the shipped ones an older install lacks.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Boxes, ChevronRight, Copy, Link2, PackagePlus, Plus, Settings2, Star } from "lucide-react";
import { motion } from "motion/react";
import type { ReactNode } from "react";
import { api, ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance, JsonSchema } from "@/api/types";
import { secretIsSet } from "@/forms/validate";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { addMissingComponents, AgentPill, agentPoll, componentStateLabel, componentTone, kindLabel, onePerKind } from "@/screens/component-state";
import { ProblemCard, problemOf } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { AutoHeight } from "@/ui/swap";
import { Tip } from "@/ui/tooltip";
import { settingPath } from "./links";
import { useSetting } from "./store";

export const componentsQuery = { queryKey: qk.components, queryFn: () => api.components(), retry: false, refetchInterval: (q: { state: { data?: ComponentInstance[] } }) => agentPoll(q.state.data) };

const dot = (c: ComponentInstance) => (c.enabled ? `var(--color-${componentTone(c.state)})` : "var(--color-old)");

export function ComponentsSettingsCard() {
  return (
    <AutoHeight>
      <ComponentList />
    </AutoHeight>
  );
}

function ComponentList() {
  const { data, isPending, error, refetch } = useQuery(componentsQuery);
  const navigate = useNavigate();
  const max = useSetting("ui.components.settings_rows");
  const add = (
    <Button size="xs" variant="ghost" icon={Plus} onClick={() => void navigate({ to: "/components", hash: "add" })}>
      Add component
    </Button>
  );
  if (isPending)
    return (
      <div aria-busy className="flex flex-col py-1">
        {Array.from({ length: max + 1 }, (_, i) => (
          <div key={i} className={cn("mx-4 flex items-center", i < max ? "h-9" : "mt-0.5 h-8")}>
            <Skeleton className={i < max ? "h-4 w-full" : "h-4 w-1/2"} />
          </div>
        ))}
      </div>
    );
  if (error instanceof ApiError && error.status === 403) return <p className="px-4 py-3 text-xs text-fg-subtle">Only admins can see and configure components.</p>;
  // A refresh that fails keeps the list that is there.
  if (error && !data) return <ProblemCard className="m-3" problem={problemOf(error)} actions={<Button size="sm" onClick={() => void refetch()}>Try again</Button>} />;
  if (!data?.length)
    return (
      <div className="flex items-center gap-3 px-4 py-2.5">
        <p className="flex-1 text-xs text-fg-subtle">No component instances yet.</p>
        {add}
      </div>
    );
  const failing = data.filter((c) => c.enabled && componentTone(c.state) === "crashed").length;
  return (
    <div className="flex flex-col py-1">
      {onePerKind(data, max).map((c) => (
        <InstanceRow key={c.id} c={c} />
      ))}
      <div className="mx-2 mt-0.5 flex items-center gap-1">
        <button
          type="button"
          onClick={() => void navigate({ to: "/components" })}
          className="group/all flex h-8 min-w-0 flex-1 items-center gap-2 rounded-sm px-2 text-xs text-fg-subtle transition-[color,background-color] duration-150 hover:bg-tint/[0.04] hover:text-fg k-ring"
        >
          <Boxes size={13} /> All components, lifecycles and defaults
          {failing > 0 && <span className="k-rise text-danger">{failing === 1 ? "1 needs attention" : `${failing} need attention`}</span>}
          <ChevronRight size={13} className="ml-auto transition-transform duration-150 group-hover/all:translate-x-0.5" />
        </button>
        {add}
      </div>
    </div>
  );
}

function InstanceRow({ c }: { c: ComponentInstance }) {
  const navigate = useNavigate();
  const qc = useQueryClient();
  const open = (configure = true) => void navigate({ to: "/components/$id", params: { id: c.id }, hash: configure ? "configure" : undefined });
  const menu = useContextMenu(() => [
    { kind: "item", label: c.configNote ? "View configuration" : "Configure…", icon: Settings2, onSelect: () => open() },
    { kind: "item", label: "Open component", icon: Boxes, onSelect: () => open(false) },
    { kind: "separator" },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(c.id, "id") },
    { kind: "item", label: "Add missing components", icon: PackagePlus, onSelect: () => void addMissingComponents(qc) },
  ]);
  return (
    <button
      type="button"
      onClick={() => open()}
      onContextMenu={menu}
      onPointerEnter={() => void qc.prefetchQuery({ queryKey: qk.component(c.id), queryFn: () => api.component(c.id) })}
      className="group/c mx-2 flex h-9 items-center gap-2.5 rounded-sm px-2 text-left text-[13px] transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.04] active:scale-[0.99] k-ring"
    >
      <Tip content={componentStateLabel(c.state, c.enabled)}>
        <span className="size-2 shrink-0 rounded-full transition-colors duration-300" style={{ background: dot(c) }} aria-label={componentStateLabel(c.state, c.enabled)} />
      </Tip>
      <span className={cn("min-w-0 truncate text-fg", !c.enabled && "text-fg-muted")}>{c.name}</span>
      {c.isDefault && <Star size={11} className="shrink-0 fill-warning text-warning" aria-label="Default for its kind" />}
      {c.agent && <AgentPill c={c} />}
      <span className="truncate text-xs text-fg-subtle">{kindLabel[c.kind] ?? c.kind}</span>
      <span className="ml-auto truncate font-mono text-[11px] text-fg-faint">{c.component}</span>
      <ChevronRight size={14} className="shrink-0 text-fg-faint transition-transform duration-150 group-hover/c:translate-x-0.5" />
    </button>
  );
}

export interface ComponentField {
  c: ComponentInstance;
  field: string;
  schema: JsonSchema;
}

function show(s: JsonSchema, v: unknown, stored = false): string {
  if (s["x-secret"]) return secretIsSet(v) ? "set" : stored ? "set · hidden" : "not set"; // stored: kept on the server, never sent back
  if (v === undefined || v === null || v === "") return "—";
  return typeof v === "object" ? JSON.stringify(v) : String(v);
}

/** A component config field in search results: opens /components/<id>#<field>, the same place /settings#<id>:<field> forwards to. */
export function ComponentFieldRow({ f, title, description, keyText }: { f: ComponentField; title: ReactNode; description: ReactNode; keyText: ReactNode }) {
  const navigate = useNavigate();
  const spring = useSpring("snappy");
  const key = `${f.c.id}:${f.field}`;
  const open = () => void navigate({ to: "/components/$id", params: { id: f.c.id }, hash: f.field });
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open in Configure", icon: Settings2, onSelect: open },
    { kind: "separator" },
    { kind: "item", label: "Copy key", icon: Copy, onSelect: () => void copy(key, "key") },
    { kind: "item", label: "Copy link to this setting", icon: Link2, onSelect: () => void copy(location.origin + settingPath(key), "link") },
  ]);
  return (
    <motion.button
      type="button"
      data-setting={key}
      onClick={open}
      onContextMenu={menu}
      initial={{ opacity: 0 }}
      animate={{ opacity: 1 }}
      transition={spring}
      className="group/row flex min-h-14 w-full items-center gap-6 px-4 py-2.5 text-left transition-colors duration-150 hover:bg-tint/[0.03] k-ring"
    >
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2 text-[13px] text-fg">
          {title}
          <span className="rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 text-fg-muted">{f.c.name}</span>
        </div>
        {description && <p className="mt-0.5 text-xs text-pretty text-fg-subtle">{description}</p>}
        <p className="mt-0.5 font-mono text-[10px] text-fg-faint">{keyText}</p>
      </div>
      <span className="max-w-48 truncate font-mono text-xs text-fg-muted">{show(f.schema, f.c.config[f.field], !!f.c.secretsSet?.includes(`/${f.field}`))}</span>
      <ChevronRight size={14} className="shrink-0 text-fg-faint transition-transform duration-150 group-hover/row:translate-x-0.5" />
    </motion.button>
  );
}
