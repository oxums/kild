// A service's Webhooks tab, a section of Settings (D210): which paths it
// records (config.capture, staged like every setting), then the recorded
// requests and answers (Captures). Recording is a managed router rule in
// front of the service: the router sends matching paths through Kild, which
// records and passes them on, and falls through to the service when Kild is
// down. The tab has three states, each with one thing to do next: no path yet
// (type one or pick a common one), recording but nothing came (the address to
// give the provider and a test command), and the list.
import { ArrowRight, CircleSlash, Copy, Link2, MoreHorizontal, Plus, SquareTerminal, Trash2, Webhook, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type FormEvent, type ReactNode } from "react";
import { runAction } from "@/actions/registry";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { useDebounced } from "@/templates/queries";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import { Captures, type Filter } from "./Captures";
import { rulePathError, samplePath } from "./logic";
import { clearService, recordPath, rulesOf, stopRecording } from "./ops";
import { listInfo, useInspectorLive, useServiceCaptures } from "./queries";
import { ReplayDialog } from "./ReplayDialog";
import type { CaptureRule } from "./types";

/** The address a copied curl command points at: the public domain, else the private one. */
export const curlBaseOf = (r: Resource) => (r.url ? r.url.replace(/\/+$/, "") : `http://${r.internalHost}${r.httpPort ? `:${r.httpPort}` : ""}`);

const SUGGESTIONS = ["/webhooks/*", "/api/webhooks/*", "/webhooks/stripe", "/webhooks/github"];
const NO_EDIT = "Changing what is recorded needs Edit on this environment";

type RuleState = "live" | "pending" | "removing";
type ShownRule = { rule: CaptureRule; state: RuleState };

export function WebhooksTab({ envId, resource }: { envId: string; resource: Resource }) {
  useInspectorLive(envId);
  const wait = useSetting("ui.inspector.filter_debounce");
  const [filter, setFilter] = useState<Filter>({ status: "", q: "" });
  const q = useDebounced(filter.q, wait);
  const list = useServiceCaptures(resource.id, { status: filter.status, q });
  // Rules, permissions and the dropped count come with the unfiltered list (the same query while no
  // filter is set), so they stay put while a filter loads.
  const info = listInfo(useServiceCaptures(resource.id, { status: "", q: "" }).data);

  if (info && !info.enabled)
    return (
      <EmptyState
        icon={CircleSlash}
        title="The webhook inspector is off"
        body="Turn it on for this project or the whole server with flags.inspector (Feature flags), then record a path here."
      />
    );

  const staged = rulesOf(resource);
  const applied = info?.rules ?? [];
  const live = new Set(applied.map((r) => r.path));
  const rules: ShownRule[] = [
    ...staged.map((rule): ShownRule => ({ rule, state: !info || live.has(rule.path) ? "live" : "pending" })),
    ...applied.filter((a) => !staged.some((r) => r.path === a.path)).map((rule): ShownRule => ({ rule, state: "removing" })),
  ];
  const canEdit = info?.canEdit ?? false;
  const recorded = !!info?.items.length;
  const ctx = { envId, resource, canEdit };

  return (
    <div className="flex h-full flex-col">
      <Captures
        envId={envId}
        q={list}
        filter={filter}
        onFilter={setFilter}
        settling={filter.q !== q}
        canEdit={canEdit}
        canSend={info?.canSend ?? false}
        curlBase={curlBaseOf(resource)}
        dropped={info?.dropped ?? 0}
        above={(rules.length > 0 || recorded) && <RecordingCard {...ctx} rules={rules} onClear={() => void clearService(resource.id, resource.name)} />}
        empty={rules.length ? <Listening {...ctx} rules={rules} /> : <Setup {...ctx} />}
      />
      <ReplayDialog />
    </div>
  );
}

type Ctx = { envId: string; resource: Resource; canEdit: boolean };

/** The path being typed, its problem, and recording it. */
function useAddPath({ envId, resource }: Pick<Ctx, "envId" | "resource">) {
  const [path, setPath] = useState("");
  const [error, setError] = useState<string | null>(null);
  const add = async (p: string) => {
    const why = rulePathError(p.trim());
    setError(why);
    if (why || !(await recordPath(envId, resource, { path: p.trim() }))) return false;
    setPath("");
    return true;
  };
  return {
    path,
    error,
    add,
    set: (p: string) => {
      setPath(p);
      setError(null);
    },
  };
}

