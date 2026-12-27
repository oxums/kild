// Change requests on a protected environment (GitHub's required reviewers;
// a merge request for infrastructure). Authors stage changes and ask; an owner
// or admin who is not the author approves (applies them) or rejects with a reason.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { Check, ChevronRight, GitPullRequestArrow, Rocket, Send, Undo2, UserRound, X } from "lucide-react";
import { useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { qk, sessionQuery, useChangeset, useProjects } from "@/api/queries";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { cn } from "@/lib/cn";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Input, Textarea } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { envsApi, requestsKey, type ChangeRequest, type Person, type RequestState } from "./api";
import { DiffRow, ErrorNote } from "./parts";

const stateChip: Record<RequestState, { label: string; cls: string }> = {
  open: { label: "Waiting", cls: "bg-warning/15 text-warning" },
  approved: { label: "Approved", cls: "bg-live/15 text-live" },
  rejected: { label: "Rejected", cls: "bg-danger/15 text-danger" },
  withdrawn: { label: "Withdrawn", cls: "bg-tint/[0.07] text-fg-muted" },
  expired: { label: "Lapsed", cls: "bg-tint/[0.07] text-fg-muted" },
};

/** "in 5m", "in 3h", "in 2d": when an open deploy approval lapses. */
const lapsesIn = (iso: string) => {
  const m = Math.max(0, Math.round((Date.parse(iso) - Date.now()) / 60000));
  return m < 60 ? `in ${m}m` : m < 2880 ? `in ${Math.round(m / 60)}h` : `in ${Math.round(m / 1440)}d`;
};

