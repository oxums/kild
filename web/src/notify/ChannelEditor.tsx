// Create or edit a channel: type, name, where it delivers, which events, the
// severity floor and the project / environment filters. Client checks run
// first; the server's 422 field errors land under the same fields. A new
// generic webhook shows its signing secret once, with a copy button.
import { useQueryClient } from "@tanstack/react-query";
import { KeyRound, Mail, X } from "lucide-react";
import { useRef, useState, type ClipboardEvent, type KeyboardEvent } from "react";
import { useProjects } from "@/api/queries";
import { cn } from "@/lib/cn";
import { CopyButton } from "@/screens/doctor-parts";
import { FormError, problemOf } from "@/screens/fields";
import { Button, useBusy } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { fieldsOf, notify } from "./api";
import { EventPicker } from "./EventPicker";
import { inputOf, TYPE_LABEL, URL_HINT, validEmail, validateChannel } from "./logic";
import { ChannelIcon } from "./ChannelRow";
import { putChannel, useEvents } from "./queries";
import type { Channel, ChannelInput, ChannelType, Severity } from "./types";

const TYPES: ChannelType[] = ["inapp", "email", "slack", "discord", "webhook"];
const blank = (): ChannelInput => ({ name: "Slack", type: "slack", enabled: true, emails: [], url: "", events: ["*"], minSeverity: "warning", projectIds: [], environmentIds: [] });
const defaultName: Record<ChannelType, string> = { email: "Email", slack: "Slack", discord: "Discord", webhook: "Webhook", inapp: "Inbox", chat: "Chat" };

export interface EditorTarget {
  /** Editing this channel; absent = a new one. */
  channel?: Channel;
  /** Start values for a new channel (Duplicate). */
  initial?: ChannelInput;
}

export function ChannelEditor({ target, projectId, onClose }: { target: EditorTarget | null; projectId?: string; onClose: () => void }) {
  return (
    <Dialog open={!!target} onOpenChange={(o) => !o && onClose()} size="lg" title={target?.channel ? `Edit “${target.channel.name}”` : projectId ? "New project channel" : "New personal channel"} description={projectId ? "Everyone in the project gets these. Owners and admins manage them." : "Only you get these."}>
      {target && <EditorBody key={target.channel?.id ?? "new"} target={target} projectId={projectId} onClose={onClose} />}
    </Dialog>
  );
}