/** Nothing is recorded yet: one field, and the paths most apps use one click away. */
function Setup(ctx: Ctx) {
  const { path, error, add, set } = useAddPath(ctx);
  const { canEdit } = ctx;
  return (
    <div className="k-rise flex min-h-0 flex-1 flex-col items-center gap-5 overflow-y-auto px-1 pt-8 pb-2">
      <div className="flex flex-col items-center gap-2 text-center">
        <span className="mb-1 grid size-12 place-items-center rounded-[14px] bg-accent/12 text-accent">
          <Webhook size={22} strokeWidth={1.75} aria-hidden />
        </span>
        <h2 className="font-display text-[17px] font-semibold">Record webhooks</h2>
        <p className="max-w-80 text-[13px] text-pretty text-fg-muted">See every request a provider sends to a path and what your service answered, then replay it while you debug.</p>
      </div>
      <form
        className="flex w-full max-w-md flex-col gap-2"
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          void add(path);
        }}
      >
        <div className="flex gap-2">
          <Input mono aria-label="Path to record" placeholder="/webhooks/*" value={path} disabled={!canEdit} aria-invalid={!!error} onChange={(e) => set(e.target.value)} className="min-w-0 flex-1" />
          <Button type="submit" variant="primary" disabled={!canEdit || !path.trim()}>
            Record
          </Button>
        </div>
        <p role={error ? "alert" : undefined} className={cn("min-h-4 text-2xs text-pretty", error ? "text-danger" : "text-fg-subtle")}>
          {error ?? (canEdit ? "* matches everything after it. Secrets are masked, and your service keeps getting every request." : NO_EDIT)}
        </p>
        <ul className="flex flex-wrap gap-1.5" aria-label="Common paths">
          {SUGGESTIONS.map((p) => (
            <li key={p}>
              <button
                type="button"
                disabled={!canEdit}
                onClick={() => void add(p)}
                className="inline-flex h-7 items-center gap-1 rounded-full bg-tint/[0.05] pr-2.5 pl-2 font-mono text-[11px] text-fg-muted outline-none transition-[background-color,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:not-disabled:bg-tint/[0.09] hover:not-disabled:text-fg active:not-disabled:scale-[0.97] disabled:opacity-45 k-ring"
              >
                <Plus size={12} aria-hidden />
                {p}
              </button>
            </li>
          ))}
        </ul>
      </form>
      <button type="button" onClick={() => void runAction("nav.captureUrls")} className="group mt-auto inline-flex items-center gap-1 rounded-xs text-xs text-fg-subtle transition-colors duration-150 hover:text-fg k-ring">
        No service to receive them yet? Use a capture URL
        <ArrowRight size={12} aria-hidden className="transition-transform duration-[calc(160ms*var(--k-dur,1))] ease-out group-hover:translate-x-0.5" />
      </button>
    </div>
  );
}

/** Recording, but nothing came yet: where to point the provider, and a command that sends one. */
function Listening({ resource, rules }: Ctx & { rules: ShownRule[] }) {
  const live = rules.filter((r) => r.state === "live");
  if (!live.length) {
    const adding = rules.some((r) => r.state === "pending");
    return <EmptyState icon={Webhook} title={adding ? "Almost recording" : "Recording stops soon"} body={adding ? "The path is staged. Apply your changes, and requests to it show up here." : "The change is staged. Apply it, or add a path to keep recording."} />;
  }
  const base = curlBaseOf(resource);
  const curl = `curl -X POST ${base}${samplePath(live[0]!.rule.path)} -H "content-type: application/json" -d "{}"`;
  return (
    <div className="k-rise flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto px-px pt-4 pb-1">
      <div className="flex flex-col items-center gap-1.5 text-center">
        <span className="relative mb-1 grid size-10 place-items-center">
          <span className="absolute size-8 rounded-full bg-live/25 motion-safe:animate-ping motion-safe:[animation-duration:2.4s]" />
          <span className="relative size-3 rounded-full bg-live" />
        </span>
        <h2 className="font-display text-[15px] font-semibold">Waiting for the first request</h2>
        <p className="max-w-80 text-[13px] text-pretty text-fg-muted">It shows up here the moment it arrives. No need to refresh.</p>
      </div>
      <Step title={live.length === 1 ? "Give the provider this address" : "Give the provider one of these addresses"}>
        {live.map(({ rule }) => (
          <CopyRow key={rule.path} text={base + rule.path} what="address" icon={Link2} />
        ))}
        {!resource.url && (
          <p className="px-1 text-xs text-pretty text-fg-muted">
            This address only works inside the project: the service has no public domain, so providers can't reach it. Add one in Settings › General, or{" "}
            <button type="button" className="rounded-xs text-accent underline-offset-2 hover:underline k-ring" onClick={() => void runAction("nav.captureUrls")}>
              use a capture URL
            </button>
            .
          </p>
        )}
      </Step>
      <Step title="Or send a test yourself">
        <CopyRow text={curl} what="test command" icon={SquareTerminal} />
      </Step>
    </div>
  );
}

