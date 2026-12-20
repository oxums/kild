// A project's chat channels (D209): the Discord and Slack channels its
// notifications and deployments are announced in. Each is a notification
// channel of type chat; the list is saved whole (PUT replaces it). A
// subscription decides what a channel hears, never what anyone may do.
// Lives in Notifications › Settings under the project's other channels;
// notify's Edit on a chat channel opens the editor here.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { CircleX, Copy, Ellipsis, MessagesSquare, Pencil, Plus, Power, RotateCw, Send, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { useProjects } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Chips } from "@/notify/ChannelEditor";
import { EventPicker } from "@/notify/EventPicker";
import { eventSummary } from "@/notify/logic";
import { nk, useEvents } from "@/notify/queries";
import type { EventType } from "@/notify/types";
import { copy } from "@/panel/ops";
import { FormError, problemOf } from "@/screens/fields";
import { revealAndFlash } from "@/settings/flash";
import { SettingText } from "@/settings/SettingLink";
import { Button, IconButton, useBusy } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { chatApi, chatKey, type ChatSubscription, type ChatTestResult } from "./api";
import { blankSub, channelHint, cleanSub, platformLabel, subHealth, subKey, subTitle, validateSub, withSub, type Severity, type SubHealth } from "./logic";
import { failedTest, PlatformIcon, TestResultNote, useChatBots, type ChatBot } from "./parts";

const EDIT = "kild:chat-edit";

/** notify's Edit on a chat channel: scroll to this section and open that row's editor. */
export function editChatSubscription(channelId: string) {
  window.dispatchEvent(new CustomEvent<string>(EDIT, { detail: channelId }));
}

interface Editing {
  /** The row being edited (subKey); null for a new one. */
  key: string | null;
  sub: ChatSubscription;
}

