// The store's dialogs, opened from menus, the panel and the palette through
// store.ts. New key writes only when the key is absent (so it never replaces
// someone's value by accident); Set expiry has the presets, a custom span and
// Never; Import streams an NDJSON file with progress and lists skipped lines;
// Clear namespace and Rotate tokens are dangerous and confirmed by typing the
// store's name (GitHub's repo-delete pattern), saying exactly what goes first.
import { CheckCircle2, Clock, Eraser, FileUp, KeyRound, Plus, Upload } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useRef, useState, type KeyboardEvent } from "react";
import { useResource } from "@/api/queries";
import { bytes } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { byteLength, compact, countdown, durationLabel, jsonProblem, keyError, keyWarning, namespaceError, nsLabel, parseDuration, parsePresets, shownKey, typedName } from "./logic";
import { clearNamespace, expireKey, importKeys, isConflict, putValue, rotate } from "./ops";
import { Expiry } from "./parts";
import { useKV } from "./queries";
import { openKVDialog, openKVEditor, useKVDialog } from "./store";
import type { ImportResult, KVRotation } from "./types";

/** ⌘/Ctrl+Enter submits from anywhere in a dialog's form. */
const submitOn = (go: () => void) => (e: KeyboardEvent) => {
  if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
    e.preventDefault();
    go();
  }
};
const close = () => openKVDialog(null);

/** Every dialog of one store; the panel renders this once. */
export function KVDialogs({ envId, kvId }: { envId: string; kvId: string }) {
  const d = useKVDialog(kvId);
  return (
    <>
      <NewKeyDialog kvId={kvId} open={d?.kind === "new"} ns={d?.kind === "new" ? (d.ns ?? "") : ""} start={d?.kind === "new" ? d.key : undefined} />
      <ExpireDialog envId={envId} kvId={kvId} d={d?.kind === "expire" ? d : null} />
      <ImportDialog envId={envId} kvId={kvId} open={d?.kind === "import"} ns={d?.ns ?? ""} />
      <ClearDialog envId={envId} kvId={kvId} open={d?.kind === "clear"} ns={d?.ns ?? ""} />
      <RotateDialog envId={envId} kvId={kvId} open={d?.kind === "rotate"} />
    </>
  );
}

type TtlChoice = "default" | "never" | "custom" | `${number}`;

