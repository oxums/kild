// The webhook of a workflow, at ?hook=<service>/<workflow>: the address and the
// secret to put in at the sender, and what became of the last calls.
import { KeyRound, Send, Webhook } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { Problem } from "@/data/parts";
import { MoreButton, Note } from "@/issues/parts";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { callText, HOOK, oneLine } from "./logic";
import { hookMenu, idOf, type FlowUi } from "./menus";
import * as ops from "./ops";
import { useClock } from "./parts";
import { useHook, useOverview } from "./queries";
import type { Workflow, WorkflowWebhook, WorkflowWebhookCall } from "./types";

export function HookSheet({ ui, id, onClose }: { ui: FlowUi; id: string | undefined; onClose(): void }) {
  // What was shown stays while the sheet slides out.
  const [last, setLast] = useState(id);
  if (id && id !== last) setLast(id);
  const cut = last?.indexOf("/") ?? -1;
  const [service, name] = [last?.slice(0, cut) ?? "", last?.slice(cut + 1) ?? ""];
  const o = useOverview(ui.projectId);
  const all = o.data;
  const w = all?.workflows.find((x) => idOf(x) === last);
  const no = w && ui.no(w.environmentId);
  const q = useHook(ui.projectId, service, name, !!id && !!w?.webhook && !no);
  return (
    <Sheet
      open={!!id}
      onOpenChange={(o) => !o && onClose()}
      title={<span className="line-clamp-2 wrap-anywhere">{oneLine(name, 120) || "Webhook"}</span>}
      // Its line is there without it too, so what comes moves nothing.
      description={w?.webhook ? HOOK[w.webhook.check].by : "\u00a0"}
    >
      {all && (!w?.webhook || no) ? (
        <EmptyState
          icon={Webhook}
          title={!w ? "This workflow is gone" : no ? "Not for you to see" : "No webhook"}
          body={!w ? "The running version does not have it. Or you may not see its environment." : no || "The running version has none. It is set in the code of the workflow, with on: { webhook: … }."}
          action={
            <Button size="sm" onClick={onClose}>
              Show the workflows
            </Button>
          }
        />
      ) : q.data && w ? (
        <Body w={w} v={q.data} ui={ui} />
      ) : q.isError || (!all && o.isError) ? (
        <Problem error={q.error ?? o.error} onRetry={() => (q.isError ? q.refetch() : o.refetch())} />
      ) : (
        <div className="flex flex-col gap-3" aria-busy aria-label="Loading the webhook">
          <Skeleton className="h-8" />
          <Skeleton className="h-8" />
          <Skeleton className="h-9" />
        </div>
      )}
    </Sheet>
  );
}

const field = "flex h-8 min-w-0 items-center gap-1 rounded-sm bg-bg/60 pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]";
const DOTS = "•".repeat(24);

function Body({ w, v, ui }: { w: Workflow; v: WorkflowWebhook; ui: FlowUi }) {
  const now = useClock(5000);
  // Shown for the secret it was read for, and no other.
  const [seen, setSeen] = useState<{ at?: string; secret: string }>();
  const shown = seen && seen.at === v.secretAt ? seen.secret : undefined;
  const read = async () => {
    try {
      setSeen({ at: v.secretAt, secret: await ops.hookSecret(w) });
    } catch (e) {
      toast({ title: "Couldn't show the secret", description: errText(e), tone: "danger" });
    }
  };
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col gap-2">
        <div className="grid grid-cols-[max-content_minmax(0,1fr)] items-center gap-x-3 gap-y-2 text-xs text-fg-muted">
          <span>Address</span>
          <div className={field}>
            <code className="min-w-0 flex-1 truncate font-mono text-2xs leading-5 text-fg select-all" title={v.address}>
              {v.address}
            </code>
            <CopyButton text={v.address} what="the address" />
            <MoreButton name="the webhook" entries={() => hookMenu(w, ui, true)} className="size-6" />
          </div>
          {v.check !== "open" && (
            <>
              <span>Secret</span>
              {v.secret ? (
                <div className={field}>
                  <code className={cn("min-w-0 flex-1 truncate font-mono text-2xs leading-5", shown ? "text-fg select-all" : "text-fg-subtle")}>{shown ?? <span aria-label="Hidden">{DOTS}</span>}</code>
                  <Button size="xs" variant="ghost" className="h-6" onClick={() => (shown ? setSeen(undefined) : read())}>
                    {shown ? "Hide" : "Show"}
                  </Button>
                  <CopyButton text={() => (shown ? Promise.resolve(shown) : ops.hookSecret(w))} what="the secret" />
                </div>
              ) : (
                <Button size="sm" icon={KeyRound} className="h-8 w-max" onClick={() => ui.askSecret(w)}>
                  Set the secret…
                </Button>
              )}
            </>
          )}
        </div>
        <p className="text-xs text-pretty text-fg-subtle">
          {HOOK[v.check].how}
          {v.prevUntil && ` The secret before this one works until ${new Date(v.prevUntil).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}.`}
        </p>
        {v.check === "open" && (
          <Note tone="warn">
            Anyone with this address can start it. Say in its code how calls are checked, like <span className="font-mono text-fg">webhook: "secret"</span>, and deploy.
          </Note>
        )}
        {v.check !== "open" && !v.secret && <Note tone="warn">Every call is refused until the secret is here.</Note>}
        {!v.reachable && (
          <Note tone="warn">
            <SettingText text="Nobody on the internet can reach this address. Give Kild a public one with server.public_url." />
          </Note>
        )}
      </div>
      <section aria-label="Last calls" className="flex flex-col gap-1">
        <div className="flex h-7 items-center justify-between">
          <h3 className="text-xs font-medium text-fg-muted">Last calls</h3>
          <Button size="xs" icon={Send} onClick={() => ui.askTest(w)}>
            Send a test…
          </Button>
        </div>
        {v.calls.length ? (
          <ul className="-mx-2">
            <AnimatePresence initial={false} mode="popLayout">
              {v.calls.map((c, i) => (
                // A call has no id. Two in the same millisecond are told apart by their place from the end, and those
                // that were refused for one reason are one row, which moves up.
                <CallRow key={c.times ? `${c.status} ${c.reason}` : `${c.at} ${v.calls.slice(i + 1).filter((x) => x.at === c.at).length}`} c={c} now={now} ui={ui} />
              ))}
            </AnimatePresence>
          </ul>
        ) : (
          <p className="py-8 text-center text-xs text-fg-subtle">None since Kild was started</p>
        )}
      </section>
    </div>
  );
}

