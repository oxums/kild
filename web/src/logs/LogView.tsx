// The shared log view: one compact toolbar row (search with Aa / .* / only-
// matching toggles, match count and navigation, level, time, share), the
// active filters as removable chips, and a virtualised list that follows new
// lines. Every log surface uses it (build and runtime logs today).
//
// Patterns: VS Code's find widget (Aa, .*, "3 of 41", Enter / Shift+Enter,
// Alt+C / Alt+R), Chrome DevTools' console level filter (levels with counts),
// Grafana's time picker (relative presets plus an absolute range), Apple's
// share sheet for the upload confirmation.
import { Popover } from "@base-ui/react/popover";
import { useVirtualizer } from "@tanstack/react-virtual";
import {
  ArrowDownToLine,
  CaseSensitive,
  ChevronDown,
  ChevronUp,
  Clock,
  CloudUpload,
  Copy,
  Download,
  Funnel,
  Layers,
  Link,
  Regex,
  Search,
  Share,
  TextSearch,
  Waypoints,
  WrapText,
  X,
} from "lucide-react";
import { Link as RouterLink, useRouter } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { useDeferredValue, useEffect, useLayoutEffect, useMemo, useRef, useState, type ButtonHTMLAttributes, type KeyboardEvent, type ReactElement, type ReactNode, type Ref } from "react";
import type { LogQuery } from "@/api/api";
import { copyText } from "@/canvas/ops";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import type { LogEntry } from "@/live/logs";
import { writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";
import { IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerScan } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { applyFilter, compileQuery, isActive, LEVELS, levelOf, linesToText, parseDuration, resolveTime, type Level, type LogFilter } from "./filter";
import { ShareDialog, noLines, useShareProviders, type ShareRequest } from "./ShareDialog";
import { useLogFilter } from "./store";
import { colorize, type Span } from "./colorize";
import { KilledIcon, MarkerEnd } from "./MarkerEnd";
import { MARKER_COLORS, markerEnds, markerOf, type Marker } from "./markers";

export interface LogViewProps {
  /** Filter state is kept per key (survives tab switches). */
  viewKey: string;
  /** Every loaded line of this view, oldest first. */
  lines: readonly LogEntry[];
  resourceId: string;
  /** Start of "This deployment" in the time filter. */
  deploymentStart?: number;
  /** When the deployment ended (undefined: still going): a step with no line after it freezes here. */
  deploymentEnd?: number;
  /** Used for file names and paste titles, e.g. "web build #12". */
  name: string;
  /** Shown when there are no lines at all. */
  empty: ReactNode;
  /** Asks the server for older matching lines (scrolling back past what is loaded). */
  loadOlder?: (beforeSeq: number, query: LogQuery) => Promise<LogEntry[]>;
  /** Called whenever the filter changes (to put it in the URL). */
  onFilterChange?: (encoded: LogFilter) => void;
  className?: string;
}

const LEVEL_STYLE: Record<Level, { label: string; text: string; dot: string; bar: string }> = {
  error: { label: "Error", text: "text-crashed", dot: "bg-crashed", bar: "bg-crashed" },
  warn: { label: "Warn", text: "text-warning", dot: "bg-warning", bar: "bg-warning" },
  info: { label: "Info", text: "text-fg", dot: "bg-fg-muted", bar: "bg-transparent" },
  debug: { label: "Debug", text: "text-fg-subtle", dot: "bg-fg-faint", bar: "bg-transparent" },
};

const NONE: LogEntry[] = [];

function useDebounced<T>(v: T, ms: number): T {
  const [d, setD] = useState(v);
  useEffect(() => {
    const t = setTimeout(() => setD(v), Math.max(0, ms));
    return () => clearTimeout(t);
  }, [v, ms]);
  return ms <= 0 ? v : d;
}

function formatTime(ms: number, mode: string): string {
  const d = new Date(ms);
  const p = (n: number, w = 2) => String(n).padStart(w, "0");
  const time = `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
  if (mode === "datetime") return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${time}`;
  if (mode === "relative") return ago(ms);
  return time;
}
const TIME_WIDTH: Record<string, string> = { time: "w-[8ch]", datetime: "w-[14ch]", relative: "w-[8ch]" };

function download(name: string, text: string) {
  const url = URL.createObjectURL(new Blob([text], { type: "text/plain;charset=utf-8" }));
  const a = Object.assign(document.createElement("a"), { href: url, download: `${name.replace(/[^\w.-]+/g, "-")}.log` });
  a.click();
  setTimeout(() => URL.revokeObjectURL(url));
}

export function LogView({ viewKey, lines: live, resourceId, deploymentStart, deploymentEnd, name, empty, loadOlder, onFilterChange, className }: LogViewProps) {
  "use no memo"; // @tanstack/react-virtual returns a mutable instance the React Compiler must not memoise
  const [f, setF] = useLogFilter(viewKey);
  const stderrLevel = useSetting("ui.logs.stderr_level");
  // Trace links: every log view in the app sits under /p/$projectId/…; outside a router (tests, embeds) there are none.
  const router = useRouter({ warn: false }) as ReturnType<typeof useRouter> | undefined;
  const projectId = router?.state.location.pathname.match(/^\/p\/([^/]+)/)?.[1];
  const tsMode = useSetting("ui.logs.timestamps");
  const wrap = useSetting("ui.logs.wrap");
  const numbers = useSetting("ui.logs.line_numbers");
  const tinted = useSetting("ui.logs.colorize");
  const markersOn = useSetting("ui.logs.markers");
  const rowH = useSetting("ui.logs.row_height");
  const maxMatches = useSetting("ui.logs.max_matches");
  const providers = useShareProviders();
  const spring = useSpring("bouncy");

  const searchRef = useRef<HTMLInputElement>(null);
  const scroller = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const [seen, setSeen] = useState(0); // lines seen when the user scrolled up (for "N new")
  const [share, setShare] = useState<ShareRequest | null>(null);

  useEffect(() => onFilterChange?.(f), [f, onFilterChange]);

  // ---- older lines from the server (scrolling back) ----
  const [older, setOlder] = useState<{ key: string; lines: LogEntry[]; done: boolean; loading: boolean }>({ key: "", lines: [], done: false, loading: false });
  const serverKey = `${f.only ? f.q : ""}|${f.regex}|${f.caseSensitive}|${f.levels.join(",")}|${JSON.stringify(f.time ?? null)}`;
  const olderLines = older.key === serverKey ? older.lines : NONE;
  const firstLive = live[0]?.seq ?? Infinity;
  const all = useMemo(() => (olderLines.length ? [...olderLines.filter((l) => l.seq < firstLive), ...live] : live), [olderLines, live, firstLive]);
  // Timed markers end at the next line of their stream, over every loaded line (filters never change a step's duration).
  const ends = useMemo(() => (markersOn ? markerEnds(all, deploymentEnd) : NO_ENDS), [all, deploymentEnd, markersOn]);

  // ---- filtering (debounced and deferred so typing never waits for a long log) ----
  const q = useDeferredValue(useDebounced(f.q, getSetting("ui.logs.search_debounce")));
  const query = useMemo(() => compileQuery(q, f.regex, f.caseSensitive), [q, f.regex, f.caseSensitive]);
  const liveQuery = compileQuery(f.q, f.regex, f.caseSensitive); // the error shows at once
  const deferredAll = useDeferredValue(all);
  const fd = useDeferredValue(f);
  const applied = useMemo(
    () => applyFilter(deferredAll, { ...fd, q }, query, { now: Date.now(), deploymentStart, stderrLevel, maxMatches }),
    [deferredAll, fd, q, query, deploymentStart, stderrLevel, maxMatches],
  );
  const { lines, ranges, matches } = applied;

  const [cur, setCur] = useState(-1);
  const matchKey = `${q}|${f.regex}|${f.caseSensitive}`;
  const [lastMatchKey, setLastMatchKey] = useState(matchKey);
  if (matchKey !== lastMatchKey) {
    setLastMatchKey(matchKey);
    setCur(-1); // a new search starts at the newest match
  }
  const curIdx = matches.length ? (cur < 0 || cur >= matches.length ? matches.length - 1 : cur) : -1;
  const curMatch = curIdx >= 0 ? matches[curIdx] : undefined;

  // ---- virtual list ----
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({
    count: lines.length,
    getScrollElement: () => scroller.current,
    estimateSize: () => rowH,
    overscan: 24,
    getItemKey: (i) => lines[i]?.seq || i,
  });

  // Follow new lines while at the bottom.
  useLayoutEffect(() => {
    if (stick.current && lines.length) v.scrollToIndex(lines.length - 1, { align: "end" });
  }, [lines.length, v]);

  // Keep the reading position when older lines are prepended.
  const prevTop = useRef<{ height: number; top: number } | null>(null);
  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && prevTop.current) {
      el.scrollTop = prevTop.current.top + (v.getTotalSize() - prevTop.current.height);
      prevTop.current = null;
    }
  }, [olderLines.length, v]);

  const fetchOlder = () => {
    if (!loadOlder || older.loading || (older.key === serverKey && older.done) || !all.length) return;
    const range = resolveTime(f.time, Date.now(), deploymentStart);
    const before = all[0]!.seq;
    const key = serverKey;
    setOlder((o) => ({ key, lines: o.key === key ? o.lines : [], done: false, loading: true }));
    const page = getSetting("ui.logs.older_page");
    loadOlder(before, {
      q: f.only && !liveQuery.error ? f.q || undefined : undefined,
      regex: f.regex,
      case: f.caseSensitive,
      levels: f.levels,
      since: range.from,
      until: range.until,
      limit: page,
    }).then(
      (got) => {
        prevTop.current = { height: v.getTotalSize(), top: scroller.current?.scrollTop ?? 0 };
        setOlder((o) => (o.key !== key ? o : { key, lines: [...got.filter((l) => l.seq < before), ...o.lines], done: got.length < page, loading: false }));
      },
      () => setOlder((o) => (o.key !== key ? o : { ...o, done: true, loading: false })), // e.g. a regex the server's RE2 rejects
    );
  };

  const goto = (i: number) => {
    if (!matches.length) return;
    const n = (i + matches.length) % matches.length;
    setCur(n);
    stick.current = false;
    v.scrollToIndex(matches[n]![0], { align: "center" });
  };

  // ---- actions ----
  const text = () => linesToText(lines);
  const copyAll = () => (lines.length ? copyText(text(), `${lines.length.toLocaleString()} lines`) : noLines());
  const downloadAll = () => (lines.length ? download(name, text()) : noLines());
  const copyLink = () => copyText(window.location.href, "link to this view");
  const level = (l: Level) => setF({ levels: [l] });
  const from = (ms: number) => setF({ time: { kind: "range", from: ms, until: f.time?.kind === "range" ? f.time.until : undefined } });
  const until = (ms: number) => setF({ time: { kind: "range", from: f.time?.kind === "range" ? f.time.from : undefined, until: ms + 1 } });
  const focusSearch = () => {
    searchRef.current?.focus();
    searchRef.current?.select();
  };

  const shareEntries = (): MenuEntry[] => [
    { kind: "item", label: "Copy as text", icon: Copy, onSelect: copyAll },
    { kind: "item", label: "Download .log", icon: Download, onSelect: downloadAll },
    { kind: "item", label: "Copy link to this view", icon: Link, onSelect: copyLink },
    { kind: "separator" },
    { kind: "label", label: "Upload the shown lines" },
    ...(providers ?? []).map(
      (p): MenuEntry => ({
        kind: "item",
        label: `Upload to ${p.name}`,
        icon: CloudUpload,
        disabled: p.enabled ? false : (p.reason ?? "Not available"),
        onSelect: () => (lines.length ? setShare({ provider: p, resourceId, text: text(), lines: lines.length, title: name }) : noLines()),
      }),
    ),
    ...(providers ? [] : [{ kind: "item", label: "Loading services…", disabled: "Asking the server", onSelect: () => {} } as MenuEntry]),
  ];

  const lineMenu = (l: LogEntry): MenuEntry[] => {
    const sel = window.getSelection()?.toString().trim() ?? "";
    const lv = levelOf(l, stderrLevel);
    return [
      ...(l.traceId && projectId
        ? ([
            { kind: "item", label: "Open trace", icon: Waypoints, onSelect: () => void router?.navigate({ to: "/p/$projectId/traces/$traceId", params: { projectId, traceId: l.traceId! }, search: { span: l.spanId || undefined } }) },
            { kind: "separator" },
          ] as MenuEntry[])
        : []),
      { kind: "item", label: "Copy line", icon: Copy, onSelect: () => copyText(l.text, "line") },
      { kind: "item", label: "Copy timestamp", onSelect: () => copyText(new Date(l.timeMs).toISOString(), "timestamp") },
      { kind: "separator" },
      { kind: "item", label: `Only ${LEVEL_STYLE[lv].label.toLowerCase()} lines`, icon: Layers, onSelect: () => level(lv) },
      { kind: "item", label: "Show from here", icon: Clock, onSelect: () => from(l.timeMs) },
      { kind: "item", label: "Show until here", onSelect: () => until(l.timeMs) },
      {
        kind: "item",
        label: sel ? `Search for “${sel.length > 24 ? sel.slice(0, 24) + "…" : sel}”` : "Search for selection",
        icon: TextSearch,
        shortcut: ["mod", "f"],
        disabled: sel ? false : "Select some text in the log first",
        onSelect: () => {
          setF({ q: sel, regex: false });
          focusSearch();
        },
      },
      { kind: "separator" },
      ...viewEntries(),
    ];
  };
  const viewEntries = (): MenuEntry[] => [
      { kind: "item", label: "Wrap long lines", icon: WrapText, checked: wrap, onSelect: () => void writeSetting("ui.logs.wrap", !wrap) },
      {
        kind: "submenu",
        label: "Timestamps",
        icon: Clock,
        items: (["time", "datetime", "relative", "off"] as const).map((m) => ({
          kind: "item" as const,
          label: { time: "Time", datetime: "Date and time", relative: "Time ago", off: "Hidden" }[m],
          checked: tsMode === m,
          onSelect: () => void writeSetting("ui.logs.timestamps", m),
        })),
      },
      { kind: "item", label: "Line numbers", checked: numbers, onSelect: () => void writeSetting("ui.logs.line_numbers", !numbers) },
      { kind: "separator" },
      ...shareEntries(),
  ];
  const onAreaMenu = useContextMenu(() => [{ kind: "item", label: "Search", icon: Search, shortcut: ["mod", "f"], onSelect: focusSearch }, { kind: "separator" }, ...viewEntries()]);

  const onKeyDown = (e: KeyboardEvent) => {
    const mod = e.metaKey || e.ctrlKey;
    if (mod && e.key.toLowerCase() === "f") {
      e.preventDefault();
      e.stopPropagation();
      focusSearch();
    } else if (mod && e.key.toLowerCase() === "g") {
      e.preventDefault();
      goto(curIdx + (e.shiftKey ? -1 : 1));
    } else if (e.altKey && e.code === "KeyC") {
      e.preventDefault();
      setF({ caseSensitive: !f.caseSensitive });
    } else if (e.altKey && e.code === "KeyR") {
      e.preventDefault();
      setF({ regex: !f.regex });
    }
  };

  const items = v.getVirtualItems();
  const atBottom = stick.current;
  const fresh = atBottom ? 0 : Math.max(0, lines.length - seen);
  const nothingAtAll = !all.length;

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- view-wide keys: ⌘F focuses the search, ⌘G and Alt+C / Alt+R work anywhere in the view
    <div className={cn("flex min-h-0 flex-col gap-2", className)} onKeyDown={onKeyDown}>
      {/* ---- toolbar ---- */}
      <div className="flex items-center gap-1">
        <div
          className={cn(
            "group/search relative flex h-7 min-w-0 flex-1 items-center rounded-sm bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)] transition-[box-shadow] duration-[calc(140ms*var(--k-dur,1))]",
            "focus-within:shadow-[inset_0_0_0_1px_var(--color-line-strong),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_25%,transparent)]",
            liveQuery.error && "shadow-[inset_0_0_0_1px_var(--color-crashed)] focus-within:shadow-[inset_0_0_0_1px_var(--color-crashed)]",
          )}
        >
          <Search aria-hidden size={13} className="pointer-events-none absolute left-2 text-fg-subtle" />
          <input
            ref={searchRef}
            type="text"
            spellCheck={false}
            aria-label="Search logs"
            aria-invalid={!!liveQuery.error || undefined}
            placeholder="Search logs"
            value={f.q}
            onChange={(e) => setF({ q: e.target.value })}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                goto(curIdx + (e.shiftKey ? -1 : 1));
              } else if (e.key === "Escape") {
                e.stopPropagation();
                if (f.q) setF({ q: "" });
                else scroller.current?.focus();
              }
            }}
            className={cn("h-full min-w-0 flex-1 bg-transparent pr-1 pl-7 text-[13px] text-fg outline-none placeholder:text-fg-subtle", f.regex && "font-mono text-xs")}
          />
          <div className="flex shrink-0 items-center gap-0.5 pr-1">
            <Toggle label="Match case" shortcut={["alt", "c"]} on={f.caseSensitive} icon={CaseSensitive} onClick={() => setF({ caseSensitive: !f.caseSensitive })} />
            <Toggle label="Use regular expression" shortcut={["alt", "r"]} on={f.regex} icon={Regex} onClick={() => setF({ regex: !f.regex })} />
            <Toggle label={f.only ? "Showing only matching lines" : "Show only matching lines"} on={f.only} icon={Funnel} onClick={() => setF({ only: !f.only })} />
          </div>
        </div>
        {/* Fixed width: the count never pushes the buttons around. */}
        <Tip content={liveQuery.error}>
          <span
            aria-live="polite"
            className={cn("w-[68px] shrink-0 truncate text-center font-mono text-2xs tabular", liveQuery.error ? "text-crashed" : matches.length ? "text-fg-muted" : "text-fg-subtle")}
          >
            {liveQuery.error ? "Bad regex" : !f.q ? "" : matches.length ? `${curIdx + 1} / ${matches.length}${applied.capped ? "+" : ""}` : "No results"}
          </span>
        </Tip>
        <IconButton label="Previous match" shortcut={["shift", "enter"]} icon={ChevronUp} size="icon-sm" disabled={!matches.length} onClick={() => goto(curIdx - 1)} />
        <IconButton label="Next match" shortcut={["enter"]} icon={ChevronDown} size="icon-sm" disabled={!matches.length} onClick={() => goto(curIdx + 1)} />
        <span className="mx-0.5 h-4 w-px bg-line" />
        <LevelPopover f={f} counts={applied.counts} set={setF}>
          <ToolbarButton label="Levels" icon={Layers} badge={f.levels.length || undefined} />
        </LevelPopover>
        <TimePopover f={f} set={setF} hasDeployment={deploymentStart !== undefined}>
          <ToolbarButton label="Time range" icon={Clock} badge={f.time ? "•" : undefined} />
        </TimePopover>
        <DropdownMenu align="end" entries={shareEntries()} trigger={<IconButton label="Share" icon={Share} size="icon-sm" />} />
      </div>

      {/* ---- active filters ---- */}
      <AnimatePresence initial={false}>
        {isActive(f) && (
          <motion.div
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="-mt-1 overflow-hidden"
          >
            <div className="flex flex-wrap items-center gap-1 pt-1">
              <AnimatePresence initial={false}>
                {f.q && <Chip key="q" spring={spring} label={`${f.only ? "Only " : ""}${f.regex ? "/" + f.q + "/" : "“" + f.q + "”"}`} onRemove={() => setF({ q: "" })} mono={f.regex} />}
                {f.levels.length > 0 && (
                  <Chip key="lv" spring={spring} label={f.levels.map((l) => LEVEL_STYLE[l].label).join(", ")} onRemove={() => setF({ levels: [] })} />
                )}
                {f.time && <Chip key="t" spring={spring} label={timeLabel(f)} onRemove={() => setF({ time: undefined })} />}
                <motion.button
                  layout
                  key="clear"
                  type="button"
                  onClick={() => setF({ q: "", levels: [], time: undefined })}
                  className="h-5 rounded-full px-2 text-2xs text-fg-subtle transition-colors hover:text-fg"
                >
                  Clear all
                </motion.button>
              </AnimatePresence>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      {/* ---- lines ---- */}
      <div className="relative">
        {nothingAtAll ? (
          <div className="grid h-[min(52vh,520px)] place-items-center rounded-md bg-bg/60 shadow-[inset_0_0_0_1px_var(--color-line)]">{empty}</div>
        ) : (
          // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the log's context menu is its fast path
          <div
            ref={scroller}
            // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a scrollable log must be focusable to scroll with the keyboard
            tabIndex={0}
            role="log"
            aria-label={name}
            onContextMenu={onAreaMenu}
            onScroll={(e) => {
              const el = e.currentTarget;
              const was = stick.current;
              stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < getSetting("ui.logs.stick_threshold");
              if (was !== stick.current) setSeen(lines.length);
              if (el.scrollTop < rowH * 3) fetchOlder();
            }}
            className={cn(
              "h-[min(52vh,520px)] overflow-auto rounded-md bg-bg/60 font-mono text-[11px] shadow-[inset_0_0_0_1px_var(--color-line)] outline-none",
              "focus-visible:shadow-[inset_0_0_0_1px_var(--color-line-strong)]",
            )}
          >
            {lines.length ? (
              <div className={cn("relative", !wrap && "w-max min-w-full")} style={{ height: v.getTotalSize() }}>
                {items.map((it) => {
                  const l = lines[it.index]!;
                  const lv = levelOf(l, stderrLevel);
                  const st = LEVEL_STYLE[lv];
                  const mk = markersOn ? markerOf(l) : undefined;
                  const end = mk && ends.get(l);
                  return (
                    <div
                      key={it.key}
                      data-index={it.index}
                      ref={v.measureElement}
                      onContextMenu={(e) => {
                        e.stopPropagation();
                        openContextMenu(e, lineMenu(l));
                      }}
                      className="absolute top-0 left-0 flex w-full gap-3 px-3 hover:bg-tint/[0.03]"
                      style={{ transform: `translateY(${it.start}px)`, lineHeight: `${rowH}px` }}
                    >
                      <span aria-hidden className={cn("absolute top-0 bottom-0 left-0 w-0.5", st.bar)} />
                      {numbers && <span className="w-8 shrink-0 text-right text-fg-faint tabular select-none">{it.index + 1}</span>}
                      {tsMode !== "off" && (
                        <button
                          type="button"
                          tabIndex={-1}
                          title={`${new Date(l.timeMs).toISOString()}: click to show from here`}
                          onClick={() => from(l.timeMs)}
                          className={cn("shrink-0 self-start text-left text-fg-faint tabular select-none hover:text-fg hover:underline", TIME_WIDTH[tsMode])}
                        >
                          {formatTime(l.timeMs, tsMode)}
                        </button>
                      )}
                      <span className={cn(wrap ? "min-w-0 break-all whitespace-pre-wrap" : "whitespace-pre", (mk && markerClass(mk)) || (l.stream === "system" ? "text-fg-muted" : st.text))}>
                        {mk?.kind === "killed" && <KilledIcon start={l.timeMs} />}
                        <Highlighted text={l.text} tints={tinted && !mk ? tintsOf(l) : NO_TINTS} ranges={ranges[it.index]!} current={curMatch && curMatch[0] === it.index ? curMatch[1] : -1} />
                      </span>
                      {mk && end !== undefined && <MarkerEnd marker={mk} start={l.timeMs} end={end} />}
                      {l.traceId && projectId && (
                        <RouterLink
                          to="/p/$projectId/traces/$traceId"
                          params={{ projectId, traceId: l.traceId }}
                          search={{ span: l.spanId || undefined }}
                          tabIndex={-1}
                          title={`Open trace ${l.traceId} in the waterfall`}
                          className={cn(end === undefined && "ml-auto", "inline-flex shrink-0 items-center gap-1 self-center rounded-sm px-1 text-[11px] leading-4 text-fg-subtle transition-[color,background-color,scale] select-none hover:bg-tint/10 hover:text-fg active:scale-95")}
                        >
                          <Waypoints className="size-3" aria-hidden />
                          trace
                        </RouterLink>
                      )}
                    </div>
                  );
                })}
              </div>
            ) : (
              <div className="flex h-40 flex-col items-center justify-center gap-2 text-xs text-fg-subtle">
                No lines match the filters.
                <button type="button" onClick={() => setF({ q: "", levels: [], time: undefined })} className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">
                  Clear filters
                </button>
              </div>
            )}
          </div>
        )}
        <AnimatePresence>
          {older.loading && (
            <motion.div
              initial={{ opacity: 0, y: -6 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, y: -6 }}
              transition={spring}
              className="pointer-events-none absolute top-2 left-1/2 flex h-6 -translate-x-1/2 items-center gap-2 rounded-full bg-surface-3 px-2.5 text-2xs text-fg-muted shadow-pop"
            >
              <SpinnerScan size={12} /> Fetching older lines…
            </motion.div>
          )}
        </AnimatePresence>
        <AnimatePresence>
          {!nothingAtAll && !atBottom && (
            <motion.button
              type="button"
              initial={{ opacity: 0, y: 8, scale: 0.96 }}
              animate={{ opacity: 1, y: 0, scale: 1 }}
              exit={{ opacity: 0, y: 8, scale: 0.96 }}
              transition={spring}
              onClick={() => {
                stick.current = true;
                setSeen(lines.length);
                v.scrollToIndex(lines.length - 1, { align: "end" });
              }}
              className="absolute right-3 bottom-3 flex h-7 items-center gap-1.5 rounded-full bg-surface-3 px-3 text-xs text-fg shadow-pop active:scale-95"
            >
              <ArrowDownToLine size={13} />
              {fresh ? `${fresh.toLocaleString()} new` : "Latest"}
            </motion.button>
          )}
        </AnimatePresence>
      </div>
      <ShareDialog req={share} onClose={() => setShare(null)} />
    </div>
  );
}