function NewKeyDialog({ kvId, open, ns: startNs, start }: { kvId: string; open: boolean; ns: string; start?: string }) {
  const v = useKV(kvId).data;
  const startType = useSetting("ui.kv.new_content_type");
  const presets = parsePresets(useSetting("ui.kv.expire_presets"));
  const ids = useId();
  const [opened, setOpened] = useState(false);
  const [ns, setNs] = useState(startNs);
  const [key, setKey] = useState("");
  const [type, setType] = useState<"application/json" | "text/plain">(startType);
  const [value, setValue] = useState("{}");
  const [ttl, setTtl] = useState<TtlChoice>("default");
  const [custom, setCustom] = useState("");
  const [taken, setTaken] = useState(false);
  // Each opening starts from the namespace (and key) it was opened for.
  if (open !== opened) {
    setOpened(open);
    if (open) {
      setNs(startNs);
      setKey(start ?? "");
      setTaken(false);
    }
  }
  const json = type === "application/json";
  const max = v?.settings.valueMaxBytes ?? 0;
  const size = byteLength(value);
  const customMs = parseDuration(custom);
  const keyProblem = key ? keyError(key, v?.settings.keyMaxBytes) : null;
  const problem =
    keyProblem ??
    namespaceError(ns) ??
    (json ? jsonProblem(value) : null) ??
    (max && size > max ? `${bytes(size)} is over this store's largest value (${bytes(max)}). Raise valueMaxBytes in Settings, or store less.` : null) ??
    (ttl === "custom" && (customMs === null || customMs < 1000) ? "Custom expiry: a number with s, m, h or d, at least 1s (90s, 5m, 2h, 7d)." : null);
  const go = async () => {
    if (!key || problem) return;
    const ttlMs = ttl === "default" ? undefined : ttl === "never" ? 0 : ttl === "custom" ? customMs! : Number(ttl);
    try {
      await putValue(kvId, { ns, key, text: json ? JSON.stringify(JSON.parse(value)) : value, contentType: json ? "application/json" : "text/plain; charset=utf-8", ifAbsent: true, ...(ttlMs !== undefined ? { ttlMs } : {}) });
      close();
      toast({ title: `Added “${shownKey(key)}”`, description: ns ? `In namespace ${ns}.` : undefined, tone: "success", action: { label: "Open", onClick: () => openKVEditor({ kvId, ns, key }) } });
      setKey("");
    } catch (e) {
      if (isConflict(e)) setTaken(true);
      else toast({ title: `Couldn't add “${shownKey(key)}”`, description: errorText(e), tone: "danger" });
    }
  };
  const defaultTtl = v?.settings.defaultTtlMs ?? 0;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      title="New key"
      description={`Written to ${v?.name ?? "the store"} only if no key has that name yet, so it never replaces a value.`}
      footer={
        <>
          <span className="mr-auto font-mono text-2xs text-fg-subtle tabular">
            {bytes(size)}
            {max ? ` / ${bytes(max)}` : ""}
          </span>
          <Button variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button variant="primary" icon={Plus} disabled={!key || !!problem} onClick={go}>
            Add key
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ⌘Enter adds; the Add key button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={submitOn(() => void go())}>
        <div className="grid grid-cols-[1fr_2fr] gap-3">
          <Field label="Namespace" htmlFor={`${ids}-ns`} hint="Empty: the default one" error={namespaceError(ns)}>
            <Input id={`${ids}-ns`} mono spellCheck={false} placeholder="default" value={ns} onChange={(e) => setNs(e.target.value)} />
          </Field>
          <Field label="Key" htmlFor={`${ids}-key`} error={keyProblem} hint={keyWarning(key)}>
            <Input
              id={`${ids}-key`}
              mono
              autoFocus
              spellCheck={false}
              autoComplete="off"
              placeholder="user/42"
              value={key}
              onChange={(e) => {
                setKey(e.target.value);
                setTaken(false);
              }}
              aria-invalid={!!keyProblem || taken || undefined}
            />
          </Field>
        </div>
        <AnimatePresence initial={false}>
          {taken && (
            <motion.p key="taken" role="alert" initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden text-xs text-pretty text-warning">
              “{shownKey(key)}” already exists in {nsLabel(ns)}.{" "}
              <button
                type="button"
                className="font-medium underline underline-offset-2"
                onClick={() => {
                  close();
                  openKVEditor({ kvId, ns, key });
                }}
              >
                Open it to edit
              </button>
              , or pick another name.
            </motion.p>
          )}
        </AnimatePresence>
        <Field label="Value" htmlFor={`${ids}-value`} error={json && value ? jsonProblem(value) : null}>
          <Textarea id={`${ids}-value`} mono rows={6} spellCheck={false} value={value} onChange={(e) => setValue(e.target.value)} className="max-h-72" />
        </Field>
        <div className="grid grid-cols-2 gap-3">
          <Field label="Type">
            <Segmented<"application/json" | "text/plain"> aria-label="Value type" size="sm" value={type} onChange={setType} items={[{ value: "application/json", label: "JSON" }, { value: "text/plain", label: "Text" }]} />
          </Field>
          <Field label="Expires" htmlFor={`${ids}-ttl`}>
            <div className="flex gap-2">
              <Select<TtlChoice>
                className="min-w-0 flex-1"
                value={ttl}
                onChange={setTtl}
                items={[
                  { value: "default", label: defaultTtl ? `Store default (${durationLabel(defaultTtl)})` : "Never (store default)" },
                  ...(defaultTtl ? [{ value: "never" as TtlChoice, label: "Never" }] : []),
                  ...presets.map((ms) => ({ value: String(ms) as TtlChoice, label: `In ${durationLabel(ms)}` })),
                  { value: "custom", label: "Custom…" },
                ]}
              />
              {ttl === "custom" && <Input id={`${ids}-ttl`} mono autoFocus className="w-20" placeholder="90m" value={custom} onChange={(e) => setCustom(e.target.value)} />}
            </div>
          </Field>
        </div>
        <p className="h-4 truncate text-2xs text-danger" title={problem ?? undefined}>
          {key ? problem : null}
        </p>
      </div>
    </Dialog>
  );
}

