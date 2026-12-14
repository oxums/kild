// Settings: every client setting, grouped like macOS System Settings (a
// sidebar of groups, inset cards of rows), searchable like VS Code's settings
// editor (every word matches title, description or key; matches highlighted;
// the query lives in the URL). Changes preview live and save in the
// background (sliders debounced by ui.settings.debounce), rolling back with a
// toast if the server refuses.
import { useQuery } from "@tanstack/react-query";
import {
  Activity,
  Archive,
  SunMoon,
  Share2,
  HardDrive,
  Asterisk,
  Box,
  ChartSpline,
  Command,
  FlaskConical,
  FolderGit2,
  Keyboard,
  KeyRound,
  Laugh,
  LayoutPanelLeft,
  Link2,
  ListTree,
  MessageSquare,
  Copy,
  Palette,
  PanelRight,
  Radio,
  RotateCcw,
  RotateCw,
  Settings2,
  ShieldAlert,
  ShieldCheck,
  Smile,
  Sparkles,
  Grid3x3,
  ScrollText,
  RefreshCcwDot,
  type LucideIcon,
} from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { Fragment, memo, useDeferredValue, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { api } from "@/api/api";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Tip } from "@/ui/tooltip";
import { SettingControl } from "./screen-controls";
import { ColorPreview, MotionPreview } from "./screen-previews";
import { matchWords, prepareDoc, splitQuery, type SearchHit } from "./screen-search";
import { previewSetting, resetSetting, writeSetting } from "./screen-write";
import { GitHubSourcesSection } from "@/sources/GitHubSourcesSection";
import { SecuritySection } from "./security";
import { BackupsSettingsCard } from "@/backups/SettingsCard";
import { CacheSettingsCard } from "@/cache/SettingsCard";
import { UpdatesSettingsCard } from "@/updates/SettingsCard";
import { UpdatesCard } from "@/update/UpdatesCard";
import { TokensSettingsCard } from "@/tokens/SettingsCard";
import { TeamNavLink } from "@/team/TeamNavLink";
import { AuditSettingsCard } from "@/audit/SettingsCard";
import { ThemePicker } from "@/theme/ThemePicker";
import { allDefs, getSetting, loadResolved, mergeDefs, resolvedSetting, sourceOf, useResolvedSetting, useSettingsVersion } from "./store";
import type { SettingDef } from "./types";

interface GroupMeta {
  title: string;
  icon: LucideIcon;
  blurb?: string;
  preview?: () => ReactNode;
}

