// Variables tab (docs/11-platform-core.md "Variables"): a table with masked
// values, inline editing and a raw .env editor. Every edit is staged (yellow,
// with Undo) until the changeset is applied, like Railway's staged variables
// (https://docs.railway.com/guides/variables). Sealed values are never shown;
// Kild's KILD_ variables sit in their own collapsible group with Reference.
import { Asterisk, Cable, ChevronRight, Copy, Eye, EyeOff, Lock, Plus, Trash2, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useCallback, useEffect, useRef, useState, type ClipboardEvent, type KeyboardEvent } from "react";
import { actionItem } from "@/actions/registry";
import { ApiError } from "@/api/api";
import { useChangeset, useVariables } from "@/api/queries";
import type { Resource, StagedChange, Variable, VariableCatalog } from "@/api/types";
import { mentionItem, variableMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Input, SearchInput } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Tip, Truncated } from "@/ui/tooltip";
import { diffVars, nameProblem, parseDotenv, stagedValue, toDotenv } from "./dotenv";
import { copy, discard, errorText, focusOnMount, stage } from "./ops";
import { clearVariableFilter, useOnSignal, variableFilter } from "./panel-store";
import { useVarCatalog } from "./vars/catalog";
import { connections, type Connection } from "./vars/connect";
import { ResourceIcon } from "./ResourceIcon";
import { platformHelp } from "./vars/platform";
import { RefField } from "./vars/RefField";
import { RefProblems, RefText } from "./vars/RefText";
import { analyze, indexCatalog, referencedIds, withOwnVars, type Analyzed, type CatalogIndex } from "./vars/refs";
import { syncReferenceWires } from "./vars/wires";
import { ImportEnvButton } from "@/templates/parts";
import { openVariablesMenu } from "@/templates/actions";
import { AgeBadge } from "@/rotation/AgeBadge";
import { rotationMenu } from "@/rotation/actions";

interface Row {
  name: string;
  /** Value as it will be after the changeset applies. */
  value?: string;
  sealed: boolean;
  change?: StagedChange;
}

const MASK = "••••••••••••";

const SEARCH_FROM = 8;

