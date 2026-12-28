// Settings › Chat (D209): every chat/* instance with a guided setup for its
// platform (each value to paste with a copy button, where it goes, the scopes
// it needs), whether Discord and Slack can reach this server at all, the
// component's own error with its fix, and Test (optionally posting in a
// channel) with the result inline. Then the channels the bot can't post in,
// the refused request count, and the linked chat accounts. Instances are
// added and configured in Components; nothing here holds credentials.
//
// Research it follows:
// - Discord's interactions docs (docs.discord.com/developers/interactions):
//   the Interactions Endpoint URL is pasted under General Information and
//   verified at once with a signed PING, so the URL must be live first.
// - Slack's HTTP Request URLs and interactivity guides (api.slack.com/apis/http,
//   docs.slack.dev/interactivity): one Request URL for slash commands and
//   Interactivity & Shortcuts, HTTPS, the signing secret from Basic Information.
// - Vercel's and Linear's integration settings: numbered steps, each value
//   copyable in place, a Test that says what happened, never a wall of docs.
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { AlertTriangle, ArrowUpRight, Check, ChevronDown, Copy, Ellipsis, Globe, MessagesSquare, Plus, RefreshCw, Send, ShieldAlert, Wrench } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { ErrorNote } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { Rich } from "@/screens/authorize-parts";
import { SettingText } from "@/settings/SettingLink";
import { Button, IconButton, useBusy } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { chatApi, refreshChat, type ChatBroken, type ChatInstance, type ChatTestResult } from "./api";
import { LinkedAccounts } from "./LinkedAccounts";
import { channelHint, chatCommand, platformLabel, platformOf, refusedText, setupSteps, stepsDone, type SetupStep } from "./logic";
import { CopyField, failedTest, overviewQuery, PlatformIcon, TestResultNote, useIsAdmin } from "./parts";

const ADD = [
  { id: "chat/discord", label: "Discord" },
  { id: "chat/slack", label: "Slack" },
  { id: "chat/fake", label: "Fake (tests and demos)" },
];

// Instances whose credentials passed a Test in this browser: their guide starts folded.
const PASSED = "kild.chat.setup-passed";
function passed(): string[] {
  try {
    const v = JSON.parse(localStorage.getItem(PASSED) ?? "[]") as unknown;
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
  } catch {
    return [];
  }
}
function markPassed(id: string) {
  try {
    localStorage.setItem(PASSED, JSON.stringify([...new Set([...passed(), id])]));
  } catch {
    // storage blocked: the guide just starts open next time
  }
}

