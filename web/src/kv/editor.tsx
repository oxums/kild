// The key editor: a sheet over the panel. JSON shows formatted, checked as
// you type (line and column of the first problem) and has a tree view; text
// shows as text; binary shows as hex or base64, read only, as do values past
// ui.kv.editor_max_bytes. Saving sends the version it was read at (etcd's
// compare-and-set), so a write someone made meanwhile is never lost: a 412
// says who won and offers Reload or Overwrite. While it is open a live change
// of the store re-reads the key, so a conflict shows before you even save.
import { AlertTriangle, Braces, Clock, Copy, Download, KeyRound, ListTree, Plus, RotateCw, Save, Trash2, WandSparkles } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { JsonTree } from "@/data/JsonTree";
import { Problem } from "@/data/parts";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Sheet } from "@/ui/dialog";
import { Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { byteLength, decodeValue, formatJson, type DecodedValue, hexDump, isJsonType, jsonProblem, nsLabel, shownKey, toBase64, valueText } from "./logic";
import { conflictVersion, copyKey, copyValue, deleteKeys, downloadValue, isConflict, putValue } from "./ops";
import { Expiry } from "./parts";
import { notFound, useKV, useValue } from "./queries";
import { openKVDialog, openKVEditor, useKVEditor, type KVEditor } from "./store";
import type { KVValue } from "./types";

type Conflict = { kind: "changed"; version?: number } | { kind: "deleted" } | null;

/** The sheet for the key open in this store's editor slot; keeps the last key while it slides out. */
export function EditorSheet({ envId, kvId }: { envId: string; kvId: string }) {
  const e = useKVEditor(kvId);
  const [shown, setShown] = useState<KVEditor>(e);
  if (e && e !== shown) setShown(e);
  const x = e ?? shown;
  if (!x) return null;
  return <Editor key={`${x.ns}\u0000${x.key}`} envId={envId} kvId={kvId} ns={x.ns} k={x.key} open={!!e} />;
}

function Editor({ envId, kvId, ns, k, open }: { envId: string; kvId: string; ns: string; k: string; open: boolean }) {
  const v = useKV(kvId).data;
  const val = useValue(kvId, ns, open ? k : null);
  const data = val.data;
  const editorMax = useSetting("ui.kv.editor_max_bytes");
  const [draft, setDraft] = useState<string | null>(null);
  const [base, setBase] = useState<KVValue | null>(null);
  const [conflict, setConflict] = useState<Conflict>(null);
  const [view, setView] = useState<"edit" | "tree" | "hex" | "base64">("edit");

  // Follow the stored value while nothing is typed; once something is, a newer read with other content is a conflict, one with the same content (Set expiry) just moves the base.
  if (data && data !== base) {
    if (!base || draft === null || valueText(data) === valueText(base)) {
      setBase(data);
      if (base && draft === null) setConflict(null);
    } else if (data.version !== base.version && conflict?.kind !== "changed") setConflict({ kind: "changed", version: data.version });
  }
  const gone = (val.isError && notFound(val.error)) || conflict?.kind === "deleted";

  // A live change of the store re-reads the open key.
  const version = v?.stats.version;
  const { refetch } = val;
  const readAt = useRef(version);
  useEffect(() => {
    if (!open || version === undefined || version === readAt.current) return;
    readAt.current = version;
    void refetch();
  }, [open, version, refetch]);

  const d = useMemo(() => (base ? decodeValue(base) : null), [base]);
  const json = !!base && (d?.kind === "json" || (isJsonType(base.contentType) && d?.kind !== "binary"));
  const tooBig = !!base && base.size > editorMax;
  const editable = !!d && d.kind !== "binary" && !tooBig;
  const original = d && d.kind !== "binary" && d.kind !== "empty" ? d.text : "";
  const text = draft ?? original;
  const dirty = draft !== null && draft !== original;
  const max = v?.settings.valueMaxBytes ?? 0;
  const size = byteLength(json ? (jsonProblem(text) ? text : JSON.stringify(JSON.parse(text))) : text);
  const tooLarge = max && size > max ? `${bytes(size)} is over this store's largest value (${bytes(max)}). Raise valueMaxBytes in Settings, or store less.` : null;
  const problem = !editable || !dirty ? null : ((json ? jsonProblem(text) : null) ?? tooLarge);
  const cas = v?.capabilities.cas ?? true;

  const close = async () => {
    if (dirty && !(await confirm({ title: "Discard your changes?", body: `Your edits to “${shownKey(k)}” are not saved.`, confirmLabel: "Discard", danger: true }))) return;
    openKVEditor(null);
  };

  const save = async (o: { overwrite?: number | "any"; asNew?: boolean } = {}) => {
    if (!base || problem || (!dirty && !o.asNew)) return;
    const body = json ? JSON.stringify(JSON.parse(text)) : text;
    try {
      await putValue(kvId, {
        ns,
        key: k,
        text: body,
        contentType: base.contentType || (json ? "application/json" : "text/plain; charset=utf-8"),
        ...(o.asNew ? { ifAbsent: true } : { keepTtl: true }),
        ...(!cas || o.asNew || o.overwrite === "any" ? {} : { ifVersion: typeof o.overwrite === "number" ? o.overwrite : base.version }),
      });
      setDraft(null);
      setConflict(null);
      setBase(null); // the refetch sets the new base
    } catch (e) {
      if (isConflict(e)) {
        const now = conflictVersion(e);
        setConflict(now === 0 ? { kind: "deleted" } : { kind: "changed", version: now });
      } else toast({ title: `Couldn't save “${shownKey(k)}”`, description: errorText(e), tone: "danger" });
    }
  };
  const reload = () => {
    setDraft(null);
    setConflict(null);
    setBase(null);
    void val.refetch();
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      void save();
    }
  };

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && void close()}
      title={
        <span className="block truncate font-mono text-sm" title={shownKey(k)}>
          {shownKey(k)}
        </span>
      }
      description={base ? `${nsLabel(ns)} · ${base.contentType || "no content type"} · ${bytes(base.size)}` : nsLabel(ns)}
      footer={
        <>
          <span className="mr-auto font-mono text-2xs text-fg-subtle tabular">{editable ? `${bytes(size)}${max ? ` / ${bytes(max)}` : ""}` : ""}</span>
          <IconButton label="Copy key" icon={KeyRound} size="icon-sm" variant="ghost" onClick={() => copyKey(k)} />
          <IconButton label="Copy value" icon={Copy} size="icon-sm" variant="ghost" disabled={!base} onClick={() => copyValue(kvId, ns, k, base ?? undefined)} />
          <IconButton label="Download value" icon={Download} size="icon-sm" variant="ghost" disabled={!base} onClick={() => {
              if (base) downloadValue(base);
            }} />
          <IconButton label="Delete key…" icon={Trash2} size="icon-sm" variant="ghost" disabled={!base || gone} onClick={() => deleteKeys(envId, kvId, ns, [k], base?.version).then((ok) => ok && openKVEditor(null))} />
          <Button variant="ghost" onClick={() => void close()}>
            {dirty ? "Cancel" : "Close"}
          </Button>
          <Button variant="primary" icon={Save} disabled={!editable || !dirty || !!problem || !!conflict} onClick={() => save()}>
            Save
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ⌘Enter saves; the Save button does the same */}
      <div className="flex min-h-0 flex-col gap-3" onKeyDown={onKeyDown}>
        <AnimatePresence initial={false}>
          {conflict && <ConflictNote key={conflict.kind} c={conflict} onReload={reload} onOverwrite={() => save({ overwrite: conflict.kind === "changed" ? (conflict.version ?? "any") : "any" })} onAsNew={() => save({ asNew: true })} />}
        </AnimatePresence>
        {val.isPending && open ? (
          <div className="flex flex-col gap-2" aria-busy aria-label="Loading value">
            <Skeleton className="h-4 w-48" />
            <Skeleton className="h-40 w-full" />
          </div>
        ) : gone && !conflict ? (
          <Gone kvId={kvId} ns={ns} k={k} />
        ) : val.isError && !base ? (
          <Problem error={val.error} onRetry={() => val.refetch()} />
        ) : base && d ? (
          <>
            <dl className="grid grid-cols-[auto_1fr_auto] items-center gap-x-4 gap-y-1 text-xs">
              <Meta label="Expires">
                <span className="font-mono tabular">
                  <Expiry at={base.expiresAt} />
                </span>
              </Meta>
              <dd className="row-span-2">
                <Button size="xs" variant="secondary" icon={Clock} onClick={() => openKVDialog({ kind: "expire", kvId, ns, key: k, expiresAt: base.expiresAt })}>
                  Set expiry…
                </Button>
              </dd>
              <Meta label="Version">
                <span title="The store version of its last write; Save sends it, so a newer write is never overwritten by mistake">{base.version}</span>
              </Meta>
            </dl>
            {!cas && <p className="rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-fg-muted">This store can't check versions, so Save overwrites whatever is there, even a newer write.</p>}
            <div className="flex h-7 items-center gap-2">
              <span className="text-xs font-medium text-fg-muted">Value</span>
              <span className="flex-1" />
              {json && editable && (
                <IconButton label="Format JSON" icon={WandSparkles} size="icon-sm" variant="ghost" disabled={!!jsonProblem(text)} onClick={() => setDraft(formatJson(text))} />
              )}
              {d.kind === "binary" ? (
                <Segmented<"hex" | "base64"> aria-label="Value view" size="sm" value={view === "base64" ? "base64" : "hex"} onChange={setView} items={[{ value: "hex", label: "Hex" }, { value: "base64", label: "Base64" }]} />
              ) : json ? (
                <Segmented<"edit" | "tree">
                  aria-label="Value view"
                  size="sm"
                  value={view === "tree" ? "tree" : "edit"}
                  onChange={setView}
                  items={[
                    { value: "edit", label: "JSON", icon: Braces },
                    { value: "tree", label: "Tree", icon: ListTree, disabled: jsonProblem(text) ? "Fix the JSON first" : undefined },
                  ]}
                />
              ) : null}
            </div>
            <Value d={d} base={base} text={text} json={json} view={view} editable={editable} tooBig={tooBig} problem={problem} onChange={setDraft} />
          </>
        ) : null}
      </div>
    </Sheet>
  );
}