function ExpireDialog({ envId, kvId, d }: { envId: string; kvId: string; d: { ns: string; key: string; expiresAt?: string } | null }) {
  const presets = parsePresets(useSetting("ui.kv.expire_presets"));
  const ids = useId();
  const [custom, setCustom] = useState("");
  // Keep the last key while the dialog fades out.
  const [shown, setShown] = useState(d);
  if (d && d !== shown) setShown(d);
  const x = d ?? shown;
  const ms = parseDuration(custom);
  const bad = !!custom && (ms === null || ms < 1000);
  const set = (t: number) =>
    x
      ? expireKey(envId, kvId, x.ns, x.key, t).then((ok) => {
          if (ok) {
            setCustom("");
            close();
          }
        })
      : Promise.resolve();
  return (
    <Dialog
      open={!!d}
      onOpenChange={(o) => !o && close()}
      size="sm"
      title="Set expiry"
      description={
        x ? (
          <span className="flex min-w-0 items-baseline gap-1.5">
            <span className="truncate font-mono" title={shownKey(x.key)}>
              {shownKey(x.key)}
            </span>
            <span className="shrink-0">· now</span>
            <span className="shrink-0 font-mono tabular">
              <Expiry at={x.expiresAt} />
            </span>
          </span>
        ) : undefined
      }
      footer={
        <>
          <Button variant="ghost" className="mr-auto" disabled={!x?.expiresAt} onClick={() => set(0)}>
            Never expire
          </Button>
          <Button variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button variant="primary" icon={Clock} disabled={!ms || bad} onClick={() => set(ms!)}>
            {ms && !bad ? `Expire in ${countdown(ms)}` : "Set"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <div className="flex flex-wrap gap-1.5">
          {presets.map((p) => (
            <Button key={p} size="xs" variant="secondary" onClick={() => set(p)}>
              {durationLabel(p)}
            </Button>
          ))}
        </div>
        <Field label="Custom" htmlFor={`${ids}-custom`} hint="From now: 90s, 45m, 6h, 14d" error={bad ? "A number with s, m, h or d, at least 1s." : null}>
          <Input id={`${ids}-custom`} mono autoComplete="off" placeholder="90m" value={custom} onChange={(e) => setCustom(e.target.value)} onKeyDown={(e) => e.key === "Enter" && ms && !bad && (e.preventDefault(), void set(ms))} />
        </Field>
      </div>
    </Dialog>
  );
}

function ImportDialog({ envId, kvId, open, ns }: { envId: string; kvId: string; open: boolean; ns: string }) {
  const shownMax = useSetting("ui.kv.import_skipped_shown");
  const spring = useSpring("snappy");
  const input = useRef<HTMLInputElement>(null);
  const [file, setFile] = useState<File | null>(null);
  const [sent, setSent] = useState<number | null>(null);
  const [result, setResult] = useState<ImportResult | null>(null);
  const [over, setOver] = useState(false);
  const reset = () => {
    setFile(null);
    setSent(null);
    setResult(null);
  };
  const done = () => {
    reset();
    close();
  };
  const go = async () => {
    if (!file) return;
    setSent(0);
    const r = await importKeys(envId, kvId, ns, file, setSent);
    setSent(null);
    if (r) setResult(r);
  };
  const busy = sent !== null;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && !busy && done()}
      title={result ? "Import finished" : "Import keys"}
      description={result ? undefined : `One JSON object a line, as Export writes them: {"key", "value" | "text" | "data", "contentType", "expiresAt"}. A line's own "ns" wins; the rest go to ${nsLabel(ns)}. Keys are written as they are, so importing twice gives the same data.`}
      footer={
        result ? (
          <Button variant="primary" onClick={done}>
            Done
          </Button>
        ) : (
          <>
            <Button variant="ghost" disabled={busy} onClick={done}>
              Cancel
            </Button>
            <Button variant="primary" icon={Upload} disabled={!file || busy} onClick={go}>
              Import
            </Button>
          </>
        )
      }
    >
      {result ? (
        <div className="flex flex-col gap-2 text-xs text-pretty text-fg-muted">
          <p className="flex items-center gap-2 text-fg">
            <CheckCircle2 size={15} className="text-live" aria-hidden />
            {compact(result.count)} {result.count === 1 ? "key" : "keys"} written.
          </p>
          {result.skipped.length > 0 && (
            <>
              <p className="text-warning">
                {result.skipped.length >= 100 ? "100 or more" : result.skipped.length} {result.skipped.length === 1 ? "line was" : "lines were"} skipped. Fix {result.skipped.length === 1 ? "it" : "them"} in the file and import again: the lines already written are just written again.
              </p>
              <ul className="max-h-48 overflow-auto rounded-md bg-surface-2 p-2 font-mono text-[11px] shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]">
                {result.skipped.slice(0, shownMax).map((s) => (
                  <li key={s.line} className="flex gap-2">
                    <span className="w-12 shrink-0 text-right text-fg-subtle tabular">{s.line}</span>
                    <span className="min-w-0 break-words text-fg-muted">{s.reason}</span>
                  </li>
                ))}
                {result.skipped.length > shownMax && <li className="text-fg-subtle">… and {result.skipped.length - shownMax} more (ui.kv.import_skipped_shown)</li>}
              </ul>
            </>
          )}
        </div>
      ) : (
        <div className="flex flex-col gap-3">
          <input ref={input} type="file" accept=".ndjson,.jsonl,.json,application/x-ndjson,application/json" className="sr-only" tabIndex={-1} onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
          <button
            type="button"
            disabled={busy}
            onClick={() => input.current?.click()}
            onDragOver={(e) => {
              e.preventDefault();
              setOver(true);
            }}
            onDragLeave={() => setOver(false)}
            onDrop={(e) => {
              e.preventDefault();
              setOver(false);
              const f = e.dataTransfer.files[0];
              if (f) setFile(f);
            }}
            className={cn(
              "flex h-24 flex-col items-center justify-center gap-1.5 rounded-lg text-xs text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out outline-none hover:bg-tint/[0.03] focus-visible:ring-2 focus-visible:ring-accent/60 active:scale-[0.99]",
              over && "bg-accent/[0.06] shadow-[inset_0_0_0_1px_var(--color-accent)]",
            )}
          >
            <FileUp size={18} aria-hidden className="text-fg-subtle" />
            {file ? (
              <span className="max-w-full truncate px-4 font-mono text-fg">
                {file.name} · {bytes(file.size)}
              </span>
            ) : (
              <span>Drop an .ndjson file, or click to pick one</span>
            )}
          </button>
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a bar that springs with a transform; <progress> can't */}
          <div className="h-1.5 overflow-hidden rounded-full bg-tint/[0.06]" role="progressbar" aria-label="Upload" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round((sent ?? 0) * 100)}>
            <motion.div className="h-full w-full origin-left rounded-full bg-accent" initial={false} animate={{ scaleX: sent ?? 0, opacity: busy ? 1 : 0 }} transition={spring} />
          </div>
          <p className="h-4 text-2xs text-fg-subtle tabular">{busy ? (sent! < 1 ? `Sending… ${Math.round(sent! * 100)}%` : "Writing keys in batches…") : " "}</p>
        </div>
      )}
    </Dialog>
  );
}