function CallRow({ c, now, ui }: { c: WorkflowWebhookCall; now: number; ui: FlowUi }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const open = c.run ? () => ui.open(c.run!) : undefined;
  const menu: MenuEntry[] = [
    { kind: "item", label: "Open its run", icon: Webhook, shortcut: ["enter"], disabled: !open && "It started none", onSelect: () => open?.() },
    ...(c.run ? [{ kind: "item" as const, label: "Copy the run's id", icon: KeyRound, onSelect: () => void ops.copy(c.run!, "the id") }] : []),
    ...(c.reason ? [{ kind: "item" as const, label: "Copy the reason", icon: KeyRound, onSelect: () => void ops.copy(c.reason!, "the reason") }] : []),
  ];
  return (
    // The whole row opens its run; the button in it is the way for the keyboard.
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-noninteractive-element-interactions
    <motion.li
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.98 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, transition: { duration: 0.14 } }}
      transition={spring}
      onClick={open}
      onContextMenu={(e) => openContextMenu(e, () => menu)}
      className={cn("grid cursor-default grid-cols-[6px_minmax(0,1fr)_auto] items-center gap-x-2.5 rounded-sm px-2 py-1.5 text-xs transition-colors duration-[calc(120ms*var(--k-dur,1))]", open && "hover:bg-tint/[0.04]")}
    >
      <span aria-hidden className={cn("size-1.5 rounded-full", c.status < 300 ? "bg-live" : c.status === 429 || c.status === 503 ? "bg-warning" : "bg-danger")} />
      <span className="flex min-w-0 items-center gap-2">
        {open ? (
          <button type="button" onClick={(e) => (e.stopPropagation(), open())} className="min-w-0 truncate rounded-xs text-fg outline-none k-ring">
            {callText(c)}
          </button>
        ) : (
          <span className="min-w-0 truncate text-fg">{callText(c)}</span>
        )}
        {c.test && <span className="shrink-0 text-2xs text-fg-subtle">Test</span>}
        {(c.times ?? 1) > 1 && (
          <span className="tabular shrink-0 text-2xs text-fg-subtle" title={`${c.times!.toLocaleString()} calls were refused for this reason`}>
            ×{c.times!.toLocaleString()}
          </span>
        )}
      </span>
      <span className="tabular flex gap-3 text-2xs text-fg-subtle">
        <span>{c.status}</span>
        <span className="w-12 text-right">{bytes(c.bytes)}</span>
        <span className="w-14 text-right" title={new Date(c.at).toLocaleString()}>
          {ago(c.at, now)}
        </span>
      </span>
      {c.reason && c.status !== 200 && (
        <span className="col-span-2 col-start-2 text-2xs text-pretty text-fg-subtle">
          <SettingText text={c.reason} />
        </span>
      )}
    </motion.li>
  );
}
