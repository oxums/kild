// The counting filters of a service (config.analytics, D202, D38): the mode,
// the presets (one click each, pinned at a version so a new list never
// changes counts unasked), the Exclude and Always count lists, a test box
// that runs the draft against a user agent and address, and a preview of
// what the draft would have kept out of the last days' logs. Saving stages
// the change like every setting; Recount applies it to past hours.
// References: Plausible's "exclude your visits" and its bot lists, Vercel
// Web Analytics filtering, Cloudflare WAF's verified-bot categories (cited
// in the commit).
import { useQuery } from "@tanstack/react-query";
import { CircleCheck, CircleSlash, Copy, ListRestart, Plus, RefreshCw, Trash2, UserX } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import type { Resource } from "@/api/types";
import { useAppContext } from "@/app/context";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { useResolvedSetting, useSettingDef } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { analyticsApi, analyticsKey, type AnalyticsConfig, type AnalyticsPreview, type AnalyticsRule, type AnalyticsTestResult, type AnalyticsView, type RuleKind } from "./api";
import { configOf, stageFilters } from "./config";
import { addRule, configKey, guess, KIND_LABEL, networkOf, percent, presetIds, removeRule, ruleProblem, togglePreset, updatePresets } from "./logic";

type List = "exclude" | "alwaysCount";

function useNumberSetting(key: string, fallback: number) {
  const r = useResolvedSetting(key);
  const def = useSettingDef(key);
  const v = r?.value !== undefined ? r.value : def?.default;
  return typeof v === "number" && v > 0 ? v : fallback;
}

export function FiltersDialog({ open, onOpenChange, envId, resource, view, onRecount }: { open: boolean; onOpenChange: (o: boolean) => void; envId: string; resource: Resource; view?: AnalyticsView; onRecount: () => void }) {
  const saved = configOf(resource, view);
  const [draft, setDraft] = useState<AnalyticsConfig>(saved);
  // Each opening starts from what is saved now (a teammate or the IaC file may have changed it).
  const [wasOpen, setWasOpen] = useState(open);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) setDraft(saved);
  }
  const dirty = configKey(draft) !== configKey(saved);
  const maxBytes = useNumberSetting("analytics.filters.max_rule_bytes", 512);
  const maxRules = useNumberSetting("analytics.filters.max_rules", 200);
  const rules = [...(draft.exclude ?? []), ...(draft.alwaysCount ?? [])];
  const problems = rules.map((r) => ruleProblem(r, maxBytes)).filter(Boolean).length + (rules.length > maxRules ? 1 : 0);

  const save = async () => {
    if (!(await stageFilters(envId, resource, draft))) return;
    onOpenChange(false);
  };
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      size="lg"
      title="Counting filters"
      description={`Which requests count in ${resource.name}'s analytics. Filters decide when a request arrives; Recount applies them to the hours the logs still hold.`}
      footer={
        <>
          <Button size="sm" variant="ghost" icon={ListRestart} className="mr-auto" disabled={view?.recount?.state === "running" ? true : undefined} onClick={onRecount}>
            Recount…
          </Button>
          {rules.length > maxRules && <span className="text-2xs text-danger">More than {maxRules} rules (analytics.filters.max_rules)</span>}
          <Button size="sm" variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" disabled={!dirty || problems > 0} onClick={save}>
            Stage
          </Button>
        </>
      }
    >
      {open && <Editor draft={draft} setDraft={setDraft} resource={resource} view={view} maxBytes={maxBytes} />}
    </Dialog>
  );
}

