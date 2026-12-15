// "Superuser setup" card, at the top of the Deployments tab of a service or
// database with config.superuserSetup: how to get into the app the first time.
// The status (what was found, where) loads without the values and isn't
// audited; the values are fetched (reveal=true, audited) only when shown,
// copied or opened, and kept in this component's state: never in the query
// cache, storage, URLs or toasts. Command sources run only on Run.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, ChevronRight, Eye, EyeOff, ExternalLink, KeyRound, Pin, Play, RefreshCw, ScrollText, ShieldAlert, SquareTerminal, Variable, X, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { clearSuperuserRequest, superuserRequested, useSignal } from "@/panel/panel-store";
import { errText } from "@/traces/http";
import { Button, IconButton, buttonVariants, useBusy } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { superuserApi, superuserKey, type SuperuserSourceView, type SuperuserView } from "./api";
import { MASK, problemOf, safeUrl } from "./logic";
import { markSuperuserSeen, setSuperuserHidden, useSuperuserHidden } from "./seen";

const TYPE_ICON: Record<string, LucideIcon> = { env: Variable, logs: ScrollText, command: SquareTerminal, value: Pin };
const STATUS_DOT: Record<SuperuserSourceView["status"], string> = {
  found: "bg-live",
  empty: "bg-fg-faint",
  error: "bg-danger",
  manual: "bg-accent",
  skipped: "bg-fg-faint/50",
};
const STATUS_LABEL: Record<SuperuserSourceView["status"], string> = { found: "Found", empty: "Nothing yet", error: "Error", manual: "Runs on demand", skipped: "Not needed" };

type Field = "url" | "user" | "password";
const FIELD_LABEL: Record<Field, string> = { url: "Link", user: "User", password: "Password" };