export function RequestsSheet({ envId, ask, open, onClose }: { envId: string; ask?: { deploy: boolean }; open: boolean; onClose: () => void }) {
  const { data: projects } = useProjects();
  const env = projects?.environments.find((e) => e.id === envId);
  const q = useQuery({ queryKey: requestsKey(envId), queryFn: () => envsApi.requests(envId), enabled: open });
  const me = useQuery(sessionQuery).data?.user.id;
  const draft = useChangeset(envId);
  const list = q.data ?? [];
  // By the draft, not the author: a request Terraform opened for me does not hold back my own draft.
  const mineOpen = list.find((r) => r.state === "open" && !!draft && r.changesetId === draft.id);
  const canAsk = !!draft?.changes.length && !mineOpen;
  const openCount = list.filter((r) => r.state === "open").length;

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Change requests · ${env?.name ?? "environment"}`}
      description={openCount ? `${openCount} waiting${list.some((r) => r.approvalOff) ? "" : " for approval"}` : "Changes to this environment need an approval before they apply."}
    >
      <div className="flex flex-col gap-4">
        {(canAsk || ask) && !mineOpen && <AskForm key={envId} envId={envId} changes={draft?.changes.length ?? 0} deploy={ask?.deploy ?? true} />}
        {q.isPending ? (
          <div className="flex flex-col gap-2">
            {[0, 1].map((i) => (
              <Skeleton key={i} className="h-16 w-full" />
            ))}
          </div>
        ) : q.error ? (
          <ErrorNote text={errorText(q.error)} />
        ) : list.length === 0 ? (
          <EmptyState icon={GitPullRequestArrow} title="No change requests yet" body="Stage changes here, then Review › Apply asks for approval instead of applying." />
        ) : (
          <ul className="flex flex-col gap-1.5">
            {list.map((r) => (
              <Row key={r.id} r={r} me={me} />
            ))}
          </ul>
        )}
      </div>
    </Sheet>
  );
}

function AskForm({ envId, changes, deploy: initialDeploy }: { envId: string; changes: number; deploy: boolean }) {
  const [message, setMessage] = useState("");
  const [deploy, setDeploy] = useState(initialDeploy);
  const [error, setError] = useState<string | null>(null);
  const ref = useRef<HTMLTextAreaElement>(null);
  const qc = useQueryClient();
  const send = async () => {
    setError(null);
    try {
      const r = await envsApi.ask(envId, message.trim(), deploy);
      qc.setQueryData<ChangeRequest[]>(requestsKey(envId), (l) => [r, ...(l ?? []).filter((x) => x.id !== r.id)]);
      toast({ title: "Asked for approval", description: "Owners and admins of the project see it here. Your staged changes stay in your draft until then.", tone: "success" });
    } catch (e) {
      setError(errorText(e));
    }
  };
  return (
    <form
      className="k-rise flex flex-col gap-2 rounded-lg bg-surface-2/60 p-3"
      onSubmit={(e) => {
        e.preventDefault();
        void send();
      }}
    >
      <div className="text-[13px] text-fg">
        Ask for approval of your {changes} staged {changes === 1 ? "change" : "changes"}
      </div>
      <Textarea
        ref={ref}
        value={message}
        maxLength={2000}
        placeholder="What does it change, and why? (optional)"
        onChange={(e) => setMessage(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) void send();
        }}
      />
      <div className="flex items-center gap-2">
        <label htmlFor="ask-deploy" className="flex items-center gap-2 text-xs text-fg-muted">
          <Switch id="ask-deploy" checked={deploy} onCheckedChange={setDeploy} aria-label="Deploy once approved" />
          Deploy once approved
        </label>
        <Button type="button" variant="primary" size="sm" icon={Send} className="ml-auto" disabled={!changes} onClick={send}>
          Ask for approval
        </Button>
      </div>
      <ErrorNote text={error} />
    </form>
  );
}

function Face({ a }: { a?: Person }) {
  return (
    <span aria-hidden className="grid size-6 shrink-0 place-items-center overflow-hidden rounded-full bg-fg-subtle text-[10px] font-semibold text-bg" style={a?.color ? { background: a.color } : undefined}>
      {a?.avatarUrl ? <img src={a.avatarUrl} alt="" width={24} height={24} className="size-6 object-cover" /> : a?.initials || <UserRound size={12} />}
    </span>
  );
}

function Row({ r, me }: { r: ChangeRequest; me?: string }) {
  const [expanded, setExpanded] = useState(false);
  const [rejecting, setRejecting] = useState(false);
  const [reason, setReason] = useState("");
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const detail = useQuery({ queryKey: ["change-request", r.id, r.updatedAt], queryFn: () => envsApi.request(r.id), enabled: expanded && r.state === "open" });
  const isOpen = r.state === "open";
  const mine = r.authorId === me;
  const off = isOpen && !!r.approvalOff;
  const isDeploy = r.kind === "deploy";
  const need = Math.max(1, r.required ?? 1);
  const have = r.approvals?.length ?? 0;
  const put = (x: ChangeRequest) => qc.setQueryData<ChangeRequest[]>(requestsKey(r.environmentId), (l) => l?.map((y) => (y.id === x.id ? { ...y, ...x } : y)));

  const approve = async () => {
    // Its author can go on editing, so an approval is for what was looked at here, or else for what is there now.
    let seen = detail.data;
    if (!seen) {
      try {
        seen = await envsApi.request(r.id);
      } catch (e) {
        toast({ title: "Couldn't approve", description: errorText(e), tone: "danger" });
        return;
      }
    }
    const changes = seen?.changes ?? r.changes;
    const ok = await confirm(
      isDeploy
        ? {
            title: `Approve ${r.author?.name ?? "this"}'s deploy?`,
            body: `${seen.services?.length ? `It starts ${seen.services.join(", ")}. ` : ""}${have + 1 < need ? `Your approval counts; it needs ${need - have - 1} more before anything starts.` : "The waiting deployments start now."}`,
            confirmLabel: "Approve deploy",
          }
        : {
            title: `${off ? "Apply" : "Approve"} ${r.author?.name ?? "this"}'s ${changes} ${changes === 1 ? "change" : "changes"}?`,
            body: r.deploy ? "They apply as a new revision and what changed deploys now." : "They apply as a new revision. Nothing deploys until someone deploys it.",
            confirmLabel: off ? (r.deploy ? "Apply and deploy" : "Apply") : r.deploy ? "Approve and deploy" : "Approve and apply",
          },
    );
    if (!ok) return;
    const send = async (sure: boolean): Promise<void> => {
      try {
        put(await envsApi.approve(r.id, seen?.version, sure));
        void qc.invalidateQueries({ queryKey: qk.env(r.environmentId) });
        toast({ title: off ? "Applied" : "Approved", tone: "success" });
      } catch (e) {
        const p = e instanceof ApiError ? e : undefined;
        if (p?.code === "confirmation_required" && !sure) {
          if (await confirm({ title: "It deletes services", body: `${p.detail ?? ""} Their deployments stop and attached data is gone for good.`, confirmLabel: off ? "Apply anyway" : "Approve anyway", danger: true })) await send(true);
          return;
        }
        if (p?.code === "request_changed") { // show what is there now
          void qc.invalidateQueries({ queryKey: requestsKey(r.environmentId) });
          void detail.refetch();
          setExpanded(true);
        }
        toast({ title: "Couldn't approve", description: errorText(e), tone: "danger" });
      }
    };
    await send(false);
  };
  const reject = async () => {
    try {
      put(await envsApi.reject(r.id, reason.trim()));
      setRejecting(false);
    } catch (e) {
      toast({ title: "Couldn't reject", description: errorText(e), tone: "danger" });
    }
  };
  const withdraw = async () => {
    try {
      await envsApi.withdraw(r.id);
      put({ ...r, state: "withdrawn" });
    } catch (e) {
      toast({ title: "Couldn't withdraw", description: errorText(e), tone: "danger" });
    }
  };

  const menu = useContextMenu(() => [
    { kind: "item", label: off ? "Apply…" : "Approve…", icon: Check, disabled: !isOpen ? "Already decided" : !r.canDecide ? (off ? "You can't change this environment" : mine ? "You can't approve your own request" : "Only owners and admins approve") : false, onSelect: () => void approve() },
    { kind: "item", label: "Reject…", icon: X, disabled: !isOpen ? "Already decided" : off ? "It needs no approval any more" : !r.canDecide ? "Only owners and admins reject" : false, onSelect: () => setRejecting(true) },
    { kind: "separator" },
    { kind: "item", label: expanded ? "Hide changes" : "Show changes", icon: ChevronRight, disabled: isDeploy ? "A deploy approval has no staged changes" : isOpen ? false : "Only open requests show their changes", onSelect: () => setExpanded(!expanded) },
    { kind: "item", label: "Withdraw", icon: Undo2, danger: true, disabled: !isOpen ? "Already decided" : !mine ? "Only its author can withdraw it" : false, onSelect: () => void withdraw() },
  ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; every entry has a button
    <li onContextMenu={menu} className="rounded-lg bg-surface-2/50 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-start gap-3 px-3 py-2.5">
        <Face a={r.author} />
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2 text-[13px]">
            <span className="truncate text-fg">{r.author?.name ?? "Someone"}</span>
            <span className={cn("shrink-0 rounded-full px-1.5 text-2xs leading-4 font-medium", stateChip[r.state].cls)}>{off ? "Not applied" : stateChip[r.state].label}</span>
            <span className="ml-auto shrink-0 text-2xs text-fg-subtle tabular-nums">{ago(r.createdAt)}</span>
          </div>
          {r.message && <p className="mt-0.5 text-[13px] text-pretty whitespace-pre-wrap text-fg-muted">{r.message}</p>}
          <div className="mt-1 flex items-center gap-1.5 text-2xs text-fg-subtle">
            {isDeploy ? (
              <>
                <Rocket size={10} aria-hidden /> deploy of {r.resourceIds?.length ?? 0} {r.resourceIds?.length === 1 ? "service" : "services"}
                {r.trigger ? ` · ${r.trigger}` : ""}
                {r.commitSha ? ` · ${r.commitSha.slice(0, 7)}` : ""}
                {need > 1 ? ` · ${have} of ${need} approvals` : ""}
                {isOpen && r.expiresAt ? ` · lapses ${lapsesIn(r.expiresAt)}` : ""}
              </>
            ) : (
              <>
                {r.changes} {r.changes === 1 ? "change" : "changes"}
              </>
            )}
            {r.deploy && !isDeploy && (
              <>
                {" · "}
                <Rocket size={10} aria-hidden /> {off ? "deploys once applied" : "deploys once approved"}
              </>
            )}
            {r.state === "approved" && r.revision ? ` · revision ${r.revision}` : ""}
            {r.decider && r.state !== "open" ? ` · by ${r.decider.name}` : ""}
          </div>
          {off && <p className="mt-1 text-xs text-pretty text-fg-muted">This environment needs no approval any more, so nobody is asked about this. Whoever may change the environment can apply it, and its author can withdraw it.</p>}
          {r.state === "rejected" && r.reason && <p className="mt-1 text-xs text-danger">“{r.reason}”</p>}
          {!!r.approvers?.length && (
            <div className="mt-1 flex items-center gap-1 text-2xs text-fg-subtle">
              <Check size={10} aria-hidden className="text-live" />
              {r.approvers.map((a) => a.name).join(", ")}
            </div>
          )}
          {isOpen && (
            <div className="mt-2 flex items-center gap-1.5">
              <button
                type="button"
                hidden={isDeploy}
                aria-expanded={expanded}
                onClick={() => setExpanded(!expanded)}
                className="k-ring -ml-1 inline-flex h-7 items-center gap-1 rounded-sm px-1.5 text-xs text-fg-muted transition-[background-color,scale] duration-150 ease-out hover:bg-surface-3 hover:text-fg active:scale-[0.97]"
              >
                <ChevronRight size={13} aria-hidden className={cn("transition-transform duration-200 ease-out", expanded && "rotate-90")} />
                Changes
              </button>
              <span className="ml-auto" />
              {mine && (
                <Button size="sm" variant="ghost" onClick={withdraw}>
                  Withdraw
                </Button>
              )}
              {r.canDecide && (
                <>
                  {!off && (
                    <Button size="sm" variant="secondary" icon={X} onClick={() => setRejecting(!rejecting)}>
                      Reject
                    </Button>
                  )}
                  <Button size="sm" variant="primary" icon={Check} onClick={approve}>
                    {off ? "Apply" : "Approve"}
                  </Button>
                </>
              )}
            </div>
          )}
        </div>
      </div>
      <AnimatePresence initial={false}>
        {rejecting && isOpen && (
          <motion.form
            key="reject"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={reduce ? { duration: 0 } : spring}
            className="overflow-hidden"
            onSubmit={(e) => {
              e.preventDefault();
              void reject();
            }}
          >
            <div className="flex items-center gap-2 border-t border-line px-3 py-2">
              <Input
                // oxlint-disable-next-line jsx-a11y/no-autofocus -- opened on purpose by Reject
                autoFocus
                value={reason}
                maxLength={500}
                placeholder="Why? The author sees this (optional)"
                aria-label="Reason for rejecting"
                onChange={(e) => setReason(e.target.value)}
                onKeyDown={(e) => e.key === "Escape" && (e.stopPropagation(), setRejecting(false))}
                className="flex-1"
              />
              <Button type="button" size="sm" variant="danger" onClick={reject}>
                Reject
              </Button>
            </div>
          </motion.form>
        )}
      </AnimatePresence>
      <AnimatePresence initial={false}>
        {expanded && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={reduce ? { duration: 0 } : spring} className="overflow-hidden">
            <div className="border-t border-line px-2 py-1.5">
              {detail.isPending ? <Skeleton className="h-9 w-full" /> : detail.error ? <ErrorNote text={errorText(detail.error)} /> : (detail.data?.diff?.resources ?? []).map((d) => <DiffRow key={d.id} d={d} />)}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </li>
  );
}
