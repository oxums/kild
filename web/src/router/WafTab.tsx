// A service's WAF tab, a section of Settings (D217): the OWASP Core Rule Set
// run by Coraza in n/caddy's gate. From top to bottom in the order you need
// them: on or off, Detect only or Block, what it matched over
// ui.router.waf_days (read from the HTTP logs, each with "Exclude…"), how
// strict it is, and the exclusions. Detect only is the default: the tab then
// counts what would have been blocked, so the owner tunes before blocking
// (CRS's paranoia and anomaly scoring guides; Cloudflare's OWASP ruleset page
// has the same three controls: paranoia, threshold, log or block).
// Every change stages config.waf like any setting. The header's context menu
// carries the same actions.
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { ClipboardCopy, Eye, MoreHorizontal, Plus, Shield, ShieldCheck, ShieldOff, Trash2, TriangleAlert, Undo2, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState, type ReactNode } from "react";
import { api } from "@/api/api";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText, stage } from "@/panel/ops";
import { SettingLink, SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { rovingKeys } from "@/ui/roving";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { countHits, effectiveWaf, PARANOIA, parseIds, pathLabel, WAF_LOG_QUERY, type WafCounts } from "./waf";
import { wafApi, wafRulesKey, wafViewKey, type WafExclusion, type WafPolicy } from "./wafApi";
import { addWafExclusion, wafEntries } from "./wafMenu";

const card = "rounded-[14px] bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]";
const CATCHES = ["SQL injection", "Cross-site scripting", "Path traversal", "Command injection", "Scanners"];

type Mode = "detect" | "block";
const MODES: { value: Mode; label: string; text: string; icon: LucideIcon }[] = [
  { value: "detect", label: "Detect only", text: "Logs matches, lets every request through.", icon: Eye },
  { value: "block", label: "Block", text: "Answers matching requests with 403.", icon: ShieldCheck },
];

export function WafTab({ envId, resource }: { envId: string; resource: Resource }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const days = useSetting("ui.router.waf_days");
  const limit = useSetting("ui.router.waf_limit");
  const own = (resource.config?.waf ?? undefined) as WafPolicy | undefined;
  // The view follows the draft (the server reads it), so refetch when config.waf changes; the old one stays up meanwhile.
  const view = useQuery({ queryKey: [...wafViewKey(resource.id), JSON.stringify(own ?? null)], queryFn: () => wafApi.view(resource.id), placeholderData: keepPreviousData });
  const v = view.data;
  // From the policy at hand, not the refetch, so a click shows at once.
  const eff = v && effectiveWaf(v, own);
  const on = eff?.on ?? false;
  const rules = useQuery({ queryKey: wafRulesKey, queryFn: () => wafApi.rules(), staleTime: Infinity, enabled: on });
  const hits = useQuery({
    queryKey: ["waf.hits", resource.id, days, limit],
    queryFn: async () => countHits((await api.logs(resource.id, { q: WAF_LOG_QUERY, regex: true, since: Date.now() - days * 86_400_000, limit })).map((l) => l.text)),
    enabled: on,
    staleTime: 30_000,
  });

  if (view.isError && !v)
    return (
      <div role="alert" className="flex flex-col items-start gap-2 rounded-md bg-danger/10 px-3 py-2.5 text-[13px]">
        <span className="text-danger">
          <SettingText text={`Couldn't read the firewall: ${errorText(view.error)}`} />
        </span>
        <span className="text-xs text-fg-muted">A new service has one once its first change is applied.</span>
        <Button size="sm" onClick={() => view.refetch()}>
          Try again
        </Button>
      </div>
    );
  if (!v || !eff)
    return (
      <div className="flex flex-col gap-3" aria-busy aria-label="Loading the firewall">
        <Skeleton className="h-[76px] w-full rounded-[14px]" />
        <Skeleton className="h-[84px] w-full rounded-[14px]" />
        <Skeleton className="h-40 w-full rounded-[14px]" />
      </div>
    );

  const editable = v.canEdit && v.flag;
  const put = (next: WafPolicy | null, what: string) =>
    // null, not a missing key: config is merged on the server, and a missing key means unchanged.
    stage(envId, resource.id, { config: { ...resource.config, waf: next } }, what).then((cs) => (void qc.invalidateQueries({ queryKey: wafViewKey(resource.id) }), cs));
  const set = (patch: Partial<WafPolicy>, what: string) => put({ ...own, ...patch }, what);
  const exclusions = own?.exclusions ?? [];
  const without = v.routersWithout ?? [];
  const noEdit = !v.flag ? "Turned off for this instance (flags.waf)" : !v.canEdit ? "Changing it needs Edit on this environment" : false;
  const notOn = noEdit || (!on && "Turn the firewall on first");

  const entries = (): MenuEntry[] => [
    { kind: "item", label: on ? "Turn the firewall off" : "Turn the firewall on", icon: on ? ShieldOff : ShieldCheck, disabled: noEdit, onSelect: () => void set({ enabled: !on }, "firewall") },
    { kind: "separator" },
    ...MODES.map((m): MenuEntry => ({ kind: "item", label: m.label, checked: on && eff.mode === m.value, disabled: notOn, onSelect: () => void set({ mode: m.value }, "firewall mode") })),
    {
      kind: "submenu",
      label: "Paranoia level",
      disabled: notOn,
      items: [1, 2, 3, 4].map((p) => ({ kind: "item", label: `Level ${p}`, checked: eff.paranoia === p, onSelect: () => void set({ paranoia: p }, "firewall paranoia level") })),
    },
    { kind: "separator" },
    { kind: "item", label: "Follow the settings", icon: Undo2, disabled: noEdit || (!own && "Already following them"), onSelect: () => void put(null, "firewall") },
    { kind: "item", label: "Copy CLI command", icon: ClipboardCopy, onSelect: () => void copy(`kild waf ${resource.name}`, "command") },
  ];

  return (
    <div className="flex flex-col gap-3">
      <Header on={on} mode={eff.mode} version={v.version} disabled={!!noEdit} entries={entries} onChange={(c) => void set({ enabled: c }, "firewall")} />

      {!v.flag && (
        <Warn>
          The firewall is turned off for this instance. An admin turns it on with <SettingLink k="flags.waf" />.
        </Warn>
      )}
      {on && without.length > 0 && (
        <Warn>
          {without.join(", ")} can't run the firewall, so requests through {without.length === 1 ? "it" : "them"} get 503. Route this service through n/caddy, or turn the firewall off.
        </Warn>
      )}

      <AnimatePresence initial={false} mode="popLayout">
        {on ? (
          <motion.div key="on" initial={{ opacity: 0, y: reduce ? 0 : 8 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring} className="flex flex-col gap-5">
            <ModeCards value={eff.mode} disabled={!editable} onChange={(m) => void set({ mode: m }, "firewall mode")} />
            <Activity
              days={days}
              limit={limit}
              loading={hits.isFetching}
              error={hits.error}
              data={hits.data}
              mode={eff.mode}
              messages={new Map((rules.data?.rules ?? []).map((r) => [r.id, r.message]))}
              canExclude={editable}
              onExclude={(id, path) => void addWafExclusion(resource.id, [id], path)}
              entries={(id, path) => wafEntries(resource.id, [id], path)}
            />
            <Section title="Sensitivity">
              <div className={cn(card, "divide-y divide-line")}>
                <div className="flex flex-col gap-2 px-3 py-2.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="text-[13px] font-medium">Paranoia level</span>
                    <Segmented
                      size="sm"
                      aria-label="Paranoia level"
                      value={String(eff.paranoia)}
                      onChange={(p) => void set({ paranoia: Number(p) }, "firewall paranoia level")}
                      items={["1", "2", "3", "4"].map((p) => ({ value: p, label: p, disabled: noEdit || undefined }))}
                    />
                  </div>
                  {/* Every level's words share one cell, so switching never moves the rows below. */}
                  <p className="grid text-xs text-pretty text-fg-muted">
                    {[1, 2, 3, 4].map((p) => (
                      <span
                        key={p}
                        aria-hidden={p !== eff.paranoia || undefined}
                        className={cn("col-start-1 row-start-1 transition-opacity duration-[calc(160ms*var(--k-dur,1))] ease-out", p !== eff.paranoia && "opacity-0")}
                      >
                        {PARANOIA[p]}
                      </span>
                    ))}
                  </p>
                </div>
                <Threshold value={eff.threshold} disabled={!editable} onSet={(n) => void set({ threshold: n }, "firewall threshold")} />
              </div>
            </Section>
            <Exclusions
              list={exclusions}
              disabled={!editable}
              known={rules.data ? new Set(rules.data.rules.map((r) => r.id)) : undefined}
              version={v.version}
              onRemove={(i) => void set({ exclusions: exclusions.filter((_, k) => k !== i) }, "firewall exclusion")}
              onAdd={(e) => set({ exclusions: [...exclusions, e] }, "firewall exclusion")}
            />
          </motion.div>
        ) : (
          v.flag && (
            <motion.div key="off" initial={{ opacity: 0, y: reduce ? 0 : 8 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring} className="flex flex-col gap-3 px-1">
              <p className="text-[13px] text-pretty text-fg-muted">Checks every request for known attacks before it reaches {resource.name}.</p>
              <ul className="flex flex-wrap gap-1.5" aria-label="What it looks for">
                {CATCHES.map((c) => (
                  <li key={c} className="rounded-full bg-tint/[0.05] px-2.5 py-1 text-xs text-fg-muted">
                    {c}
                  </li>
                ))}
              </ul>
              <p className="text-xs text-pretty text-fg-subtle">
                {eff.mode === "detect" ? "It starts in Detect only: you see what it would have stopped, and nothing is blocked until you choose Block." : "It starts in Block here (waf.mode): matching requests get 403 as soon as it is on."} Default for services:{" "}
                <SettingLink k="waf.enabled" />
              </p>
            </motion.div>
          )
        )}
      </AnimatePresence>
    </div>
  );
}

function Warn({ children }: { children: ReactNode }) {
  return (
    <p className="k-rise flex items-start gap-2 rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty">
      <TriangleAlert size={14} className="mt-px shrink-0 text-paused" aria-hidden />
      <span>{children}</span>
    </p>
  );
}

function Section({ title, aside, children }: { title: string; aside?: ReactNode; children: ReactNode }) {
  return (
    <section className="flex flex-col gap-2">
      <div className="flex min-h-5 items-center gap-2 px-1">
        <h3 className="text-[13px] font-semibold">{title}</h3>
        <span className="flex-1" />
        {aside}
      </div>
      {children}
    </section>
  );
}

function Header({ on, mode, version, disabled, entries, onChange }: { on: boolean; mode: Mode; version: string; disabled: boolean; entries(): MenuEntry[]; onChange(on: boolean): void }) {
  const menu = useContextMenu(entries);
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const state = !on ? "off" : mode;
  const Icon = state === "off" ? Shield : state === "block" ? ShieldCheck : Eye;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu's actions are controls on the tab too
    <div onContextMenu={menu} className={cn(card, "flex items-center gap-3 px-3 py-3")}>
      <span
        className={cn(
          "grid size-10 shrink-0 place-items-center rounded-[11px] transition-colors duration-[calc(240ms*var(--k-dur,1))] ease-out",
          state === "off" ? "bg-tint/[0.06] text-fg-muted" : state === "block" ? "bg-live/15 text-live" : "bg-accent/15 text-accent",
        )}
      >
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={state} initial={{ opacity: 0, scale: reduce ? 1 : 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.6, transition: { duration: 0.1 } }} transition={bouncy}>
            <Icon size={20} strokeWidth={1.8} aria-hidden />
          </motion.span>
        </AnimatePresence>
      </span>
      <div className="min-w-0 flex-1">
        <h2 className="truncate text-sm font-semibold">Web application firewall</h2>
        <p className="truncate text-xs text-fg-muted">{state === "off" ? "Off" : state === "block" ? "Blocking attacks" : "Watching, nothing is blocked"}</p>
        <p className="truncate text-2xs text-fg-subtle">OWASP Core Rule Set {version}</p>
      </div>
      <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu(e, entries)} />
      <Switch checked={on} onCheckedChange={onChange} disabled={disabled} aria-label="Firewall" />
    </div>
  );
}

function ModeCards({ value, disabled, onChange }: { value: Mode; disabled: boolean; onChange(m: Mode): void }) {
  const spring = useSpring("snappy");
  const id = useId();
  return (
    <div role="radiogroup" tabIndex={-1} aria-label="When a request matches" className="grid grid-cols-2 gap-2" onKeyDown={(e) => !disabled && rovingKeys(e, MODES, value, onChange)}>
      {MODES.map((m) => {
        const active = m.value === value;
        return (
          <button
            key={m.value}
            type="button"
            // a button with role=radio is the APG radio-group pattern
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
            role="radio"
            aria-checked={active}
            disabled={disabled}
            tabIndex={active ? 0 : -1}
            onClick={() => !active && onChange(m.value)}
            className={cn(
              card,
              "relative flex flex-col gap-1 px-3 py-2.5 text-left outline-none k-ring",
              "transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:not-disabled:scale-[0.98] disabled:cursor-not-allowed disabled:opacity-60",
              !active && "hover:not-disabled:bg-surface-3",
            )}
          >
            {active && <motion.span layoutId={`waf-mode-${id}`} transition={spring} className="pointer-events-none absolute inset-0 rounded-[14px] bg-accent/[0.07] shadow-[0_0_0_1.5px_var(--color-accent)]" />}
            <span className="relative flex items-center gap-1.5 text-[13px] font-medium">
              <m.icon size={14} className={cn("shrink-0", active ? "text-accent" : "text-fg-muted")} aria-hidden />
              {m.label}
            </span>
            <span className="relative text-xs text-pretty text-fg-muted">{m.text}</span>
          </button>
        );
      })}
    </div>
  );
}

function Activity({
  days,
  limit,
  loading,
  error,
  data,
  mode,
  messages,
  canExclude,
  onExclude,
  entries,
}: {
  days: number;
  limit: number;
  loading: boolean;
  error: unknown;
  data?: WafCounts;
  mode: Mode;
  messages: Map<number, string>;
  canExclude: boolean;
  onExclude(id: number, path: string): void;
  entries(id: number, path: string): MenuEntry[];
}) {
  const top = (data?.rules ?? []).slice(0, 5);
  const max = top[0]?.n ?? 1;
  const total = data ? data.blocked + data.detected : 0;
  return (
    <Section
      title={`Last ${days === 1 ? "day" : `${days} days`}`}
      aside={
        <>
          <span className="grid size-3.5 place-items-center">{loading && <SpinnerScan size={12} className="text-fg-subtle" />}</span>
          <SettingLink k="ui.router.waf_days" className="text-2xs" />
        </>
      }
    >
      <div className={cn(card, "overflow-hidden")}>
        <dl className="grid grid-cols-2 divide-x divide-line">
          <Stat label="Blocked" n={data?.blocked} capped={total >= limit} tone={data?.blocked ? "text-live" : undefined} />
          <Stat label="Would have been blocked" n={data?.detected} capped={total >= limit} tone={mode === "detect" && data?.detected ? "text-paused" : undefined} />
        </dl>
        {error ? (
          <p role="alert" className="border-t border-line px-3 py-2.5 text-xs text-danger">
            <SettingText text={`Couldn't read the HTTP logs: ${errorText(error)}`} />
          </p>
        ) : top.length ? (
          <ul aria-label="Rules matched most" className="flex flex-col border-t border-line py-1">
            {top.map((r) => (
              <Match key={r.id} id={r.id} n={r.n} share={r.n / max} path={r.path} message={messages.get(r.id)} canExclude={canExclude} onExclude={() => onExclude(r.id, r.path)} entries={() => entries(r.id, r.path)} />
            ))}
          </ul>
        ) : (
          <p className="border-t border-line px-3 py-2.5 text-xs text-fg-subtle">{data ? "Nothing matched: clean traffic, or nobody has visited yet." : "Reading the HTTP logs…"}</p>
        )}
      </div>
      {total >= limit && (
        <p className="px-1 text-2xs text-fg-subtle">
          Counted from the latest {limit} matches (<SettingLink k="ui.router.waf_limit" />).
        </p>
      )}
    </Section>
  );
}

function Stat({ label, n, capped, tone }: { label: string; n?: number; capped: boolean; tone?: string }) {
  return (
    <div className="flex flex-col-reverse px-3 py-2.5">
      <dt className="truncate text-xs text-fg-muted">{label}</dt>
      <dd className={cn("font-display text-[22px] leading-7 font-semibold tabular-nums", tone)}>{n === undefined ? "\u2007" : `${n}${capped && n ? "+" : ""}`}</dd>
    </div>
  );
}

function Match({ id, n, share, path, message, canExclude, onExclude, entries }: { id: number; n: number; share: number; path: string; message?: string; canExclude: boolean; onExclude(): void; entries(): MenuEntry[] }) {
  const menu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Exclude is also a button
    <li onContextMenu={menu} className="flex items-center gap-2 px-3 py-1.5 text-xs transition-colors duration-[calc(120ms*var(--k-dur,1))] hover:bg-tint/[0.03]">
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        <span className="truncate text-fg" title={message}>
          {message ?? `Rule ${id}`}
        </span>
        <span className="flex min-w-0 items-center gap-1.5 text-2xs text-fg-subtle">
          <span className="font-mono">{id}</span>
          <span className="truncate font-mono" title={path}>
            {path}
          </span>
        </span>
        <span aria-hidden className="h-[3px] rounded-full bg-tint/[0.06]">
          <span className="block h-full rounded-full bg-accent/70" style={{ width: `${Math.max(2, share * 100)}%` }} />
        </span>
      </div>
      <span className="w-10 shrink-0 text-right text-fg-muted tabular-nums">{n}×</span>
      <Button size="xs" variant="ghost" icon={ShieldOff} disabled={!canExclude} onClick={onExclude}>
        Exclude…
      </Button>
    </li>
  );
}