function timeLabel(f: LogFilter): string {
  const t = f.time!;
  if (t.kind === "preset") return t.preset === "deployment" ? "This deployment" : `Last ${t.preset}`;
  const fmt = (ms: number) => new Date(ms).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
  if (t.from !== undefined && t.until !== undefined) return `${fmt(t.from)} – ${fmt(t.until)}`;
  return t.from !== undefined ? `From ${fmt(t.from)}` : `Until ${fmt(t.until!)}`;
}

function Chip({ label, onRemove, mono, spring }: { label: string; onRemove: () => void; mono?: boolean; spring: object }) {
  return (
    <motion.span
      layout
      initial={{ opacity: 0, scale: 0.9 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: 0.9 }}
      transition={spring}
      className="flex h-5 max-w-56 items-center gap-1 rounded-full bg-tint/[0.07] pr-0.5 pl-2 text-2xs text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]"
    >
      <span className={cn("truncate", mono && "font-mono")}>{label}</span>
      <button
        type="button"
        aria-label={`Remove filter ${label}`}
        onClick={onRemove}
        className="grid size-4 shrink-0 place-items-center rounded-full text-fg-subtle transition-[background-color,color,scale] hover:bg-tint/10 hover:text-fg active:scale-90"
      >
        <X size={10} />
      </button>
    </motion.span>
  );
}