function Value({ d, base, text, json, view, editable, tooBig, problem, onChange }: { d: DecodedValue; base: KVValue; text: string; json: boolean; view: string; editable: boolean; tooBig: boolean; problem: string | null; onChange(t: string): void }) {
  const hexMax = useSetting("ui.kv.hex_max_bytes");
  const editorMax = useSetting("ui.kv.editor_max_bytes");
  const pre = "min-h-40 overflow-auto rounded-md bg-surface-2 p-3 font-mono text-[11px] leading-[1.55] break-all whitespace-pre-wrap text-fg shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]";
  if (d.kind === "binary") {
    const dump = view === "base64" ? null : hexDump(d.bytes, hexMax);
    return (
      <pre className={pre}>
        {dump ? dump.lines.join("\n") : toBase64(d.bytes)}
        {dump && dump.more > 0 && <span className="text-fg-subtle">{`\n… ${dump.more} more bytes (ui.kv.hex_max_bytes). Copy value copies all of them, as base64.`}</span>}
      </pre>
    );
  }
  if (tooBig)
    return (
      <>
        <p className="text-xs text-pretty text-fg-subtle">
          {bytes(base.size)} is over ui.kv.editor_max_bytes ({bytes(editorMax)}), so it opens read only. Copy value or Download gets all of it; raise the setting to edit values this big here.
        </p>
        <pre className={pre}>{`${text.slice(0, editorMax)}…`}</pre>
      </>
    );
  if (json && view === "tree" && !jsonProblem(text))
    return (
      <div className="min-h-40 overflow-auto rounded-md bg-surface-2 p-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <JsonTree value={JSON.parse(text)} />
      </div>
    );
  return (
    <div className="flex flex-col gap-1">
      <Textarea
        aria-label="Value"
        mono
        spellCheck={false}
        readOnly={!editable}
        value={text}
        placeholder={json ? "null" : "(empty)"}
        onChange={(e) => onChange(e.target.value)}
        aria-invalid={!!problem || undefined}
        className="max-h-[60vh] min-h-40"
      />
      <p className="h-4 truncate text-2xs text-danger" role={problem ? "alert" : undefined} title={problem ?? undefined}>
        {problem}
      </p>
    </div>
  );
}