function Threshold({ value, disabled, onSet }: { value: number; disabled: boolean; onSet(n: number): void }) {
  const [text, setText] = useState<string | null>(null);
  const id = useId();
  const n = Number(text);
  const bad = text !== null && !(Number.isInteger(n) && n >= 1 && n <= 10000);
  const commit = () => {
    if (text !== null && !bad && n !== value) onSet(n);
    setText(null);
  };
  return (
    <div className="flex items-center gap-3 px-3 py-2.5">
      <div className="min-w-0 flex-1">
        <label htmlFor={id} className="text-[13px] font-medium">
          Threshold
        </label>
        <p id={`${id}-d`} className={cn("text-xs text-pretty", bad ? "text-danger" : "text-fg-muted")}>
          {bad ? "A whole number from 1 to 10000." : "The score that counts as an attack. 5 is one critical match; higher lets more through."}
        </p>
      </div>
      <Input
        id={id}
        value={text ?? String(value)}
        disabled={disabled}
        onChange={(e) => setText(e.target.value)}
        onBlur={commit}
        onKeyDown={(e) => {
          if (e.key === "Enter") commit();
          if (e.key === "Escape") setText(null);
        }}
        inputMode="numeric"
        aria-invalid={bad}
        aria-describedby={`${id}-d`}
        className="h-7 w-16 text-center tabular-nums"
      />
    </div>
  );
}