export function SuperuserCard({ resource }: { resource: Resource }) {
  const rid = resource.id;
  const qc = useQueryClient();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const hidden = useSuperuserHidden(rid);
  const q = useQuery({
    queryKey: superuserKey(rid),
    queryFn: () => superuserApi.get(rid),
    retry: (n, e) => !problemOf(e).final && n < 2,
    staleTime: 30_000,
    refetchOnWindowFocus: false,
    enabled: !hidden,
  });
  // A revealed answer (reveal=true or a run): component state only.
  const [answer, setAnswer] = useState<SuperuserView | null>(null);
  const [shown, setShown] = useState(false);
  const [runs, setRuns] = useState<Record<number, { ok: boolean; reason?: string }>>({});
  const inflight = useRef<Promise<SuperuserView> | null>(null);

  useEffect(() => markSuperuserSeen(rid), [rid]);

  // "Superuser setup…" from the canvas or palette: scroll here and flash.
  const ref = useRef<HTMLElement>(null);
  const [flash, setFlash] = useState(0);
  const sig = useSignal("panel.superuser");
  useEffect(() => {
    if (!superuserRequested(rid)) return;
    clearSuperuserRequest(rid);
    ref.current?.scrollIntoView({ block: "nearest", behavior: reduce ? "auto" : "smooth" });
    ref.current?.focus({ preventScroll: true });
    // The request is an outside event (canvas menu, palette): flashing once per request is the sync.
    // oxlint-disable-next-line react/set-state-in-effect
    setFlash((n) => n + 1);
    // sig re-runs this on each new request for an already mounted card.
    // oxlint-disable-next-line react/exhaustive-effect-dependencies
  }, [sig, rid, reduce]);

  const status = q.data;
  const view = answer ?? status;
  const has = (view?.has ?? []) as Field[];
  const fields: Field[] = view?.found ? (["url", "user", "password"] as const).filter((f) => has.includes(f)) : [];
  const sources = status?.sources ?? answer?.sources ?? [];
  const isUrl = (view?.kind || status?.kind) === "url" || (fields.length === 1 && fields[0] === "url");
  const title = view?.title || (isUrl ? "Setup link" : "Superuser login");
  const appHost = resource.appliedDomains?.[0]?.host;

  const reveal = (): Promise<SuperuserView> => {
    if (answer) return Promise.resolve(answer);
    inflight.current ??= superuserApi.get(rid, { reveal: true }).then(
      (v) => {
        inflight.current = null;
        setAnswer(v);
        return v;
      },
      (e: unknown) => {
        inflight.current = null;
        throw e;
      },
    );
    return inflight.current;
  };
  const valueOf = (f: Field) => () =>
    f === "user" && status?.user ? Promise.resolve(status.user) : reveal().then((v) => {
      if (!v[f]) throw new Error(`The setup gave no ${FIELD_LABEL[f].toLowerCase()}. Refresh to look again.`);
      return v[f]!;
    });

  const refresh = () => {
    setAnswer(null);
    setShown(false);
    setRuns({});
    return q.refetch();
  };

  const hide = () => {
    setSuperuserHidden(rid, true);
    toast({ title: `${title} hidden`, description: "Bring it back in Settings › Show superuser info.", action: { label: "Undo", onClick: () => setSuperuserHidden(rid, false) } });
  };

  const toggleShown = async () => {
    if (shown) return setShown(false);
    try {
      await reveal();
      setShown(true);
    } catch (e) {
      toast({ title: "Couldn't show the password", description: errText(e), tone: "danger" });
    }
  };

  const openLink = async () => {
    const known = safeUrl(answer?.url);
    if (known) return void window.open(known, "_blank", "noopener,noreferrer");
    // Opened now, inside the click, so popup blockers allow it; pointed at the link once it arrives.
    const w = window.open("", "_blank");
    try {
      const v = await reveal();
      const url = safeUrl(v.url);
      if (!url) throw new Error(v.url ? "The setup gave a link that isn't http or https, so Kild won't open it. Fix the source's regex in Settings › Superuser setup." : "The setup gave no link. Refresh to look again.");
      if (w) {
        w.opener = null;
        w.location.href = url;
      } else window.open(url, "_blank", "noopener,noreferrer");
    } catch (e) {
      w?.close();
      toast({ title: "Couldn't open the setup link", description: errText(e), tone: "danger" });
    }
  };

  const run = (s: SuperuserSourceView) =>
    superuserApi.run(rid, s.index).then(
      (v) => {
        const mine = v.sources?.find((x) => x.index === s.index);
        setRuns((r) => ({ ...r, [s.index]: v.found ? { ok: true } : { ok: false, reason: mine?.reason || v.reason } }));
        if (v.found) {
          setAnswer(v);
          setShown(true);
          // the run may have created a login: the next status lookup should see it
          void qc.invalidateQueries({ queryKey: superuserKey(rid), refetchType: "none" });
        }
      },
      (e: unknown) => setRuns((r) => ({ ...r, [s.index]: { ok: false, reason: errText(e) } })),
    );

  const menu = useContextMenu((): MenuEntry[] => [
    ...(isUrl
      ? [
          { kind: "item" as const, label: "Open setup link", icon: ExternalLink, disabled: view?.found ? (false as const) : "Nothing found yet", onSelect: () => void openLink() },
        ]
      : []),
    ...fields.map((f) => ({
      kind: "item" as const,
      label: `Copy ${FIELD_LABEL[f].toLowerCase()}`,
      icon: KeyRound,
      onSelect: () => void copyText(valueOf(f), FIELD_LABEL[f].toLowerCase()),
    })),
    ...(fields.includes("password")
      ? [{ kind: "item" as const, label: shown ? "Hide password" : "Show password", icon: shown ? EyeOff : Eye, onSelect: () => void toggleShown() }]
      : []),
    ...sources
      .filter((s) => s.type === "command")
      .map((s) => ({ kind: "item" as const, label: `Run “${s.label}”`, icon: Play, onSelect: () => void run(s) })),
    { kind: "separator" },
    ...(appHost ? [{ kind: "item" as const, label: "Open app", icon: ExternalLink, onSelect: () => void window.open(`https://${appHost}`, "_blank", "noopener,noreferrer") }] : []),
    { kind: "item", label: "Refresh", icon: RefreshCw, onSelect: () => void refresh() },
    { kind: "item", label: "Hide", icon: X, onSelect: hide },
  ]);

  const problem = q.error ? problemOf(q.error) : null;

  return (
    <AnimatePresence initial={false}>
      {!hidden && (
    <motion.section
      key="card"
      ref={ref}
      tabIndex={-1}
      aria-label={title}
      initial={{ opacity: 0, y: reduce ? 0 : -6, scale: reduce ? 1 : 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, y: reduce ? 0 : -6, scale: reduce ? 1 : 0.98, transition: { duration: 0.15 } }}
      transition={spring}
      onContextMenu={menu}
      className="relative mb-4 rounded-[14px] border border-line bg-[color-mix(in_oklab,var(--color-bg),var(--color-canvas)_50%)] px-3.5 py-3 outline-none shadow-[inset_0_1px_0_color-mix(in_oklab,var(--color-tint)_3%,transparent)]"
    >
      {/* the flash: a ring that fades out, replayed per request */}
      {flash > 0 && (
        <motion.span
          key={flash}
          aria-hidden
          initial={{ opacity: 1, scale: reduce ? 1 : 1.015 }}
          animate={{ opacity: 0, scale: 1 }}
          transition={{ duration: reduce ? 0.6 : 1.1, ease: "easeOut" }}
          className="pointer-events-none absolute -inset-px rounded-[inherit] ring-2 ring-accent"
        />
      )}
      <header className="flex h-7 items-center gap-2">
        <span className="grid size-6 shrink-0 place-items-center rounded-full bg-accent/12 text-accent">
          <KeyRound size={13} strokeWidth={2.2} />
        </span>
        <div className="min-w-0 flex-1">
          <h3 className="truncate text-[13px] font-medium text-fg">{title}</h3>
        </div>
        {appHost && (
          <a href={`https://${appHost}`} target="_blank" rel="noopener noreferrer" className={cn(buttonVariants({ variant: "ghost", size: "xs" }), "text-fg-subtle")}>
            Open app
            <ExternalLink aria-hidden strokeWidth={1.9} />
          </a>
        )}
        <IconButton label="Refresh" size="icon-sm" icon={RefreshCw} onClick={refresh} className={cn(q.isFetching && "[&_svg]:animate-spin")} />
        <IconButton label="Hide (Settings › Show superuser info brings it back)" size="icon-sm" icon={X} onClick={hide} />
      </header>

      {/* Fixed-height body states, so loading → loaded doesn't jump much. */}
      <div className="mt-2 min-h-[52px]">
        {q.isPending ? (
          <div className="flex flex-col gap-1.5" aria-busy>
            <div className="h-[26px] animate-pulse rounded-sm bg-tint/[0.05]" />
            <div className="h-[26px] animate-pulse rounded-sm bg-tint/[0.05]" />
          </div>
        ) : problem ? (
          <Notice icon={ShieldAlert} tone="danger" title={problem.title}>
            {problem.detail}
            {problem.retryAfter ? ` Try again in ${problem.retryAfter} s.` : ""}
          </Notice>
        ) : view?.found ? (
          <div className="flex flex-col gap-1">
            {fields.map((f) => (
              <ValueRow
                key={f}
                label={FIELD_LABEL[f]}
                value={answer?.[f] ?? (f === "user" ? status?.user : undefined)}
                hidden={f === "user" ? !(answer?.user ?? status?.user) : !answer || (f === "password" && !shown)}
                copy={valueOf(f)}
                extra={
                  f === "password" ? (
                    <EyeToggle shown={shown} onToggle={toggleShown} />
                  ) : f === "url" ? (
                    <IconButton label="Open setup link" size="icon-sm" icon={ExternalLink} onClick={openLink} />
                  ) : null
                }
              />
            ))}
            {isUrl && fields.includes("url") && (
              <Button size="sm" variant="primary" icon={ExternalLink} className="mt-1.5 self-start" onClick={openLink}>
                Open setup link
              </Button>
            )}
          </div>
        ) : (
          <Notice icon={AlertTriangle} tone="warning" title="Nothing found yet">
            {view?.reason}
          </Notice>
        )}
        {view?.note && <p className="mt-2 text-xs text-fg-muted">{view.note}</p>}
        {view?.hint && <p className="mt-2 text-xs text-fg-subtle">{view.hint}</p>}
      </div>

      {sources.length > 0 && <Sources key={status?.found ? "found" : "missing"} sources={sources} runs={runs} open={!status?.found} onRun={run} />}
    </motion.section>
      )}
    </AnimatePresence>
  );
}

