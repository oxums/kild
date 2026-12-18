// A variable value field (single-line input or the raw .env textarea) that
// understands references:
// - typing `${{` opens an autocomplete anchored at the `${{`, below its line (flips above when there is
//   no room), so it never covers the text being typed. Combobox pattern: focus stays in the field and
//   aria-activedescendant points at the highlighted option (WAI-ARIA APG,
//   https://www.w3.org/WAI/ARIA/apg/patterns/combobox/); the first option is pre-selected and
//   Enter/Tab accept it like VS Code's suggest widget (https://code.visualstudio.com/docs/editing/intellisense);
// - groups cascade into a side panel placed with the menu system's placement and safe triangle
//   (@/ui/placement, @/ui/safe-triangle, ui.menu.* timings), → / ← / Esc move between levels;
// - inside `${{ fn(` a signature hint shows the argument under the caret;
// - references are coloured in place by a backdrop behind transparent field text (Will Boyd's
//   highlight-within-textarea technique, https://codersblock.com/blog/highlight-text-inside-a-textarea/);
//   unknown references and cycles get a red wavy underline.
import { ChevronRight, CornerDownLeft, Lock, Sigma } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useLayoutEffect, useRef, useState, type KeyboardEvent, type PointerEvent as ReactPointerEvent, type ReactNode } from "react";
import { createPortal } from "react-dom";
import type { ID, VariableCatalog } from "@/api/types";
import { cn } from "@/lib/cn";
import { useBrandColors, type brandColor } from "@/canvas/brand";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { Input, Textarea } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { place, type Anchor } from "@/ui/placement";
import { inSafeZone, type Pt } from "@/ui/safe-triangle";
import { ResourceIcon } from "../ResourceIcon";
import { caretRect, insertInto, signatureAt, triggerAt } from "./caret";
import { refColor, resourceColor, TONE, wash } from "./colors";
import { highlightRuns } from "./fuzzy";
import { analyze, indexCatalog, type Analyzed, type CatalogIndex } from "./refs";
import "./vars.css";
import { groupForNs, groupItems, pickable, rootItems, SELF, SHARED, type Pickable, type SuggestItem } from "./suggest";

type Field = HTMLInputElement | HTMLTextAreaElement;

export interface RefFieldProps {
  multiline?: boolean;
  value: string;
  onChange(v: string): void;
  /** The environment's catalog with this resource's rows applied (withOwnVars); undefined while loading. */
  catalog: VariableCatalog | undefined;
  selfId: ID;
  /** The variable being edited (cycles through it are flagged). For the raw editor, the key of each line is used. */
  selfKey?: string;
  /** The reference under the caret changed (for a preview line under the field). */
  onCaretRef?(a: Analyzed | null): void;
  fieldRef?: (el: Field | null) => void;
  className?: string;
  placeholder?: string;
  type?: string;
  autoFocus?: boolean;
  "aria-label"?: string;
  "aria-invalid"?: boolean;
  onKeyDown?(e: KeyboardEvent<Field>): void;
  onBlur?(): void;
  onFocus?(e: React.FocusEvent<Field>): void;
  onPaste?(e: React.ClipboardEvent<Field>): void;
}

interface Scoped<T> {
  start: number;
  v: T;
}