function Meta({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <dt className="text-fg-subtle">{label}</dt>
      <dd className="min-w-0 truncate font-mono text-fg-muted">{children}</dd>
    </>
  );
}

function ConflictNote({ c, onReload, onOverwrite, onAsNew }: { c: NonNullable<Conflict>; onReload(): void; onOverwrite(): Promise<unknown>; onAsNew(): Promise<unknown> }) {
  const spring = useSpring("bouncy");
  return (
    <motion.div
      role="alert"
      initial={{ opacity: 0, y: -4, scale: 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
      transition={spring}
      className="flex flex-col gap-2 rounded-md bg-warning/10 p-3 text-xs text-pretty text-fg-muted shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_35%,transparent)]"
    >
      <span className="flex items-start gap-2">
        <AlertTriangle size={14} className="mt-px shrink-0 text-warning" aria-hidden />
        {c.kind === "deleted" ? (
          <span>
            <span className="font-medium text-fg">Someone deleted this key</span> (or it expired) while you were editing. Save as new to write your version, or close to let it go.
          </span>
        ) : (
          <span>
            <span className="font-medium text-fg">Someone else changed this key</span>
            {c.version ? ` (now version ${c.version})` : ""} since you opened it. Reload to see theirs (your edits are dropped), or Overwrite to replace theirs with yours.
          </span>
        )}
      </span>
      <span className="flex justify-end gap-2">
        {c.kind === "deleted" ? (
          <Button size="xs" variant="primary" icon={Plus} onClick={onAsNew}>
            Save as new
          </Button>
        ) : (
          <>
            <Button size="xs" variant="ghost" icon={RotateCw} onClick={onReload}>
              Reload theirs
            </Button>
            <Button size="xs" variant="secondary" onClick={onOverwrite}>
              Overwrite
            </Button>
          </>
        )}
      </span>
    </motion.div>
  );
}

function Gone({ kvId, ns, k }: { kvId: string; ns: string; k: string }) {
  return (
    <div className="flex flex-col items-start gap-3 rounded-md bg-tint/[0.03] p-4 text-xs text-pretty text-fg-muted">
      <span>
        <span className="font-medium text-fg">This key is gone.</span> It expired, or someone deleted it, after the list loaded. Write it again to bring it back.
      </span>
      <Button
        size="xs"
        variant="secondary"
        icon={Plus}
        onClick={() => {
          openKVEditor(null);
          openKVDialog({ kind: "new", kvId, ns, key: k });
        }}
      >
        New key with this name
      </Button>
    </div>
  );
}