function ClearDialog({ envId, kvId, open, ns: startNs }: { envId: string; kvId: string; open: boolean; ns: string }) {
  const r = useResource(envId, kvId);
  const v = useKV(kvId).data;
  const name = r?.name ?? "";
  const ids = useId();
  const [ns, setNs] = useState<string | null>(null);
  const [typed, setTyped] = useState("");
  const target = ns ?? startNs;
  const count = v?.namespaces.find((n) => n.name === target)?.keys ?? 0;
  const ok = typedName(typed, name);
  const done = () => {
    setTyped("");
    setNs(null);
    close();
  };
  const go = () => (ok ? clearNamespace(envId, kvId, target, typed.trim()).then((d) => d && done()) : Promise.resolve());
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && done()}
      size="sm"
      title={`Clear ${nsLabel(target)} in ${name}?`}
      description="Deletes every key of the namespace for good. It cannot be undone: Export it first if you may need it."
      footer={
        <>
          <Button variant="ghost" onClick={done}>
            Cancel
          </Button>
          <Button variant="danger" icon={Eraser} disabled={!ok} onClick={go}>
            Delete {compact(count)} {count === 1 ? "key" : "keys"}
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Enter clears once the name matches; the button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={(e) => e.key === "Enter" && ok && (e.preventDefault(), void go())}>
        <Field label="Namespace">
          <Select value={`ns:${target}`} onChange={(s) => setNs(s.slice(3))} items={(v?.namespaces ?? [{ name: "", keys: 0 }]).map((n) => ({ value: `ns:${n.name}`, label: nsLabel(n.name), hint: compact(n.keys) }))} />
        </Field>
        <p className="text-xs text-pretty text-fg-muted">Services reading these keys get “not found” at once. A large namespace is deleted in batches; if it stops halfway, clearing again finishes it.</p>
        <Field label={<>Type <span className="font-mono text-fg">{name}</span> to confirm</>} htmlFor={`${ids}-name`}>
          <Input id={`${ids}-name`} mono autoComplete="off" spellCheck={false} placeholder={name} value={typed} onChange={(e) => setTyped(e.target.value)} aria-invalid={(!!typed && !name.startsWith(typed.trim())) || undefined} />
        </Field>
      </div>
    </Dialog>
  );
}