export function RefField(p: RefFieldProps) {
  const { multiline, value, catalog, selfId } = p;
  const enabled = useSetting("ui.vars.suggest");
  const highlight = useSetting("ui.vars.highlight") && p.type !== "password";
  const rows = useSetting("ui.vars.suggest_rows");
  const deep = useSetting("ui.vars.suggest_deep");
  const previews = useSetting("ui.vars.suggest_previews");
  const depth = useSetting("ui.vars.preview_depth");
  const uid = useId();
  const elRef = useRef<Field | null>(null);
  const backRef = useRef<HTMLDivElement>(null);
  const [caret, setCaret] = useState(-1);
  const [focused, setFocused] = useState(false);
  // The list opens on typing (or Ctrl+Space), not when the caret merely walks into a reference.
  const [armed, setArmed] = useState<number | null>(null);
  const [kbGroup, setKbGroup] = useState<Scoped<string> | null>(null);
  const [hoverGroup, setHoverGroup] = useState<Scoped<string> | null>(null);
  const [a0, setA0] = useState({ q: "\0", i: 0 });
  const [a1, setA1] = useState({ q: "\0", i: 0 });
  const [level, setLevel] = useState<0 | 1>(0);

  const idx: CatalogIndex | null = catalog ? indexCatalog(catalog) : null;
  const trig = idx && focused && enabled && p.type !== "password" ? triggerAt(value, caret) : null;
  const sig = trig ? signatureAt(value, caret) : null;
  const live = !!trig && trig.start === armed;
  const open = live && !sig;
  const scoped = <T,>(s: Scoped<T> | null) => (s && trig && s.start === trig.start ? s.v : null);
  const dotted = trig ? /^([^.]*)\.([\s\S]*)$/.exec(trig.q) : null;
  const nsGroup = dotted && idx ? groupForNs(idx, selfId, dotted[1]!.trim()) : null;
  const kb = dotted ? null : scoped(kbGroup);
  const group = dotted ? nsGroup : (kb ?? scoped(hoverGroup));
  const subQ = dotted ? dotted[2]!.trim() : kb ? trig!.q : "";
  const rootQ = dotted || kb ? "" : (trig?.q ?? "");
  const opts = { previews, depth, deep };
  const root: SuggestItem[] = open && idx ? (dotted && !nsGroup ? [] : rootItems(idx, selfId, rootQ, opts)) : [];
  const sub: SuggestItem[] | null = open && idx && group ? groupItems(idx, selfId, group, subQ, opts) : null;
  const first = (list: SuggestItem[]) => Math.max(0, list.findIndex(pickable));
  const groupIndex = group ? root.findIndex((i) => i.kind === "group" && i.id === group) : -1;
  const active0 = dotted || kb ? groupIndex : a0.q === rootQ ? a0.i : first(root);
  const subKey = `${group}|${subQ}`;
  const active1 = sub ? (a1.q === subKey ? Math.min(a1.i, sub.length - 1) : first(sub)) : -1;
  const lvl: 0 | 1 = dotted || kb ? 1 : sub && level === 1 ? 1 : 0;

  // Analysis for highlighting and the caret preview.
  const analyzed = idx && (highlight || p.onCaretRef) ? analyzeField(idx, selfId, value, p.selfKey, multiline, depth) : [];
  const atCaret = analyzed.find((a) => a.token.kind !== "text" && caret > a.token.start && caret < a.token.end) ?? null;
  const lastCaretRef = useRef<Analyzed | null>(null);
  useLayoutEffect(() => {
    const prev = lastCaretRef.current;
    if (prev?.token.start === atCaret?.token.start && prev?.token.end === atCaret?.token.end && prev?.preview === atCaret?.preview && prev?.problem === atCaret?.problem) return;
    lastCaretRef.current = atCaret;
    p.onCaretRef?.(atCaret);
  });

  const sync = () => {
    const el = elRef.current;
    if (!el) return;
    setCaret(el.selectionStart === el.selectionEnd ? (el.selectionStart ?? -1) : -1);
    if (backRef.current) backRef.current.style.transform = `translate(${-el.scrollLeft}px, ${-el.scrollTop}px)`;
  };

  const rewriteQuery = (text: string) => {
    const el = elRef.current;
    if (!el || !trig) return;
    insertInto(el, trig.start + 3, caret, text);
    sync();
  };
  const enter = (id: string) => {
    if (!trig || !idx) return;
    setHoverGroup(null);
    setLevel(1);
    if (id === SELF) {
      rewriteQuery(" ");
      setKbGroup({ start: trig.start, v: SELF });
    } else rewriteQuery(id === SHARED ? " shared." : ` ${idx.byId.get(id)?.ref ?? id}.`);
  };
  const leave = () => {
    setLevel(0);
    setHoverGroup(null);
    setKbGroup(null);
    if (dotted || kb) rewriteQuery(" ");
  };
  const pick = (item: Pickable) => {
    const el = elRef.current;
    if (!el || !trig) return;
    if (item.kind === "group") return enter(item.id);
    setKbGroup(null);
    setHoverGroup(null);
    setLevel(0);
    insertInto(el, trig.start, trig.end, item.insert, item.kind === "fn" ? item.back : 0);
    sync();
  };

  const move = (list: SuggestItem[], cur: number, dir: 1 | -1) => {
    const nav = list.map((x, i) => (pickable(x) ? i : -1)).filter((i) => i >= 0);
    if (!nav.length) return cur;
    const k = nav.indexOf(cur);
    return nav[k < 0 ? 0 : (k + dir + nav.length) % nav.length]!;
  };

  const onKeyDown = (e: KeyboardEvent<Field>) => {
    const done = () => {
      e.preventDefault();
      e.stopPropagation();
    };
    if (e.key === " " && (e.ctrlKey || e.metaKey) && enabled) {
      // Ctrl+Space: start a reference here, or bring the dismissed list back.
      done();
      const el = elRef.current;
      if (trig) setArmed(trig.start);
      else if (el) {
        const at = el.selectionStart ?? value.length;
        insertInto(el, at, el.selectionEnd ?? at, "${{ ");
        sync();
      }
      return;
    }
    if (open) {
      const list = lvl === 1 && sub ? sub : root;
      const cur = lvl === 1 && sub ? active1 : active0;
      const set = (i: number) => (lvl === 1 && sub ? setA1({ q: subKey, i }) : setA0({ q: rootQ, i }));
      switch (e.key) {
        case "ArrowDown":
        case "ArrowUp":
          done();
          if (lvl === 0 && hoverGroup) setHoverGroup(null);
          set(move(list, cur, e.key === "ArrowDown" ? 1 : -1));
          return;
        case "ArrowRight": {
          const it = root[active0];
          if (lvl === 0 && it?.kind === "group") {
            done();
            enter(it.id);
          }
          break;
        }
        case "ArrowLeft":
          if (lvl === 1) {
            done();
            leave();
          }
          break;
        case "Enter":
        case "Tab": {
          const it = list[cur];
          if (pickable(it)) {
            done();
            pick(it);
            return;
          }
          if (e.key === "Enter" && list.length === 0) break;
          break;
        }
        case "Escape":
          done();
          if (lvl === 1) leave();
          else setArmed(null);
          return;
      }
    } else if (sig && live && e.key === "Escape") {
      done();
      setArmed(null);
      return;
    }
    if (!e.defaultPrevented) p.onKeyDown?.(e);
  };

  const common = {
    ref: (el: Field | null) => {
      elRef.current = el;
      p.fieldRef?.(el);
    },
    value,
    placeholder: p.placeholder,
    spellCheck: false,
    autoFocus: p.autoFocus,
    "aria-label": p["aria-label"],
    "aria-invalid": p["aria-invalid"],
    role: "combobox",
    "aria-autocomplete": "list" as const,
    "aria-expanded": open && root.length > 0,
    "aria-controls": open ? `${uid}-list` : undefined,
    "aria-activedescendant": open ? (lvl === 1 && active1 >= 0 ? `${uid}-s${active1}` : active0 >= 0 ? `${uid}-r${active0}` : undefined) : undefined,
    onChange: (e: React.ChangeEvent<Field>) => {
      const t = triggerAt(e.target.value, e.target.selectionStart ?? -1);
      setArmed(t ? t.start : null);
      p.onChange(e.target.value);
      queueMicrotask(sync);
    },
    onSelect: sync,
    onScroll: sync,
    onKeyDown,
    onKeyUp: sync,
    onFocus: (e: React.FocusEvent<Field>) => {
      setFocused(true);
      p.onFocus?.(e);
      queueMicrotask(sync);
    },
    onBlur: () => {
      setFocused(false);
      setLevel(0);
      p.onBlur?.();
    },
    onPaste: p.onPaste,
    className: cn(p.className, highlight && "k-ref-field"),
  };

  return (
    <div className={cn("k-ref-wrap relative min-w-0", multiline ? "flex flex-col" : "flex flex-1")}>
      {highlight && <Backdrop multiline={multiline} value={value} analyzed={analyzed} selfId={selfId} backRef={backRef} className={p.className} />}
      {multiline ? (
        <Textarea mono {...(common as React.ComponentProps<typeof Textarea>)} />
      ) : (
        <Input mono type={p.type} {...(common as React.ComponentProps<typeof Input>)} />
      )}
      {open && root.length + (sub?.length ?? 0) > 0 && (
        <Suggest
          uid={uid}
          field={elRef}
          start={trig!.start}
          root={root}
          sub={sub}
          group={group}
          active0={active0}
          active1={active1}
          level={lvl}
          rows={rows}
          nsMiss={dotted && !nsGroup ? dotted[1]!.trim() : null}
          onHover0={(i) => {
            setA0({ q: rootQ, i });
            setLevel(0);
          }}
          onHover1={(i) => {
            setA1({ q: subKey, i });
            setLevel(1);
          }}
          onOpenGroup={(id) => trig && !dotted && !kb && setHoverGroup(id ? { start: trig.start, v: id } : null)}
          onPick={pick}
        />
      )}
      {open && dotted && !nsGroup && <NsMiss field={elRef} start={trig!.start} ns={dotted[1]!.trim()} />}
      {sig && live && idx && <SignatureHint field={elRef} start={trig!.start} sig={sig} catalog={idx.catalog} />}
    </div>
  );
}