function Step({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="flex flex-col gap-1.5">
      <h3 className="px-1 text-xs font-medium text-fg-muted">{title}</h3>
      {children}
    </section>
  );
}

function CopyRow({ text, what, icon: Icon }: { text: string; what: string; icon: typeof Link2 }) {
  const doCopy = () => copy(text, what);
  const menu = useContextMenu(() => [{ kind: "item", label: `Copy ${what}`, icon: Copy, onSelect: () => void doCopy() }]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Copy is also a button
    <div onContextMenu={menu} className="flex h-9 items-center gap-2 rounded-[10px] bg-surface-2 pr-1 pl-3 shadow-[0_0_0_1px_var(--color-line)]">
      <Icon size={13} aria-hidden className="shrink-0 text-fg-subtle" />
      <code className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={text}>
        {text}
      </code>
      <IconButton label={`Copy ${what}`} icon={Copy} size="icon-sm" onClick={doCopy} />
    </div>
  );
}

/** The recorded paths as chips, staged ones marked, and the field to add one. */
function RecordingCard({ envId, resource, canEdit, rules, onClear }: Ctx & { rules: ShownRule[]; onClear(): void }) {
  const { path, error, add, set } = useAddPath({ envId, resource });
  const [adding, setAdding] = useState(false);
  const plus = useRef<HTMLButtonElement>(null);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const live = rules.some((r) => r.state === "live");
  const staged = rules.some((r) => r.state !== "live");
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Record another path…", icon: Plus, disabled: !canEdit && NO_EDIT, onSelect: () => setAdding(true) },
    { kind: "item", label: "Capture URLs…", icon: Link2, onSelect: () => void runAction("nav.captureUrls") },
    { kind: "separator" },
    { kind: "item", label: "Stop recording every path", icon: CircleSlash, disabled: !canEdit ? NO_EDIT : rules.some((r) => r.state !== "removing") ? false : "No path is recorded", onSelect: () => void stopRecording(envId, resource) },
    { kind: "item", label: "Delete every recording…", icon: Trash2, danger: true, disabled: canEdit ? false : "Needs Edit on this environment", onSelect: onClear },
  ];
  const menu = useContextMenu(entries);
  const close = () => {
    setAdding(false);
    set("");
    requestAnimationFrame(() => plus.current?.focus());
  };
  const note = error ?? (staged ? "Dashed paths are staged: apply your changes to start or stop recording them." : null);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- every action is also in the More button and on the chips
    <div onContextMenu={menu} className="flex shrink-0 flex-col gap-2 rounded-[14px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-6 items-center gap-2">
        <span className="relative grid size-2 place-items-center">
          {live && <span className="absolute inset-0 rounded-full bg-live/50 motion-safe:animate-ping motion-safe:[animation-duration:2.4s]" />}
          <span className={cn("size-2 rounded-full transition-colors duration-300", live ? "bg-live" : "bg-fg-faint")} />
        </span>
        <h2 className="flex-1 text-[13px] font-semibold">{live ? "Recording" : "Not recording"}</h2>
        <IconButton label="More" icon={MoreHorizontal} size="icon-sm" className="-mr-1.5" onClick={(e) => openContextMenu(e, entries)} />
      </div>
      <div className="flex flex-wrap items-center gap-1.5">
        <AnimatePresence initial={false} mode="popLayout">
          {rules.map((r) => (
            <RuleChip key={r.rule.path} envId={envId} resource={resource} canEdit={canEdit} {...r} />
          ))}
          {adding ? (
            <motion.form
              key="form"
              layout={reduce ? false : "position"}
              initial={{ opacity: 0, scale: reduce ? 1 : 0.95 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, transition: { duration: 0.08 } }}
              transition={spring}
              className="flex min-w-56 flex-1 items-center gap-1"
              onSubmit={(e) => {
                e.preventDefault();
                void add(path).then((ok) => ok && close());
              }}
              onKeyDown={(e) => {
                if (e.key !== "Escape") return;
                e.preventDefault();
                close();
              }}
            >
              <Input mono autoFocus aria-label="Path to record" placeholder="/webhooks/*" value={path} aria-invalid={!!error} onChange={(e) => set(e.target.value)} className="h-7 min-w-0 flex-1 text-xs" />
              <Button type="submit" size="sm" disabled={!path.trim()}>
                Record
              </Button>
              <IconButton label="Cancel" icon={X} size="icon-sm" onClick={close} />
            </motion.form>
          ) : (
            <motion.button
              key="add"
              ref={plus}
              type="button"
              layout={reduce ? false : "position"}
              initial={{ opacity: 0 }}
              animate={{ opacity: 1 }}
              exit={{ opacity: 0, transition: { duration: 0.08 } }}
              disabled={!canEdit}
              title={canEdit ? undefined : NO_EDIT}
              onClick={() => setAdding(true)}
              className="inline-flex h-7 items-center gap-1 rounded-full px-2 text-xs text-fg-muted outline-none transition-[background-color,color] duration-[calc(160ms*var(--k-dur,1))] hover:not-disabled:bg-tint/[0.06] hover:not-disabled:text-fg disabled:opacity-45 k-ring"
            >
              <Plus size={13} aria-hidden />
              Add path
            </motion.button>
          )}
        </AnimatePresence>
      </div>
      {note && (
        <p role={error ? "alert" : undefined} className={cn("k-rise text-2xs text-pretty", error ? "text-danger" : "text-fg-subtle")}>
          {note}
        </p>
      )}
    </div>
  );
}

