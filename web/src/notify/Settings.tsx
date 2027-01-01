// Notifications › Settings: my channels, the current project's channels, and my
// preferences (muted events, quiet hours).
import { useQueryClient } from "@tanstack/react-query";
import { BellOff, BellRing, Moon, Plus, RotateCw, Send, X } from "lucide-react";
import { useState, type ReactNode } from "react";
import { useProjects } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { lastLocation } from "@/app/last";
import { ChatSubscriptions, editChatSubscription } from "@/chat/Subscriptions";
import { problemOf } from "@/screens/fields";
import { Button } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Hold, Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { notify } from "./api";
import { ChannelEditor, type EditorTarget } from "./ChannelEditor";
import { channelError, ChannelRow } from "./ChannelRow";
import { browserTimezone, eventGroups, inputOf } from "./logic";
import { savePrefs, useChannels, useEvents, usePrefs } from "./queries";
import type { EventType, Prefs } from "./types";

export function NotifySettings() {
  const ctx = useAppContext();
  const projects = useProjects().data?.projects;
  const projectId = ctx.projectId ?? lastLocation().projectId;
  const project = projects?.find((p) => p.id === projectId);
  const events = useEvents().data ?? [];
  return (
    <div ref={inOrder} className="-mx-2 flex min-h-0 flex-1 flex-col gap-6 overflow-y-auto px-2 pb-16">
      <ChannelSection title="Personal channels" blurb="Where your own notifications go. Only you get these." events={events} />
      {projectId && !projects && <Hold />}
      {project && (
        <ChannelSection
          key={project.id}
          title={`${project.name} channels`}
          blurb="Shared with everyone in the project, e.g. the team's Slack. Owners and admins manage them."
          projectId={project.id}
          events={events}
        />
      )}
      {project && <ChatSubscriptions key={`chat-${project.id}`} projectId={project.id} projectName={project.name} />}
      <PrefsSection events={events} />
    </div>
  );
}

function Section({ title, blurb, actions, children }: { title: string; blurb: string; actions?: ReactNode; children: ReactNode }) {
  return (
    <section className="flex flex-col gap-2">
      <div className="flex items-end justify-between gap-3">
        <div className="min-w-0">
          <h2 className="font-display text-[15px] text-fg">{title}</h2>
          <p className="text-xs text-fg-subtle">{blurb}</p>
        </div>
        <div className="flex shrink-0 items-center gap-1">{actions}</div>
      </div>
      <div className="overflow-hidden rounded-lg bg-surface/60 shadow-[0_0_0_1px_var(--color-line)]">{children}</div>
    </section>
  );
}

function ChannelSection({ title, blurb, projectId, events }: { title: string; blurb: string; projectId?: string; events: EventType[] }) {
  const channels = useChannels(projectId);
  const [editing, setEditing] = useState<EditorTarget | null>(null);
  const sendTest = async () => {
    try {
      const r = await notify.sendProjectNotification(projectId!, { title: "Test notification", body: "Sent from Notifications › Settings to check the project's channels.", severity: "info" });
      toast({ tone: "success", title: r.deduped ? "Already sent a moment ago" : "Test notification sent", description: r.deduped ? "The same notification went out moments ago, so it wasn't repeated." : "Every project channel that takes custom.message gets it." });
    } catch (err) {
      channelError("Couldn't send the test notification", err, true);
    }
  };
  return (
    <Section
      title={title}
      blurb={blurb}
      actions={
        <>
          {projectId && (
            <Button size="xs" variant="ghost" icon={Send} onClick={sendTest} title="Send a custom.message notification to this project">
              Send test notification
            </Button>
          )}
          <Button size="xs" icon={Plus} onClick={() => setEditing({})}>
            Add channel
          </Button>
        </>
      }
    >
      {channels.isPending ? (
        [0, 1].map((i) => (
          <div key={i} className="flex h-14 items-center gap-3 border-b border-line px-3 last:border-b-0">
            <Skeleton className="size-8 rounded-sm" />
            <div className="flex-1 space-y-1.5">
              <Skeleton className="h-3.5 w-1/4" />
              <Skeleton className="h-3 w-1/2" />
            </div>
          </div>
        ))
      ) : channels.isError ? (
        <EmptyState
          icon={BellOff}
          title={problemOf(channels.error).title}
          body={problemOf(channels.error).detail ?? "The server answered with an error."}
          action={
            <Button size="sm" icon={RotateCw} onClick={() => channels.refetch()}>
              Try again
            </Button>
          }
        />
      ) : !channels.data.length ? (
        <EmptyState
          icon={BellRing}
          title="No channels yet"
          body={projectId ? "Send the project's alerts and deploy failures to Slack, Discord, email or your own webhook." : "Get notified by email, Slack, Discord or a webhook, besides the inbox."}
          action={
            <Button size="sm" icon={Plus} onClick={() => setEditing({})}>
              Add channel
            </Button>
          }
        />
      ) : (
        channels.data.map((c) => (
          <ChannelRow key={c.id} channel={c} projectId={projectId} events={events} onEdit={() => (c.type === "chat" ? editChatSubscription(c.id) : setEditing({ channel: c }))} onDuplicate={() => setEditing({ initial: inputOf(c, true) })} />
        ))
      )}
      <ChannelEditor target={editing} projectId={projectId} onClose={() => setEditing(null)} />
    </Section>
  );
}