function analyzeField(idx: CatalogIndex, selfId: ID, value: string, selfKey: string | undefined, multiline: boolean | undefined, depth: number): Analyzed[] {
  if (!value.includes("${{")) return [];
  // One value (multi-line or not, its key given); otherwise the raw .env editor.
  if (!multiline || selfKey !== undefined) return analyze(idx, selfId, value, selfKey, depth);
  // Raw .env editor: analyse each line's value with its own key, offsets kept in the whole text.
  const out: Analyzed[] = [];
  let at = 0;
  for (const line of value.split("\n")) {
    const m = /^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=/.exec(line);
    if (m && line.includes("${{")) {
      const off = at + m[0].length;
      for (const a of analyze(idx, selfId, line.slice(m[0].length), m[1], depth))
        if (a.token.kind !== "text") out.push({ ...a, token: { ...a.token, start: a.token.start + off, end: a.token.end + off } });
    }
    at += line.length + 1;
  }
  return out;
}

// ---------------------------------------------------------------- highlight backdrop

function Backdrop({
  multiline,
  value,
  analyzed,
  selfId,
  backRef,
  className,
}: {
  multiline?: boolean;
  value: string;
  analyzed: Analyzed[];
  selfId: ID;
  backRef: { current: HTMLDivElement | null };
  className?: string;
}) {
  const color = useBrandColors();
  const parts: ReactNode[] = [];
  let at = 0;
  for (const a of analyzed) {
    if (a.token.kind === "text") continue;
    if (a.token.start > at) parts.push(value.slice(at, a.token.start));
    const c = refColor(a, selfId, color);
    parts.push(
      <span
        key={a.token.start}
        className={cn("rounded-[3px]", a.problem && "underline decoration-danger decoration-wavy decoration-1 underline-offset-[3px]")}
        style={{ color: c, background: wash(c, a.problem ? 10 : 14) }}
      >
        {value.slice(a.token.start, a.token.end)}
      </span>,
    );
    at = a.token.end;
  }
  parts.push(value.slice(at) + (multiline ? "\n" : ""));
  return (
    <div aria-hidden className={cn("k-ref-back pointer-events-none absolute inset-0 overflow-hidden rounded-sm", className)} style={{ padding: 0 }}>
      <div
        ref={backRef}
        className={cn(
          "font-mono text-xs text-fg",
          multiline ? "px-2.5 py-1.5 leading-5 break-words whitespace-pre-wrap" : "flex h-full items-center px-2.5 whitespace-pre",
        )}
      >
        {multiline ? parts : <span>{parts}</span>}
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- panels

/** Places a fixed panel against an anchor before paint (like MenuPopup). */
function usePlaced(ref: { current: HTMLElement | null }, anchor: () => Anchor | null, deps: unknown[]) {
  useLayoutEffect(() => {
    const el = ref.current;
    const a = anchor();
    if (!el || !a) return;
    const pl = place(el.offsetWidth, el.offsetHeight, a, window.innerWidth, window.innerHeight);
    el.style.left = `${pl.x}px`;
    el.style.top = `${pl.y}px`;
    el.style.transformOrigin = `${pl.originX}px ${pl.originY}px`;
    el.style.visibility = "visible";
    // oxlint-disable-next-line react-hooks/exhaustive-deps -- the caller lists what moves the panel
  }, deps);
}

const lineAnchor = (field: { current: Field | null }, start: number): Anchor | null => {
  const el = field.current;
  if (!el) return null;
  return { kind: "rect", rect: caretRect(el, start), side: "bottom", align: "start", gap: getSetting("ui.vars.suggest_gap") };
};

const panelCls =
  "flex flex-col overflow-hidden rounded-md border border-line bg-overlay text-fg shadow-pop backdrop-blur-xl backdrop-saturate-150 select-none";

function Suggest(props: {
  uid: string;
  field: { current: Field | null };
  start: number;
  root: SuggestItem[];
  sub: SuggestItem[] | null;
  group: string | null;
  active0: number;
  active1: number;
  level: 0 | 1;
  rows: number;
  nsMiss: string | null;
  onHover0(i: number): void;
  onHover1(i: number): void;
  onOpenGroup(id: string | null): void;
  onPick(item: Pickable): void;
}) {
  const { uid, root, sub, active0, active1, rows } = props;
  const width = useSetting("ui.vars.suggest_width");
  const density = useSetting("ui.menu.density");
  const rowH = density === "comfortable" ? 30 : 26;
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const rootRef = useRef<HTMLDivElement>(null);
  const subRef = useRef<HTMLDivElement>(null);
  const rowsRef = useRef<(HTMLDivElement | null)[]>([]);
  const exitRef = useRef<Pt | null>(null);
  const timers = useRef<{ open?: ReturnType<typeof setTimeout>; safe?: ReturnType<typeof setTimeout> }>({});
  const groupRow = props.group ? root.findIndex((i) => i.kind === "group" && i.id === props.group) : -1;

  usePlaced(rootRef, () => lineAnchor(props.field, props.start), [props.start, root.length]);
  usePlaced(
    subRef,
    () => {
      const r = rowsRef.current[groupRow]?.getBoundingClientRect();
      return r ? { kind: "rect", rect: r, side: "right", align: "start", gap: 4, alignOffset: -5 } : null;
    },
    [groupRow, sub?.length, props.start, root.length],
  );

  useLayoutEffect(() => {
    if (active0 >= 0) rowsRef.current[active0]?.scrollIntoView({ block: "nearest" });
  }, [active0]);

  const clear = () => {
    clearTimeout(timers.current.open);
    clearTimeout(timers.current.safe);
  };
  const hover = (i: number) => {
    clear();
    props.onHover0(i);
    const it = root[i];
    if (it?.kind === "group") {
      if (props.group !== it.id) timers.current.open = setTimeout(() => props.onOpenGroup(it.id), getSetting("ui.menu.submenu_delay"));
    } else if (props.group) props.onOpenGroup(null);
  };
  const onRowMove = (i: number, ev: ReactPointerEvent) => {
    if (sub && props.group && i !== groupRow && getSetting("ui.menu.safe_triangle") && exitRef.current && subRef.current) {
      if (inSafeZone(exitRef.current, { x: ev.clientX, y: ev.clientY }, subRef.current.getBoundingClientRect())) {
        clearTimeout(timers.current.safe);
        timers.current.safe = setTimeout(() => hover(i), getSetting("ui.menu.safe_timeout"));
        return;
      }
    }
    if (i !== active0 || props.level === 1) hover(i);
  };

  const activeItem = props.level === 1 && sub ? sub[active1] : root[active0];
  const keep = (e: ReactPointerEvent) => e.preventDefault(); // the field keeps focus

  return createPortal(
    <>
      <motion.div
        ref={rootRef}
        id={`${uid}-list`}
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a cascading, filtered combobox popup; <select>/<datalist> can't do this
        role="listbox"
        aria-label="References"
        data-k-menu=""
        onPointerDown={keep}
        initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.96, y: -2 }}
        animate={{ opacity: 1, scale: 1, y: 0, transition: spring }}
        style={{ position: "fixed", left: 0, top: 0, width, visibility: "hidden", zIndex: 70 }}
        className={panelCls}
      >
        <div className="overflow-y-auto overscroll-contain p-1" style={{ maxHeight: rows * rowH + 8 }}>
          {root.map((it, i) => (
            <Row
              key={it.id}
              id={`${uid}-r${i}`}
              item={it}
              rowH={rowH}
              active={i === active0}
              dim={props.level === 1 && i !== groupRow}
              expanded={it.kind === "group" ? props.group === it.id : undefined}
              rowRef={(el) => {
                rowsRef.current[i] = el;
              }}
              onMove={(ev) => onRowMove(i, ev)}
              onLeave={(ev) => {
                if (it.kind === "group") exitRef.current = { x: ev.clientX, y: ev.clientY };
              }}
              onPick={props.onPick}
            />
          ))}
          {root.length === 0 && props.nsMiss === null && <div className="px-2 py-1.5 text-xs text-fg-subtle">Nothing matches</div>}
        </div>
        <Details item={props.level === 0 ? activeItem : undefined} />
      </motion.div>
      <AnimatePresence>
        {sub && groupRow >= 0 && (
          <motion.div
            key={props.group}
            ref={subRef}
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- see the root panel
            role="listbox"
            aria-label={root[groupRow]?.kind === "group" ? (root[groupRow] as { label: string }).label : "Variables"}
            data-k-menu=""
            onPointerDown={keep}
            onPointerEnter={() => clearTimeout(timers.current.safe)}
            initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.96, x: -4 }}
            animate={{ opacity: 1, scale: 1, x: 0, transition: spring }}
            exit={{ opacity: 0, transition: { duration: 0.1 } }}
            style={{ position: "fixed", left: 0, top: 0, width, visibility: "hidden", zIndex: 71 }}
            className={panelCls}
          >
            <SubList uid={uid} items={sub} active={active1} rowH={rowH} rows={rows} level={props.level} onHover={props.onHover1} onPick={props.onPick} />
            <Details item={props.level === 1 ? activeItem : undefined} />
          </motion.div>
        )}
      </AnimatePresence>
    </>,
    document.body,
  );
}