function Notice({ icon: Icon, tone, title, children }: { icon: LucideIcon; tone: "danger" | "warning"; title: string; children: ReactNode }) {
  return (
    <div role={tone === "danger" ? "alert" : "status"} className={cn("flex gap-2 rounded-sm px-2.5 py-2 text-xs", tone === "danger" ? "bg-danger/8" : "bg-warning/8")}>
      <Icon size={14} className={cn("mt-px shrink-0", tone === "danger" ? "text-danger" : "text-warning")} />
      <div className="min-w-0">
        <p className="font-medium text-fg">{title}</p>
        {children && <p className="mt-0.5 text-fg-muted">{children}</p>}
      </div>
    </div>
  );
}

function ValueRow({ label, value, hidden, copy, extra }: { label: string; value?: string; hidden: boolean; copy: () => Promise<string>; extra?: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="flex h-[26px] items-center gap-2 rounded-sm bg-tint/[0.035] pr-0.5 pl-2.5">
      <span className="w-16 shrink-0 text-2xs text-fg-subtle">{label}</span>
      <span className="relative min-w-0 flex-1 overflow-hidden">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span
            key={hidden ? "mask" : "value"}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: reduce ? "none" : "blur(3px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, y: reduce ? 0 : -4, filter: reduce ? "none" : "blur(3px)" }}
            transition={spring}
            className={cn("block truncate font-mono text-xs", hidden ? "tracking-wider text-fg-faint" : "text-fg select-all")}
          >
            {hidden ? MASK : value}
          </motion.span>
        </AnimatePresence>
      </span>
      {extra}
      <CopyButton text={copy} what={label.toLowerCase()} />
    </div>
  );
}

