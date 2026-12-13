// Create / edit sheet. The URL field detects the format as you type (the
// server's EffectiveFormat rules), the event picker previews payloads, and
// custom header values are write-only: saved ones show "set" and an empty
// value keeps them. On create, the secret is shown once afterwards.
import { useQueryClient } from "@tanstack/react-query";
import { Lock, Plus, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { useProjects } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { fieldsOf } from "../api";
import { EventPicker } from "./EventPicker";
import { checkUrl, draftOf, effectiveFormat, FORMAT_LABEL, inputOf, newRow, renameRow, validateDraft, type Draft, type HeaderRow } from "./logic";
import { FormatBadge } from "./parts";
import { createWebhook, errText, updateWebhook, useEventTypes } from "./queries";
import { setHookUi, useHookUi } from "./store";
import type { Format, Webhook } from "./types";

export function EditorHost({ projectId }: { projectId: string }) {
  const editing = useHookUi((s) => s.editing);
  const preset = useHookUi((s) => s.preset);
  // Keep the last target rendered while the sheet animates out; a new target remounts the form.
  const [last, setLast] = useState<{ w: Webhook | "new"; key: number } | null>(null);
  if (editing && editing !== last?.w) setLast({ w: editing, key: (last?.key ?? 0) + 1 });
  const shown = editing ?? last?.w;
  if (!shown) return null;
  return <Editor key={last?.key} projectId={projectId} target={shown} preset={preset} open={!!editing} onClose={() => setHookUi({ editing: null })} />;
}

const LEVEL = { error: "text-danger", warn: "text-warning", ok: "text-fg-subtle" } as const;

function Editor({ projectId, target, preset, open, onClose }: { projectId: string; target: Webhook | "new"; preset: Partial<Draft> | null; open: boolean; onClose: () => void }) {
  const qc = useQueryClient();
  const before = target === "new" ? undefined : target;
  const [d, setD] = useState<Draft>(() => ({ ...draftOf(before), ...(before ? {} : (preset ?? {})) }));
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [problem, setProblem] = useState<string | null>(null);
  const [touched, setTouched] = useState(false);
  const nameRef = useRef<HTMLInputElement>(null);
  const events = useEventTypes();
  const envs = (useProjects().data?.environments ?? []).filter((e) => e.projectId === projectId);
  const spring = useSpring("snappy");
  const reduce = useReduce();

  const set = <K extends keyof Draft>(k: K, v: Draft[K]) => {
    setD((x) => ({ ...x, [k]: v }));
    if (errors[k]) setErrors((x) => Object.fromEntries(Object.entries(x).filter(([key]) => key !== k)));
  };
  const eff = effectiveFormat(d.format, d.url);
  const urlCheck = checkUrl(d.url);
  const live = touched ? validateDraft(d, Infinity) : {};
  const err = (k: string) => errors[k] ?? live[k];

  const save = async () => {
    setTouched(true);
    const e = validateDraft(d, Infinity);
    if (Object.keys(e).length) {
      setErrors(e);
      return;
    }
    setProblem(null);
    try {
      if (before) {
        const patch = inputOf(d, before);
        if (Object.keys(patch).length) await updateWebhook(qc, before, patch);
      } else await createWebhook(qc, projectId, inputOf(d));
      onClose();
    } catch (x) {
      const f = fieldsOf(x);
      setErrors(f);
      setProblem(errText(x));
    }
  };

  const setRow = (key: string, patch: Partial<HeaderRow>) => set("headers", d.headers.map((r) => (r.key === key ? { ...r, ...patch } : r)));

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      initialFocus={nameRef}
      title={before ? `Edit “${before.name}”` : "Add a webhook"}
      description={before ? undefined : "Kild POSTs signed JSON to your URL when the events you pick happen. Slack and Discord URLs get native chat messages."}
      footer={
        <>
          <div className="mr-auto min-w-0 flex-1 text-2xs text-danger" role={problem ? "alert" : undefined}>
            <span className="line-clamp-2">{problem}</span>
          </div>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save}>
            {before ? "Save" : "Add webhook"}
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-1"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <Field label="Name" htmlFor="wh-name" error={err("name")} hint="Shown here and in notifications.">
          <Input id="wh-name" ref={nameRef} value={d.name} maxLength={100} placeholder="CI bridge" aria-invalid={!!err("name") || undefined} onChange={(e) => set("name", e.target.value)} />
        </Field>

        <Field
          label={
            <span className="flex items-center gap-2">
              URL
              <FormatBadge format={d.format} effective={eff} />
            </span>
          }
          htmlFor="wh-url"
          error={err("url")}
          hint={<span title={urlCheck?.text} className={LEVEL[urlCheck?.level ?? "ok"]}>{urlCheck?.text || (eff === "standard" ? "https:// only. Kild signs every request (Standard Webhooks)." : `Detected a ${eff === "slack" ? "Slack" : "Discord"} webhook: events arrive as chat messages.`)}</span>}
        >
          <Input id="wh-url" mono value={d.url} maxLength={2048} placeholder="https://example.com/hooks/kild" spellCheck={false} autoComplete="off" aria-invalid={!!err("url") || undefined} onChange={(e) => set("url", e.target.value)} />
        </Field>

        <Field label="Description" htmlFor="wh-desc" hint="Optional: what listens here and who owns it.">
          <Textarea id="wh-desc" value={d.description} maxLength={500} rows={2} onChange={(e) => set("description", e.target.value)} />
        </Field>

        <div className="flex flex-col gap-1.5 pb-4">
          <span className="text-xs font-medium text-fg-muted">Format</span>
          <div className="flex items-center gap-3">
            <Segmented<Format>
              aria-label="Format"
              size="sm"
              value={d.format}
              onChange={(v) => set("format", v)}
              items={(["auto", "standard", "slack", "discord"] as Format[]).map((f) => ({ value: f, label: f === "standard" ? "Standard" : FORMAT_LABEL[f] }))}
            />
            <span className="text-2xs text-fg-subtle">{d.format === "auto" ? "Picked from the URL." : d.format === "standard" ? "Signed JSON for your own code." : "Chat message."}</span>
          </div>
        </div>

        <div className="flex flex-col gap-1.5 pb-1">
          <span className="text-xs font-medium text-fg-muted">Events</span>
          {events.data ? (
            <EventPicker value={d.events} onChange={(v) => set("events", v)} events={events.data} format={eff} invalid={!!err("events")} />
          ) : events.error ? (
            <div className="rounded-md bg-danger/10 px-3 py-2 text-xs text-danger">Couldn't load the event types: {errText(events.error)}</div>
          ) : (
            <Skeleton className="h-[calc(36px+4*32px+8px+20px+160px)] rounded-md" />
          )}
          <div className="h-4 text-2xs text-danger">{err("events")}</div>
        </div>

        <div className="flex flex-col gap-1.5 pb-4">
          <span className="text-xs font-medium text-fg-muted">Environments</span>
          <div className="flex flex-wrap gap-1.5">
            <Chip on={!d.environments.length} onClick={() => set("environments", [])}>
              Every environment
            </Chip>
            {envs.map((e) => (
              <Chip key={e.id} on={d.environments.includes(e.id)} onClick={() => set("environments", d.environments.includes(e.id) ? d.environments.filter((x) => x !== e.id) : [...d.environments, e.id])}>
                {e.name}
              </Chip>
            ))}
          </div>
          {err("environments") && <div className="text-2xs text-danger">{err("environments")}</div>}
        </div>

        <div className="flex flex-col gap-1.5">
          <div className="flex items-baseline gap-2">
            <span className="shrink-0 text-xs font-medium whitespace-nowrap text-fg-muted">Custom headers</span>
            <span className="min-w-0 text-2xs text-fg-subtle">Sent with every delivery, e.g. Authorization. Values are encrypted and never shown again.</span>
          </div>
          <div className="flex flex-col">
            <AnimatePresence initial={false}>
              {d.headers.map((r) => (
                <motion.div
                  key={r.key}
                  initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
                  animate={{ height: "auto", opacity: 1 }}
                  exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
                  transition={spring}
                  // overflow-hidden for the height animation; the inset keeps the inputs' borders and focus rings inside it.
                  className="-mx-1 overflow-hidden px-1"
                >
                  <div className="flex items-center gap-1.5 py-[3px]">
                    <Input mono aria-label="Header name" placeholder="Authorization" value={r.name} className="w-[38%]" onChange={(e) => set("headers", d.headers.map((x) => (x.key === r.key ? renameRow(x, e.target.value) : x)))} />
                    <div className="relative min-w-0 flex-1">
                      <Input
                        mono
                        type="password"
                        aria-label={`Value of ${r.name || "header"}`}
                        autoComplete="new-password"
                        placeholder={r.stored ? "set: leave empty to keep" : "Bearer …"}
                        value={r.value}
                        className={cn(r.stored && "pl-7")}
                        onChange={(e) => setRow(r.key, { value: e.target.value })}
                      />
                      {r.stored && <Lock aria-hidden size={12} className="absolute top-1/2 left-2.5 -translate-y-1/2 text-live" />}
                    </div>
                    <IconButton label="Remove header" icon={X} size="icon-sm" onClick={() => set("headers", d.headers.filter((x) => x.key !== r.key))} />
                  </div>
                </motion.div>
              ))}
            </AnimatePresence>
            <Button variant="ghost" size="sm" icon={Plus} className="self-start" onClick={() => set("headers", [...d.headers, newRow()])}>
              Add header
            </Button>
          </div>
          <div className="h-4 text-2xs text-danger">{err("headers")}</div>
        </div>
        <button type="submit" hidden aria-label="Save" />
      </form>
    </Sheet>
  );
}

function Chip({ on, onClick, children }: { on: boolean; onClick: () => void; children: React.ReactNode }) {
  return (
    <button
      type="button"
      aria-pressed={on}
      onClick={onClick}
      className={cn(
        "h-6 rounded-full px-2.5 text-xs outline-none k-ring active:scale-[0.96]",
        "transition-[background-color,color,box-shadow,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out",
        on ? "bg-accent/18 text-fg shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_55%,transparent)]" : "bg-surface-2 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] hover:text-fg",
      )}
    >
      {children}
    </button>
  );
}