const NO_TINTS: Span[] = [];
const NO_ENDS = new Map<LogEntry, number>();

/** A marked line's colour: its colour marker, purple steps, yellow health checks, dark red kills. */
function markerClass(m: Marker): string | undefined {
  switch (m.kind) {
    case "color":
      return MARKER_COLORS[m.color];
    case "step":
      return "text-ram";
    case "healthcheck":
      return "text-warning";
    case "killed":
      return "font-medium text-[color-mix(in_oklab,var(--color-crashed)_72%,black)]";
  }
  return undefined; // a wait keeps the line's own colour
}
// Lines are immutable once received, so each is tinted once, not on every scroll frame.
const tintCache = new WeakMap<LogEntry, Span[]>();
function tintsOf(l: LogEntry): Span[] {
  let t = tintCache.get(l);
  if (!t) tintCache.set(l, (t = l.ansi?.length ? l.ansi : colorize(l.text, l.stream))); // the app's own colours win
  return t;
}

/** The line cut at every tint and search-match boundary; matches draw over tints. */
function Highlighted({ text, tints, ranges, current }: { text: string; tints: Span[]; ranges: [number, number][]; current: number }) {
  if (!ranges.length && !tints.length) return <>{text}</>;
  const cuts = new Set([0, text.length]);
  for (const [s, e] of tints) cuts.add(s).add(e);
  for (const [s, e] of ranges) cuts.add(s).add(e);
  const at = [...cuts].sort((x, y) => x - y);
  const out: ReactNode[] = [];
  for (let i = 0; i < at.length - 1; i++) {
    const s = at[i]!;
    const e = at[i + 1]!;
    const piece = text.slice(s, e);
    const m = ranges.findIndex(([rs, re]) => s >= rs && e <= re);
    if (m >= 0) {
      out.push(
        <mark key={s} className={cn("rounded-[2px] text-fg", m === current ? "bg-[color-mix(in_oklab,var(--color-warning)_70%,transparent)] text-bg" : "bg-[color-mix(in_oklab,var(--color-warning)_28%,transparent)]")}>
          {piece}
        </mark>,
      );
      continue;
    }
    const tint = tints.find(([ts, te]) => s >= ts && e <= te);
    out.push(tint ? <span key={s} className={tint[2]}>{piece}</span> : piece);
  }
  return <>{out}</>;
}