function SubList(p: { uid: string; items: SuggestItem[]; active: number; rowH: number; rows: number; level: 0 | 1; onHover(i: number): void; onPick(item: Pickable): void }) {
  const rowsRef = useRef<(HTMLDivElement | null)[]>([]);
  useLayoutEffect(() => {
    if (p.active >= 0) rowsRef.current[p.active]?.scrollIntoView({ block: "nearest" });
  }, [p.active]);
  return (
    <div className="overflow-y-auto overscroll-contain p-1" style={{ maxHeight: p.rows * p.rowH + 8 }}>
      {p.items.map((it, i) => (
        <Row
          key={it.id}
          id={`${p.uid}-s${i}`}
          item={it}
          rowH={p.rowH}
          active={i === p.active && p.level === 1}
          rowRef={(el) => {
            rowsRef.current[i] = el;
          }}
          onMove={() => i !== p.active || p.level !== 1 ? p.onHover(i) : undefined}
          onPick={p.onPick}
        />
      ))}
      {p.items.length === 0 && <div className="px-2 py-1.5 text-xs text-fg-subtle">No variables match</div>}
    </div>
  );
}

function Hl({ text, hits }: { text: string; hits: number[] }) {
  return (
    <>
      {highlightRuns(text, hits).map((r, i) =>
        r.hit ? (
          <span key={i} className="font-semibold text-fg">
            {r.text}
          </span>
        ) : (
          r.text
        ),
      )}
    </>
  );
}