const TIME = /^([01]\d|2[0-3]):[0-5]\d$/;

function PrefsSection({ events }: { events: EventType[] }) {
  const qc = useQueryClient();
  const prefs = usePrefs();
  const p = prefs.data;
  const save = (next: Prefs) => void savePrefs(qc, next);
  const title = (pattern: string) => events.find((e) => e.name === pattern)?.title ?? eventGroups(events).find((g) => g.pattern === pattern)?.group;

  const addable: MenuEntry[] = eventGroups(events).map((g) => ({
    kind: "submenu" as const,
    label: g.group,
    items: [
      ...(g.pattern ? [{ kind: "item" as const, label: `All ${g.group.toLowerCase()} (${g.pattern})`, disabled: p?.muted.includes(g.pattern) ? "Already muted" : (false as const), onSelect: () => p && save({ ...p, muted: [...p.muted, g.pattern!] }) }, { kind: "separator" as const }] : []),
      ...g.events.map((e) => ({ kind: "item" as const, label: e.title, disabled: p?.muted.includes(e.name) ? "Already muted" : (false as const), onSelect: () => p && save({ ...p, muted: [...p.muted, e.name] }) })),
    ],
  }));

  return (
    <Section title="Preferences" blurb="Apply to you on every channel, the inbox included.">
      {!p ? (
        prefs.isError ? (
          <EmptyState
            icon={BellOff}
            title={problemOf(prefs.error).title}
            body={problemOf(prefs.error).detail}
            action={
              <Button size="sm" icon={RotateCw} onClick={() => prefs.refetch()}>
                Try again
              </Button>
            }
          />
        ) : (
          <div className="space-y-3 p-3">
            <Skeleton className="h-4 w-1/3" />
            <Skeleton className="h-4 w-1/2" />
          </div>
        )
      ) : (
        <>
          <div className="flex items-start gap-3 border-b border-line px-3 py-3">
            <BellOff size={15} className="mt-0.5 shrink-0 text-fg-subtle" />
            <div className="min-w-0 flex-1">
              <div className="text-[13px] text-fg">Muted events</div>
              <div className="mb-2 text-xs text-fg-subtle">Never delivered to you, anywhere. Project channels still get them.</div>
              <div className="flex flex-wrap items-center gap-1">
                {p.muted.map((m) => (
                  <span key={m} className="k-rise inline-flex h-6 items-center gap-1 rounded-full bg-surface-3 pr-1 pl-2.5 text-xs text-fg">
                    {title(m) ?? m}
                    {title(m) && <span className="font-mono text-2xs text-fg-subtle">{m}</span>}
                    <button type="button" aria-label={`Unmute ${m}`} onClick={() => save({ ...p, muted: p.muted.filter((x) => x !== m) })} className="grid size-4 place-items-center rounded-full text-fg-subtle outline-none k-ring hover:bg-tint/10 hover:text-fg">
                      <X size={11} strokeWidth={2.2} />
                    </button>
                  </span>
                ))}
                <DropdownMenu
                  entries={addable.length ? addable : [{ kind: "label", label: "No events to mute" }]}
                  trigger={
                    <Button size="xs" variant="ghost" icon={Plus}>
                      Mute an event
                    </Button>
                  }
                />
              </div>
            </div>
          </div>
          <QuietHours prefs={p} onSave={save} />
        </>
      )}
    </Section>
  );
}