function Toggle({ label, shortcut, on, icon: Icon, onClick }: { label: string; shortcut?: string[]; on: boolean; icon: typeof Search; onClick: () => void }) {
  return (
    <Tip content={label} shortcut={shortcut}>
      <button
        type="button"
        aria-label={label}
        aria-pressed={on}
        onClick={onClick}
        className={cn(
          "grid size-5 place-items-center rounded-[4px] transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-90",
          on ? "bg-accent/25 text-fg shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_60%,transparent)]" : "text-fg-subtle hover:bg-tint/[0.06] hover:text-fg",
        )}
      >
        <Icon size={14} strokeWidth={1.9} />
      </button>
    </Tip>
  );
}

function ToolbarButton({
  label,
  icon: Icon,
  badge,
  ...rest
}: { label: string; icon: typeof Search; badge?: number | string; ref?: Ref<HTMLButtonElement> } & ButtonHTMLAttributes<HTMLButtonElement>) {
  return (
    <Tip content={label}>
      <button
        type="button"
        aria-label={label}
        {...rest}
        className="k-ring relative grid size-7 place-items-center rounded-xs text-fg-muted transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.94] data-popup-open:bg-tint/[0.06] data-popup-open:text-fg"
      >
        <Icon size={14} strokeWidth={1.9} />
        <AnimatePresence>
          {badge !== undefined && (
            <motion.span
              initial={{ scale: 0.5, opacity: 0 }}
              animate={{ scale: 1, opacity: 1 }}
              exit={{ scale: 0.5, opacity: 0 }}
              className="absolute -top-0.5 -right-0.5 grid h-3.5 min-w-3.5 place-items-center rounded-full bg-accent px-0.5 text-[9px] leading-none font-semibold text-on-accent"
            >
              {badge}
            </motion.span>
          )}
        </AnimatePresence>
      </button>
    </Tip>
  );
}