const toneColor = (it: Extract<SuggestItem, { kind: "key" }>, color: typeof brandColor) =>
  it.tone === "shared" ? TONE.shared : it.tone === "platform" ? "var(--color-fg-subtle)" : it.resource && !it.insert.startsWith("${{ shared.") && it.insert.includes(".") ? resourceColor(it.resource, color) : TONE.own;

function Row(p: {
  id: string;
  item: SuggestItem;
  rowH: number;
  active: boolean;
  dim?: boolean;
  expanded?: boolean;
  rowRef(el: HTMLDivElement | null): void;
  onMove(ev: ReactPointerEvent): void;
  onLeave?(ev: ReactPointerEvent): void;
  onPick(item: Pickable): void;
}) {
  const color = useBrandColors();
  const it = p.item;
  if (it.kind === "label")
    return (
      <div role="presentation" className="truncate px-2 pt-1.5 pb-0.5 text-2xs font-medium text-fg-subtle">
        {it.label}
      </div>
    );
  return (
    // Keyboard lives on the field (combobox + aria-activedescendant), so options take no focus of their own.
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events
    <div
      id={p.id}
      ref={p.rowRef}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- options of the custom listbox above
      role="option"
      tabIndex={-1}
      aria-selected={p.active}
      aria-label={it.kind === "group" ? `${it.label}, ${it.count} entries, press right arrow to open` : undefined}
      data-highlighted={p.active || undefined}
      onPointerMove={(ev) => ev.pointerType !== "touch" && p.onMove(ev)}
      onPointerLeave={p.onLeave}
      onClick={() => p.onPick(it)}
      style={{ height: p.rowH }}
      className={cn(
        "flex shrink-0 cursor-default items-center gap-2 rounded-sm px-2 text-[13px] leading-none",
        "transition-[background-color,opacity] duration-[calc(60ms*var(--k-dur,1))]",
        p.active ? "bg-tint/[0.08]" : p.expanded && "bg-tint/[0.05]",
        p.dim && "opacity-60",
      )}
    >
      <span className="grid size-4 shrink-0 place-items-center text-fg-muted">
        {it.kind === "group" ? (
          it.resource && it.id !== SELF ? (
            <ResourceIcon icon={it.icon} name={it.label} size={14} />
          ) : (
            <span className="grid size-3.5 place-items-center rounded-[4px] text-[9px] font-bold" style={{ background: wash(it.id === SHARED ? TONE.shared : TONE.own, 28), color: it.id === SHARED ? TONE.shared : TONE.own }}>
              {it.id === SHARED ? "S" : "@"}
            </span>
          )
        ) : it.kind === "fn" ? (
          <Sigma size={13} style={{ color: TONE.fn }} />
        ) : it.sealed ? (
          <Lock size={11} />
        ) : (
          <span className="size-1.5 rounded-full" style={{ background: toneColor(it, color) }} />
        )}
      </span>
      <span className={cn("min-w-0 truncate py-1", it.kind !== "group" && "font-mono text-xs", "text-fg-muted")}>
        {it.kind === "key" && it.path && <span className="text-fg-subtle">{it.path} › </span>}
        <Hl text={it.label} hits={it.hits} />
        {it.kind === "fn" && <span className="text-fg-subtle">()</span>}
      </span>
      <span className="min-w-0 flex-1" />
      {it.kind === "group" && <span className="shrink-0 truncate text-2xs text-fg-subtle tabular">{it.hint ?? it.count}</span>}
      {it.kind === "key" && it.preview !== undefined && (
        <span className={cn("max-w-[45%] min-w-0 shrink truncate font-mono text-2xs", it.sealed ? "tracking-widest text-fg-faint" : "text-fg-subtle")}>{it.preview || "empty"}</span>
      )}
      {it.kind === "group" && <ChevronRight aria-hidden size={14} className="-mr-1 shrink-0 text-fg-subtle" />}
    </div>
  );
}

