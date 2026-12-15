// Deploy gates of one environment: who approves deploys, freeze and deploy
// windows, break glass, scheduled changes and what waits right now.
// Approvals follow GitHub's environment protection rules (required reviewers,
// prevent self-review, admin bypass): https://docs.github.com/actions/reference/deployments-and-environments
// Windows follow Argo CD sync windows (cron + duration + zone, deny beats allow):
// https://argo-cd.readthedocs.io/en/stable/user-guide/sync_windows/ and GitLab
// deploy freezes (one-off freeze periods): https://docs.gitlab.com/api/freeze_periods
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import {
  CalendarClock,
  CircleCheck,
  Clock,
  Copy,
  GitPullRequestArrow,
  MessageSquare,
  Pencil,
  Plus,
  Power,
  Siren,
  Snowflake,
  Trash2,
  X,
} from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { useEnvironmentView, useProjects } from "@/api/queries";
import { setEnvsUi } from "@/envs/store";
import { ErrorNote } from "@/envs/parts";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { sources } from "@/sources/api";
import { AccessPrompt } from "@/sources/AccessPrompt";
import { putAccess, seenAccess, useAccessLive } from "@/sources/queries";
import { useDebounced } from "@/templates/queries";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import {
  DEFAULT_TRIGGERS,
  gatesApi,
  gatesKey,
  TRIGGERS,
  type GatesView,
  type Policy,
  type Schedule,
  type Trigger,
  type WaitingDeployment,
  type Window,
  type WindowPreview,
} from "./api";
import { setGatesUi } from "./store";
import { fromZoned, localZone, toZoned, when } from "./time";

const ZONES: readonly string[] = (() => {
  try {
    return [
      "UTC",
      ...Intl.supportedValuesOf("timeZone").filter((z) => z !== "UTC"),
    ];
  } catch {
    return ["UTC"];
  }
})();

const APPROVER_ROLES = [
  { id: "owner", label: "Owners" },
  { id: "admin", label: "Admins" },
  { id: "editor", label: "Editors" },
  { id: "deployer", label: "Deployers" },
];

const EXPIRY = [
  { value: "0", label: "Server default", hint: "gates.approval.expiry" },
  { value: "60", label: "1 hour" },
  { value: "480", label: "8 hours" },
  { value: "1440", label: "1 day" },
  { value: "4320", label: "3 days" },
  { value: "10080", label: "1 week" },
];

const card = "rounded-lg bg-surface-2/50 shadow-[0_0_0_1px_var(--color-line)]";
const same = (a: unknown, b: unknown) =>
  JSON.stringify(a ?? null) === JSON.stringify(b ?? null);
const isConfirm = (e: unknown) =>
  e instanceof ApiError &&
  (e.code === "confirmation_required" || e.status === 428);

interface Draft {
  policy: Policy;
  ws: Window[];
}