function Editor({ draft, setDraft, resource, view, maxBytes }: { draft: AnalyticsConfig; setDraft: (c: AnalyticsConfig) => void; resource: Resource; view?: AnalyticsView; maxBytes: number }) {
  const { projectId = "" } = useAppContext();
  const presets = useQuery({ queryKey: analyticsKey.presets(projectId), queryFn: () => analyticsApi.presets(projectId), staleTime: 60_000 }).data;
  const versions = Object.fromEntries((presets?.presets ?? []).map((p) => [p.id, p.version]));
  const on = new Set(presetIds(draft, presets?.defaults ?? null));
  const only = draft.count === "only-allowlisted";
  const add = (list: List, r: AnalyticsRule) => setDraft({ ...draft, [list]: addRule(draft[list], r) });
  const me = presets?.yourAddress;
  const updates = view?.status.presetUpdates ?? [];

  return (
    <div className="flex flex-col gap-5">
      <div className="flex flex-wrap items-center gap-3">
        <Segmented<"all" | "only">
          size="sm"
          aria-label="What counts"
          value={only ? "only" : "all"}
          onChange={(v) => setDraft({ ...draft, count: v === "only" ? "only-allowlisted" : "all-except-excluded" })}
          items={[
            { value: "all", label: "Count all except excluded", title: "Every request counts unless a preset or an Exclude rule matches it" },
            { value: "only", label: "Count only the allowlist", title: "Only requests an Always count rule matches count" },
          ]}
        />
        <span className="flex-1" />
        {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
        <label className="flex items-center gap-2 text-xs text-fg-muted">
          <Switch checked={!draft.off} onCheckedChange={(v) => setDraft({ ...draft, off: !v })} aria-label="Count this service" />
          Count this service
        </label>
      </div>
      {only && !(draft.alwaysCount ?? []).length && <p className="rounded-md bg-danger/8 px-3 py-2 text-xs text-danger">The always-count list is empty, so nothing would count. Add a rule below, or count all except excluded.</p>}

      <section className="flex flex-col gap-2">
        <h3 className="text-xs font-medium text-fg-muted">Presets {draft.presets ? "" : <span className="font-normal text-fg-subtle">· following the project's defaults</span>}</h3>
        {updates.length > 0 && (
          <div className="flex flex-col gap-1.5 rounded-md bg-accent/8 px-3 py-2 text-xs">
            {updates.map((u) => (
              <p key={u.id} className="text-fg-muted">
                <span className="font-medium text-fg">{presets?.presets?.find((p) => p.id === u.id)?.name ?? u.id}</span> v{u.from} → v{u.to}
                {(u.added?.length ?? 0) > 0 && <span className="text-live"> · adds {u.added!.join(", ")}</span>}
                {(u.removed?.length ?? 0) > 0 && <span className="text-danger"> · removes {u.removed!.join(", ")}</span>}
              </p>
            ))}
            <Button size="xs" variant="ghost" icon={RefreshCw} className="self-start" onClick={() => setDraft(updatePresets(draft, versions))}>
              Use today's lists
            </Button>
          </div>
        )}
        <div className="grid grid-cols-2 gap-1.5">
          {(presets?.presets ?? []).map((p) => (
            // oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside
            <label key={p.id} title={[p.description, ...(p.userAgents ?? []).slice(0, 12), ...(p.ranges ?? [])].join("\n")} className={cn("flex h-12 cursor-pointer items-center gap-2.5 rounded-md px-2.5 shadow-[0_0_0_1px_var(--color-line)] transition-colors", on.has(p.id) ? "bg-accent/8" : "bg-surface-2 hover:bg-surface-3")}>
              <Switch checked={on.has(p.id)} onCheckedChange={(v) => setDraft(togglePreset(draft, presets?.defaults ?? null, versions, p.id, v))} aria-label={p.name} />
              <span className="flex min-w-0 flex-col">
                <span className="truncate text-xs text-fg">{p.name}</span>
                <span className="truncate text-2xs text-fg-subtle">
                  {p.description} · v{p.version}
                </span>
              </span>
            </label>
          ))}
          {!presets && [0, 1, 2, 3].map((i) => <Skeleton key={i} className="h-12 rounded-md" />)}
        </div>
      </section>

      <RuleList title="Exclude" hint="Never counted." list="exclude" rules={draft.exclude ?? []} other="alwaysCount" draft={draft} setDraft={setDraft} maxBytes={maxBytes}>
        {me && (
          <div className="flex flex-wrap gap-1.5">
            <Button size="xs" variant="ghost" icon={UserX} onClick={() => add("exclude", { kind: "ip", value: me, note: "My visits" })}>
              Exclude my visits ({me})
            </Button>
            {networkOf(me) && (
              <Button size="xs" variant="ghost" icon={UserX} onClick={() => add("exclude", { kind: "cidr", value: networkOf(me)!, note: "My network" })}>
                Exclude my network
              </Button>
            )}
          </div>
        )}
      </RuleList>
      <RuleList title="Always count" hint="Counted even when a preset or an Exclude rule matches." list="alwaysCount" rules={draft.alwaysCount ?? []} other="exclude" draft={draft} setDraft={setDraft} maxBytes={maxBytes} />

      <TestBox resource={resource} draft={draft} onAdd={add} />
      <PreviewBox resource={resource} draft={draft} />
    </div>
  );
}

const KINDS = (Object.keys(KIND_LABEL) as RuleKind[]).map((k) => ({ value: k, label: KIND_LABEL[k] }));

function RuleList({
  title,
  hint,
  list,
  other,
  rules,
  draft,
  setDraft,
  maxBytes,
  children,
}: {
  title: string;
  hint: string;
  list: List;
  other: List;
  rules: AnalyticsRule[];
  draft: AnalyticsConfig;
  setDraft: (c: AnalyticsConfig) => void;
  maxBytes: number;
  children?: ReactNode;
}) {
  const [text, setText] = useState("");
  const [kind, setKind] = useState<RuleKind | null>(null); // null: follow the guess
  const g = guess(text);
  const next: AnalyticsRule = { kind: kind ?? g.kind, value: kind && kind !== g.kind ? text.trim() : g.value };
  const problem = text.trim() ? ruleProblem(next, maxBytes) : null;
  const submit = () => {
    if (!text.trim() || problem) return;
    setDraft({ ...draft, [list]: addRule(draft[list], next) });
    setText("");
    setKind(null);
  };
  return (
    <section className="flex flex-col gap-2">
      <h3 className="text-xs font-medium text-fg-muted">
        {title} <span className="font-normal text-fg-subtle">· {hint}</span>
      </h3>
      <div className="flex flex-col">
        <AnimatePresence initial={false}>
          {rules.map((r) => (
            <RuleRow
              key={r.kind + "|" + r.value}
              r={r}
              problem={ruleProblem(r, maxBytes)}
              onRemove={() => setDraft({ ...draft, [list]: removeRule(draft[list], r) })}
              onMove={() => setDraft({ ...draft, [list]: removeRule(draft[list], r), [other]: addRule(draft[other], r) })}
              moveLabel={other === "exclude" ? "Move to Exclude" : "Move to Always count"}
            />
          ))}
        </AnimatePresence>
        {rules.length === 0 && <p className="flex h-7 items-center text-xs text-fg-subtle">No rules.</p>}
      </div>
      <form
        className="flex items-start gap-1.5"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        <Select<RuleKind> aria-label="Rule kind" value={kind ?? g.kind} onChange={setKind} items={KINDS} className="w-44 shrink-0" />
        <div className="flex min-w-0 flex-1 flex-col gap-1">
          <Input mono value={text} onChange={(e) => setText(e.target.value)} placeholder="Googlebot, 203.0.113.9, 10.0.0.0/8, AS15169 or /regex/" aria-invalid={!!problem || undefined} />
          <p className={cn("h-4 text-2xs", problem ? "text-danger" : "text-fg-subtle")}>{problem ?? (text.trim() && !kind ? `Read as: ${KIND_LABEL[g.kind]}` : "")}</p>
        </div>
        <IconButton label={`Add to ${title}`} icon={Plus} size="icon-sm" type="submit" disabled={!text.trim() || !!problem} />
      </form>
      {children}
    </section>
  );
}

function RuleRow({ r, problem, onRemove, onMove, moveLabel }: { r: AnalyticsRule; problem: string | null; onRemove: () => void; onMove: () => void; moveLabel: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const entries = (): MenuEntry[] => [
    { kind: "item", label: moveLabel, icon: RefreshCw, onSelect: onMove },
    { kind: "item", label: "Copy value", icon: Copy, onSelect: () => void copy(r.value, "Rule") },
    { kind: "separator" },
    { kind: "item", label: "Remove", icon: Trash2, danger: true, onSelect: onRemove },
  ];
  const menu = useContextMenu(entries);
  return (
    <motion.div
      layout={reduce ? false : "position"}
      initial={reduce ? false : { opacity: 0, y: -4 }}
      animate={{ opacity: 1, y: 0 }}
      exit={{ opacity: 0, transition: { duration: 0.1 } }}
      transition={spring}
      onContextMenu={menu}
      className="group/row grid h-8 grid-cols-[9rem_minmax(0,1fr)_auto] items-center gap-2 rounded-sm px-1 text-xs hover:bg-tint/[0.04]"
    >
      <span className="truncate text-fg-subtle">{KIND_LABEL[r.kind]}</span>
      <span className="flex min-w-0 items-baseline gap-2">
        <span className={cn("truncate font-mono", problem && "text-danger")} title={problem ?? r.value}>
          {r.value}
        </span>
        {r.note && <span className="truncate text-2xs text-fg-subtle">{r.note}</span>}
      </span>
      <IconButton label="Remove" icon={Trash2} size="icon-sm" className="opacity-0 transition-opacity group-hover/row:opacity-100 focus-visible:opacity-100" onClick={onRemove} />
    </motion.div>
  );
}

/** Runs the draft against a user agent and an address as you type (after a short pause). */
function TestBox({ resource, draft, onAdd }: { resource: Resource; draft: AnalyticsConfig; onAdd: (l: List, r: AnalyticsRule) => void }) {
  const [ua, setUA] = useState("");
  const [addr, setAddr] = useState("");
  const [res, setRes] = useState<AnalyticsTestResult | { error: string } | null>(null);
  const body = JSON.stringify(draft); // a string, so an equal draft does not test again
  useEffect(() => {
    if (!ua.trim() && !addr.trim()) return;
    let live = true;
    const t = setTimeout(() => {
      analyticsApi
        .test(resource.id, { userAgent: ua, address: addr.trim(), config: JSON.parse(body) as AnalyticsConfig })
        .then((r) => live && setRes(r))
        .catch((e: unknown) => live && setRes({ error: errorText(e) }));
    }, 250);
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [ua, addr, body, resource.id]);
  const shown = ua.trim() || addr.trim() ? res : null;
  const net = addr.trim() ? networkOf(addr.trim()) : null;
  return (
    <section className="flex flex-col gap-2">
      <h3 className="text-xs font-medium text-fg-muted">
        Test <span className="font-normal text-fg-subtle">· with these filters, before staging</span>
      </h3>
      <div className="grid grid-cols-[minmax(0,2fr)_minmax(0,1fr)] gap-1.5">
        <Input mono value={ua} onChange={(e) => setUA(e.target.value)} placeholder="User agent" aria-label="User agent to test" />
        <Input mono value={addr} onChange={(e) => setAddr(e.target.value)} placeholder="Address" aria-label="Address to test" />
      </div>
      <div className="flex min-h-8 items-center gap-2 text-xs" aria-live="polite">
        {shown && "error" in shown ? (
          <span className="text-danger">{shown.error}</span>
        ) : shown ? (
          <>
            {shown.counted ? <CircleCheck size={14} className="shrink-0 text-live" aria-hidden /> : <CircleSlash size={14} className="shrink-0 text-warning" aria-hidden />}
            <span className="min-w-0 flex-1 text-pretty">
              <span className="font-medium">{shown.counted ? "Counted" : "Not counted"}</span> <span className="text-fg-muted">{shown.why}</span>
              {(shown.country || shown.asn) && <span className="ml-1 font-mono text-2xs text-fg-subtle">{[shown.country, shown.asn ? `AS${shown.asn}` : ""].filter(Boolean).join(" ")}</span>}
            </span>
            {shown.counted && ua.trim() && (
              <Button size="xs" variant="ghost" onClick={() => onAdd("exclude", { kind: "ua", value: ua.trim() })}>
                Exclude this user agent
              </Button>
            )}
            {shown.counted && net && (
              <Button size="xs" variant="ghost" onClick={() => onAdd("exclude", { kind: "cidr", value: net })}>
                Exclude {net}
              </Button>
            )}
          </>
        ) : (
          <span className="text-fg-subtle">Type a user agent or an address.</span>
        )}
      </div>
    </section>
  );
}

/** What the draft would have kept out of the last days' logs, next to what the applied filters keep out. */
function PreviewBox({ resource, draft }: { resource: Resource; draft: AnalyticsConfig }) {
  const [state, setState] = useState<{ key: string; p?: AnalyticsPreview; error?: string; busy?: boolean } | null>(null);
  const key = configKey(draft);
  const days = Math.round(useNumberSetting("analytics.preview.window", 7 * 864e5) / 864e5) || 7;
  const run = async () => {
    setState({ key, busy: true });
    try {
      setState({ key, p: await analyticsApi.preview(resource.id, draft) });
    } catch (e) {
      setState({ key, error: errorText(e) });
    }
  };
  const p = state?.p;
  const stale = state && state.key !== key;
  return (
    <section className="flex flex-col gap-2">
      <h3 className="text-xs font-medium text-fg-muted">
        Preview <span className="font-normal text-fg-subtle">· on the last {days} days of logs</span>
      </h3>
      <div className="flex min-h-9 items-center gap-3 rounded-md bg-surface-2 px-3 text-xs shadow-[0_0_0_1px_var(--color-line)]">
        {state?.busy ? (
          <>
            <SpinnerScan size={14} />
            <span className="text-fg-muted">Reading the logs…</span>
          </>
        ) : state?.error ? (
          <span className="text-danger">
            <SettingText text={state.error} />
          </span>
        ) : p ? (
          <span className={cn("min-w-0 flex-1", stale && "opacity-50")}>
            Would keep out <span className="font-mono font-medium tabular">{percent(p.proposed.share)}</span> of {p.lines.toLocaleString()} requests
            <span className="text-fg-subtle"> (now {percent(p.current.share)})</span>
            {!p.complete && <span className="text-fg-subtle"> · newest lines only (analytics.preview.max_lines)</span>}
          </span>
        ) : (
          <span className="flex-1 text-fg-subtle">See what these filters would have kept out before you stage them.</span>
        )}
        <span className="flex-1" />
        <Button size="xs" variant="ghost" onClick={run} disabled={state?.busy}>
          {p && !stale ? "Again" : "Preview"}
        </Button>
      </div>
    </section>
  );
}
