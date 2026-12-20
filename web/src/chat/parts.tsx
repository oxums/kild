// Small pieces shared by the chat screens: the platform mark, a value with a
// copy button, the inline test result that springs open, and the queries.
import { useQuery } from "@tanstack/react-query";
import { CircleCheck, CircleX, FlaskConical, MessagesSquare, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { sessionQuery } from "@/api/queries";
import { NodeIcon } from "@/canvas/NodeIcon";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/screens/doctor-parts";
import { componentsQuery } from "@/settings/components-card";
import { SettingText } from "@/settings/SettingLink";
import { chatApi, chatKey, type ChatTestResult } from "./api";
import { platformLabel, platformOf } from "./logic";

/** Discord and Slack as their SVGL logos (as notify's channel icons), a flask for the fake, a bubble otherwise. */
export function PlatformIcon({ platform, size = 15, className }: { platform: string; size?: number; className?: string }) {
  if (platform === "discord" || platform === "slack") return <NodeIcon icon={{ kind: "svgl", value: platform }} name={platformLabel(platform)} size={size} className={className} />;
  const I = platform === "fake" ? FlaskConical : MessagesSquare;
  return <I size={size} strokeWidth={1.8} className={cn("shrink-0 text-fg-muted", className)} aria-hidden />;
}

/** A value to paste elsewhere: mono, selectable whole, with a copy button that morphs to a check. */
export function CopyField({ label, value }: { label: string; value: string }) {
  return (
    <div className="flex min-w-0 items-center gap-1 rounded-sm bg-bg/60 py-1 pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <code className="min-w-0 flex-1 truncate font-mono text-2xs leading-5 text-fg select-all" title={value}>
        {value}
      </code>
      <CopyButton text={value} label={`Copy ${label.toLowerCase()}`} />
    </div>
  );
}

/** A test's outcome under the row that ran it: springs open, stays until dismissed or the next test. */
export function TestResultNote({ result, onDismiss, className }: { result: ChatTestResult | null; onDismiss: () => void; className?: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {result && (
        <motion.div
          key={result.message}
          initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
          transition={spring}
          className="overflow-hidden"
        >
          <div
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a live region around rich content
            role="status"
            className={cn(
              "flex gap-2 rounded-md px-3 py-2 text-xs",
              result.ok ? "bg-live/[0.08] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-live)_25%,transparent)]" : "bg-danger/[0.09] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]",
              className,
            )}
          >
            {result.ok ? <CircleCheck size={14} className="mt-px shrink-0 text-live" /> : <CircleX size={14} className="mt-px shrink-0 text-danger" />}
            <div className="min-w-0 flex-1 text-pretty text-fg">
              <SettingText text={result.message} />
              {(result.botName || result.teamName) && (
                <div className="mt-0.5 text-2xs text-fg-subtle">
                  {[result.botName && `Bot ${result.botName}`, result.teamName && `in ${result.teamName}`, result.messageId && `message ${result.messageId}`].filter(Boolean).join(" · ")}
                </div>
              )}
            </div>
            <button type="button" aria-label="Dismiss" onClick={onDismiss} className="grid size-5 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none k-ring hover:text-fg">
              <X size={12} />
            </button>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** A refused test reads like a failed one: what happened and the fix. */
export function failedTest(err: unknown): ChatTestResult {
  const e = err as { message?: string; detail?: string };
  return { ok: false, message: e.detail ? `${e.message ?? "The test failed"}. ${e.detail}` : (e.message ?? String(err)) };
}

// ---------------------------------------------------------------- queries

export const overviewQuery = { queryKey: chatKey.overview, queryFn: () => chatApi.overview(), retry: false } as const;

export function useIsAdmin() {
  const role = useQuery(sessionQuery).data?.user.role;
  return role === "owner" || role === "admin";
}

export interface ChatBot {
  id: string;
  name: string;
  platform: string;
}

/**
 * The chat bots to pick from: GET /v1/chat lists them for admins; the
 * components list has them for everyone who can read it. Either is enough.
 */
export function useChatBots(): { bots: ChatBot[]; pending: boolean } {
  const ov = useQuery(overviewQuery);
  const comps = useQuery(componentsQuery);
  const bots = new Map<string, ChatBot>();
  for (const c of comps.data ?? []) if (c.kind === "chat") bots.set(c.id, { id: c.id, name: c.name, platform: platformOf(c.component) });
  for (const i of ov.data?.instances ?? []) bots.set(i.id, { id: i.id, name: i.name, platform: i.platform || platformOf(i.component) });
  return { bots: [...bots.values()], pending: ov.isPending && comps.isPending };
}