export function VariablesTab({ envId, resource }: { envId: string; resource: Resource }) {
  const q0 = useVariables(resource.id);
  // A service that is only staged has nothing stored yet: some servers answer 404 for it.
  const draftOnly = !resource.status && q0.error instanceof ApiError && q0.error.status === 404;
  const { data, isPending, error } = draftOnly ? { data: [] as Variable[], isPending: false as const, error: null } : q0;
  const changeset = useChangeset(envId);
  const catalogQuery = useVarCatalog(envId);
  const [mode, setMode] = useState<"table" | "raw">("table");
  const [adding, setAdding] = useState(false);
  const [prefill, setPrefill] = useState<{ name: string; value: string }>();
  const [q, setQ] = useState(() => variableFilter(resource.id));
  // A wire's "Show references" asks for a filter; take it once.
  useOnSignal("variable.filter", () => {
    const f = variableFilter(resource.id);
    if (f) setQ(f);
    clearVariableFilter(resource.id);
  });
  useEffect(() => clearVariableFilter(resource.id), [resource.id]);
  useOnSignal("variable.add", () => {
    setMode("table");
    setPrefill(undefined);
    setAdding(true);
  });

  if (isPending)
    return (
      <div className="flex flex-col gap-1.5 pt-11">
        {[0, 1, 2, 3].map((i) => (
          <Skeleton key={i} className="h-9 rounded-sm" />
        ))}
      </div>
    );
  if (error) return <EmptyState icon={Asterisk} title="Couldn't load variables" body={errorText(error)} />;

  const changes = new Map(
    (changeset?.changes ?? [])
      .filter((c) => c.resourceId === resource.id && c.path.startsWith("variables."))
      .map((c) => [c.path.slice("variables.".length), c]),
  );
  const own = data.filter((v) => !v.platform && !v.shared);
  const platform = data.filter((v) => v.platform);
  const shared = data.filter((v) => v.shared && !v.platform);
  const rows: Row[] = own.map((v) => {
    const c = changes.get(v.name);
    return c && c.op !== "delete" ? { name: v.name, change: c, ...stagedValue(c.after) } : { name: v.name, sealed: v.sealed, change: c, value: v.value };
  });
  for (const [name, c] of changes) if (!own.some((v) => v.name === name)) rows.push({ name, change: c, ...stagedValue(c.after) });
  // A service that is only staged keeps its variables inside the create change. No per-row
  // change: undoing one row must never discard the whole new service.
  const created = changeset?.changes.find((c) => c.op === "create" && c.resourceId === resource.id);
  for (const [name, v] of Object.entries((created?.after as { variables?: Record<string, unknown> } | undefined)?.variables ?? {}))
    if (!rows.some((r) => r.name === name)) rows.push({ name, ...stagedValue(v) });
  rows.sort((a, b) => a.name.localeCompare(b.name));
  const taken = new Set(rows.map((r) => r.name));
  const needle = q.trim().toLowerCase();
  const visible = needle ? rows.filter((r) => r.name.toLowerCase().includes(needle)) : rows;

  // The catalog with this service's rows as they will be (local edits count for previews and cycles).
  const ownVars = Object.fromEntries(rows.filter((r) => r.change?.op !== "delete").map((r) => [r.name, r.sealed ? undefined : (r.value ?? "")]));
  const catalog = catalogQuery.data ? withOwnVars(catalogQuery.data, resource.id, ownVars) : undefined;
  const idx = catalog ? indexCatalog(catalog) : null;

  const put = async (all: Record<string, string | null>) => {
    // A sealed variable's new value stays sealed (sealedVariables); the server refuses a name in both maps.
    const sealedNow = new Set(rows.filter((r) => r.sealed).map((r) => r.name));
    const vars = Object.fromEntries(Object.entries(all).filter(([k, v]) => !(sealedNow.has(k) && v !== null)));
    const sealedVariables = Object.fromEntries(Object.entries(all).filter(([k, v]) => sealedNow.has(k) && v !== null));
    const patch = { ...(Object.keys(vars).length ? { variables: vars } : {}), ...(Object.keys(sealedVariables).length ? { sealedVariables } : {}) };
    const cs = await stage(envId, resource.id, patch, Object.keys(all).length > 1 ? "variables" : "variable");
    // A reference to another service draws its wire on the canvas right away (D42).
    if (cs && idx) {
      const next = { ...ownVars };
      for (const [k, v] of Object.entries(vars)) if (v === null) delete next[k];
      else next[k] = v;
      syncReferenceWires(envId, resource.id, referencedIds(idx, resource.id, Object.values(ownVars)), referencedIds(idx, resource.id, Object.values(next)));
    }
    return cs;
  };
  const refs = { catalog, idx, selfId: resource.id };
  const suggested = catalog && idx && mode === "table" ? connections(catalog, idx, resource.id, Object.values(ownVars), taken) : [];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- a context menu; every entry is also a button
    <div className="flex flex-col gap-3" onContextMenu={(e) => openVariablesMenu(e, resource.id, () => (setMode("table"), setPrefill(undefined), setAdding(true)))}>
      <div className="@container">
        <div className="flex h-8 items-center gap-2">
          <Segmented
            aria-label="Editor"
            value={mode}
            onChange={setMode}
            items={[
              { value: "table", label: "Table" },
              { value: "raw", label: "Raw editor" },
            ]}
          />
          {/* The filter takes what is left, so its coming and going moves nothing. */}
          <div className="min-w-0 flex-1">{mode === "table" && (rows.length >= SEARCH_FROM || q) && <SearchInput value={q} onChange={setQ} placeholder="Filter" />}</div>
          {mode === "table" && <ImportEnvButton envId={envId} resourceId={resource.id} />}
          {mode === "table" && (
            <Button size="md" variant="secondary" icon={Plus} aria-label="New variable" onClick={() => (setPrefill(undefined), setAdding(true))} disabled={adding}>
              <span>
                New<span className="@max-[32rem]:hidden"> variable</span>
              </span>
            </Button>
          )}
        </div>
      </div>

      <AnimatePresence initial={false}>{suggested.length > 0 && <Suggestions key="suggest" items={suggested} onConnect={(c) => (setMode("table"), setPrefill({ name: c.name, value: c.value }), setAdding(true))} />}</AnimatePresence>

      {mode === "raw" ? (
        <RawEditor rows={rows} refs={refs} onStage={put} onDone={() => setMode("table")} />
      ) : (
        <>
          <ul className="flex flex-col">
            <AnimatePresence initial={false}>
              {adding && (
                <AddRow
                  key={`__add${prefill?.name ?? ""}`}
                  initial={prefill}
                  taken={taken}
                  refs={refs}
                  onCancel={() => (setAdding(false), setPrefill(undefined))}
                  onAdd={(vars) => (setAdding(false), setPrefill(undefined), put(vars))}
                />
              )}
              {visible.map((r) => (
                <VarRow key={r.name} row={r} envId={envId} resourceId={resource.id} refs={refs} onStage={put} />
              ))}
            </AnimatePresence>
          </ul>
          {rows.length === 0 && !adding && (
            <EmptyState
              icon={Asterisk}
              title="No variables yet"
              body={
                <>
                  Add the values this service reads at build or run time. Paste a whole <span className="font-mono">.env</span> into the name field to add many at once.
                </>
              }
              action={
                <Button size="sm" variant="primary" icon={Plus} onClick={() => (setPrefill(undefined), setAdding(true))}>
                  New variable
                </Button>
              }
            />
          )}
          {needle && visible.length === 0 && rows.length > 0 && <p className="py-6 text-center text-xs text-fg-subtle">No variables match “{q}”</p>}
        </>
      )}

      {shared.length > 0 && <ReadOnlyGroup vars={shared} kind="shared" envId={envId} resourceId={resource.id} />}
      {platform.length > 0 && <ReadOnlyGroup vars={platform} kind="platform" envId={envId} resourceId={resource.id} />}
    </div>
  );
}