function Exclusions({ list, disabled, known, version, onRemove, onAdd }: { list: WafExclusion[]; disabled: boolean; known?: Set<number>; version: string; onRemove(i: number): void; onAdd(e: WafExclusion): Promise<unknown> }) {
  const [ids, setIds] = useState("");
  const [path, setPath] = useState("");
  const reduce = useReduce();
  const spring = useSpring("snappy");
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
  const add = () =>
    onAdd({ rules: parsed.ids, path: path.trim() }).then((staged) => {
      if (!staged) return; // the toast said why; keep what was typed
      setIds("");
      setPath("");
    });
  return (
    <Section title="Exclusions" aside={list.length > 0 && <span className="text-xs text-fg-subtle tabular-nums">{list.length}</span>}>
      <div className={cn(card, "overflow-hidden")}>
        <AnimatePresence initial={false}>
          {list.map((e, i) => (
            <motion.div
              key={`${e.path ?? ""}:${e.rules.join(",")}`}
              initial={{ opacity: 0, height: reduce ? "auto" : 0 }}
              animate={{ opacity: 1, height: "auto" }}
              exit={{ opacity: 0, height: reduce ? "auto" : 0 }}
              transition={spring}
              className="overflow-hidden"
            >
              <Exclusion e={e} disabled={disabled} onRemove={() => onRemove(i)} />
            </motion.div>
          ))}
        </AnimatePresence>
        <form
          className="flex items-center gap-1.5 px-3 py-2.5"
          onSubmit={(e) => {
            e.preventDefault();
            if (!disabled && parsed.ids.length && !problem) void add();
          }}
        >
          <Input value={ids} disabled={disabled} onChange={(e) => setIds(e.target.value)} placeholder="Rule ids, 942100" mono aria-label="Rule ids" className="h-7 min-w-0 flex-1 text-xs" />
          <Input value={path} disabled={disabled} onChange={(e) => setPath(e.target.value)} placeholder="Every path" mono aria-label="Path (empty: every path)" className="h-7 min-w-0 flex-1 text-xs" />
          <Button type="submit" size="sm" icon={Plus} disabled={disabled || !parsed.ids.length || !!problem}>
            Add
          </Button>
        </form>
      </div>
      <p className={cn("min-h-4 px-1 text-2xs text-pretty", problem ? "text-danger" : "text-fg-subtle")}>{problem || "Skips a rule where it raises false alarms. Exclude… on a match above fills this in for you."}</p>
    </Section>
  );
}

function Exclusion({ e, disabled, onRemove }: { e: WafExclusion; disabled: boolean; onRemove(): void }) {
  const ids = e.rules.join(", ");
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy rule ids", icon: ClipboardCopy, onSelect: () => void copy(e.rules.join(","), "rule ids") },
    { kind: "separator" },
    { kind: "item", label: "Remove exclusion", icon: Trash2, danger: true, disabled: disabled && "Changing it needs Edit on this environment", onSelect: onRemove },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Remove is also a button
    <div onContextMenu={menu} className="flex items-center gap-2 border-b border-line px-3 py-1.5 text-xs">
      <span className="min-w-0 flex-1 truncate font-mono" title={ids}>
        {ids}
      </span>
      <span className="max-w-[50%] truncate font-mono text-fg-muted" title={pathLabel(e.path)}>
        {pathLabel(e.path)}
      </span>
      <IconButton label={`Remove the exclusion of ${ids}`} icon={Trash2} size="icon-sm" disabled={disabled} onClick={onRemove} />
    </div>
  );
}