export function ChatSettingsCard() {
  const navigate = useNavigate();
  const admin = useIsAdmin();
  const ov = useQuery(overviewQuery);
  const add = (component?: string) => void navigate({ to: "/components", hash: component ? `add=${component}` : "add" });
  const addMenu: MenuEntry[] = [
    ...ADD.map((a) => ({ kind: "item" as const, label: a.label, icon: MessagesSquare, onSelect: () => add(a.id) })),
    { kind: "separator" },
    { kind: "item", label: "All components…", icon: Plus, onSelect: () => add() },
  ];
  const instances = ov.data?.instances ?? [];
  const names = Object.fromEntries(instances.map((i) => [i.id, i.name]));

  let body;
  if (ov.isPending)
    body = (
      <div className="flex flex-col gap-1.5" aria-busy>
        <Skeleton className="h-10 w-full" />
        <Skeleton className="h-6 w-2/3" />
      </div>
    );
  else if (ov.error) body = <ErrorNote text={errorText(ov.error)} />;
  else if (!admin)
    body = (
      <p className="flex items-start gap-2 text-xs text-pretty text-fg-subtle">
        <MessagesSquare size={14} className="mt-px shrink-0" aria-hidden />
        <span>
          An instance admin sets up the Discord or Slack bot. Once it's in your server or workspace, run <Rich text={chatCommand("link")} /> there to use Kild from chat as yourself.
        </span>
      </p>
    );
  else if (!instances.length)
    body = (
      <div className="k-rise flex items-start gap-2.5 rounded-sm bg-bg/50 px-3 py-2.5">
        <MessagesSquare size={15} className="mt-0.5 shrink-0 text-fg-subtle" aria-hidden />
        <div className="flex min-w-0 flex-col gap-2">
          <p className="text-xs text-pretty text-fg-subtle">
            Run Kild from Discord or Slack: status, deploy, rollback, logs, approvals and the assistant, each as the Kild user who asks. Add a bot, then follow its setup here.
          </p>
          <div className="flex gap-1.5">
            {ADD.slice(0, 2).map((a) => (
              <Button key={a.id} size="xs" onClick={() => add(a.id)}>
                <PlatformIcon platform={platformOf(a.id)} size={12} />
                Add {a.label}
              </Button>
            ))}
          </div>
        </div>
      </div>
    );
  else
    body = (
      <ul className="flex flex-col gap-2">
        {instances.map((i) => (
          <InstanceCard key={i.id} i={i} />
        ))}
      </ul>
    );

  const refused = refusedText(ov.data?.refused ?? 0);
  return (
    <div className="flex flex-col gap-3 px-4 py-3">
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-xs font-medium text-fg-muted">Chat bots</h3>
        <span className="flex-1" />
        {admin && (
          <>
            <Button size="xs" variant="ghost" icon={RefreshCw} onClick={() => refreshChat()} disabled={ov.isPending} title="Ask every chat component again">
              Refresh
            </Button>
            <DropdownMenu
              align="end"
              entries={addMenu}
              trigger={
                <Button size="xs" icon={Plus} iconRight={ChevronDown}>
                  Add a chat bot
                </Button>
              }
            />
          </>
        )}
      </div>
      {body}
      {!!ov.data?.broken?.length && <BrokenList items={ov.data.broken} names={names} />}
      {refused && (
        <p className="flex items-start gap-1.5 text-2xs text-pretty text-fg-subtle">
          <ShieldAlert size={11} className="mt-px shrink-0" aria-hidden />
          <span>
            <SettingText text={refused} />
          </span>
        </p>
      )}
      <div className="border-t border-line pt-3">
        <LinkedAccounts own={ov.data ? (ov.data.links ?? []) : undefined} ownError={ov.error} admin={admin} />
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- one instance

/** Runs a test and keeps its result for the row; shared by the instance card and the broken list. */
function useTest(instance: string, onPass?: () => void) {
  const [result, setResult] = useState<ChatTestResult | null>(null);
  const { busy, spinning, track } = useBusy();
  const run = (channel?: string) => {
    if (busy) return;
    setResult(null);
    void track(
      chatApi.test(instance, channel?.trim() || undefined).then(
        (r) => {
          setResult(r);
          if (r.ok) onPass?.();
          // A post that worked clears a broken mark on the server.
          if (channel) void refreshChat();
        },
        (err) => setResult(failedTest(err)),
      ),
    );
  };
  return { result, clear: () => setResult(null), run, spinning, busy };
}

function InstanceCard({ i }: { i: ChatInstance }) {
  const navigate = useNavigate();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const platform = i.platform || platformOf(i.component);
  const [ok, setOk] = useState(() => passed().includes(i.id));
  const [open, setOpen] = useState(() => !passed().includes(i.id) || !!i.needsPublicUrl || !!i.error);
  const [channel, setChannel] = useState("");
  const test = useTest(i.id, () => {
    setOk(true);
    markPassed(i.id);
  });
  const steps = setupSteps(i, ok);
  const done = stepsDone(steps);
  const configure = () => void navigate({ to: "/components/$id", params: { id: i.id }, hash: "configure" });
  const entries = (): MenuEntry[] => [
    { kind: "item", label: channel.trim() ? "Test message" : "Test credentials", icon: Send, disabled: test.busy ? "A test is running" : false, onSelect: () => test.run(channel) },
    { kind: "item", label: "Copy interactions URL", icon: Copy, disabled: i.interactionsUrl ? false : "No URL until server.public_url is set", onSelect: () => void copy(i.interactionsUrl, "interactions URL") },
    { kind: "item", label: "Copy scopes", icon: Copy, disabled: i.scopes ? false : "The component didn't name any", onSelect: () => void copy(i.scopes, "scopes") },
    { kind: "item", label: open ? "Hide setup guide" : "Show setup guide", icon: ChevronDown, onSelect: () => setOpen((o) => !o) },
    { kind: "separator" },
    { kind: "item", label: "Open component settings", icon: Wrench, onSelect: configure },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(i.id, "id") },
  ];
  const menu = useContextMenu(entries);
  const status = i.running && !i.error ? { text: "Answering", cls: "bg-live/12 text-live" } : i.error ? { text: "Not answering", cls: "bg-danger/12 text-danger" } : { text: "Stopped", cls: "bg-tint/[0.06] text-fg-subtle" };

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: every entry is also a button or the ⋯ menu on the row
    <li onContextMenu={menu} className="k-rise overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-10 items-center gap-2 px-2.5">
        <PlatformIcon platform={platform} size={16} />
        <span className="min-w-0 truncate text-[13px] text-fg">{i.name}</span>
        <span className="truncate text-xs text-fg-subtle">{platformLabel(platform)}</span>
        <span className={cn("shrink-0 rounded-full px-1.5 text-[10px] leading-4 transition-colors duration-200", status.cls)}>{status.text}</span>
        <span className="flex-1" />
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen((o) => !o)}
          className="flex h-6 shrink-0 items-center gap-1 rounded-xs px-1.5 text-2xs text-fg-subtle tabular outline-none k-ring transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.97]"
        >
          Setup {done} of {steps.length}
          <ChevronDown size={12} aria-hidden className={cn("transition-transform duration-200 ease-out", open && "rotate-180")} />
        </button>
        <IconButton label="Open component settings" icon={Wrench} size="icon-sm" onClick={configure} />
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label="More" icon={Ellipsis} size="icon-sm" />} />
      </div>

      {i.error && (
        <p role="alert" className="mx-2.5 mb-2 flex items-start gap-1.5 rounded-xs bg-danger/10 px-2 py-1.5 text-2xs text-pretty">
          <AlertTriangle size={12} className="mt-px shrink-0 text-danger" aria-hidden />
          <span className="min-w-0 text-fg-muted">
            <SettingText text={i.error} />
          </span>
        </p>
      )}
      {i.needsPublicUrl && (
        <div className="mx-2.5 mb-2 flex items-start gap-2 rounded-xs bg-warning/10 px-2 py-1.5 text-2xs text-pretty shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_25%,transparent)]">
          <Globe size={12} className="mt-px shrink-0 text-warning" aria-hidden />
          <div className="min-w-0 flex-1">
            <div className="font-medium text-fg">Discord and Slack can't reach this server yet</div>
            <div className="mt-0.5 text-fg-muted">
              <SettingText text={i.publicUrlHelp ?? "Set server.public_url to an address on the internet."} />
            </div>
          </div>
          <Button size="xs" variant="ghost" className="shrink-0" onClick={() => void navigate({ to: "/settings", search: {}, hash: "server.public_url" })}>
            Set public URL
          </Button>
        </div>
      )}

      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <ol className="flex flex-col gap-2.5 border-t border-line/60 px-2.5 py-2.5">
              {steps.map((s, n) => (
                <Step key={s.id} s={s} n={n + 1} onConfigure={s.id === "app" && platform !== "fake" ? configure : undefined} />
              ))}
            </ol>
          </motion.div>
        )}
      </AnimatePresence>

      <form
        className="flex items-center gap-1.5 border-t border-line/60 px-2.5 py-2"
        onSubmit={(e) => {
          e.preventDefault();
          test.run(channel);
        }}
      >
        <Input
          aria-label="Channel id for a test message (optional)"
          mono
          value={channel}
          onChange={(e) => setChannel(e.target.value)}
          placeholder={`Channel id to post in (optional), e.g. ${channelHint(platform).placeholder}`}
          title={channelHint(platform).hint}
          spellCheck={false}
          autoComplete="off"
          className="h-7 flex-1 text-2xs"
        />
        <Button type="submit" size="sm" icon={Send} pending={test.spinning} disabled={!i.running}>
          {channel.trim() ? "Send test message" : "Test"}
        </Button>
      </form>
      <TestResultNote result={test.result} onDismiss={test.clear} className="mx-2.5 mb-2.5" />
    </li>
  );
}