/** "Connect to Redis": one click opens the new-variable row filled with the reference, to check or edit before adding. */
function Suggestions({ items, onConnect }: { items: Connection[]; onConnect(c: Connection): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.section
      aria-label="Suggested variables"
      initial={{ height: 0, opacity: 0 }}
      animate={{ height: "auto", opacity: 1 }}
      exit={{ height: 0, opacity: 0 }}
      transition={spring}
      className="-mx-1 overflow-hidden px-1"
    >
      <div className="flex flex-col gap-1 rounded-md bg-accent/[0.06] p-1.5 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_18%,transparent)]">
        <div className="flex items-center gap-1.5 px-1.5 pt-0.5 text-2xs font-medium text-fg-subtle">
          <Cable size={11} aria-hidden /> Suggested
        </div>
        <ul className="flex flex-col">
          <AnimatePresence initial={false}>
            {items.map((c) => (
              <motion.li
                key={c.resource.id}
                layout="position"
                initial={{ opacity: 0, y: reduce ? 0 : -4 }}
                animate={{ opacity: 1, y: 0 }}
                exit={{ opacity: 0, scale: reduce ? 1 : 0.96, transition: { duration: 0.12 } }}
                transition={spring}
              >
                <button
                  type="button"
                  onClick={() => onConnect(c)}
                  title={`Preview ${c.name} = ${c.value} before adding`}
                  className="group flex h-8 w-full items-center gap-2 rounded-sm px-1.5 text-left text-[13px] transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] active:scale-[0.98]"
                >
                  <ResourceIcon icon={c.resource.icon} size={16} name={c.resource.name} />
                  <span className="text-fg">Connect to {c.resource.name}</span>
                  <span className="truncate font-mono text-2xs text-fg-subtle">{c.name}</span>
                  <span className="flex-1" />
                  <Plus size={14} className="text-fg-subtle transition-colors group-hover:text-fg" aria-hidden />
                </button>
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      </div>
    </motion.section>
  );
}

interface Refs {
  catalog: VariableCatalog | undefined;
  idx: CatalogIndex | null;
  selfId: string;
}

function StagedBadge({ change }: { change: StagedChange }) {
  const label = change.op === "create" ? "new" : change.op === "delete" ? "removing" : "edited";
  return <span className="shrink-0 rounded-full bg-staged/15 px-1.5 text-[10px] leading-4 font-medium text-staged">{label}</span>;
}

function VarRow({ row, envId, resourceId, refs, onStage }: { row: Row; envId: string; resourceId: string; refs: Refs; onStage: (v: Record<string, string | null>) => Promise<unknown> }) {
  const hover = useSetting("ui.variables.reveal_on_hover");
  const [pinned, setPinned] = useState(false);
  const [editing, setEditing] = useState(false);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  useOnSignal(`variable.reveal.${row.name}`, () => setPinned(true));
  const subject = { envId, resourceId, name: row.name, value: row.value ?? "" };
  const menu = useContextMenu(() => [
    actionItem("variable.copy_name", { subject }),
    actionItem("variable.copy_value", { subject }),
    actionItem("variable.reveal", { subject }),
    actionItem("variable.reference", { subject }),
    actionItem("variable.seal", { subject }),
    mentionItem(variableMention(row.name, envId, resourceId)),
    ...(row.sealed ? rotationMenu({ ...subject, staged: row.change?.op ?? "" }) : []),
    { kind: "separator" },
    actionItem("variables.importEnv", { targets: [resourceId] }),
    actionItem("variable.delete", { subject }),
  ]);
  const deleting = row.change?.op === "delete";
  const canReveal = !row.sealed && !deleting;
  // A multi-line value (a PEM key, a JSON blob) shows its first line; revealing it pinned shows every line.
  const lines = row.sealed ? 1 : (row.value ?? "").split("\n").length;
  const expanded = pinned && lines > 1 && !editing;

  return (
    <motion.li
      layout="position"
      initial={{ opacity: 0, y: reduce ? 0 : -6 }}
      animate={{ opacity: 1, y: 0 }}
      exit={{ opacity: 0, transition: { duration: 0.12 } }}
      transition={spring}
      onContextMenu={menu}
      className={cn(
        "group/row relative flex min-h-9 gap-3 rounded-sm px-2.5 transition-colors duration-150",
        expanded ? "items-start py-2.5" : "items-center",
        row.change ? "bg-staged/[0.07] hover:bg-staged/[0.1]" : "hover:bg-tint/[0.04]",
      )}
    >
      {row.change && <span aria-hidden className="absolute top-1.5 bottom-1.5 left-0 w-0.5 rounded-full bg-staged" />}
      <span className={cn("w-[38%] min-w-0 truncate font-mono text-xs text-fg", deleting && "text-fg-subtle line-through")} title={row.name}>
        {row.name}
      </span>
      {editing ? (
        <ValueEditor
          initial={row.sealed ? "" : (row.value ?? "")}
          sealed={row.sealed}
          name={row.name}
          refs={refs}
          onCancel={() => setEditing(false)}
          onSave={(v) => {
            setEditing(false);
            if (row.sealed || v !== row.value) void onStage({ [row.name]: v });
          }}
        />
      ) : (
        <button
          type="button"
          disabled={deleting}
          onClick={() => setEditing(true)}
          title={deleting ? undefined : "Click to edit"}
          className="group/val grid min-w-0 flex-1 cursor-text text-left font-mono text-xs outline-none disabled:cursor-default"
        >
          {row.sealed ? (
            <span className="inline-flex items-center gap-1.5 text-fg-subtle">
              •••
              <span className="inline-flex items-center gap-1 rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4">
                <Lock size={9} /> sealed
              </span>
            </span>
          ) : (
            <>
              <span
                className={cn(
                  "col-start-1 row-start-1 truncate tracking-[0.1em] text-fg-subtle transition-opacity duration-150",
                  (pinned || (hover && canReveal)) && "group-hover/row:opacity-0",
                  pinned && "opacity-0",
                )}
              >
                {MASK}
              </span>
              <span
                className={cn(
                  "col-start-1 row-start-1 text-fg-muted opacity-0 transition-opacity duration-150",
                  expanded ? "max-h-72 overflow-auto break-all whitespace-pre-wrap" : "truncate",
                  hover && canReveal && "group-hover/row:opacity-100",
                  pinned && "opacity-100",
                )}
              >
                {row.value ? (
                  <RefText value={expanded ? row.value : row.value.split("\n", 1)[0]!} idx={refs.idx} selfId={refs.selfId} selfKey={row.name} />
                ) : (
                  <span className="text-fg-faint italic">empty</span>
                )}
              </span>
            </>
          )}
        </button>
      )}
      {!editing && (
        <div className="flex shrink-0 items-center gap-0.5">
          {!row.sealed && !deleting && <RefProblems value={row.value} idx={refs.idx} selfId={refs.selfId} selfKey={row.name} />}
          {lines > 1 && (
            <button
              type="button"
              onClick={() => setPinned((p) => !p)}
              title={pinned ? "Show the first line only" : "Show every line"}
              className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 font-mono text-[10px] leading-4 text-fg-subtle transition-[background-color,scale] duration-150 hover:bg-tint/[0.1] active:scale-95"
            >
              {lines} lines
            </button>
          )}
          {row.sealed && !deleting && <AgeBadge envId={envId} owner={resourceId} name={row.name} />}
          {row.change && <StagedBadge change={row.change} />}
          <div className="flex items-center gap-0.5 opacity-0 transition-opacity duration-150 group-focus-within/row:opacity-100 group-hover/row:opacity-100">
            {canReveal && (
              <IconButton label={pinned ? "Hide" : "Reveal"} icon={pinned ? EyeOff : Eye} size="icon-sm" onClick={() => setPinned((p) => !p)} />
            )}
            {!row.sealed && <IconButton label="Copy value" icon={Copy} size="icon-sm" onClick={() => copy(row.value ?? "", "value")} />}
            {!deleting && <IconButton label="Delete" icon={Trash2} size="icon-sm" onClick={() => onStage({ [row.name]: null })} />}
          </div>
          {row.change && <IconButton label="Undo staged change" icon={Undo2} size="icon-sm" onClick={() => discard(envId, row.change!)} />}
        </div>
      )}
    </motion.li>
  );
}

/**
 * One value. It becomes a textarea for a value with line breaks, on Shift+Enter or on pasting
 * several lines (an <input> drops line breaks); Enter saves, Shift+Enter adds a line.
 * A sealed multi-line value is typed masked (text-security).
 */
function ValueEditor({ initial, sealed, name, refs, onSave, onCancel }: { initial: string; sealed: boolean; name: string; refs: Refs; onSave(v: string): void; onCancel(): void }) {
  const [v, setV] = useState(initial);
  const [multi, setMulti] = useState(initial.includes("\n"));
  const caret = useRef<number | null>(null);
  const switching = useRef(false); // the input is swapped for a textarea: its blur isn't the user leaving
  const mount = useCallback((el: HTMLInputElement | HTMLTextAreaElement | null) => {
    if (!el) return;
    el.focus();
    if (caret.current !== null) el.setSelectionRange(caret.current, caret.current);
    caret.current = null;
    switching.current = false;
  }, []);
  const breakAt = (el: HTMLInputElement | HTMLTextAreaElement, insert: string) => {
    const a = el.selectionStart ?? v.length;
    const b = el.selectionEnd ?? a;
    caret.current = a + insert.length;
    switching.current = true;
    setV(v.slice(0, a) + insert + v.slice(b));
    setMulti(true);
  };
  return (
    <div className="flex min-w-0 flex-1 items-center gap-1.5">
      <RefField
        key={multi ? "multi" : "one"}
        multiline={multi}
        fieldRef={mount}
        className={multi ? cn("max-h-72 min-h-20 leading-5", sealed && "[-webkit-text-security:disc]") : "h-7"}
        value={v}
        catalog={refs.catalog}
        selfId={refs.selfId}
        selfKey={name}
        type={sealed && !multi ? "password" : "text"}
        placeholder={sealed ? "New sealed value" : "Value, or ${{ to reference"}
        onFocus={(e) => !multi && e.currentTarget.select()}
        onChange={setV}
        onPaste={(e) => {
          const text = e.clipboardData.getData("text");
          if (multi || !text.includes("\n")) return;
          e.preventDefault();
          breakAt(e.currentTarget, text.replace(/\r\n?/g, "\n"));
        }}
        onBlur={() => !switching.current && (v === initial ? onCancel() : onSave(v))}
        onKeyDown={(e) => {
          if (e.key === "Enter" && e.shiftKey) {
            if (!multi) {
              e.preventDefault();
              breakAt(e.currentTarget, "\n");
            }
            return; // a textarea adds the line itself
          }
          if (e.key === "Enter") {
            e.preventDefault();
            onSave(v);
          }
          if (e.key === "Escape") {
            e.preventDefault();
            e.stopPropagation();
            onCancel();
          }
        }}
      />
    </div>
  );
}

/** New variable. Pasting "NAME=value" or a whole .env into the name field fills or adds them all. */
function AddRow({ initial, taken, refs, onAdd, onCancel }: { initial?: { name: string; value: string }; taken: Set<string>; refs: Refs; onAdd(v: Record<string, string>): void; onCancel(): void }) {
  const [name, setName] = useState(initial?.name ?? "");
  const [value, setValue] = useState(initial?.value ?? "");
  const [tried, setTried] = useState(false);
  const valueRef = useRef<HTMLInputElement | HTMLTextAreaElement | null>(null);
  const [atCaret, setAtCaret] = useState<Analyzed | null>(null);
  const spring = useSpring("bouncy");
  const cycle = refs.idx && name ? analyze(refs.idx, refs.selfId, value, name).find((a) => a.problem?.startsWith("Cycle"))?.problem : undefined;
  const problem = nameProblem(name, taken) ?? cycle;
  const submit = () => {
    setTried(true);
    if (!problem) onAdd({ [name]: value });
  };
  const onPaste = (e: ClipboardEvent<HTMLInputElement>) => {
    const text = e.clipboardData.getData("text");
    if (!text.includes("=")) return;
    const { vars, errors } = parseDotenv(text);
    const keys = Object.keys(vars);
    if (!keys.length || errors.length) return;
    e.preventDefault();
    if (keys.length === 1) {
      setName(keys[0]!);
      setValue(vars[keys[0]!]!);
      valueRef.current?.focus();
    } else onAdd(vars);
  };
  const esc = (e: KeyboardEvent) => {
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      onCancel();
    }
    if (e.key === "Enter") submit();
  };
  return (
    <motion.li
      initial={{ opacity: 0, scale: 0.98, y: -4 }}
      animate={{ opacity: 1, scale: 1, y: 0 }}
      exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
      transition={spring}
      className="mb-1 flex flex-col gap-1 rounded-md bg-surface p-2 shadow-[0_0_0_1px_var(--color-line)]"
    >
      <div className="flex items-center gap-2">
        <Input
          ref={focusOnMount}
          mono
          className="h-7 w-[38%]"
          placeholder="NAME"
          value={name}
          aria-invalid={(tried && !!problem) || undefined}
          spellCheck={false}
          onPaste={onPaste}
          onChange={(e) => setName(e.target.value.replace(/[\s-]/g, "_"))}
          onKeyDown={esc}
        />
        <RefField
          fieldRef={(el) => {
            valueRef.current = el;
          }}
          className="h-7"
          placeholder="value, or type ${{ to reference"
          value={value}
          catalog={refs.catalog}
          selfId={refs.selfId}
          selfKey={name || undefined}
          onChange={setValue}
          onCaretRef={setAtCaret}
          onKeyDown={esc}
        />
        <Button size="sm" variant="primary" onClick={submit}>
          Add
        </Button>
      </div>
      <div className="flex h-4 items-center justify-between px-0.5 text-2xs">
        <span className="relative min-w-0 flex-1">
          <span className={cn("absolute inset-0 truncate text-danger transition-opacity duration-150", !(tried && problem) && "opacity-0")}>{problem}</span>
          <CaretPreview a={tried && problem ? null : atCaret} />
        </span>
        <span className="flex items-center gap-1 text-fg-subtle">
          <Kbd keys={["enter"]} /> add <Kbd keys={["esc"]} /> cancel
        </span>
      </div>
    </motion.li>
  );
}

/** What the reference under the caret resolves to, in the reserved hint line. */
function CaretPreview({ a }: { a: Analyzed | null }) {
  return (
    <AnimatePresence initial={false}>
      {a && (
        <motion.span
          key={a.token.start}
          initial={{ opacity: 0, y: 2 }}
          animate={{ opacity: 1, y: 0 }}
          exit={{ opacity: 0, transition: { duration: 0.08 } }}
          className={cn("absolute inset-0 truncate font-mono", a.problem ? "text-danger" : "text-fg-subtle")}
        >
          {a.problem ?? (
            <>
              <span className="text-fg-muted">{a.target?.label ?? (a.token.kind === "fn" ? a.token.name : "")}</span> → {a.preview || "empty"}
            </>
          )}
        </motion.span>
      )}
    </AnimatePresence>
  );
}

function RawEditor({ rows, refs, onStage, onDone }: { rows: Row[]; refs: Refs; onStage: (v: Record<string, string | null>) => Promise<unknown>; onDone(): void }) {
  const editable = Object.fromEntries(rows.filter((r) => !r.sealed && r.change?.op !== "delete").map((r) => [r.name, r.value ?? ""]));
  const sealed = rows.filter((r) => r.sealed);
  // Diffed against the variables as the text started: one added or changed meanwhile (a teammate,
  // another tab) is not in the text, and diffing against the live list would delete or revert it.
  const [start] = useState(editable);
  const [text, setText] = useState(() => toDotenv(start));
  const { vars, errors } = parseDotenv(text);
  // Removing a sealed name from the text must not delete it: sealed values aren't in the text at all.
  const patch = diffVars(start, vars);
  for (const r of sealed) if (r.name in vars) patch[r.name] = vars[r.name]!;
  const count = Object.keys(patch).length;
  // Check references against the text as it stands (this service's variables replaced by the editor's).
  const idx = refs.catalog ? indexCatalog(withOwnVars(refs.catalog, refs.selfId, { ...Object.fromEntries(sealed.map((r) => [r.name, undefined])), ...vars })) : null;
  const refProblems = idx
    ? Object.entries(vars).flatMap(([k, v]) => (v.includes("${{") ? analyze(idx, refs.selfId, v, k).flatMap((a) => (a.problem ? [{ key: k, message: a.problem, cycle: a.problem.startsWith("Cycle") }] : [])) : []))
    : [];
  const cycles = refProblems.filter((p) => p.cycle).length;
  const blocked =
    errors.length > 0
      ? `Fix ${errors.length === 1 ? "the error" : `${errors.length} errors`} first`
      : cycles
        ? "Break the reference cycle first"
        : count === 0
          ? "No changes"
          : undefined;
  const apply = async () => {
    if (blocked) return;
    await onStage(patch);
    onDone();
  };
  return (
    <div className="flex flex-col gap-2">
      <RefField
        multiline
        fieldRef={focusOnMount}
        aria-label="Variables as .env"
        className="min-h-56 leading-5"
        value={text}
        catalog={refs.catalog}
        selfId={refs.selfId}
        placeholder={"DATABASE_URL=${{ Postgres.DATABASE_URL }}\nPORT=3000"}
        onChange={setText}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
            e.preventDefault();
            void apply();
          }
        }}
      />
      <ul className="flex min-h-4 flex-col gap-0.5 text-2xs text-danger">
        {errors.slice(0, 6).map((er) => (
          <li key={er.line}>
            <span className="font-mono text-fg-subtle">line {er.line}</span> {er.message}
          </li>
        ))}
        {refProblems.slice(0, Math.max(0, 6 - errors.length)).map((p) => (
          <li key={`${p.key}:${p.message}`} className={p.cycle ? undefined : "text-warning"}>
            <span className="font-mono text-fg-subtle">{p.key}</span> {p.message}
          </li>
        ))}
      </ul>
      <div className="flex items-center gap-2">
        {sealed.length > 0 && (
          <span className="text-2xs text-fg-subtle">
            {sealed.length} sealed {sealed.length === 1 ? "variable isn't" : "variables aren't"} shown and stay as they are.
          </span>
        )}
        <span className="flex-1" />
        <Button size="sm" variant="ghost" onClick={onDone}>
          Cancel
        </Button>
        <Tip content={blocked} shortcut={blocked ? undefined : ["mod", "enter"]}>
          <span>
            <Button size="sm" variant="primary" disabled={!!blocked} onClick={apply}>
              Stage {count || ""} {count === 1 ? "change" : "changes"}
            </Button>
          </span>
        </Tip>
      </div>
    </div>
  );
}