/** The highlighted entry's description, in a fixed-height footer (no shift as the highlight moves). */
function Details({ item }: { item: SuggestItem | undefined }) {
  const text =
    item?.kind === "key"
      ? (item.description ?? (item.tone === "shared" ? "Shared variable of this environment" : item.tone === "export" ? "Exported value" : "Variable"))
      : item?.kind === "fn"
        ? `${item.signature} · ${item.description}`
        : item?.kind === "group"
          ? item.id === SELF
            ? "This service's own variables"
            : item.id === SHARED
              ? "Variables shared by the whole environment"
              : `Variables, exports and Kild values of ${item.label}`
          : "";
  return (
    <div className="flex h-7 shrink-0 items-center gap-2 border-t border-line px-2.5 text-2xs text-fg-subtle">
      <span className="min-w-0 flex-1 truncate">{text}</span>
      <span className="flex shrink-0 items-center gap-1">
        {item?.kind === "group" ? <Kbd keys={["right"]} /> : <CornerDownLeft size={11} />}
      </span>
    </div>
  );
}

function NsMiss({ field, start, ns }: { field: { current: Field | null }; start: number; ns: string }) {
  const ref = useRef<HTMLOutputElement>(null);
  usePlaced(ref, () => lineAnchor(field, start), [start, ns]);
  return createPortal(
    <output ref={ref} style={{ position: "fixed", left: 0, top: 0, visibility: "hidden", zIndex: 70 }} className={cn(panelCls, "px-2.5 py-1.5 text-xs text-fg-muted")}>
      No service named “{ns}”. Type <span className="font-mono">shared.</span> or a service name.
    </output>,
    document.body,
  );
}