function Step({ s, n, onConfigure }: { s: SetupStep; n: number; onConfigure?: () => void }) {
  const spring = useSpring("bouncy");
  return (
    <li className="grid grid-cols-[20px_minmax(0,1fr)] gap-x-2">
      <span
        className={cn(
          "mt-px grid size-5 place-items-center rounded-full text-[10px] leading-none font-semibold tabular transition-[background-color,color] duration-200",
          s.state === "done" ? "bg-live text-bg" : s.state === "blocked" ? "bg-warning/15 text-warning" : "bg-surface-3 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]",
        )}
        aria-label={s.state === "done" ? "Done" : s.state === "blocked" ? "Blocked" : `Step ${n}`}
      >
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={s.state} initial={{ scale: 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.4, opacity: 0 }} transition={spring} className="grid place-items-center">
            {s.state === "done" ? <Check size={11} strokeWidth={3} /> : s.state === "blocked" ? "!" : n}
          </motion.span>
        </AnimatePresence>
      </span>
      <div className="flex min-w-0 flex-col gap-1">
        <div className="flex items-center gap-2">
          <span className="text-xs text-fg">{s.title}</span>
          {s.href && (
            <a href={s.href} target="_blank" rel="noreferrer" className="inline-flex items-center gap-0.5 rounded-xs text-2xs text-accent outline-none k-ring hover:underline">
              {new URL(s.href).hostname}
              <ArrowUpRight size={11} aria-hidden />
            </a>
          )}
          {onConfigure && (
            <button type="button" onClick={onConfigure} className="rounded-xs text-2xs text-fg-subtle outline-none k-ring hover:text-fg hover:underline">
              Paste them here
            </button>
          )}
        </div>
        <p className="text-2xs text-pretty text-fg-subtle">
          <Rich text={s.body} />
        </p>
        {s.copy && <CopyField label={s.copy.label} value={s.copy.value} />}
        {s.blocked && (
          <p className="text-2xs text-pretty text-warning">
            <SettingText text={s.blocked} />
          </p>
        )}
      </div>
    </li>
  );
}