export function ChatSubscriptions({ projectId, projectName }: { projectId: string; projectName: string }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const subs = useQuery({ queryKey: chatKey.subs(projectId), queryFn: () => chatApi.subscriptions(projectId), retry: false });
  const { bots } = useChatBots();
  const events = useEvents().data ?? [];
  const [editing, setEditing] = useState<Editing | null>(null);
  const section = useRef<HTMLElement>(null);
  const list = subs.data ?? [];

  const save = async (next: ChatSubscription[]) => {
    const r = await chatApi.putSubscriptions(projectId, next.map(cleanSub));
    qc.setQueryData(chatKey.subs(projectId), r);
    // They are notification channels too: the list above shows them.
    void qc.invalidateQueries({ queryKey: nk.channels(projectId) });
    return r;
  };

  // Latest list for the event handler without re-subscribing on every change.
  const latest = useRef(list);
  useEffect(() => {
    latest.current = list;
  });
  useEffect(() => {
    const on = (e: Event) => {
      const id = (e as CustomEvent<string>).detail;
      const s = latest.current.find((x) => x.id === id);
      const row = section.current?.querySelector<HTMLElement>(`[data-chat-sub="${CSS.escape(id)}"]`);
      if (row) revealAndFlash(row);
      else section.current?.scrollIntoView({ block: "center", behavior: "smooth" });
      if (s) setEditing({ key: subKey(s), sub: s });
    };
    window.addEventListener(EDIT, on);
    return () => window.removeEventListener(EDIT, on);
  }, []);

  const add = () => setEditing({ key: null, sub: blankSub(bots.length === 1 ? bots[0]!.id : "") });

  let body;
  if (subs.isPending)
    body = [0, 1].map((i) => (
      <div key={i} className="flex h-14 items-center gap-3 border-b border-line px-3 last:border-b-0">
        <Skeleton className="size-8 rounded-sm" />
        <div className="flex-1 space-y-1.5">
          <Skeleton className="h-3.5 w-1/4" />
          <Skeleton className="h-3 w-1/2" />
        </div>
      </div>
    ));
  else if (subs.isError)
    body = (
      <EmptyState
        icon={MessagesSquare}
        title={problemOf(subs.error).title}
        body={problemOf(subs.error).detail ?? "The server answered with an error."}
        action={
          <Button size="sm" icon={RotateCw} onClick={() => subs.refetch()}>
            Try again
          </Button>
        }
      />
    );
  else if (!list.length)
    body = (
      <EmptyState
        icon={MessagesSquare}
        title="No chat channels yet"
        body={
          bots.length
            ? "Announce this project's deployments and alerts in a Discord or Slack channel, each deployment one message edited live, with Approve and Roll back buttons."
            : "Add a Discord or Slack bot first: an instance admin does it in Settings › Chat. Then pick the channels here."
        }
        action={
          bots.length ? (
            <Button size="sm" icon={Plus} onClick={add}>
              Add chat channel
            </Button>
          ) : (
            <Button size="sm" onClick={() => void navigate({ to: "/settings", search: { section: "Chat" } })}>
              Open Settings › Chat
            </Button>
          )
        }
      />
    );
  else
    body = (
      <AnimatePresence initial={false}>
        {list.map((s) => (
          <SubRow
            key={subKey(s)}
            s={s}
            bot={bots.find((b) => b.id === s.instance)}
            events={events}
            onEdit={() => setEditing({ key: subKey(s), sub: s })}
            onToggle={async (enabled) => {
              const before = list;
              qc.setQueryData(chatKey.subs(projectId), withSub(list, subKey(s), { ...s, enabled }));
              try {
                await save(withSub(before, subKey(s), { ...s, enabled }));
              } catch (err) {
                qc.setQueryData(chatKey.subs(projectId), before);
                failToast(`Couldn't turn ${subTitle(s)} ${enabled ? "on" : "off"}`, err);
              }
            }}
            onRemove={async () => {
              const ok = await confirm({
                title: `Stop posting in ${subTitle(s)}?`,
                body: `${projectName}'s notifications and deployments stop appearing there. Messages already posted stay. You can add the channel again any time.`,
                confirmLabel: "Remove channel",
                danger: true,
              });
              if (!ok) return;
              try {
                await save(withSub(list, subKey(s), null));
                toast({ tone: "success", title: `Removed ${subTitle(s)}` });
              } catch (err) {
                failToast(`Couldn't remove ${subTitle(s)}`, err);
              }
            }}
          />
        ))}
      </AnimatePresence>
    );

  return (
    <section ref={section} id="chat-subscriptions" className="flex scroll-mt-4 flex-col gap-2">
      <div className="flex items-end justify-between gap-3">
        <div className="min-w-0">
          <h2 className="font-display text-[15px] text-fg">{projectName} in chat</h2>
          <p className="text-xs text-fg-subtle">Discord and Slack channels that hear about this project. What a channel hears never changes what anyone may do.</p>
        </div>
        <div className="flex shrink-0 items-center gap-1">
          <Button size="xs" icon={Plus} onClick={add} disabled={!subs.isSuccess || !bots.length} title={bots.length ? undefined : "No chat bot yet: an instance admin adds one in Settings › Chat"}>
            Add chat channel
          </Button>
        </div>
      </div>
      <div className="overflow-hidden rounded-lg bg-surface/60 shadow-[0_0_0_1px_var(--color-line)]">{body}</div>
      <Dialog
        open={!!editing}
        onOpenChange={(o) => !o && setEditing(null)}
        size="lg"
        title={editing?.key ? `Edit ${subTitle(editing.sub)}` : "New chat channel"}
        description="Its bot posts the project's notifications there, and live deployments when you turn them on."
      >
        {editing && <EditorBody key={editing.key ?? "new"} editing={editing} list={list} bots={bots} projectId={projectId} events={events} onSave={save} onClose={() => setEditing(null)} />}
      </Dialog>
    </section>
  );
}

function failToast(title: string, err: unknown) {
  const p = problemOf(err);
  toast({ tone: "danger", title, description: p.detail ? `${p.title}. ${p.detail}` : p.title });
}

// ---------------------------------------------------------------- a row

const dot: Record<SubHealth, string> = {
  ok: "bg-live shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-live)_18%,transparent)]",
  failing: "bg-warning shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-warning)_20%,transparent)]",
  broken: "bg-danger shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-danger)_20%,transparent)]",
  off: "bg-fg-faint",
};
const healthWords: Record<SubHealth, string> = { ok: "Posting here.", failing: "The last post failed; Kild retries.", broken: "The bot can't post here.", off: "Turned off: nothing is posted." };