export function GatesSheet({
  envId,
  focus,
  open,
  onClose,
}: {
  envId: string;
  focus?: "windows" | "approvals" | "waiting";
  open: boolean;
  onClose: () => void;
}) {
  const q = useQuery({
    queryKey: gatesKey(envId),
    queryFn: () => gatesApi.get(envId),
    enabled: open,
  });
  const { data: projects } = useProjects();
  const env = projects?.environments.find((e) => e.id === envId);
  const qc = useQueryClient();
  const [draft, setDraft] = useState<Draft | null>(null);
  const v = q.data;
  const base: Draft | null = v
    ? { policy: v.policy, ws: v.workspaceWindows }
    : null;
  // A draft equal to the server's is no draft: later server changes show through.
  const dirty = !!draft && !same(draft, base);
  const cur = dirty ? draft : base;
  const set = (p: Partial<Policy>) =>
    cur && setDraft({ ...cur, policy: { ...cur.policy, ...p } });
  const setWs = (ws: Window[]) => cur && setDraft({ ...cur, ws });

  useEffect(() => {
    if (!open || !focus || !v) return;
    document
      .getElementById(`gates-${focus}`)
      ?.scrollIntoView({ block: "start", behavior: "smooth" });
  }, [open, focus, v]);

  const save = async () => {
    if (!cur || !v || !base) return;
    const run = async <T,>(
      f: (confirmWeaken: boolean) => Promise<T>,
    ): Promise<T | null> => {
      try {
        return await f(false);
      } catch (e) {
        if (!isConfirm(e)) throw e;
        const ok = await confirm({
          title: "Loosen the deploy gates?",
          body: `${(e as ApiError).detail ?? ""} Deploys that would have waited go through.`,
          confirmLabel: "Save anyway",
          danger: true,
        });
        return ok ? f(true) : null;
      }
    };
    try {
      let next: GatesView | null = v;
      if (!same(cur.ws, base.ws)) {
        const r = await run((c) =>
          gatesApi.putWorkspaceWindows(v.workspaceId, cur.ws, c),
        );
        if (!r) return;
        next = { ...next, workspaceWindows: r.windows };
      }
      if (!same(cur.policy, base.policy)) {
        const r = await run((c) => gatesApi.put(envId, cur.policy, c));
        if (!r) return;
        next = r;
      }
      qc.setQueryData(gatesKey(envId), next);
      setDraft(null);
      toast({
        title: "Deploy gates saved",
        description: "Waiting deployments were checked against the new rules.",
        tone: "success",
      });
    } catch (e) {
      toast({
        title: "Couldn't save the deploy gates",
        description: errorText(e),
        tone: "danger",
      });
    }
  };

  const ro = !v?.canManage;
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Deploy gates · ${env?.name ?? "environment"}`}
      description="Approvals, freeze windows and scheduled changes. Every deploy path asks these before it starts."
      footer={
        <div className="flex items-center gap-2">
          <span className="min-w-0 flex-1 truncate text-xs text-fg-subtle">
            {dirty
              ? "Unsaved changes"
              : ro
                ? "Only owners and admins change these"
                : v?.policy.updatedAt
                  ? `Saved ${ago(v.policy.updatedAt)}`
                  : "Nothing set yet"}
          </span>
          <Button
            size="sm"
            variant="ghost"
            disabled={!dirty}
            onClick={() => setDraft(null)}
          >
            Discard
          </Button>
          <Button
            size="sm"
            variant="primary"
            disabled={!dirty || ro}
            onClick={save}
          >
            Save
          </Button>
        </div>
      }
    >
      {q.isPending ? (
        <div className="flex flex-col gap-3" aria-busy>
          {[48, 120, 160, 140].map((h, i) => (
            <div key={i} style={{ height: h }}>
              <Skeleton className="size-full rounded-lg" />
            </div>
          ))}
        </div>
      ) : q.error || !v || !cur ? (
        <ErrorNote text={errorText(q.error)} />
      ) : (
        <div className="flex flex-col gap-5">
          <NowBanner v={v} />
          <Section
            id="gates-waiting"
            title="Waiting now"
            description="Deployments that hold until an approval, a window or a dependency lets them start."
          >
            <Waiting envId={envId} v={v} />
          </Section>
          <Section
            id="gates-schedules"
            title="Scheduled changes"
            description="Staged changes applied at a set time."
            action={
              <Button
                size="sm"
                variant="secondary"
                icon={CalendarClock}
                onClick={() => setGatesUi({ schedule: { envId } })}
              >
                Schedule…
              </Button>
            }
          >
            <Schedules envId={envId} list={v.schedules} />
          </Section>
          <Section
            id="gates-approvals"
            title="Approvals"
            description="Deploys wait for a second person, like GitHub's required reviewers."
          >
            <Approvals policy={cur.policy} set={set} ro={ro} />
          </Section>
          <Section
            id="gates-windows"
            title="Freeze and deploy windows"
            description="A freeze holds deploys while it is open. With deploy windows, deploys start only inside one."
          >
            <Windows
              windows={cur.policy.windows ?? []}
              onChange={(windows) => set({ windows })}
              ws={cur.ws}
              onWsChange={setWs}
              ro={ro}
              wsRo={!v.canManageWorkspace}
            />
          </Section>
          <Section
            id="gates-breakglass"
            title="Break glass"
            description="Who may start a deploy past approvals and windows, with a reason. Always audited and announced."
          >
            <RoleChips
              value={cur.policy.breakGlass?.roles ?? []}
              disabled={ro}
              onChange={(roles) =>
                set({ breakGlass: { ...cur.policy.breakGlass, roles } })
              }
            />
            <p className="mt-1.5 text-2xs text-fg-subtle">
              {(cur.policy.breakGlass?.roles?.length ?? 0) +
                (cur.policy.breakGlass?.users?.length ?? 0) ===
              0
                ? "Nobody can break glass here."
                : cur.policy.breakGlass?.users?.length
                  ? `And ${cur.policy.breakGlass.users.length} chosen ${cur.policy.breakGlass.users.length === 1 ? "person" : "people"} (set with the API).`
                  : ""}
            </p>
          </Section>
          <Section
            id="gates-github"
            title="GitHub"
            description="A check run on the commit with Approve and Reject buttons, for repositories connected through GitHub."
          >
            <GitHubSettings projectId={env?.projectId} envId={envId} v={v} />
          </Section>
        </div>
      )}
    </Sheet>
  );
}

function Section({
  id,
  title,
  description,
  action,
  children,
}: {
  id: string;
  title: string;
  description: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section id={id} className="scroll-mt-2">
      <div className="mb-2 flex items-end gap-2">
        <div className="min-w-0 flex-1">
          <h3 className="text-[13px] font-medium text-fg">{title}</h3>
          <p className="text-xs text-pretty text-fg-muted">{description}</p>
        </div>
        {action}
      </div>
      {children}
    </section>
  );
}

function NowBanner({ v }: { v: GatesView }) {
  const b = v.now.blocked;
  const Icon = b ? Snowflake : CircleCheck;
  return (
    <div
      className={cn(
        "flex items-start gap-2.5 rounded-lg px-3 py-2.5 text-[13px]",
        b ? "bg-sky-500/10 text-fg" : "bg-live/10 text-fg",
      )}
    >
      <Icon
        size={16}
        aria-hidden
        className={cn("mt-0.5 shrink-0", b ? "text-sky-500" : "text-live")}
      />
      <div className="min-w-0">
        <div className="font-medium">
          {b ? "Deploys are held now" : "Deploys can start now"}
        </div>
        <div className="text-xs text-pretty text-fg-muted">
          {b
            ? v.now.reason
            : v.policy.approval?.enabled
              ? "Approvals still apply to the triggers that need them."
              : "No window holds deploys at the moment."}
          {b && v.now.until ? ` Until ${when(v.now.until, localZone())}.` : ""}
        </div>
      </div>
    </div>
  );
}

// ---- waiting ----

function Waiting({ envId, v }: { envId: string; v: GatesView }) {
  const names = useEnvironmentView(envId).data?.resources;
  if (!v.waiting.length)
    return (
      <p className={cn(card, "px-3 py-2.5 text-xs text-fg-subtle")}>
        Nothing waits.
      </p>
    );
  return (
    <ul className="flex flex-col gap-1.5">
      {v.waiting.map((d) => (
        <WaitingRow
          key={d.id}
          envId={envId}
          d={d}
          name={names?.find((r) => r.id === d.resourceId)?.name ?? "A service"}
          canBreak={v.canBreakGlass}
        />
      ))}
    </ul>
  );
}

function WaitingRow({
  envId,
  d,
  name,
  canBreak,
}: {
  envId: string;
  d: WaitingDeployment;
  name: string;
  canBreak: boolean;
}) {
  const approval = /approv/i.test(d.message ?? "");
  const breakGlass = () =>
    setGatesUi({
      breakGlass: { envId, deploymentId: d.id, name, waitingFor: d.message },
    });
  const noBreak = canBreak
    ? false
    : "Only the people and roles under Break glass can";
  const menu = useContextMenu(() => [
    {
      kind: "item",
      label: "Approvals…",
      icon: GitPullRequestArrow,
      onSelect: () => setEnvsUi({ requests: { envId } }),
    },
    {
      kind: "item",
      label: "Break glass…",
      icon: Siren,
      danger: true,
      disabled: noBreak,
      onSelect: breakGlass,
    },
    { kind: "separator" },
    {
      kind: "item",
      label: "Copy deployment id",
      icon: Copy,
      onSelect: () => void navigator.clipboard.writeText(d.id),
    },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; every entry has a button
    <li
      onContextMenu={menu}
      className={cn(card, "k-rise flex items-start gap-3 px-3 py-2.5")}
    >
      <Clock size={15} aria-hidden className="mt-0.5 shrink-0 text-warning" />
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2 text-[13px]">
          <span className="truncate text-fg">{name}</span>
          <span className="ml-auto shrink-0 text-2xs text-fg-subtle tabular-nums">
            {ago(d.createdAt)}
          </span>
        </div>
        {d.message && (
          <p className="mt-0.5 text-xs text-pretty text-fg-muted">
            {d.message}
          </p>
        )}
        <div className="mt-2 flex items-center justify-end gap-1.5">
          {approval && (
            <Button
              size="sm"
              variant="secondary"
              icon={GitPullRequestArrow}
              onClick={() => setEnvsUi({ requests: { envId } })}
            >
              Approvals
            </Button>
          )}
          <Button
            size="sm"
            variant="ghost"
            icon={Siren}
            disabled={!canBreak}
            title={noBreak || undefined}
            onClick={breakGlass}
          >
            Break glass…
          </Button>
        </div>
      </div>
    </li>
  );
}

// ---- schedules ----

const scheduleChip: Record<Schedule["state"], { label: string; cls: string }> =
  {
    scheduled: { label: "Scheduled", cls: "bg-accent/14 text-accent" },
    applied: { label: "Applied", cls: "bg-live/15 text-live" },
    failed: { label: "Failed", cls: "bg-danger/15 text-danger" },
    cancelled: { label: "Cancelled", cls: "bg-tint/[0.07] text-fg-muted" },
  };

function Schedules({ envId, list }: { envId: string; list: Schedule[] }) {
  if (!list.length)
    return (
      <div className={card}>
        <EmptyState
          icon={CalendarClock}
          title="Nothing scheduled"
          body="Stage changes, then schedule them for a quiet hour: they apply then, rebased on whatever changed meanwhile."
        />
      </div>
    );
  return (
    <ul className="flex flex-col gap-1.5">
      {list.map((s) => (
        <ScheduleRow key={s.id} envId={envId} s={s} />
      ))}
    </ul>
  );
}

function ScheduleRow({ envId, s }: { envId: string; s: Schedule }) {
  const qc = useQueryClient();
  const cancel = async () => {
    const ok = await confirm({
      title: "Cancel the scheduled changes?",
      body: "They stay in the draft; nothing applies at the set time.",
      confirmLabel: "Cancel schedule",
      danger: true,
    });
    if (!ok) return;
    try {
      await gatesApi.cancelSchedule(s.id);
      qc.setQueryData<GatesView>(
        gatesKey(envId),
        (v) =>
          v && { ...v, schedules: v.schedules.filter((x) => x.id !== s.id) },
      );
      toast({ title: "Schedule cancelled", tone: "success" });
    } catch (e) {
      toast({
        title: "Couldn't cancel",
        description: errorText(e),
        tone: "danger",
      });
    }
  };
  const pending = s.state === "scheduled";
  const menu = useContextMenu(() => [
    {
      kind: "item",
      label: "Reschedule…",
      icon: Pencil,
      disabled: pending ? false : "It already ran",
      onSelect: () => setGatesUi({ schedule: { envId } }),
    },
    {
      kind: "item",
      label: "Cancel…",
      icon: X,
      danger: true,
      disabled: pending ? false : "It already ran",
      onSelect: () => void cancel(),
    },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; every entry has a button
    <li
      onContextMenu={menu}
      className={cn(card, "k-rise flex items-start gap-3 px-3 py-2.5")}
    >
      <CalendarClock
        size={15}
        aria-hidden
        className="mt-0.5 shrink-0 text-accent"
      />
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2 text-[13px]">
          <span className="truncate text-fg tabular-nums">
            {when(s.applyAt, s.timeZone)}
          </span>
          <span
            className={cn(
              "shrink-0 rounded-full px-1.5 text-2xs leading-4 font-medium",
              scheduleChip[s.state].cls,
            )}
          >
            {scheduleChip[s.state].label}
          </span>
        </div>
        <div className="mt-0.5 text-2xs text-fg-subtle">
          {s.changes} {s.changes === 1 ? "change" : "changes"}
          {s.deploy ? " · deploys after" : ""}
          {s.onConflict === "fail" ? " · fails on conflict" : ""}
        </div>
        {s.message && (
          <p className="mt-0.5 text-xs text-fg-muted">{s.message}</p>
        )}
        {s.note && (
          <p
            className={cn(
              "mt-1 text-xs",
              s.state === "failed" ? "text-danger" : "text-fg-muted",
            )}
          >
            {s.note}
          </p>
        )}
        {pending && (
          <div className="mt-2 flex justify-end gap-1.5">
            <Button size="sm" variant="ghost" onClick={cancel}>
              Cancel
            </Button>
            <Button
              size="sm"
              variant="secondary"
              icon={Pencil}
              onClick={() => setGatesUi({ schedule: { envId } })}
            >
              Reschedule
            </Button>
          </div>
        )}
      </div>
    </li>
  );
}

// ---- approvals ----

function Chip({
  on,
  onClick,
  disabled,
  title,
  children,
}: {
  on: boolean;
  onClick: () => void;
  disabled?: boolean;
  title?: string;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      aria-pressed={on}
      disabled={disabled}
      title={title}
      onClick={onClick}
      className={cn(
        "k-ring inline-flex h-7 items-center rounded-full px-2.5 text-xs transition-[background-color,color,scale,box-shadow] duration-150 ease-out active:scale-[0.96] disabled:opacity-50",
        on
          ? "bg-accent/14 text-accent shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_40%,transparent)]"
          : "bg-surface-3/60 text-fg-muted hover:text-fg",
      )}
    >
      {children}
    </button>
  );
}

function RoleChips({
  value,
  onChange,
  disabled,
}: {
  value: string[];
  onChange: (v: string[]) => void;
  disabled?: boolean;
}) {
  return (
    <div className="flex flex-wrap gap-1.5">
      {APPROVER_ROLES.map((r) => (
        <Chip
          key={r.id}
          on={value.includes(r.id)}
          disabled={disabled}
          onClick={() =>
            onChange(
              value.includes(r.id)
                ? value.filter((x) => x !== r.id)
                : [...value, r.id],
            )
          }
        >
          {r.label}
        </Chip>
      ))}
    </div>
  );
}

function Toggle({
  id,
  label,
  hint,
  checked,
  onChange,
  disabled,
}: {
  id: string;
  label: string;
  hint?: string;
  checked: boolean;
  onChange: (v: boolean) => void;
  disabled?: boolean;
}) {
  return (
    <label htmlFor={id} className="flex items-center gap-3 py-1">
      <span className="min-w-0 flex-1">
        <span className="block text-[13px] text-fg">{label}</span>
        {hint && (
          <span className="block text-2xs text-pretty text-fg-subtle">
            {hint}
          </span>
        )}
      </span>
      <Switch
        id={id}
        checked={checked}
        onCheckedChange={onChange}
        disabled={disabled}
        aria-label={label}
      />
    </label>
  );
}

function Approvals({
  policy,
  set,
  ro,
}: {
  policy: Policy;
  set: (p: Partial<Policy>) => void;
  ro: boolean;
}) {
  const a = policy.approval ?? { enabled: false };
  const put = (p: Partial<typeof a>) => set({ approval: { ...a, ...p } });
  const triggers = a.triggers?.length ? a.triggers : DEFAULT_TRIGGERS;
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const toggle = (t: Trigger) => {
    const next = triggers.includes(t)
      ? triggers.filter((x) => x !== t)
      : [...triggers, t];
    put({ triggers: next.length ? next : [t] });
  };
  return (
    <div className={cn(card, "px-3 py-2")}>
      <Toggle
        id="gates-approval"
        label="Deploys need approval"
        hint="The deployment waits in Waiting; approvers get a notification and a change request."
        checked={a.enabled}
        disabled={ro}
        onChange={(enabled) => put({ enabled })}
      />
      <AnimatePresence initial={false}>
        {a.enabled && (
          <motion.div
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={reduce ? { duration: 0 } : spring}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-3 border-t border-line pt-3 pb-1">
              <div className="flex items-center gap-3">
                <span className="flex-1 text-[13px] text-fg">
                  Approvals needed
                </span>
                <Segmented
                  size="sm"
                  value={String(a.required || 1)}
                  onChange={(v) => !ro && put({ required: Number(v) })}
                  items={["1", "2", "3", "4", "5"].map((v) => ({
                    value: v,
                    label: v,
                    disabled: ro ? "Only owners and admins" : undefined,
                  }))}
                />
              </div>
              <div>
                <div className="mb-1.5 text-xs font-medium text-fg-muted">
                  Who approves
                </div>
                <RoleChips
                  value={a.roles ?? []}
                  disabled={ro}
                  onChange={(roles) => put({ roles })}
                />
                <p className="mt-1 text-2xs text-fg-subtle">
                  {(a.roles?.length ?? 0) + (a.users?.length ?? 0) === 0
                    ? "None picked: owners and admins of the project."
                    : a.users?.length
                      ? `And ${a.users.length} chosen ${a.users.length === 1 ? "person" : "people"} (set with the API).`
                      : " "}
                </p>
              </div>
              <div>
                <div className="mb-1.5 text-xs font-medium text-fg-muted">
                  For deploys started by
                </div>
                <div className="flex flex-wrap gap-1.5">
                  {TRIGGERS.map((t) => (
                    <Chip
                      key={t.id}
                      on={triggers.includes(t.id)}
                      disabled={ro}
                      title={t.hint}
                      onClick={() => toggle(t.id)}
                    >
                      {t.label}
                    </Chip>
                  ))}
                </div>
              </div>
              <Toggle
                id="gates-destructive"
                label="Only when something is deleted"
                hint="Deploys that remove a service, volume or route need approval; the rest start at once."
                checked={!!a.destructiveOnly}
                disabled={ro}
                onChange={(destructiveOnly) => put({ destructiveOnly })}
              />
              <Toggle
                id="gates-self"
                label="Allow approving your own deploy"
                hint="Off: like GitHub's “prevent self-review”, someone else must approve."
                checked={!!a.allowSelf}
                disabled={ro}
                onChange={(allowSelf) => put({ allowSelf })}
              />
              <div className="flex items-center gap-3">
                <span className="flex-1">
                  <span className="block text-[13px] text-fg">
                    Open requests lapse after
                  </span>
                  <span className="block text-2xs text-fg-subtle">
                    The deployment fails then; deploy again to ask again.
                  </span>
                </span>
                <Select
                  className="w-36"
                  disabled={ro}
                  value={String(a.expiryMinutes ?? 0)}
                  onChange={(v) =>
                    put({ expiryMinutes: Number(v) || undefined })
                  }
                  items={EXPIRY}
                />
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

// ---- windows ----

function describe(w: Window): string {
  const tz = w.timeZone || "UTC";
  if (w.schedule) {
    const m = w.minutes ?? 0;
    const len =
      m % 1440 === 0
        ? `${m / 1440} d`
        : m % 60 === 0
          ? `${m / 60} h`
          : `${m} min`;
    return `${w.schedule} · ${len} · ${tz}`;
  }
  if (w.from && w.until) return `${when(w.from, tz)} → ${when(w.until, tz)}`;
  return "Not set up yet";
}

function Windows({
  windows,
  onChange,
  ws,
  onWsChange,
  ro,
  wsRo,
}: {
  windows: Window[];
  onChange: (w: Window[]) => void;
  ws: Window[];
  onWsChange: (w: Window[]) => void;
  ro: boolean;
  wsRo: boolean;
}) {
  const [editing, setEditing] = useState<string | null>(null);
  const hours = useSetting("ui.gates.freeze_hours");
  const delay = useSetting("ui.gates.preview_debounce");
  const count = useSetting("ui.gates.upcoming");
  const all = [...windows, ...ws];
  const debounced = useDebounced(all, delay);
  const preview = useQuery({
    queryKey: ["gates-preview", JSON.stringify(debounced), count],
    queryFn: () => gatesApi.previewWindows(debounced, count),
    enabled: debounced.length > 0,
    placeholderData: (p) => p,
  });
  const at = (i: number): WindowPreview | undefined => preview.data?.windows[i];

  const add = (w: Window) => {
    onChange([...windows, w]);
    setEditing(`env:${windows.length}`);
  };
  const freezeNow = () => {
    const tz = localZone();
    const now = new Date();
    add({
      name: "Freeze",
      kind: "deny",
      from: now.toISOString(),
      until: new Date(now.getTime() + hours * 3600_000).toISOString(),
      timeZone: tz,
    });
  };

  const rows = (
    list: Window[],
    scope: "env" | "ws",
    put: (l: Window[]) => void,
    locked: boolean,
    offset: number,
  ) =>
    list.map((w, i) => (
      <WindowRow
        key={`${scope}:${w.id ?? `new-${i}`}`}
        w={w}
        scope={scope}
        locked={locked}
        preview={at(offset + i)}
        editing={editing === `${scope}:${i}`}
        onEdit={(on) => setEditing(on ? `${scope}:${i}` : null)}
        onChange={(n) => put(list.map((x, j) => (j === i ? n : x)))}
        onDuplicate={() =>
          put([...list, { ...w, id: undefined, name: `${w.name} copy` }])
        }
        onDelete={async () => {
          const ok = await confirm({
            title: `Delete “${w.name || "window"}”?`,
            body:
              w.kind === "deny"
                ? "Deploys it holds start once you save."
                : "Deploys are no longer limited to it once you save.",
            confirmLabel: "Delete window",
            danger: true,
          });
          if (ok) put(list.filter((_, j) => j !== i));
        }}
      />
    ));

  return (
    <div className="flex flex-col gap-1.5">
      {all.length === 0 && (
        <div className={card}>
          <EmptyState
            icon={Snowflake}
            title="No windows"
            body="Freeze deploys over the holidays or a launch, or allow them only in office hours."
          />
        </div>
      )}
      <ul className="flex flex-col gap-1.5">
        {rows(windows, "env", onChange, ro, 0)}
        {rows(ws, "ws", onWsChange, wsRo, windows.length)}
      </ul>
      {!ro && (
        <div className="flex gap-1.5">
          <Button
            size="sm"
            variant="secondary"
            icon={Snowflake}
            onClick={freezeNow}
          >
            Freeze now
          </Button>
          <Button
            size="sm"
            variant="ghost"
            icon={Plus}
            onClick={() =>
              add({
                name: "Weekend freeze",
                kind: "deny",
                schedule: "0 18 * * 5",
                minutes: 60 * 62,
                timeZone: localZone(),
              })
            }
          >
            Add window
          </Button>
        </div>
      )}
    </div>
  );
}

function WindowRow({
  w,
  scope,
  locked,
  preview,
  editing,
  onEdit,
  onChange,
  onDuplicate,
  onDelete,
}: {
  w: Window;
  scope: "env" | "ws";
  locked: boolean;
  preview?: WindowPreview;
  editing: boolean;
  onEdit: (on: boolean) => void;
  onChange: (w: Window) => void;
  onDuplicate: () => void;
  onDelete: () => void;
}) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const why = locked
    ? scope === "ws"
      ? "Only workspace admins change workspace windows"
      : "Only owners and admins"
    : false;
  const Icon = w.kind === "deny" ? Snowflake : CalendarClock;
  const menu = useContextMenu(() => [
    {
      kind: "item",
      label: editing ? "Done editing" : "Edit",
      icon: Pencil,
      disabled: why,
      onSelect: () => onEdit(!editing),
    },
    {
      kind: "item",
      label: w.disabled ? "Turn on" : "Turn off",
      icon: Power,
      disabled: why,
      onSelect: () => onChange({ ...w, disabled: !w.disabled }),
    },
    {
      kind: "item",
      label: "Duplicate",
      icon: Copy,
      disabled: why,
      onSelect: onDuplicate,
    },
    { kind: "separator" },
    {
      kind: "item",
      label: "Delete…",
      icon: Trash2,
      danger: true,
      disabled: why,
      onSelect: onDelete,
    },
  ]);
  const open = preview?.openNow && !w.disabled;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; every entry has a button
    <li
      onContextMenu={menu}
      className={cn(card, "k-rise", w.disabled && "opacity-60")}
    >
      <div className="flex items-center gap-3 px-3 py-2">
        <Icon
          size={15}
          aria-hidden
          className={cn(
            "shrink-0",
            w.kind === "deny" ? "text-sky-500" : "text-accent",
          )}
        />
        <button
          type="button"
          disabled={!!why}
          onClick={() => onEdit(!editing)}
          aria-expanded={editing}
          className="k-ring min-w-0 flex-1 rounded-sm text-left"
        >
          <span className="flex items-center gap-1.5 text-[13px]">
            <span className="truncate text-fg">
              {w.name || "Untitled window"}
            </span>
            {scope === "ws" && (
              <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 text-fg-muted">
                Workspace
              </span>
            )}
            {open && (
              <span className="shrink-0 rounded-full bg-sky-500/15 px-1.5 text-2xs leading-4 font-medium text-sky-500">
                {w.kind === "deny" ? "Frozen now" : "Open now"}
              </span>
            )}
          </span>
          <span className="block truncate font-mono text-2xs text-fg-subtle">
            {describe(w)}
          </span>
          {preview?.error ? (
            <span className="block text-2xs text-danger">{preview.error}</span>
          ) : null}
        </button>
        <Switch
          checked={!w.disabled}
          disabled={!!why}
          onCheckedChange={(on) => onChange({ ...w, disabled: !on })}
          aria-label={`${w.name} on`}
        />
      </div>
      <AnimatePresence initial={false}>
        {editing && (
          <motion.div
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={reduce ? { duration: 0 } : spring}
            className="overflow-hidden"
          >
            <WindowEditor w={w} onChange={onChange} preview={preview} />
          </motion.div>
        )}
      </AnimatePresence>
    </li>
  );
}

function WindowEditor({
  w,
  onChange,
  preview,
}: {
  w: Window;
  onChange: (w: Window) => void;
  preview?: WindowPreview;
}) {
  const tz = w.timeZone || "UTC";
  const repeats = w.schedule !== undefined;
  const set = (p: Partial<Window>) => onChange({ ...w, ...p });
  const id = (s: string) => `gw-${w.id ?? "new"}-${s}`;
  return (
    <div className="flex flex-col gap-2 border-t border-line px-3 pt-3 pb-2">
      <div className="flex flex-wrap items-center gap-2">
        <Segmented
          size="sm"
          value={w.kind}
          onChange={(kind) => set({ kind })}
          items={[
            { value: "deny", label: "Freeze", icon: Snowflake },
            { value: "allow", label: "Deploy window", icon: CalendarClock },
          ]}
        />
        <Segmented
          size="sm"
          value={repeats ? "repeat" : "once"}
          onChange={(m) =>
            m === "repeat"
              ? set({
                  schedule: "0 18 * * 5",
                  minutes: w.minutes || 60,
                  from: undefined,
                  until: undefined,
                })
              : set({
                  schedule: undefined,
                  minutes: undefined,
                  from: w.from ?? new Date().toISOString(),
                  until:
                    w.until ?? new Date(Date.now() + 86400_000).toISOString(),
                })
          }
          items={[
            { value: "repeat", label: "Repeats" },
            { value: "once", label: "Once" },
          ]}
        />
      </div>
      <div className="grid grid-cols-2 gap-x-2">
        <Field label="Name" htmlFor={id("name")}>
          <Input
            id={id("name")}
            value={w.name}
            maxLength={80}
            onChange={(e) => set({ name: e.target.value })}
          />
        </Field>
        <Field label="Time zone" htmlFor={id("tz")}>
          <AutocompleteInput
            id={id("tz")}
            mono
            value={tz}
            items={ZONES}
            onChange={(timeZone) => set({ timeZone })}
            placeholder="UTC"
          />
        </Field>
        {repeats ? (
          <>
            <Field
              label="Starts (cron)"
              htmlFor={id("cron")}
              hint="min hour day month weekday"
            >
              <Input
                id={id("cron")}
                mono
                value={w.schedule ?? ""}
                onChange={(e) => set({ schedule: e.target.value })}
                placeholder="0 18 * * 5"
              />
            </Field>
            <Field
              label="Lasts (minutes)"
              htmlFor={id("min")}
              hint={
                w.minutes ? `${Math.round((w.minutes / 60) * 10) / 10} h` : " "
              }
            >
              <Input
                id={id("min")}
                type="number"
                min={1}
                value={w.minutes ?? ""}
                onChange={(e) =>
                  set({ minutes: Number(e.target.value) || undefined })
                }
              />
            </Field>
          </>
        ) : (
          <>
            <Field label="From" htmlFor={id("from")}>
              <Input
                id={id("from")}
                type="datetime-local"
                value={w.from ? toZoned(w.from, tz) : ""}
                onChange={(e) =>
                  set({ from: fromZoned(e.target.value, tz)?.toISOString() })
                }
              />
            </Field>
            <Field label="Until" htmlFor={id("until")}>
              <Input
                id={id("until")}
                type="datetime-local"
                value={w.until ? toZoned(w.until, tz) : ""}
                onChange={(e) =>
                  set({ until: fromZoned(e.target.value, tz)?.toISOString() })
                }
              />
            </Field>
          </>
        )}
      </div>
      <div>
        <div className="mb-1.5 text-xs font-medium text-fg-muted">
          {w.kind === "deny"
            ? "Still allowed during it"
            : "Also allowed outside it"}
        </div>
        <div className="flex flex-wrap gap-1.5">
          {TRIGGERS.map((t) => {
            const on = !!w.exempt?.includes(t.id);
            return (
              <Chip
                key={t.id}
                on={on}
                title={t.hint}
                onClick={() =>
                  set({
                    exempt: on
                      ? w.exempt!.filter((x) => x !== t.id)
                      : [...(w.exempt ?? []), t.id],
                  })
                }
              >
                {t.label}
              </Chip>
            );
          })}
        </div>
      </div>
      <div className="min-h-9 text-2xs text-fg-subtle">
        {preview?.upcoming.length ? (
          <>
            <div className="mb-0.5 font-medium text-fg-muted">Next</div>
            <ul className="tabular-nums">
              {preview.upcoming.map((o) => (
                <li key={o.from}>
                  {when(o.from, tz)} → {when(o.until, tz)}
                </li>
              ))}
            </ul>
          </>
        ) : preview && !preview.error ? (
          "It does not open again."
        ) : null}
      </div>
    </div>
  );
}

// ---- GitHub ----

function GitHubSettings({
  projectId,
  envId,
  v,
}: {
  projectId?: string;
  envId: string;
  v: GatesView;
}) {
  const qc = useQueryClient();
  useAccessLive();
  const access = v.github.approvals ? (v.github.access ?? []) : [];
  useEffect(() => seenAccess(v.github.access ?? []), [v.github.access]);
  const setFlag = async (
    key: "gates.github.approvals" | "gates.github.write_access_enough",
    on: boolean,
  ) => {
    if (!projectId) return;
    if (key === "gates.github.write_access_enough" && on) {
      const ok = await confirm({
        title: "Count GitHub write access as approval?",
        body: "Anyone with write access to the repository approves from GitHub, even without a Kild account. The approval is recorded under their GitHub login.",
        confirmLabel: "Allow it",
        danger: true,
      });
      if (!ok) return;
    }
    try {
      await gatesApi.setProjectConfig(projectId, key, on);
      qc.setQueryData<GatesView>(
        gatesKey(envId),
        (x) =>
          x && {
            ...x,
            github: {
              ...x.github,
              [key === "gates.github.approvals"
                ? "approvals"
                : "writeAccessEnough"]: on,
            },
          },
      );
      // Turned on: say at once whether the App can put the buttons there.
      if (key === "gates.github.approvals" && on)
        void sources.access().then((list) => list.forEach(putAccess), () => {});
    } catch (e) {
      toast({
        title: "Couldn't change the GitHub setting",
        description: errorText(e),
        tone: "danger",
      });
    }
  };
  const ro = !v.canManage;
  return (
    <div className={cn(card, "px-3 py-2")}>
      <Toggle
        id="gates-gh"
        label="Approve from GitHub"
        hint="Adds a “Kild approval” check run to the commit; Approve and Reject buttons decide there. Applies to every environment of the project."
        checked={v.github.approvals}
        disabled={ro || !projectId}
        onChange={(on) => void setFlag("gates.github.approvals", on)}
      />
      <Toggle
        id="gates-gh-write"
        label="Write access is enough"
        hint="Off: the GitHub account must belong to a Kild user who may approve here (they signed in to Kild with GitHub once)."
        checked={v.github.writeAccessEnough}
        disabled={ro || !projectId || !v.github.approvals}
        onChange={(on) => void setFlag("gates.github.write_access_enough", on)}
      />
      <p className="flex items-center gap-1.5 pt-1 text-2xs text-fg-subtle">
        <MessageSquare size={11} aria-hidden /> PR comments list what waits for
        approval.
      </p>
      {access.map((a) => (
        <AccessPrompt key={a.instanceId} access={a} className="mt-2" />
      ))}
    </div>
  );
}