function EditorBody({ target, projectId, onClose }: { target: EditorTarget; projectId?: string; onClose: () => void }) {
  const qc = useQueryClient();
  const editing = !!target.channel;
  const [v, setV] = useState<ChannelInput>(() => (target.channel ? inputOf(target.channel) : (target.initial ?? blank())));
  const [touched, setTouched] = useState(false);
  const [server, setServer] = useState<{ fields: Record<string, string>; error: { title: string; detail?: string } | null; attempt: number }>({ fields: {}, error: null, attempt: 0 });
  const [secret, setSecret] = useState<string | null>(null);
  const events = useEvents();
  const projects = useProjects().data;
  const scope = projectId ? "project" : "user";
  const { busy, spinning, track } = useBusy();

  const local = validateChannel(v, { scope, editing });
  const errors = { ...(touched ? local : {}), ...server.fields };
  const set = (patch: Partial<ChannelInput>) => {
    setV((x) => ({ ...x, ...patch }));
    // A field the user changes drops its server error.
    setServer((s) => ({ ...s, fields: Object.fromEntries(Object.entries(s.fields).filter(([k]) => !(k in patch))) }));
  };

  const save = async () => {
    setTouched(true);
    if (Object.keys(local).length) return;
    const body: ChannelInput = {
      ...v,
      name: v.name.trim(),
      emails: v.type === "email" ? v.emails : undefined,
      url: v.type === "slack" || v.type === "discord" || v.type === "webhook" ? v.url?.trim() || undefined : undefined,
      projectIds: projectId ? undefined : v.projectIds,
    };
    try {
      if (editing) {
        const c = await notify.updateChannel(target.channel!.id, body, projectId);
        putChannel(qc, c, projectId);
        onClose();
      } else {
        const c = await notify.createChannel(body, projectId);
        const { secret: s, ...chan } = c;
        putChannel(qc, chan, projectId);
        if (s) setSecret(s);
        else onClose();
      }
    } catch (err) {
      setServer((x) => ({ fields: fieldsOf(err), error: problemOf(err), attempt: x.attempt + 1 }));
    }
  };

  if (secret)
    return (
      <div className="flex flex-col gap-3">
        <div className="flex gap-2.5 rounded-md bg-warning/10 px-3 py-2.5 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_28%,transparent)]">
          <KeyRound size={15} className="mt-0.5 shrink-0 text-warning" />
          <div className="text-[13px]">
            <div className="text-fg">Copy the signing secret now</div>
            <div className="mt-0.5 text-xs text-fg-muted">It's shown only this once. Lost it? Delete the channel and create it again.</div>
          </div>
        </div>
        <div className="flex items-center gap-2 rounded-sm bg-surface-2 py-1.5 pr-1.5 pl-3 shadow-[0_0_0_1px_var(--color-line)]">
          <code className="min-w-0 flex-1 truncate font-mono text-xs text-fg select-all">{secret}</code>
          <CopyButton text={secret} label="Copy secret" />
        </div>
        <p className="text-xs text-pretty text-fg-muted">
          Every request carries <code className="font-mono">webhook-id</code>, <code className="font-mono">webhook-timestamp</code> and <code className="font-mono">webhook-signature</code> headers. Verify them with any{" "}
          <a href="https://www.standardwebhooks.com/" target="_blank" rel="noreferrer" className="text-accent hover:underline">
            Standard Webhooks
          </a>{" "}
          library and this secret before you trust the body.
        </p>
        <div className="flex justify-end">
          <Button variant="primary" onClick={onClose}>
            Done
          </Button>
        </div>
      </div>
    );

  const evs = events.data ?? [];
  const envs = projects?.environments.filter((e) => (projectId ? e.projectId === projectId : !v.projectIds?.length || v.projectIds.includes(e.projectId))) ?? [];
  const projectName = (id: string) => projects?.projects.find((p) => p.id === id)?.name ?? id;
  const hint = URL_HINT[v.type];

  return (
    <form
      className="flex flex-col gap-1"
      onSubmit={(e) => {
        e.preventDefault();
        if (!busy) void track(save());
      }}
    >
      <FormError error={server.error} attempt={server.attempt} />
      <div role="radiogroup" aria-label="Channel type" className="mb-3 grid grid-cols-5 gap-1.5">
        {TYPES.map((t) => {
          const on = v.type === t;
          return (
            <button
              key={t}
              type="button"
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- APG radio group of buttons
              role="radio"
              aria-checked={on}
              disabled={editing && !on}
              title={editing && !on ? "A channel's type can't change. Create a new channel instead." : undefined}
              onClick={() => set({ type: t, name: !v.name || v.name === defaultName[v.type] ? defaultName[t] : v.name, url: "" })}
              className={cn(
                "flex h-16 flex-col items-center justify-center gap-1.5 rounded-md text-xs outline-none k-ring",
                "transition-[background-color,box-shadow,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:not-disabled:scale-[0.96] disabled:opacity-35",
                on ? "bg-accent/12 text-fg shadow-[inset_0_0_0_1.5px_var(--color-accent)]" : "bg-surface-2 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] hover:not-disabled:text-fg",
              )}
            >
              <ChannelIcon type={t} size={18} />
              {TYPE_LABEL[t]}
            </button>
          );
        })}
      </div>

      <div className="grid grid-cols-[1fr_auto] items-start gap-4">
        <Field label="Name" htmlFor="nch-name" error={errors.name}>
          <Input id="nch-name" value={v.name} aria-invalid={!!errors.name} placeholder="On-call Slack" onChange={(e) => set({ name: e.target.value })} autoComplete="off" />
        </Field>
        <Field label="Enabled">
          <div className="flex h-8 items-center">
            <Switch checked={v.enabled ?? true} onCheckedChange={(x) => set({ enabled: x })} aria-label="Enabled" />
          </div>
        </Field>
      </div>

      {v.type === "email" && (
        <Field
          label="Addresses"
          error={errors.emails}
          hint={scope === "user" ? "Empty sends to your own account address. Enter, comma or space adds one." : "Enter, comma or space adds one."}
        >
          <EmailChips value={v.emails ?? []} onChange={(emails) => set({ emails })} invalid={!!errors.emails} />
        </Field>
      )}
      {hint && (
        <Field label={`${TYPE_LABEL[v.type]} webhook URL`} htmlFor="nch-url" error={errors.url} hint={editing ? `Saved as ${target.channel?.url ?? "a hidden URL"}. Leave empty to keep it.` : hint.hint}>
          <Input id="nch-url" mono value={v.url ?? ""} aria-invalid={!!errors.url} placeholder={editing ? "Paste a new URL to replace it" : hint.placeholder} onChange={(e) => set({ url: e.target.value })} autoComplete="off" spellCheck={false} />
        </Field>
      )}
      {v.type === "inapp" && (
        <p className="mb-4 flex items-center gap-2 text-xs text-fg-muted">
          <Mail size={13} className="text-fg-subtle" />
          {scope === "user" ? "Lands in your inbox and on the bell." : "Lands in the inbox of everyone who can read this project."}
        </p>
      )}

      <Field label="Events" error={errors.events} hint="Groups store as group.* and pick up events added later.">
        {events.isPending ? (
          <Skeleton className="h-48 w-full rounded-md" />
        ) : events.isError ? (
          <div className="rounded-md bg-danger/10 px-3 py-2 text-xs text-fg-muted">Couldn't load the event list: {problemOf(events.error).title}. Close and open the editor to try again.</div>
        ) : (
          <EventPicker value={v.events ?? []} onChange={(next) => set({ events: next })} events={evs} invalid={!!errors.events} />
        )}
      </Field>

      <Field label="Minimum severity" hint={v.minSeverity === "critical" ? "Only critical events." : v.minSeverity === "warning" ? "Warnings and critical events." : "Every severity."}>
        <Segmented<Severity>
          aria-label="Minimum severity"
          value={v.minSeverity ?? "info"}
          onChange={(minSeverity) => set({ minSeverity })}
          items={[
            { value: "info", label: "Info" },
            { value: "warning", label: "Warning" },
            { value: "critical", label: "Critical" },
          ]}
        />
      </Field>

      {!projectId && (
        <Field label="Projects" hint={v.projectIds?.length ? "Only these projects. Instance-wide notices (updates, security) come regardless." : "All projects you can read, and instance-wide notices."}>
          <Chips
            options={(projects?.projects ?? []).map((p) => ({ id: p.id, label: p.name }))}
            value={v.projectIds ?? []}
            onChange={(projectIds) => set({ projectIds, environmentIds: (v.environmentIds ?? []).filter((id) => !projectIds.length || projectIds.includes(projects?.environments.find((e) => e.id === id)?.projectId ?? "")) })}
          />
        </Field>
      )}
      <Field label="Environments" hint={v.environmentIds?.length ? "Only these environments." : "All environments."}>
        <Chips
          options={envs.map((e) => ({ id: e.id, label: projectId || (v.projectIds?.length ?? 0) === 1 ? e.name : `${projectName(e.projectId)} / ${e.name}` }))}
          value={v.environmentIds ?? []}
          onChange={(environmentIds) => set({ environmentIds })}
        />
      </Field>

      <div className="-mx-5 mt-1 -mb-4 flex items-center justify-end gap-2 border-t border-line bg-canvas/60 px-5 py-3">
        <Button variant="ghost" onClick={onClose}>
          Cancel
        </Button>
        <Button variant="primary" type="submit" pending={spinning}>
          {editing ? "Save" : "Create channel"}
        </Button>
      </div>
    </form>
  );
}