const GROUPS: Record<string, GroupMeta> = {
  "ui.theme": { title: "Appearance", icon: SunMoon, blurb: "Dark, light or high contrast, or follow the system. Also in the command palette and the canvas menu.", preview: () => <ThemePicker /> },
  "ui.motion": { title: "Motion", icon: Sparkles, blurb: "How things move. Springs are Apple-style: a duration and a bounce.", preview: () => <MotionPreview /> },
  "ui.layout": { title: "Layout", icon: LayoutPanelLeft, blurb: "Size and shape of the interface." },
  "ui.export": { title: "Architecture export", icon: Share2, blurb: "Defaults of the Export architecture dialog (⇧⌘E on the canvas). The dialog remembers your last choices here." },
  "ui.color": { title: "Colours", icon: Palette, blurb: "Metric and state colours, used the same way everywhere.", preview: () => <ColorPreview /> },
  "ui.canvas": { title: "Canvas", icon: Grid3x3, blurb: "The grid, zoom, sparklines and the wires' rope physics." },
  "ui.panel": { title: "Service panel", icon: PanelRight },
  "ui.variables": { title: "Variables", icon: Asterisk },
  "ui.metrics": { title: "Metrics", icon: ChartSpline },
  "ui.icons": { title: "Icon picker", icon: Smile },
  "ui.emoji": { title: "Emoji", icon: Laugh, blurb: "Every emoji is drawn as Twemoji, the same on every system, from packs built into Kild." },
  "ui.menu": { title: "Menus", icon: ListTree, blurb: "Context menus and dropdowns." },
  "ui.feedback": { title: "Feedback", icon: MessageSquare, blurb: "Toasts, tooltips, spinners and confirmations." },
  "ui.danger": { title: "Safety", icon: ShieldAlert },
  "ui.shortcuts": { title: "Keyboard", icon: Keyboard },
  "ui.palette": { title: "Command palette", icon: Command },
  "ui.live": { title: "Live connection", icon: Radio, blurb: "The realtime socket that keeps every view current." },
  "ui.settings": { title: "This screen", icon: Settings2 },
  "ui.auth": { title: "Sign-in & setup", icon: KeyRound },
  "ui.mock": { title: "Demo data", icon: FlaskConical, blurb: "The in-browser backend used with ?mock=1." },
  "ui.components": { title: "Components", icon: Box },
  "sources.github": { title: "Sources", icon: FolderGit2, blurb: "The GitHub App everyone deploys repositories through, and your own GitHub account.", preview: () => <GitHubSourcesSection /> },
  "ui.backups": { title: "Backups", icon: Archive, blurb: "Backups, restores and instance export. Destinations and every policy are on their own page.", preview: () => <BackupsSettingsCard /> },
  "ui.cache": { title: "Build cache", icon: HardDrive, blurb: "Build cache usage and hit rates, the registry's pull-through cache, and image auto-updates are on their own page.", preview: () => <CacheSettingsCard /> },
  "ui.updates": { title: "App updates", icon: RefreshCcwDot, blurb: "New versions of deployed images and templates, on their own page.", preview: () => <UpdatesSettingsCard /> },
  update: { title: "Updates", icon: RotateCw, blurb: "Which releases this instance gets, and one-click updates with automatic rollback.", preview: () => <UpdatesCard /> },
  "ui.security": { title: "Security", icon: ShieldCheck, blurb: "The master key that encrypts every secret on this instance.", preview: () => <SecuritySection /> },
  "ui.tokens": { title: "API tokens", icon: KeyRound, blurb: "Tokens for the CLI, scripts and CI, and trust rules that let GitHub Actions deploy without a stored secret, are on their own page.", preview: () => <TokensSettingsCard /> },
  "audit.retention": { title: "Audit log", icon: ScrollText, blurb: "How long audit entries are kept and how often old ones are pruned. The log itself is on its own page.", preview: () => <AuditSettingsCard /> },
  "audit.value": { title: "Audit values", icon: ScrollText },
  "audit.export": { title: "Audit export", icon: ScrollText },
};
/** The Security group's own rows (not settings), so search finds them too. */
const SECURITY_ROWS = prepareDoc({
  key: "ui.security.recovery_key",
  title: "Recovery key",
  description: "Download the master key's recovery copy again, or rotate the master key. Encryption, secrets, password.",
  group: "Security",
});
const ORDER = Object.keys(GROUPS);

function groupOf(d: SettingDef) {
  return d.group || d.key.split(".").slice(0, 2).join(".");
}
function metaOf(g: string): GroupMeta {
  if (GROUPS[g]) return GROUPS[g];
  const last = g.split(".").at(-1) ?? g;
  return { title: last.charAt(0).toUpperCase() + last.slice(1).replace(/_/g, " "), icon: Activity };
}

/** Loads server-only setting defs and the resolved values once (cheap, cached). */
function useServerSettings() {
  const q = useQuery({ queryKey: ["settings"], queryFn: () => api.settings(), staleTime: 60_000 });
  useEffect(() => {
    if (!q.data) return;
    mergeDefs(q.data.defs);
    loadResolved(q.data.values);
  }, [q.data]);
}