function SignatureHint({ field, start, sig, catalog }: { field: { current: Field | null }; start: number; sig: { name: string; arg: number }; catalog: VariableCatalog }) {
  const ref = useRef<HTMLDivElement>(null);
  const f = catalog.functions.find((x) => x.name === sig.name);
  usePlaced(ref, () => lineAnchor(field, start), [start, sig.name, sig.arg]);
  if (!f) return null;
  const param = f.params[sig.arg];
  return createPortal(
    <div ref={ref} role="tooltip" style={{ position: "fixed", left: 0, top: 0, visibility: "hidden", zIndex: 70 }} className={cn(panelCls, "max-w-96 gap-0.5 px-2.5 py-1.5")}>
      <div className="font-mono text-xs text-fg-muted">
        {f.name}(
        {f.params.map((x, i) => (
          <span key={x.name}>
            {i > 0 && ", "}
            <span className={cn(i === sig.arg && "font-semibold text-fg underline decoration-accent underline-offset-2")}>
              {x.name}
              {x.optional && "?"}
            </span>
          </span>
        ))}
        )
      </div>
      <div className="text-2xs text-fg-subtle">
        {param ? (
          <>
            <span className="text-fg-muted">{param.name}</span> {param.description}
            {param.default && <> · default {param.default}</>}
          </>
        ) : (
          f.description
        )}
      </div>
    </div>,
    document.body,
  );
}