/** Toggle chips; none chosen means "all". */
export function Chips({ options, value, onChange }: { options: { id: string; label: string }[]; value: string[]; onChange: (v: string[]) => void }) {
  if (!options.length) return <div className="text-xs leading-7 text-fg-subtle">None to pick from.</div>;
  return (
    <div className="flex flex-wrap gap-1">
      {options.map((o) => {
        const on = value.includes(o.id);
        return (
          <button
            key={o.id}
            type="button"
            aria-pressed={on}
            onClick={() => onChange(on ? value.filter((x) => x !== o.id) : [...value, o.id])}
            className={cn(
              "h-6 rounded-full px-2.5 text-xs outline-none k-ring transition-[background-color,color,box-shadow,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.96]",
              on ? "bg-accent/15 text-fg shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_55%,transparent)]" : "bg-surface-2 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] hover:text-fg",
            )}
          >
            {o.label}
          </button>
        );
      })}
    </div>
  );
}

/** Email addresses as chips: Enter, comma, space, Tab or blur adds; Backspace on empty removes the last; a pasted list splits. */
function EmailChips({ value, onChange, invalid }: { value: string[]; onChange: (v: string[]) => void; invalid: boolean }) {
  const [draft, setDraft] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const add = (raw: string) => {
    const parts = raw.split(/[\s,;]+/).map((s) => s.trim()).filter(Boolean);
    if (!parts.length) return;
    onChange([...value, ...parts.filter((p) => !value.includes(p))]);
    setDraft("");
  };
  const key = (e: KeyboardEvent<HTMLInputElement>) => {
    if ((e.key === "Enter" || e.key === "," || e.key === " " || (e.key === "Tab" && draft)) && draft.trim()) {
      e.preventDefault();
      add(draft);
    } else if (e.key === "Backspace" && !draft && value.length) onChange(value.slice(0, -1));
  };
  const paste = (e: ClipboardEvent<HTMLInputElement>) => {
    const text = e.clipboardData.getData("text");
    if (/[\s,;]/.test(text.trim())) {
      e.preventDefault();
      add(text);
    }
  };
  return (
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- focuses the input inside
    <div
      onClick={() => input.current?.focus()}
      className={cn(
        "flex min-h-8 flex-wrap items-center gap-1 rounded-sm bg-surface-2 px-1.5 py-1 shadow-[0_0_0_1px_var(--color-line)] focus-within:bg-surface-3 focus-within:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_22%,transparent)]",
        invalid && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_70%,transparent)]",
      )}
    >
      {value.map((m) => (
        <span key={m} className={cn("k-rise inline-flex h-5 items-center gap-1 rounded-full pr-1 pl-2 font-mono text-2xs", validEmail(m) ? "bg-surface-3 text-fg" : "bg-danger/15 text-danger")}>
          {m}
          <button type="button" aria-label={`Remove ${m}`} onClick={() => onChange(value.filter((x) => x !== m))} className="grid size-3.5 place-items-center rounded-full text-fg-subtle hover:bg-tint/10 hover:text-fg">
            <X size={10} strokeWidth={2.4} />
          </button>
        </span>
      ))}
      <input
        ref={input}
        aria-label="Add an email address"
        type="email"
        value={draft}
        onChange={(e) => setDraft(e.target.value)}
        onKeyDown={key}
        onPaste={paste}
        onBlur={() => add(draft)}
        placeholder={value.length ? "" : "ops@example.com"}
        className="h-6 min-w-32 flex-1 bg-transparent px-1 text-[13px] text-fg outline-none placeholder:text-fg-subtle"
      />
    </div>
  );
}