/** Variables this service gets but doesn't own: Kild's KILD_* ones, or the environment's shared ones attached to it. */
function ReadOnlyGroup({ vars, kind, envId, resourceId }: { vars: Variable[]; kind: "platform" | "shared"; envId: string; resourceId: string }) {
  const platformOpen = useSetting("ui.variables.platform_open");
  const initial = kind === "shared" || platformOpen;
  const [open, setOpen] = useState(initial);
  const spring = useSpring("gentle");
  return (
    <div className="mt-2 flex flex-col">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
        className="flex h-8 items-center gap-1.5 rounded-sm px-1 text-xs text-fg-muted transition-colors duration-150 hover:text-fg"
      >
        <ChevronRight size={14} className={cn("transition-transform duration-200 ease-out", open && "rotate-90")} />
        <span className="tabular">{vars.length}</span> {kind === "shared" ? `shared variable${vars.length === 1 ? "" : "s"} from the environment` : "variables added by Kild"}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.ul
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            {vars.map((v) => (
              <ReadOnlyRow key={v.name} v={v} kind={kind} envId={envId} resourceId={resourceId} />
            ))}
          </motion.ul>
        )}
      </AnimatePresence>
    </div>
  );
}

function ReadOnlyRow({ v, kind, envId, resourceId }: { v: Variable; kind: "platform" | "shared"; envId: string; resourceId: string }) {
  const why = kind === "shared" ? "Shared by the environment: edit it in the environment's shared variables" : "Added by Kild";
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void copy(v.name, "name") },
    { kind: "item", label: "Copy value", icon: Copy, disabled: v.sealed ? "Sealed values can't be read" : false, onSelect: () => void copy(v.value ?? "", "value") },
    { kind: "item", label: "Copy reference", icon: Asterisk, onSelect: () => void copy(`\${{ ${v.name} }}`, "reference") },
    mentionItem(variableMention(v.name, envId, kind === "shared" ? undefined : resourceId)),
    ...(v.sealed && kind === "shared" ? rotationMenu({ owner: "shared", name: v.name }) : []),
    { kind: "separator" },
    { kind: "item", label: "Delete", icon: Trash2, disabled: why, onSelect: () => {} },
  ]);
  const help = kind === "platform" ? platformHelp[v.name] : undefined;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; Reference is a button
    <li onContextMenu={menu} className="group/row flex min-h-10 items-center gap-3 rounded-sm px-2.5 py-1 hover:bg-tint/[0.04]">
      <div className="w-[38%] min-w-0">
        <Truncated as="div" className="font-mono text-xs text-fg-muted">{v.name}</Truncated>
        {help && <Truncated as="div" className="text-[10px] leading-3.5 text-fg-subtle">{help}</Truncated>}
      </div>
      <Truncated className="min-w-0 flex-1 font-mono text-xs text-fg-subtle">
        {v.sealed ? (
          <span className="inline-flex items-center gap-1.5">
            •••
            <span className="inline-flex items-center gap-1 rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4">
              <Lock size={9} /> sealed
            </span>
          </span>
        ) : (
          v.value
        )}
      </Truncated>
      {v.sealed && kind === "shared" && <AgeBadge owner="shared" name={v.name} />}
      <Button size="xs" variant="ghost" icon={Asterisk} onClick={() => copy(`\${{ ${v.name} }}`, "reference")}>
        Reference
      </Button>
    </li>
  );
}