function QuietHours({ prefs, onSave }: { prefs: Prefs; onSave: (p: Prefs) => void }) {
  const q = prefs.quietHours;
  const [start, setStart] = useState(q.start);
  const [end, setEnd] = useState(q.end);
  const [tz, setTz] = useState(q.timezone || browserTimezone());
  const zones = (Intl as { supportedValuesOf?: (k: string) => string[] }).supportedValuesOf?.("timeZone") ?? [];
  const tzBad = !!tz && zones.length > 0 && !zones.includes(tz) && tz !== "UTC";
  const commit = (patch: Partial<Prefs["quietHours"]>) => {
    const next = { ...q, start, end, timezone: tz, ...patch };
    if (!TIME.test(next.start) || !TIME.test(next.end) || (zones.length && !zones.includes(next.timezone) && next.timezone !== "UTC")) return;
    onSave({ ...prefs, quietHours: next });
  };
  return (
    <div className="flex items-start gap-3 px-3 py-3">
      <Moon size={15} className="mt-0.5 shrink-0 text-fg-subtle" />
      <div className="min-w-0 flex-1">
        <div className="flex items-center justify-between gap-3">
          <div>
            <div className="text-[13px] text-fg">Quiet hours</div>
            <div className="text-xs text-fg-subtle">Hold notifications at night and send them after. Critical ones still come through.</div>
          </div>
          <Switch checked={q.enabled} onCheckedChange={(enabled) => commit({ enabled, timezone: tz || browserTimezone() })} aria-label="Quiet hours" />
        </div>
        <div className={`mt-2.5 flex flex-wrap items-center gap-2 text-xs text-fg-muted transition-opacity duration-200 ${q.enabled ? "" : "opacity-50"}`}>
          From
          <Input type="time" aria-label="Quiet hours start" className="h-7 w-28 font-mono text-xs" value={start} onChange={(e) => setStart(e.target.value)} onBlur={() => commit({})} />
          to
          <Input type="time" aria-label="Quiet hours end" className="h-7 w-28 font-mono text-xs" value={end} onChange={(e) => setEnd(e.target.value)} onBlur={() => commit({})} />
          in
          <Input
            aria-label="Time zone"
            aria-invalid={tzBad}
            list="kild-timezones"
            className="h-7 w-52 font-mono text-xs"
            value={tz}
            onChange={(e) => setTz(e.target.value)}
            onBlur={() => commit({})}
            title={tzBad ? `“${tz}” isn't a time zone. Pick one from the list, e.g. ${browserTimezone()}.` : undefined}
          />
          <datalist id="kild-timezones">
            {zones.map((z) => (
              <option key={z} value={z}>
                {z}
              </option>
            ))}
          </datalist>
          {tz !== browserTimezone() && (
            <Button size="xs" variant="ghost" onClick={() => (setTz(browserTimezone()), commit({ timezone: browserTimezone() }))}>
              Use {browserTimezone()}
            </Button>
          )}
        </div>
        {/* Reserved line: the error never shifts the layout. */}
        <div role={tzBad ? "alert" : undefined} className={`mt-1 h-4 text-2xs text-danger transition-opacity duration-150 ${tzBad ? "opacity-100" : "opacity-0"}`}>
          {tzBad && `“${tz}” isn't a time zone. Pick one from the list, e.g. ${browserTimezone()}.`}
        </div>
      </div>
    </div>
  );
}