function EyeToggle({ shown, onToggle }: { shown: boolean; onToggle: () => Promise<void> }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const { busy, spinning, track } = useBusy();
  const Icon = shown ? EyeOff : Eye;
  return (
    <button
      type="button"
      aria-label={shown ? "Hide password" : "Show password"}
      aria-pressed={shown}
      aria-busy={busy || undefined}
      onClick={() => !busy && void track(onToggle())}
      className="k-ring relative grid size-6 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.9]"
    >
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={spinning ? "spin" : shown ? "off" : "on"}
          initial={{ opacity: 0, scale: reduce ? 1 : 0.5, rotate: reduce ? 0 : -30 }}
          animate={{ opacity: 1, scale: 1, rotate: 0 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.5, rotate: reduce ? 0 : 30 }}
          transition={spring}
          className="grid place-items-center"
        >
          {spinning ? <SpinnerClassic size={12} /> : <Icon size={13} />}
        </motion.span>
      </AnimatePresence>
    </button>
  );
}

function Sources({
  sources,
  runs,
  open: initial,
  onRun,
}: {
  sources: SuperuserSourceView[];
  runs: Record<number, { ok: boolean; reason?: string }>;
  open: boolean;
  onRun: (s: SuperuserSourceView) => Promise<void>;
}) {
  const [open, setOpen] = useState(initial);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="mt-2 border-t border-line pt-1.5">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
        className="k-ring -mx-1 inline-flex h-6 items-center gap-1 rounded-full px-2 text-2xs font-medium text-fg-subtle outline-none transition-[color,background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] hover:text-fg-muted active:scale-[0.96]"
      >
        <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="grid place-items-center">
          <ChevronRight size={12} />
        </motion.span>
        {sources.length} {sources.length === 1 ? "source" : "sources"}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.ul
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={reduce ? { duration: 0 } : spring}
            className="-mx-1 overflow-hidden px-1"
          >
            {sources.map((s) => (
              <SourceRow key={s.index} s={s} run={runs[s.index]} onRun={onRun} />
            ))}
          </motion.ul>
        )}
      </AnimatePresence>
    </div>
  );
}

function SourceRow({ s, run, onRun }: { s: SuperuserSourceView; run?: { ok: boolean; reason?: string }; onRun: (s: SuperuserSourceView) => Promise<void> }) {
  const { busy, spinning, track } = useBusy();
  const status: SuperuserSourceView["status"] = run ? (run.ok ? "found" : "error") : s.status;
  const reason = run ? run.reason : s.reason;
  const Icon = TYPE_ICON[s.type] ?? Pin;
  return (
    <li className="flex items-start gap-2 py-1.5">
      <Icon size={13} className="mt-0.5 shrink-0 text-fg-subtle" />
      <div className="min-w-0 flex-1">
        <div className="flex h-[18px] items-center gap-1.5">
          <span className="truncate text-xs text-fg">{s.label}</span>
          <span className={cn("size-1.5 shrink-0 rounded-full transition-colors duration-300", STATUS_DOT[status])} />
          <span className="shrink-0 text-2xs text-fg-subtle">{STATUS_LABEL[status]}</span>
        </div>
        {reason && status !== "manual" && <p className="mt-0.5 text-2xs text-fg-muted">{reason}</p>}
      </div>
      {s.type === "command" && (
        <Button
          size="xs"
          variant="secondary"
          aria-label={`Run ${s.label}`}
          aria-busy={busy || undefined}
          onClick={() => {
            if (!busy) void track(onRun(s));
          }}
          className="shrink-0"
        >
          {/* the classic spinner swaps in for the icon only after ui.feedback.spinner_delay */}
          <span className="grid size-3.5 place-items-center">{spinning ? <SpinnerClassic size={12} /> : <Play aria-hidden strokeWidth={1.9} />}</span>
          {run?.ok ? "Run again" : "Run"}
        </Button>
      )}
    </li>
  );
}