export function SettingsScreen({ query, onQueryChange, section }: { query: string; onQueryChange(q: string): void; section?: string }) {
  useServerSettings();
  const version = useSettingsVersion();
  const scroller = useRef<HTMLDivElement>(null);
  const search = useRef<HTMLInputElement>(null);
  // Search is focused on arrival and by ⌘F, like the macOS and VS Code settings.
  useEffect(() => {
    search.current?.focus();
    const onKey = (e: KeyboardEvent) => {
      if (e.key.toLowerCase() === "f" && (e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey) {
        e.preventDefault();
        search.current?.select();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);
  const [active, setActive] = useState(ORDER[0]!);
  const [advanced, setAdvanced] = useState<Set<string>>(() => new Set());
  // Typing updates the field at once; filtering ~400 rows renders at lower priority
  // and is dropped when the next keystroke lands (React's useDeferredValue).
  const deferred = useDeferredValue(query);
  const searching = deferred.trim().length > 0;

  // Lowercased once per defs change (version bumps on merges and writes), not per keystroke.
  // oxlint-disable-next-line react-hooks/exhaustive-deps -- version is the store's change signal
  const index = useMemo(() => allDefs().map((d) => ({ def: d, doc: prepareDoc({ key: d.key, title: d.title, description: d.description ?? "", group: metaOf(groupOf(d)).title }) })), [version]);
  const { groups, ordered, securityHit } = useMemo(() => {
    const words = splitQuery(deferred);
    const groups = new Map<string, { def: SettingDef; hit: SearchHit }[]>();
    const hits: { def: SettingDef; hit: SearchHit }[] = [];
    for (const { def, doc } of index) {
      const hit = matchWords(doc, words);
      if (hit) hits.push({ def, hit });
    }
    // Typo-forgiving matches only when nothing matches for real; otherwise they are noise.
    const exact = hits.some((h) => !h.hit.fuzzy);
    for (const h of hits) {
      if (exact && h.hit.fuzzy) continue;
      const g = groupOf(h.def);
      const list = groups.get(g);
      if (list) list.push(h);
      else groups.set(g, [h]);
    }
    const securityHit = words.length > 0 && !!matchWords(SECURITY_ROWS, words);
    if ((securityHit || !words.length) && !groups.has("ui.security")) groups.set("ui.security", []);
    const ordered = [...groups.keys()].sort((a, b) => {
      const ia = ORDER.indexOf(a);
      const ib = ORDER.indexOf(b);
      return (ia < 0 ? 99 : ia) - (ib < 0 ? 99 : ib) || a.localeCompare(b);
    });
    return { groups, ordered, securityHit };
  }, [index, deferred]);
  const total = [...groups.values()].reduce((n, l) => n + l.length, 0) + (securityHit ? 1 : 0);

  const onScroll = () => {
    const el = scroller.current;
    if (!el) return;
    let cur = ordered[0] ?? "";
    for (const g of ordered) {
      const s = el.querySelector<HTMLElement>(`[data-group="${g}"]`);
      if (s && s.offsetTop - el.offsetTop - 80 <= el.scrollTop) cur = g;
    }
    if (cur !== active) setActive(cur);
  };
  const jump = (g: string) => {
    const el = scroller.current;
    const s = el?.querySelector<HTMLElement>(`[data-group="${g}"]`);
    if (el && s) el.scrollTo({ top: s.offsetTop - el.offsetTop - 16, behavior: "smooth" });
    setActive(g);
  };
  // ?section=<group>: scroll to it and light it up briefly (links from GitHub's return page, toasts, docs).
  const [flash, setFlash] = useState<string | null>(null);
  const [flashFor, setFlashFor] = useState<string | undefined>(undefined);
  if (section !== flashFor) {
    setFlashFor(section);
    setFlash(section ?? null);
  }
  useEffect(() => {
    if (!section) return;
    const raf = requestAnimationFrame(() => jump(section));
    const t = setTimeout(() => setFlash(null), getSetting("ui.sources.highlight_duration"));
    return () => {
      cancelAnimationFrame(raf);
      clearTimeout(t);
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once per deep link; jump reads the latest layout
  }, [section]);

  return (
    <div className="mx-auto flex h-full max-w-5xl gap-8 px-2 pt-4">
      <nav aria-label="Setting groups" className="flex w-52 shrink-0 flex-col gap-3">
        <SearchInput
          ref={search}
          value={query}
          onChange={onQueryChange}
          placeholder="Search settings"
          shortcut={["mod", "f"]}
          onKeyDown={(e) => e.key === "Enter" && ordered[0] && jump(ordered[0])}
        />
        <ul className="flex flex-col gap-px overflow-y-auto pb-6">
          {ordered.map((g) => {
            const m = metaOf(g);
            const on = active === g;
            return (
              <li key={g}>
                <button
                  type="button"
                  onClick={() => jump(g)}
                  aria-current={on || undefined}
                  className={cn(
                    "relative flex h-8 w-full items-center gap-2.5 rounded-sm px-2 text-[13px] transition-colors duration-150",
                    on ? "text-fg" : "text-fg-muted hover:bg-tint/[0.04] hover:text-fg",
                  )}
                >
                  {on && <motion.span layoutId="settings-nav" className="absolute inset-0 rounded-sm bg-tint/[0.07]" transition={{ type: "spring", duration: 0.3, bounce: 0.15 }} />}
                  <span className="relative grid size-5 place-items-center rounded-[6px] bg-surface-3 text-fg-muted">
                    <m.icon size={12} strokeWidth={2} />
                  </span>
                  <span className="relative flex-1 truncate text-left">{m.title}</span>
                  {searching && <span className="relative text-2xs text-fg-subtle tabular">{groups.get(g)?.length}</span>}
                </button>
              </li>
            );
          })}
        </ul>
        <TeamNavLink />
      </nav>

      <div ref={scroller} onScroll={onScroll} className="min-w-0 flex-1 overflow-y-auto pb-24" style={{ scrollbarGutter: "stable" }}>
        <div className="mb-5 flex items-baseline justify-between">
          <h1 className="font-display text-2xl font-semibold">Settings</h1>
          <span className="text-xs text-fg-subtle tabular">
            {searching ? `${total} ${total === 1 ? "result" : "results"}` : "Changes apply instantly and follow you to every device."}
          </span>
        </div>
        {ordered.length === 0 ? (
          <EmptyState icon={Settings2} title={`No settings match “${deferred}”`} body="Try a shorter word, or a key like ui.motion.speed." />
        ) : (
          ordered.map((g) => {
            const m = metaOf(g);
            const rows = groups.get(g)!;
            const basic = searching ? rows : rows.filter((r) => !r.def.advanced);
            const adv = searching ? [] : rows.filter((r) => r.def.advanced);
            const showAdv = advanced.has(g);
            return (
              <section
                key={g}
                data-group={g}
                className={cn(
                  "mb-8 scroll-mt-4 rounded-xl transition-[box-shadow,background-color] duration-700 ease-out",
                  flash === g && "bg-accent/[0.05] shadow-[0_0_0_8px_color-mix(in_oklab,var(--color-accent),transparent_90%)]",
                )}
              >
                <header className="mb-2 flex items-center gap-2.5">
                  <span className="grid size-6 place-items-center rounded-[7px] bg-surface-3 text-fg">
                    <m.icon size={13} strokeWidth={2} />
                  </span>
                  <h2 className="text-[15px] font-medium">{m.title}</h2>
                </header>
                {m.blurb && !searching && <p className="mb-3 text-xs text-fg-subtle">{m.blurb}</p>}
                <div className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
                  {m.preview && (!searching || (g === "ui.security" && securityHit)) && (
                    <div className={cn((basic.length > 0 || (adv.length > 0 && showAdv)) && "border-b border-line")}>{m.preview()}</div>
                  )}
                  {basic.map((r, i) => (
                    <Fragment key={r.def.key}>
                      {i > 0 && <div className="mx-4 h-px bg-line" />}
                      <Row def={r.def} hit={r.hit} />
                    </Fragment>
                  ))}
                  <AdvancedRows rows={adv} open={showAdv} hasBasic={basic.length > 0} />
                </div>
                {adv.length > 0 && (
                  <button
                    type="button"
                    aria-expanded={showAdv}
                    onClick={() =>
                      setAdvanced((s) => {
                        const n = new Set(s);
                        if (n.has(g)) n.delete(g);
                        else n.add(g);
                        return n;
                      })
                    }
                    className="mt-1.5 ml-1 text-xs text-fg-subtle transition-colors hover:text-fg"
                  >
                    {showAdv ? "Hide advanced" : `Show advanced (${adv.length})`}
                  </button>
                )}
              </section>
            );
          })
        )}
      </div>
    </div>
  );
}

function AdvancedRows({ rows, open, hasBasic }: { rows: { def: SettingDef; hit: SearchHit }[]; open: boolean; hasBasic: boolean }) {
  const spring = useSpring("gentle");
  return (
    <AnimatePresence initial={false}>
      {open && rows.length > 0 && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          {rows.map((r, i) => (
            <Fragment key={r.def.key}>
              {(i > 0 || hasBasic) && <div className="mx-4 h-px bg-line" />}
              <Row def={r.def} hit={r.hit} />
            </Fragment>
          ))}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** Highlights matched character positions. */
function Marked({ text, at }: { text: string; at: number[] }) {
  if (!at.length) return <>{text}</>;
  const set = new Set(at);
  const parts: ReactNode[] = [];
  let run = "";
  let on = false;
  const flush = (k: number) => {
    if (!run) return;
    parts.push(on ? <mark key={k} className="rounded-[2px] bg-accent/30 text-fg">{run}</mark> : run);
    run = "";
  };
  for (let i = 0; i < text.length; i++) {
    const m = set.has(i);
    if (m !== on) {
      flush(i);
      on = m;
    }
    run += text[i];
  }
  flush(text.length);
  return <>{parts}</>;
}

// Debounced saves per key, remembering the value before the first preview so
// a failure rolls back to it.
const pending = new Map<string, { timer: ReturnType<typeof setTimeout>; prev: ReturnType<typeof resolvedSetting> }>();

async function change(def: SettingDef, value: unknown, debounce?: boolean) {
  if (def.dangerous && !debounce) {
    const ok = await confirm({
      title: `Change “${def.title}”?`,
      body: def.description || "This setting affects safety checks.",
      confirmLabel: "Change it",
      danger: true,
    });
    if (!ok) return;
  }
  if (!debounce) {
    const p = pending.get(def.key);
    if (p) clearTimeout(p.timer);
    pending.delete(def.key);
    void writeSetting(def.key, value, p?.prev ?? resolvedSetting(def.key));
    return;
  }
  const p = pending.get(def.key);
  const prev = p ? p.prev : resolvedSetting(def.key);
  if (p) clearTimeout(p.timer);
  previewSetting(def.key, value);
  pending.set(def.key, {
    prev,
    timer: setTimeout(() => {
      pending.delete(def.key);
      void writeSetting(def.key, value, prev);
    }, getSetting("ui.settings.debounce")),
  });
}

const sourceStyle = {
  default: "text-fg-faint",
  instance: "bg-cpu/12 text-cpu",
  you: "bg-accent/15 text-accent",
} as const;

// Memoised: a row re-renders only when its own hit changes; its value comes from useResolvedSetting.
const Row = memo(function Row({ def, hit }: { def: SettingDef; hit: SearchHit }) {
  const r = useResolvedSetting(def.key);
  const value = r?.value !== undefined ? r.value : def.default;
  const source = sourceOf(r);
  const locked = r?.locked;
  const id = `setting-${def.key}`;
  const spring = useSpring("bouncy");
  const menu = useContextMenu(() => [
    { kind: "item", label: "Reset to default", icon: RotateCcw, disabled: source === "you" ? false : "Already the default", onSelect: () => void resetSetting(def.key) },
    { kind: "separator" },
    { kind: "item", label: "Copy key", icon: Copy, onSelect: () => void copy(def.key, "key") },
    { kind: "item", label: "Copy value", icon: Copy, onSelect: () => void copy(JSON.stringify(value), "value") },
    { kind: "item", label: "Copy link to this setting", icon: Link2, onSelect: () => void copy(`${location.origin}/settings?q=${encodeURIComponent(def.key)}`, "link") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; reset and copy are also buttons or keys
    <div onContextMenu={menu} className="group/row flex min-h-14 items-center gap-6 px-4 py-2.5">
      <div className="min-w-0 flex-1">
        <label htmlFor={id} className="flex items-center gap-2 text-[13px] text-fg">
          <span>
            <Marked text={def.title} at={hit.title} />
          </span>
          {def.restart && (
            <Tip content="Takes effect after a reload">
              <button type="button" onClick={() => location.reload()} aria-label="Reload to apply" className="text-fg-subtle hover:text-fg">
                <RotateCw size={11} />
              </button>
            </Tip>
          )}
        </label>
        {def.description && (
          <p className="mt-0.5 text-xs text-pretty text-fg-subtle">
            <Marked text={def.description} at={hit.description} />
          </p>
        )}
        <p className={cn("mt-0.5 font-mono text-[10px] text-fg-faint transition-opacity duration-150", !hit.key.length && "opacity-0 group-hover/row:opacity-100")}>
          <Marked text={def.key} at={hit.key} />
        </p>
      </div>
      <div className="flex shrink-0 items-center gap-2">
        <AnimatePresence initial={false}>
          {source === "you" && !locked && (
            <motion.span initial={{ opacity: 0, scale: 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.6 }} transition={spring}>
              <Tip content="Reset to default">
                <button
                  type="button"
                  aria-label={`Reset ${def.title}`}
                  onClick={() => void resetSetting(def.key)}
                  className="grid size-6 place-items-center rounded-full text-fg-subtle transition-[color,background-color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-90"
                >
                  <RotateCcw size={12} />
                </button>
              </Tip>
            </motion.span>
          )}
        </AnimatePresence>
        <Tip content={locked ? `Locked: ${locked}` : source === "instance" ? "Set for the whole instance" : source === "you" ? "Your setting" : "Kild's default"}>
          <span className={cn("rounded-full px-1.5 text-[10px] leading-4 font-medium transition-colors duration-200", sourceStyle[source])}>{locked ? "locked" : source}</span>
        </Tip>
        <fieldset disabled={!!locked} className={cn("flex min-w-0 items-center", (def.kind === "int" || def.kind === "float" || def.kind === "duration") && def.min !== undefined && "w-72")}>
          <SettingControl id={id} def={def} value={value} onChange={(v, o) => void change(def, v, o?.debounce)} />
        </fieldset>
      </div>
    </div>
  );
});