function SubRow({
  s,
  bot,
  events,
  onEdit,
  onToggle,
  onRemove,
}: {
  s: ChatSubscription;
  bot?: ChatBot;
  events: EventType[];
  onEdit: () => void;
  onToggle: (enabled: boolean) => Promise<void>;
  onRemove: () => Promise<void>;
}) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const [result, setResult] = useState<ChatTestResult | null>(null);
  const { busy, spinning, track } = useBusy();
  const health = subHealth(s);
  const problem = s.broken || s.lastError;
  const platform = bot?.platform ?? "";

  const test = () => {
    if (busy) return;
    setResult(null);
    void track(chatApi.test(s.instance, s.channel).then(setResult, (err) => setResult(failedTest(err))));
  };
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Send test", icon: Send, onSelect: test, disabled: busy ? "A test is running" : s.enabled ? false : "Turn the channel on to test it" },
    { kind: "item", label: "Edit…", icon: Pencil, onSelect: onEdit },
    { kind: "item", label: "Copy channel id", icon: Copy, onSelect: () => void copy(s.channel, "channel id") },
    { kind: "item", label: s.enabled ? "Disable" : "Enable", icon: Power, onSelect: () => void onToggle(!s.enabled) },
    { kind: "separator" },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, onSelect: () => void onRemove() },
  ];
  const menu = useContextMenu(entries);
  const envs = s.environmentIds?.length ?? 0;

  return (
    <motion.div
      initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
      animate={{ height: "auto", opacity: 1 }}
      exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
      transition={spring}
      data-chat-sub={s.id}
      onContextMenu={menu}
      className="overflow-hidden border-b border-line last:border-b-0"
    >
      <div className="flex h-14 items-center gap-3 px-3">
        <span className={cn("grid size-8 shrink-0 place-items-center rounded-sm bg-surface-3 shadow-[inset_0_0_0_1px_var(--color-line)] transition-opacity", !s.enabled && "opacity-50")}>
          <PlatformIcon platform={platform} size={15} />
        </span>
        <div className={cn("min-w-0 flex-1 transition-opacity", !s.enabled && "opacity-60")}>
          <div className="flex items-center gap-1.5">
            <span className="truncate text-[13px] font-medium text-fg">{subTitle(s)}</span>
            {s.deployments && <span className="shrink-0 rounded-full bg-building/12 px-1.5 text-[10px] leading-4 text-building">Live deployments</span>}
          </div>
          <div className="truncate text-xs text-fg-subtle">
            {bot ? `${bot.name} (${platformLabel(platform)})` : s.instance}
            <span className="px-1.5 text-fg-faint">·</span>
            {eventSummary(s.events?.length ? s.events : ["*"], (s.minSeverity ?? "warning") as Severity, events)}
            {envs > 0 && (
              <>
                <span className="px-1.5 text-fg-faint">·</span>
                {envs} {envs === 1 ? "environment" : "environments"}
              </>
            )}
          </div>
        </div>
        <Tip content={<span className="max-w-64 text-pretty">{healthWords[health]}</span>}>
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a status dot */}
          <span role="img" aria-label={healthWords[health]} className="grid size-6 place-items-center">
            <span className={cn("size-2 rounded-full transition-[background-color,box-shadow] duration-300", dot[health])} />
          </span>
        </Tip>
        <Button size="xs" variant="ghost" icon={Send} pending={spinning} disabled={!s.enabled} title={s.enabled ? "Post a test message in this channel" : "Turn the channel on to test it"} onClick={test}>
          Send test
        </Button>
        <Switch checked={s.enabled} onCheckedChange={(v) => void onToggle(v)} aria-label={`${subTitle(s)} enabled`} />
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label="More" icon={Ellipsis} size="icon-sm" />} />
      </div>
      {problem && !result && (
        <div className={cn("-mt-1.5 flex gap-1.5 px-3 pb-2.5 pl-14 text-xs text-pretty", s.broken ? "text-danger/90" : "text-warning")}>
          <CircleX size={13} className="mt-0.5 shrink-0" />
          <span className="min-w-0 text-fg-muted">
            <SettingText text={problem} />
          </span>
        </div>
      )}
      <TestResultNote result={result} onDismiss={() => setResult(null)} className="mx-3 mb-2.5 ml-14" />
    </motion.div>
  );
}

// ---------------------------------------------------------------- editor

