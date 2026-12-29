// Cards the assistant's tool calls leave in an answer (D158, D159):
// - an approval card for an action in a protected environment (and for
//   starting a coding task): the exact action, why it asks, a countdown, and
//   Approve / Decline; the click runs it once with your own permissions.
//   Pattern: Railway's agent approval cards ("covers the exact arguments,
//   works once, and expires"), Cloudflare Agent Lee ("no action is taken
//   until you select Confirm").
// - a note the assistant suggests remembering, saved only on Save.
// - a web search's sources.
// Context menus carry the same actions as the buttons.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowUpRight, BookmarkPlus, Check, Copy, Globe, ShieldAlert, ShieldCheck, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import * as sdk from "@/gen/api/sdk.gen";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { confirmRefused } from "@/peers/signin/again";
import { copy } from "@/sandboxes/actions";
import { errText, o } from "@/traces/http";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { toast } from "@/ui/toast";
import { assistantApi, type AssistantApproval } from "./api";
import { appendNote, approvalOf, codingTaskOf, noteOf, preview, webSearchOf, type ToolUI } from "./logic";
import { send } from "./store";

const card = "mt-1 rounded-[12px] border border-line bg-canvas p-2.5 text-[12.5px]";

/** mm:ss left until t, ticking every second ("" once past). */
function useCountdown(until: string | undefined): string {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!until) return;
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [until]);
  const left = until ? Date.parse(until) - now : 0;
  if (left <= 0) return "";
  const s = Math.ceil(left / 1000);
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

const stateText: Record<string, string> = {
  done: "Done",
  failed: "Failed",
  denied: "Declined: nothing ran",
  expired: "Expired: nothing ran. Ask the assistant again.",
  running: "Running…",
};

function ApprovalCard({ id, where }: { id: string; where: { environmentId?: string; projectId?: string } }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const spring = useSpring("bouncy");
  const key = ["assistant", "approval", id];
  const q = useQuery({ queryKey: key, queryFn: () => assistantApi.approval(id) });
  const [busy, setBusy] = useState<"approve" | "deny" | null>(null);
  const a = q.data;
  const left = useCountdown(a?.state === "pending" ? a.expiresAt : undefined);
  const state = a?.state === "pending" && a.expiresAt && !left ? "expired" : (a?.state ?? "pending");
  const decide = async (approve: boolean) => {
    const name = a?.operation === "delete-project" || a?.operation === "delete-environment" ? (a.input as { confirm?: string } | null)?.confirm : undefined;
    if (approve && name && !(await confirm({ title: `${a!.title}?`, body: a!.detail, confirmLabel: "Delete", danger: true, typeToConfirm: name }))) return;
    setBusy(approve ? "approve" : "deny");
    qc.setQueryData<AssistantApproval>(key, (x) => (x && approve ? { ...x, state: "running" } : x));
    try {
      const done = await assistantApi.decide(id, approve);
      qc.setQueryData(key, done);
      confirmRefused(done.result);
    } catch (e) {
      void qc.invalidateQueries({ queryKey: key });
      toast({ tone: "danger", title: approve ? "Couldn't run it" : "Couldn't decline it", description: errText(e) });
    } finally {
      setBusy(null);
    }
  };
  const task = a?.operation === "create-coding-task" && state === "done" ? codingTaskOf(a.result) : null;
  const openTask = () => {
    if (task && a?.projectId && a.environmentId) void navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: a.projectId, envId: a.environmentId }, search: { task: task.id } });
  };
  const pending = state === "pending";
  const menu = useContextMenu(() => [
    { kind: "item", label: "Approve", icon: ShieldCheck, disabled: pending ? false : "Not waiting for approval", onSelect: () => void decide(true) },
    { kind: "item", label: "Decline", icon: X, disabled: pending ? false : "Not waiting for approval", onSelect: () => void decide(false) },
    { kind: "separator" },
    { kind: "item", label: "Copy details", icon: Copy, disabled: a?.detail ? false : "Nothing to copy", onSelect: () => copy(a?.detail ?? "", "Details") },
    { kind: "item", label: "Copy result", icon: Copy, disabled: a?.result ? false : "No result yet", onSelect: () => copy(a?.result ?? "", "Result") },
  ]);
  if (!a) return <div className={cn(card, "h-[92px] animate-pulse")} aria-busy />; // same height as the card, so nothing jumps
  return (
    <motion.article layout="position" initial={{ opacity: 0, y: 6, scale: 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} transition={spring} onContextMenu={menu}
      className={cn(card, pending && a.production && "border-warning/40")} aria-label={`Approval: ${a.title}`}>
      <div className="flex items-start gap-2">
        <ShieldAlert size={15} aria-hidden className={cn("mt-px shrink-0", a.production ? "text-warning" : "text-fg-subtle")} />
        <div className="min-w-0 flex-1">
          <div className="flex items-start gap-1.5">
            <span className="min-w-0 font-medium wrap-anywhere text-fg">{a.title}</span>
            {a.environmentName && (
              <span className={cn("shrink-0 rounded-full px-1.5 text-[10px] leading-4 font-medium", a.production ? "bg-warning/15 text-warning" : "bg-tint/[0.06] text-fg-muted")}>
                {a.environmentName}
              </span>
            )}
          </div>
          {a.detail && <pre className="mt-1 max-h-40 overflow-auto rounded-sm bg-surface-3 px-1.5 py-1 font-mono text-[11px] whitespace-pre-wrap text-fg">{a.detail}</pre>}
          <p className="mt-1 text-[11.5px] text-fg-subtle">{a.reason} It runs once, as you.</p>
        </div>
      </div>
      <AnimatePresence mode="popLayout" initial={false}>
        <motion.div key={state} initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: -4 }} transition={spring} className="mt-2 flex min-h-7 items-center gap-1.5">
          {pending ? (
            <>
              <Button size="sm" variant="primary" icon={ShieldCheck} pending={busy === "approve"} disabled={!!busy} onClick={() => void decide(true)}>
                Approve
              </Button>
              <Button size="sm" variant="ghost" icon={X} pending={busy === "deny"} disabled={!!busy} onClick={() => void decide(false)}>
                Decline
              </Button>
              <span className="ml-auto font-mono text-[11px] text-fg-subtle tabular-nums" title="assistant.approvals.ttl">
                {left}
              </span>
            </>
          ) : (
            <>
              <span className={cn("flex min-w-0 items-center gap-1.5", state === "done" ? "text-live" : state === "failed" ? "text-crashed" : "text-fg-subtle")}>
                {state === "done" ? <Check size={13} /> : state === "running" ? null : <X size={13} />}
                <span className="truncate">{stateText[state] ?? state}</span>
                {state === "failed" && a.result && <span className="truncate text-fg-muted">{preview(a.result, 120)}</span>}
              </span>
              {task && (
                <Button size="xs" variant="ghost" icon={ArrowUpRight} onClick={openTask}>
                  Open coding task
                </Button>
              )}
              {(state === "done" || state === "failed" || state === "denied") && (
                <Button size="xs" variant="ghost" className="ml-auto" onClick={() => void send(state === "denied" ? "I declined it." : "I approved it. Continue.", where, [])}>
                  Tell the assistant
                </Button>
              )}
            </>
          )}
        </motion.div>
      </AnimatePresence>
    </motion.article>
  );
}