function RuleChip({ envId, resource, canEdit, rule, state }: { envId: string; resource: Resource; canEdit: boolean } & ShownRule) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const removing = state === "removing";
  const stop = () => void stopRecording(envId, resource, rule.path);
  const again = () => void recordPath(envId, resource, rule);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy address", icon: Copy, onSelect: () => void copy(curlBaseOf(resource) + rule.path, "address") },
    { kind: "separator" },
    removing
      ? { kind: "item", label: `Keep recording ${rule.path}`, icon: Plus, disabled: !canEdit && NO_EDIT, onSelect: again }
      : { kind: "item", label: `Stop recording ${rule.path}`, icon: CircleSlash, disabled: !canEdit && NO_EDIT, onSelect: stop },
  ]);
  return (
    <motion.span
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.9 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.95, transition: { duration: 0.12 } }}
      transition={spring}
      onContextMenu={menu}
      className={cn(
        "inline-flex h-7 max-w-full items-center gap-1 rounded-full border pr-1 pl-2.5 font-mono text-[11px]",
        state === "live" ? "border-transparent bg-tint/[0.07] text-fg" : "border-dashed border-staged/60 bg-staged/10",
        removing ? "text-fg-subtle" : "text-fg",
      )}
    >
      <Tip content={removing ? "Staged to stop: apply to finish" : state === "pending" ? "Staged: apply to start recording" : `Keeps ${rule.keepCount ? `the last ${rule.keepCount} requests` : "as many requests as inspector.keep.count says"}`}>
        <span className={cn("truncate", removing && "line-through")}>{rule.path}</span>
      </Tip>
      {canEdit && (
        <button
          type="button"
          aria-label={removing ? `Keep recording ${rule.path}` : `Stop recording ${rule.path}`}
          className="grid size-5 shrink-0 place-items-center rounded-full text-fg-subtle outline-none transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.1] hover:text-fg active:scale-90 k-ring"
          onClick={removing ? again : stop}
        >
          {removing ? <Plus size={12} aria-hidden /> : <X size={12} aria-hidden />}
        </button>
      )}
    </motion.span>
  );
}