function RotateDialog({ envId, kvId, open }: { envId: string; kvId: string; open: boolean }) {
  const r = useResource(envId, kvId);
  const name = r?.name ?? "";
  const ids = useId();
  const [typed, setTyped] = useState("");
  const [redeploy, setRedeploy] = useState(true);
  const [result, setResult] = useState<KVRotation | null>(null);
  const ok = typedName(typed, name);
  const done = () => {
    setTyped("");
    setResult(null);
    close();
  };
  const go = async () => {
    if (!ok) return;
    const out = await rotate(envId, kvId, typed.trim(), redeploy);
    if (out) setResult(out);
  };
  const waiting = result ? result.connected.filter((c) => !result.redeployed.includes(c)) : [];
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && done()}
      size="sm"
      title={result ? "Tokens rotated" : `Rotate the tokens of ${name}?`}
      description={result ? undefined : "Every KV_TOKEN and KV_READ_TOKEN of this store stops working at once (401). Use it when a token leaked."}
      footer={
        result ? (
          <Button variant="primary" onClick={done}>
            Done
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={done}>
              Cancel
            </Button>
            <Button variant="danger" icon={KeyRound} disabled={!ok} onClick={go}>
              Rotate tokens
            </Button>
          </>
        )
      }
    >
      {result ? (
        <div className="flex flex-col gap-2 text-xs text-pretty text-fg-muted">
          <p className="flex items-center gap-2 text-fg">
            <CheckCircle2 size={15} className="text-live" aria-hidden />
            Now on token generation <span className="font-mono">{result.generation}</span>.
          </p>
          {result.redeployed.length > 0 && <p>Redeploying with the new token: {result.redeployed.join(", ")}.</p>}
          {waiting.length > 0 && <p className="text-warning">Get 401 until redeployed: {waiting.join(", ")}. Redeploy them from their menu.</p>}
          {!result.connected.length && <p>No service on the canvas references this store. Clients outside Kild need the new token: copy it in Connect.</p>}
        </div>
      ) : (
        // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Enter rotates once the name matches; the button does the same
        <div className="flex flex-col gap-3" onKeyDown={(e) => e.key === "Enter" && ok && (e.preventDefault(), void go())}>
          <div className="flex items-center gap-3 text-xs">
            <Switch id={`${ids}-redeploy`} checked={redeploy} onCheckedChange={setRedeploy} />
            <label htmlFor={`${ids}-redeploy`} className="text-pretty text-fg-muted">
              Redeploy the services that reference it now, so they get the new token. Off: they get 401 until their next deploy.
            </label>
          </div>
          <Field label={<>Type <span className="font-mono text-fg">{name}</span> to confirm</>} htmlFor={`${ids}-name`}>
            <Input id={`${ids}-name`} mono autoComplete="off" spellCheck={false} placeholder={name} value={typed} onChange={(e) => setTyped(e.target.value)} aria-invalid={(!!typed && !name.startsWith(typed.trim())) || undefined} />
          </Field>
        </div>
      )}
    </Dialog>
  );
}