function EditorBody({
  editing,
  list,
  bots,
  projectId,
  events,
  onSave,
  onClose,
}: {
  editing: Editing;
  list: ChatSubscription[];
  bots: ChatBot[];
  projectId: string;
  events: EventType[];
  onSave: (next: ChatSubscription[]) => Promise<unknown>;
  onClose: () => void;
}) {
  const [v, setV] = useState<ChatSubscription>(editing.sub);
  const [touched, setTouched] = useState(false);
  const [server, setServer] = useState<{ error: { title: string; detail?: string } | null; attempt: number }>({ error: null, attempt: 0 });
  const { busy, spinning, track } = useBusy();
  const envs = useProjects().data?.environments.filter((e) => e.projectId === projectId) ?? [];
  const bot = bots.find((b) => b.id === v.instance);
  const platform = bot?.platform ?? "";
  const others = list.filter((s) => subKey(s) !== editing.key);
  const local = validateSub(v, platform, others);
  const errors = touched ? local : {};
  const hint = channelHint(platform);
  const set = (patch: Partial<ChatSubscription>) => setV((x) => ({ ...x, ...patch }));

  const save = async () => {
    setTouched(true);
    if (Object.keys(local).length) return;
    try {
      await onSave(withSub(list, editing.key, v));
      onClose();
    } catch (err) {
      setServer((x) => ({ error: problemOf(err), attempt: x.attempt + 1 }));
    }
  };

  return (
    <form
      className="flex flex-col gap-1"
      noValidate
      onSubmit={(e) => {
        e.preventDefault();
        if (!busy) void track(save());
      }}
    >
      <FormError error={server.error} attempt={server.attempt} />
      <div className="grid grid-cols-[minmax(0,1fr)_auto] items-start gap-4">
        <Field label="Bot" error={errors.instance} hint={bot ? `Posts as ${bot.name}.` : "The Discord or Slack bot that posts here."}>
          <Select<string>
            aria-label="Bot"
            value={v.instance || null}
            onChange={(instance) => set({ instance })}
            placeholder="Pick a bot…"
            items={bots.map((b) => ({ value: b.id, label: b.name, icon: <PlatformIcon platform={b.platform} size={14} />, hint: platformLabel(b.platform) }))}
          />
        </Field>
        <Field label="Enabled">
          <div className="flex h-8 items-center">
            <Switch checked={v.enabled} onCheckedChange={(enabled) => set({ enabled })} aria-label="Enabled" />
          </div>
        </Field>
      </div>
      <div className="grid grid-cols-2 gap-4">
        <Field label="Channel id" htmlFor="chat-sub-channel" error={errors.channel} hint={hint.hint}>
          <Input id="chat-sub-channel" mono value={v.channel} aria-invalid={!!errors.channel} placeholder={hint.placeholder} onChange={(e) => set({ channel: e.target.value })} autoComplete="off" spellCheck={false} />
        </Field>
        <Field label="Channel name" htmlFor="chat-sub-name" hint="Optional: how the channel shows here, e.g. deploys.">
          <Input id="chat-sub-name" value={v.channelName ?? ""} placeholder="deploys" onChange={(e) => set({ channelName: e.target.value })} autoComplete="off" spellCheck={false} />
        </Field>
      </div>

      <div className="mb-3 flex items-start justify-between gap-4 rounded-md bg-surface-2/60 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="min-w-0">
          <div className="text-[13px] text-fg">Show deployments live</div>
          <div className="text-xs text-pretty text-fg-subtle">Each deployment is one message, edited in place from started to its end, with Approve, Reject, Roll back and View logs buttons.</div>
        </div>
        <Switch checked={v.deployments} onCheckedChange={(deployments) => set({ deployments })} aria-label="Show deployments live" />
      </div>

      <Field label="Events" error={errors.events} hint="Groups store as group.* and pick up events added later.">
        {events.length ? <EventPicker value={v.events ?? []} onChange={(next) => set({ events: next })} events={events} invalid={!!errors.events} /> : <Skeleton className="h-48 w-full rounded-md" />}
      </Field>
      <Field label="Minimum severity" hint={v.minSeverity === "critical" ? "Only critical events." : v.minSeverity === "info" ? "Every severity." : "Warnings and critical events."}>
        <Segmented<Severity>
          aria-label="Minimum severity"
          value={(v.minSeverity ?? "warning") as Severity}
          onChange={(minSeverity) => set({ minSeverity })}
          items={[
            { value: "info", label: "Info" },
            { value: "warning", label: "Warning" },
            { value: "critical", label: "Critical" },
          ]}
        />
      </Field>
      <Field label="Environments" hint={v.environmentIds?.length ? "Only these environments." : "All environments."}>
        <Chips options={envs.map((e) => ({ id: e.id, label: e.name }))} value={v.environmentIds ?? []} onChange={(environmentIds) => set({ environmentIds })} />
      </Field>

      <div className="-mx-5 mt-1 -mb-4 flex items-center justify-end gap-2 border-t border-line bg-canvas/60 px-5 py-3">
        <Button variant="ghost" onClick={onClose}>
          Cancel
        </Button>
        <Button variant="primary" type="submit" pending={spinning}>
          {editing.key ? "Save" : "Add channel"}
        </Button>
      </div>
    </form>
  );
}