const popupClass = cn(
  "origin-(--transform-origin) rounded-lg bg-overlay p-2 shadow-float outline-none backdrop-blur-xl",
  "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-out",
  "data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(120ms*var(--k-dur,1))]",
);

function Pop({ trigger, children, width }: { trigger: ReactElement; children: ReactNode; width: string }) {
  return (
    <Popover.Root>
      <Popover.Trigger render={trigger} />
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="end" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup className={cn(popupClass, width)}>{children}</Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

type SetFilter = (next: Partial<LogFilter>) => void;

function LevelPopover({ f, counts, set, children }: { f: LogFilter; counts: Record<Level, number>; set: SetFilter; children: ReactElement }) {
  const toggle = (l: Level) => set({ levels: f.levels.includes(l) ? f.levels.filter((x) => x !== l) : LEVELS.filter((x) => x === l || f.levels.includes(x)) });
  const quick = (ls: Level[], label: string) => {
    const on = ls.length === f.levels.length && ls.every((l) => f.levels.includes(l));
    return (
      <button
        type="button"
        onClick={() => set({ levels: on ? [] : ls })}
        className={cn("h-6 rounded-xs px-2 text-xs transition-colors", on ? "bg-tint/10 text-fg" : "text-fg-muted hover:bg-tint/[0.06] hover:text-fg")}
      >
        {label}
      </button>
    );
  };
  return (
    <Pop trigger={children} width="w-64">
      <div className="px-1 pb-1.5 text-2xs font-medium tracking-wide text-fg-subtle uppercase">Levels</div>
      <div className="flex flex-wrap gap-1">
        {LEVELS.map((l) => {
          const on = f.levels.includes(l);
          return (
            <button
              key={l}
              type="button"
              aria-pressed={on}
              onClick={() => toggle(l)}
              className={cn(
                "flex h-6 items-center gap-1.5 rounded-full px-2 text-xs transition-[background-color,color,box-shadow,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-95",
                on ? "bg-tint/12 text-fg shadow-[inset_0_0_0_1px_var(--color-line-strong)]" : "text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] hover:text-fg",
              )}
            >
              <span className={cn("size-1.5 rounded-full", LEVEL_STYLE[l].dot)} />
              {LEVEL_STYLE[l].label}
              <span className="font-mono text-2xs text-fg-subtle tabular">{counts[l].toLocaleString()}</span>
            </button>
          );
        })}
      </div>
      <div className="mt-2 flex items-center gap-1 border-t border-line pt-2">
        {quick(["error"], "Errors only")}
        {quick(["error", "warn"], "Errors and warnings")}
        <span className="flex-1" />
        {f.levels.length > 0 && (
          <button type="button" onClick={() => set({ levels: [] })} className="h-6 px-1.5 text-xs text-fg-subtle hover:text-fg">
            All
          </button>
        )}
      </div>
    </Pop>
  );
}

const toLocalInput = (ms?: number) => {
  if (ms === undefined) return "";
  const d = new Date(ms - new Date(ms).getTimezoneOffset() * 60_000);
  return d.toISOString().slice(0, 19);
};
const fromLocalInput = (s: string) => (s ? new Date(s).getTime() : undefined);

function TimePopover({ f, set, hasDeployment, children }: { f: LogFilter; set: SetFilter; hasDeployment: boolean; children: ReactElement }) {
  const presets = useSetting("ui.logs.time_presets")
    .split(",")
    .map((s) => s.trim())
    .filter((s) => Number.isFinite(parseDuration(s)));
  const range = f.time?.kind === "range" ? f.time : undefined;
  const chip = (preset: string, label: string) => {
    const on = f.time?.kind === "preset" && f.time.preset === preset;
    return (
      <button
        key={preset}
        type="button"
        aria-pressed={on}
        onClick={() => set({ time: on ? undefined : { kind: "preset", preset } })}
        className={cn(
          "h-6 rounded-full px-2.5 text-xs transition-[background-color,color,box-shadow,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-95",
          on ? "bg-tint/12 text-fg shadow-[inset_0_0_0_1px_var(--color-line-strong)]" : "text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] hover:text-fg",
        )}
      >
        {label}
      </button>
    );
  };
  const input = (label: string, value: number | undefined, onChange: (v?: number) => void) => (
    <label className="flex items-center gap-2 text-xs text-fg-subtle">
      <span className="w-9">{label}</span>
      <input
        type="datetime-local"
        step={1}
        value={toLocalInput(value)}
        onChange={(e) => onChange(fromLocalInput(e.target.value))}
        className="h-7 min-w-0 flex-1 rounded-xs bg-surface-2 px-2 font-mono text-2xs text-fg shadow-[inset_0_0_0_1px_var(--color-line)] outline-none [color-scheme:dark] focus:shadow-[inset_0_0_0_1px_var(--color-line-strong)]"
      />
    </label>
  );
  return (
    <Pop trigger={children} width="w-72">
      <div className="px-1 pb-1.5 text-2xs font-medium tracking-wide text-fg-subtle uppercase">Time</div>
      <div className="flex flex-wrap gap-1">
        {presets.map((p) => chip(p, `Last ${p}`))}
        {hasDeployment && chip("deployment", "This deployment")}
      </div>
      <div className="mt-2 flex flex-col gap-1.5 border-t border-line pt-2">
        {input("From", range?.from, (v) => set({ time: v === undefined && range?.until === undefined ? undefined : { kind: "range", from: v, until: range?.until } }))}
        {input("To", range?.until, (v) => set({ time: v === undefined && range?.from === undefined ? undefined : { kind: "range", from: range?.from, until: v } }))}
        <p className="px-1 text-2xs text-fg-faint">Tip: click a line's time to show from there.</p>
      </div>
    </Pop>
  );
}