// ---------------------------------------------------------------- broken channels

function BrokenList({ items, names }: { items: ChatBroken[]; names: Record<string, string> }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <section className="flex flex-col gap-1.5" aria-label="Channels the bot can't post in">
      <h3 className="flex items-center gap-1.5 text-xs font-medium text-fg-muted">
        Can't post in <span className="rounded-full bg-danger/12 px-1.5 text-[10px] leading-4 text-danger tabular">{items.length}</span>
      </h3>
      <ul className="overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
        <AnimatePresence initial={false}>
          {items.map((b) => (
            <motion.li
              key={`${b.instance}|${b.channel}`}
              initial={{ height: 0, opacity: 0 }}
              animate={{ height: "auto", opacity: 1 }}
              exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
              transition={spring}
              className="overflow-hidden border-b border-line/60 last:border-b-0"
            >
              <BrokenRow b={b} name={names[b.instance] ?? b.instance} />
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
    </section>
  );
}

function BrokenRow({ b, name }: { b: ChatBroken; name: string }) {
  const test = useTest(b.instance);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Test again", icon: Send, disabled: test.busy ? "A test is running" : false, onSelect: () => test.run(b.channel) },
    { kind: "item", label: "Copy channel id", icon: Copy, onSelect: () => void copy(b.channel, "channel id") },
  ]);
  return (
    <div onContextMenu={menu} className="flex flex-col gap-1 px-2.5 py-2">
      <div className="flex items-center gap-2">
        <span className="min-w-0 truncate font-mono text-xs text-fg">{b.channel}</span>
        <span className="truncate text-2xs text-fg-subtle">via {name}</span>
        <Tip content={new Date(b.since).toLocaleString()}>
          <span className="shrink-0 text-2xs text-fg-subtle tabular">since {ago(b.since)}</span>
        </Tip>
        <span className="flex-1" />
        <IconButton label="Copy channel id" icon={Copy} size="icon-sm" onClick={() => void copy(b.channel, "channel id")} />
        <Button size="xs" variant="ghost" icon={Send} pending={test.spinning} onClick={() => test.run(b.channel)}>
          Test again
        </Button>
      </div>
      <p className="text-2xs text-pretty text-fg-muted">
        <SettingText text={b.error} />
      </p>
      <TestResultNote result={test.result} onDismiss={test.clear} />
    </div>
  );
}