/** Approval cards for the calls that asked for one. */
export function ApprovalCards({ tools, where }: { tools: readonly ToolUI[]; where: { environmentId?: string; projectId?: string } }) {
  return tools.flatMap((t) => {
    const p = approvalOf(t);
    return p ? [<ApprovalCard key={p.approvalId} id={p.approvalId} where={where} />] : [];
  });
}

function NoteCard({ scope, note, projectId }: { scope: "project" | "personal"; note: string; projectId?: string }) {
  const spring = useSpring("bouncy");
  const [state, setState] = useState<"idle" | "saving" | "saved" | "dismissed">("idle");
  const key = scope === "project" ? "assistant.memory.project" : "assistant.memory.personal";
  const where = scope === "project" ? "this project's notes" : "your notes";
  const save = async () => {
    if (scope === "project" && !projectId) return toast({ tone: "danger", title: "No project here", description: "Open the project, then click Save again." });
    setState("saving");
    try {
      const sc = scope === "project" ? "project" : "user";
      // The value in effect where it is saved (the project's, or yours), so the new line is added, not swapped in.
      const res = await sdk.listSettings({ ...o, query: { client: true, ...(scope === "project" ? { projectId } : {}) } });
      const current = String(res.data.values?.find((x) => x.key === key)?.value ?? "");
      await sdk.setSetting({ ...o, path: { scope: sc, key }, query: scope === "project" ? { id: projectId } : {}, body: { value: appendNote(current, note) } });
      setState("saved");
      toast({ tone: "success", title: "Saved to " + where, description: "Edit or remove it in Settings → AI." });
    } catch (e) {
      setState("idle");
      toast({ tone: "danger", title: "Couldn't save the note", description: `${errText(e)} Project notes need the right to change this project's settings; save it as your own note instead, or ask an admin.` });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Save", icon: BookmarkPlus, disabled: state === "idle" ? false : "Already handled", onSelect: () => void save() },
    { kind: "item", label: "Copy note", icon: Copy, onSelect: () => copy(note, "Note") },
    { kind: "item", label: "Dismiss", icon: X, disabled: state === "idle" ? false : "Already handled", onSelect: () => setState("dismissed") },
  ]);
  return (
    <AnimatePresence initial={false}>
      {state !== "dismissed" && (
        <motion.div layout="position" initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring} onContextMenu={menu}
          className={cn(card, "flex items-center gap-2 py-1.5")}>
          <BookmarkPlus size={14} aria-hidden className="shrink-0 text-fg-subtle" />
          <span className="min-w-0 flex-1 text-fg-muted">
            Remember in {where}: <span className="text-fg">{note}</span>
          </span>
          {state === "saved" ? (
            <span className="flex shrink-0 items-center gap-1 text-live"><Check size={13} /> Saved</span>
          ) : (
            <>
              <Button size="xs" variant="primary" pending={state === "saving"} onClick={() => void save()}>
                Save
              </Button>
              <Button size="xs" variant="ghost" disabled={state === "saving"} onClick={() => setState("dismissed")}>
                Dismiss
              </Button>
            </>
          )}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** Notes the assistant suggested in these calls. */
export function NoteCards({ tools, projectId }: { tools: readonly ToolUI[]; projectId?: string }) {
  return tools.flatMap((t) => {
    const n = noteOf(t);
    return n ? [<NoteCard key={t.id} scope={n.scope} note={n.note} projectId={projectId} />] : [];
  });
}

/** The sources a web search found, as links. */
export function WebSources({ t }: { t: ToolUI }) {
  const w = webSearchOf(t);
  if (!w?.sources.length) return null;
  return (
    <ul className="mt-0.5 mb-1 ml-7 flex flex-col gap-0.5 text-[12px]">
      {w.sources.map((s) => (
        <li key={s.url} className="flex min-w-0 items-center gap-1.5">
          <Globe size={11} aria-hidden className="shrink-0 text-fg-subtle" />
          <a href={s.url} target="_blank" rel="noreferrer noopener" className="truncate text-fg-muted underline-offset-2 hover:text-fg hover:underline" title={s.url}>
            {s.title}
          </a>
        </li>
      ))}
    </ul>
  );
}
