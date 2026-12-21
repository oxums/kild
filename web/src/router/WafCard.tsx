// Managed rules on a service's Router tab (D217): the OWASP Core Rule Set run
// by Coraza in n/caddy's gate. One card: on/off, Detect only or Block, the
// paranoia level (CRS's own wording for each level), the anomaly threshold,
// the exclusions, and what the firewall matched over ui.router.waf_days read
// from the HTTP logs, each with "Exclude…". Detect only is the default: the
// card then counts what would have been blocked, so the owner can tune before
// blocking (CRS's tuning guide; Cloudflare's "log" action before "block").
// Every change stages config.waf like any setting. The card's context menu
// carries the same actions.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Shield, ShieldCheck, ShieldOff, Trash2, Undo2, ClipboardCopy, Plus, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import { api } from "@/api/api";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText, stage } from "@/panel/ops";
import { SettingLink } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { SpinnerScan } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { countHits, PARANOIA, parseIds, pathLabel, WAF_LOG_QUERY } from "./waf";
import { wafApi, wafRulesKey, wafViewKey, type WafExclusion, type WafPolicy } from "./wafApi";
import { addWafExclusion, wafEntries } from "./wafMenu";

const card = "flex flex-col gap-2.5 rounded-[12px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]";

export function WafCard({ envId, resource }: { envId: string; resource: Resource }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const days = useSetting("ui.router.waf_days");
  const limit = useSetting("ui.router.waf_limit");
  const own = resource.config?.waf as WafPolicy | undefined;
  const pol: WafPolicy = own ?? {};
  // The view follows the draft (the server reads it), so refetch when config.waf changes.
  const view = useQuery({ queryKey: [...wafViewKey(resource.id), JSON.stringify(own ?? null)], queryFn: () => wafApi.view(resource.id) });
  const v = view.data;
  const on = v?.on ?? false;
  const rules = useQuery({ queryKey: wafRulesKey, queryFn: () => wafApi.rules(), staleTime: Infinity, enabled: on });
  const hits = useQuery({
    queryKey: ["waf.hits", resource.id, days, limit],
    queryFn: async () => countHits((await api.logs(resource.id, { q: WAF_LOG_QUERY, regex: true, since: Date.now() - days * 86_400_000, limit })).map((l) => l.text)),
    enabled: on,
    staleTime: 30_000,
  });

  const put = (next: WafPolicy | undefined, what: string) => {
    const { waf: _, ...rest } = resource.config ?? {};
    return stage(envId, resource.id, { config: next ? { ...rest, waf: next } : rest }, what).then((cs) => (void qc.invalidateQueries({ queryKey: wafViewKey(resource.id) }), cs));
  };
  const set = (patch: Partial<WafPolicy>, what: string) => put({ ...pol, ...patch }, what);
  const eff = v?.effective;
  const mode = eff?.mode ?? "detect";
  const exclusions = pol.exclusions ?? [];
  const removeExclusion = (i: number) => set({ exclusions: exclusions.filter((_, k) => k !== i) }, "firewall exclusion");
  const editable = !!v?.canEdit && !!v.flag;

  const entries = (): MenuEntry[] => [
    { kind: "item", label: on ? "Turn the firewall off" : "Turn the firewall on", icon: on ? ShieldOff : ShieldCheck, disabled: !editable && "You can't change this service", onSelect: () => void set({ enabled: !on }, "firewall") },
    { kind: "item", label: "Detect only", checked: mode === "detect", disabled: !on && "Turn the firewall on first", onSelect: () => void set({ mode: "detect" }, "firewall mode") },
    { kind: "item", label: "Block", checked: mode === "block", disabled: !on && "Turn the firewall on first", onSelect: () => void set({ mode: "block" }, "firewall mode") },
    { kind: "separator" },
    { kind: "item", label: "Follow the settings", icon: Undo2, disabled: !own && "Already following them", onSelect: () => void put(undefined, "firewall") },
    { kind: "item", label: "Copy CLI command", icon: ClipboardCopy, onSelect: () => void copy(`kild waf ${resource.name}`, "command") },
  ];
  const menu = useContextMenu(entries);
  const without = v?.routersWithout ?? [];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu's actions are controls on the card too
    <div onContextMenu={menu} className={card}>
      <div className="flex items-start gap-2">
        <Shield size={15} className="mt-0.5 shrink-0 text-fg-muted" aria-hidden />
        <div className="min-w-0 flex-1">
          <h4 className="text-[13px] font-medium">
            Managed rules <span className="font-normal text-fg-subtle">OWASP Core Rule Set{v ? ` ${v.version}` : ""}</span>
          </h4>
          <p className="text-2xs text-fg-subtle">
            {view.error
              ? `Couldn't read the firewall: ${errorText(view.error)}. A new service has one once its first change is applied.`
              : !v
              ? "\u00a0"
              : !v.flag
                ? "Turned off for this instance (flags.waf). An admin turns it on in Settings › Feature flags."
                : on
                  ? mode === "block"
                    ? "Blocks SQL injection, cross-site scripting, path traversal and other attacks with 403."
                    : "Detect only: matches are logged, nothing is blocked. Tune, then switch to Block."
                  : "Off. On, it checks every request for attacks, starting in Detect only. Default: "}
            {v && !on && v.flag && <SettingLink k="waf.enabled" />}
          </p>
        </div>
        <Switch checked={on} onCheckedChange={(c) => void set({ enabled: c }, "firewall")} disabled={!editable} aria-label="Firewall" />
      </div>

      {without.length > 0 && on && (
        <p className="flex items-start gap-1.5 text-2xs text-paused">
          <TriangleAlert size={12} className="mt-px shrink-0" aria-hidden />
          <span>
            {without.join(", ")} can't run the firewall, so requests through {without.length === 1 ? "it" : "them"} get 503. Route this service through n/caddy, or turn the firewall off.
          </span>
        </p>
      )}

      <AnimatePresence initial={false}>
        {on && eff && (
          <motion.div key="waf" initial={{ height: 0, opacity: 0, y: reduce ? 0 : -4 }} animate={{ height: "auto", opacity: 1, y: 0 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-3 pt-0.5">
              <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
                <Segmented
                  size="sm"
                  aria-label="Mode"
                  value={mode}
                  onChange={(m) => void set({ mode: m }, "firewall mode")}
                  items={[
                    { value: "detect", label: "Detect only" },
                    { value: "block", label: "Block" },
                  ]}
                />
                <div className="flex items-center gap-1.5">
                  <span className="text-xs text-fg-muted">Paranoia</span>
                  <Segmented
                    size="sm"
                    aria-label="Paranoia level"
                    value={String(eff.paranoia) as "1" | "2" | "3" | "4"}
                    onChange={(p) => void set({ paranoia: Number(p) }, "firewall paranoia level")}
                    items={(["1", "2", "3", "4"] as const).map((p) => ({ value: p, label: p }))}
                  />
                </div>
                <Threshold value={eff.threshold} onSet={(n) => void set({ threshold: n }, "firewall threshold")} />
              </div>
              <p className="-mt-1.5 min-h-4 truncate text-2xs text-fg-subtle">{PARANOIA[eff.paranoia]}</p>

              <Matches
                days={days}
                loading={hits.isFetching}
                error={hits.error}
                data={hits.data}
                mode={mode}
                messages={new Map((rules.data?.rules ?? []).map((r) => [r.id, r.message]))}
                onExclude={(id, path) => void addWafExclusion(resource.id, [id], path)}
                entries={(id, path) => wafEntries(resource.id, [id], path)}
              />

              <Exclusions list={exclusions} known={rules.data ? new Set(rules.data.rules.map((r) => r.id)) : undefined} version={v?.version ?? ""} onRemove={removeExclusion} onAdd={(e) => set({ exclusions: [...exclusions, e] }, "firewall exclusion")} />
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function Threshold({ value, onSet }: { value: number; onSet(n: number): void }) {
  const [text, setText] = useState<string | null>(null);
  const id = useId();
  const n = Number(text);
  const bad = text !== null && !(Number.isInteger(n) && n >= 1 && n <= 10000);
  const commit = () => {
    if (text !== null && !bad && n !== value) onSet(n);
    setText(null);
  };
  return (
    <span className="flex items-center gap-1.5 text-xs text-fg-muted" title="The anomaly score that blocks. 5 is one critical match (the Core Rule Set's default); higher blocks less.">
      <label htmlFor={id}>Threshold</label>
      <Input
        id={id}
        value={text ?? String(value)}
        onChange={(e) => setText(e.target.value)}
        onBlur={commit}
        onKeyDown={(e) => {
          if (e.key === "Enter") commit();
          if (e.key === "Escape") setText(null);
        }}
        inputMode="numeric"
        aria-invalid={bad}
        className={cn("h-7 w-16 tabular-nums", bad && "text-crashed")}
      />
    </span>
  );
}

function Matches({
  days,
  loading,
  error,
  data,
  mode,
  messages,
  onExclude,
  entries,
}: {
  days: number;
  loading: boolean;
  error: unknown;
  data?: ReturnType<typeof countHits>;
  mode: string;
  messages: Map<number, string>;
  onExclude(id: number, path: string): void;
  entries(id: number, path: string): MenuEntry[];
}) {
  const top = (data?.rules ?? []).slice(0, 5);
  return (
    <div className="flex flex-col gap-1">
      <div className="flex min-h-5 items-center gap-2 text-xs">
        <span className="font-medium">Last {days === 1 ? "day" : `${days} days`}</span>
        {data ? (
          <span className="text-fg-muted tabular-nums">
            {data.blocked} blocked · <span className={cn(mode === "detect" && data.detected > 0 && "text-paused")}>{data.detected} would have been blocked</span>
          </span>
        ) : error ? (
          <span className="text-crashed">Couldn't read the HTTP logs: {errorText(error)}</span>
        ) : null}
        {loading && <SpinnerScan size={12} className="text-fg-subtle" />}
        <SettingLink k="ui.router.waf_days" className="ml-auto" />
      </div>
      {data && !top.length && <p className="text-2xs text-fg-subtle">Nothing matched. Clean traffic, or nobody has visited yet.</p>}
      {top.map((r) => (
        <Match key={r.id} id={r.id} n={r.n} path={r.path} message={messages.get(r.id)} onExclude={() => onExclude(r.id, r.path)} entries={() => entries(r.id, r.path)} />
      ))}
    </div>
  );
}

function Match({ id, n, path, message, onExclude, entries }: { id: number; n: number; path: string; message?: string; onExclude(): void; entries(): MenuEntry[] }) {
  const menu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Exclude is also a button
    <div onContextMenu={menu} className="flex items-center gap-2 text-xs">
      <span className="w-14 shrink-0 font-mono text-fg-muted">{id}</span>
      <span className="min-w-0 flex-1 truncate" title={message}>
        {message ?? "\u00a0"}
        <span className="text-fg-subtle"> · {path}</span>
      </span>
      <span className="w-10 shrink-0 text-right text-fg-muted tabular-nums">{n}×</span>
      <Button size="xs" variant="ghost" icon={ShieldOff} onClick={onExclude}>
        Exclude…
      </Button>
    </div>
  );
}

function Exclusions({ list, known, version, onRemove, onAdd }: { list: WafExclusion[]; known?: Set<number>; version: string; onRemove(i: number): void; onAdd(e: WafExclusion): Promise<unknown> }) {
  const [ids, setIds] = useState("");
  const [path, setPath] = useState("");
  const parsed = parseIds(ids);
  const unknown = known ? parsed.ids.filter((i) => !known.has(i)) : [];
  const badPath = path.trim() !== "" && !path.trim().startsWith("/");
  const problem = parsed.bad.length
    ? `${parsed.bad.join(", ")}: rule ids are six digits, like 942100.`
    : unknown.length
      ? `${unknown.join(", ")}: not a request rule in Core Rule Set ${version}. List them with kild waf rules.`
      : badPath
        ? "Paths start with /, like /search or /api/*."
        : "";
  return (
    <div className="flex flex-col gap-1">
      <span className="text-xs font-medium">Exclusions</span>
      <AnimatePresence initial={false}>
        {list.map((e, i) => (
          <motion.div key={`${e.path ?? ""}:${e.rules.join(",")}`} layout initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden">
            <div className="flex items-center gap-2 text-xs">
              <span className="min-w-0 flex-1 truncate">
                <span className="font-mono">{e.rules.join(", ")}</span>
                <span className="text-fg-subtle"> on {pathLabel(e.path)}</span>
              </span>
              <Button size="xs" variant="ghost" icon={Trash2} aria-label={`Remove the exclusion of ${e.rules.join(", ")}`} onClick={() => onRemove(i)} />
            </div>
          </motion.div>
        ))}
      </AnimatePresence>
      {!list.length && <p className="text-2xs text-fg-subtle">None. Add one from a match above, or by rule id here.</p>}
      <div className="flex items-center gap-1.5">
        <Input value={ids} onChange={(e) => setIds(e.target.value)} placeholder="942100 942190" mono aria-label="Rule ids" className="h-7 w-36" />
        <Input value={path} onChange={(e) => setPath(e.target.value)} placeholder="every path, or /search" mono aria-label="Path" className="h-7 min-w-0 flex-1" />
        <Button
          size="xs"
          icon={Plus}
          disabled={!parsed.ids.length || !!problem}
          onClick={() =>
            onAdd({ rules: parsed.ids, path: path.trim() }).then((staged) => {
              if (!staged) return; // the toast said why; keep what was typed
              setIds("");
              setPath("");
            })
          }
        >
          Add
        </Button>
      </div>
      <p className="min-h-4 text-2xs text-crashed">{problem}</p>
    </div>
  );
}
