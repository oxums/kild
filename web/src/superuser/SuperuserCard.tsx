// "Superuser setup" card, at the top of the Deployments tab of a service or
// database with config.superuserSetup: how to get into the app the first time.
// The status (what was found, where) loads without the values and isn't
// audited; the values are fetched (reveal=true, audited) only when shown,
// copied or opened, and kept in this component's state: never in the query
// cache, storage, URLs or toasts. Command sources run only on Run.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, ChevronRight, Eye, EyeOff, ExternalLink, KeyRound, Link2, LockKeyhole, Pin, Play, RefreshCw, ScrollText, ShieldAlert, SquareTerminal, User, Variable, X, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { clearSuperuserRequest, superuserRequested, useSignal } from "@/panel/panel-store";
import { AutoHeight } from "@/screens/authorize-parts";
import { errText } from "@/traces/http";
import { Button, IconButton, buttonVariants, useBusy } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { superuserApi, superuserKey, type SuperuserSourceView, type SuperuserView } from "./api";
import { hintOf, MASK, problemOf, safeUrl } from "./logic";
import { setSuperuserHidden, useSuperuserHidden } from "./seen";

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
const FIELD_ICON: Record<Field, LucideIcon> = { url: Link2, user: User, password: LockKeyhole };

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
  // null: open by itself while nothing is found.
  const [openSources, setOpenSources] = useState<boolean | null>(null);
  const inflight = useRef<Promise<SuperuserView> | null>(null);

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
    setOpenSources(null);
    return q.refetch();
  };

  const hide = () => {
    setSuperuserHidden(rid, true);
    toast({ title: `${title} hidden`, description: "Bring it back in Settings › Show superuser info.", undo: () => setSuperuserHidden(rid, false) });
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
  const sourcesOpen = openSources ?? !status?.found;
  const hint = hintOf(view?.hint);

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
      className="relative mb-3 rounded-[12px] border border-line bg-[color-mix(in_oklab,var(--color-bg),var(--color-canvas)_50%)] px-2.5 py-1.5 outline-none shadow-[inset_0_1px_0_color-mix(in_oklab,var(--color-tint)_3%,transparent)]"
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
      <header className="flex items-start gap-1.5">
        <KeyRound size={13} strokeWidth={2.2} aria-hidden className="mt-[5.5px] shrink-0 text-accent" />
        <h3 className="min-w-0 flex-1 py-0.5 text-[13px] leading-5 font-medium break-words text-fg">{title}</h3>
        <div className="-mr-1 flex shrink-0">
          {sources.length > 0 && (
            <Tip content={`${sourcesOpen ? "Hide" : "Show"} where it comes from`}>
              <button
                type="button"
                aria-label={`Where it comes from: ${sources.length} ${sources.length === 1 ? "source" : "sources"}`}
                aria-expanded={sourcesOpen}
                onClick={() => setOpenSources(!sourcesOpen)}
                className={cn(buttonVariants({ variant: "ghost", size: "icon-sm" }), "size-6")}
              >
                <motion.span initial={false} animate={{ rotate: sourcesOpen ? 90 : 0 }} transition={spring} className="grid place-items-center">
                  <ChevronRight aria-hidden strokeWidth={1.9} />
                </motion.span>
              </button>
            </Tip>
          )}
          {appHost && (
            <Tip content="Open app">
              <a href={`https://${appHost}`} target="_blank" rel="noopener noreferrer" aria-label="Open app" className={cn(buttonVariants({ variant: "ghost", size: "icon-sm" }), "size-6")}>
                <ExternalLink aria-hidden strokeWidth={1.9} />
              </a>
            </Tip>
          )}
          <IconButton label="Refresh" size="icon-sm" icon={RefreshCw} onClick={refresh} className={cn("size-6", q.isFetching && "[&_svg]:animate-spin")} />
          <IconButton label="Hide (Settings › Show superuser info brings it back)" size="icon-sm" icon={X} onClick={hide} className="size-6" />
        </div>
      </header>

      {/* Loading is as tall as a login; anything else springs to its height. */}
      <AutoHeight>
        {q.isPending ? (
          <div className="mt-0.5 h-12 animate-pulse rounded-sm bg-tint/[0.05]" aria-busy />
        ) : problem ? (
          <Notice icon={ShieldAlert} tone="danger" title={problem.title}>
            {problem.detail}
            {problem.retryAfter ? ` Try again in ${problem.retryAfter} s.` : ""}
          </Notice>
        ) : view?.found ? (
          <dl className="mt-0.5 rounded-sm bg-tint/[0.035]">
            {fields.map((f) => (
              <ValueRow
                key={f}
                icon={FIELD_ICON[f]}
                label={FIELD_LABEL[f]}
                value={answer?.[f] ?? (f === "user" ? status?.user : undefined)}
                hidden={f === "user" ? !(answer?.user ?? status?.user) : !answer || (f === "password" && !shown)}
                copy={valueOf(f)}
                extra={
                  f === "password" ? (
                    <EyeToggle shown={shown} onToggle={toggleShown} />
                  ) : f === "url" ? (
                    <Button size="xs" variant={isUrl ? "primary" : "ghost"} aria-label="Open setup link" className="h-5" onClick={openLink}>
                      Open
                    </Button>
                  ) : null
                }
              />
            ))}
          </dl>
        ) : (
          <Notice icon={AlertTriangle} tone="warning" title="Nothing found yet">
            {view?.reason?.replace(/^Nothing found yet\.\s*/, "")}
          </Notice>
        )}
        {!problem && view?.note && <p className="mt-1 text-xs leading-4 text-pretty text-fg-muted">{view.note}</p>}
        {!problem && view?.found && hint && <p className="mt-1 text-xs leading-4 text-pretty text-fg-subtle">{hint}</p>}
      </AutoHeight>

      <AnimatePresence initial={false}>
        {sources.length > 0 && sourcesOpen && (
          <motion.ul
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="-mx-1 overflow-hidden px-1"
          >
            {sources.map((s) => (
              <SourceRow key={s.index} s={s} run={runs[s.index]} said={view?.found ? undefined : view?.reason} onRun={run} />
            ))}
          </motion.ul>
        )}
      </AnimatePresence>
    </motion.section>
      )}
    </AnimatePresence>
  );
}

function Notice({ icon: Icon, tone, title, children }: { icon: LucideIcon; tone: "danger" | "warning"; title: string; children: ReactNode }) {
  return (
    <div role={tone === "danger" ? "alert" : "status"} className={cn("mt-0.5 flex gap-1.5 rounded-sm px-2 py-1 text-xs leading-4", tone === "danger" ? "bg-danger/8" : "bg-warning/8")}>
      <Icon size={13} aria-hidden className={cn("mt-[1.5px] shrink-0", tone === "danger" ? "text-danger" : "text-warning")} />
      <p className="min-w-0 text-pretty break-words text-fg-muted">
        <span className="font-medium text-fg">{title}.</span> {children}
      </p>
    </div>
  );
}

/** One value on one row; only one too long for the panel wraps, so all of it can be read. */
function ValueRow({ icon: Icon, label, value, hidden, copy, extra }: { icon: LucideIcon; label: string; value?: string; hidden: boolean; copy: () => Promise<string>; extra?: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="flex min-h-6 items-start gap-1.5 pl-2">
      <dt title={label} className="grid h-6 shrink-0 place-items-center text-fg-subtle">
        <Icon size={12} aria-hidden />
        <span className="sr-only">{label}</span>
      </dt>
      <dd className="relative min-w-0 flex-1 py-1">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span
            key={hidden ? "mask" : "value"}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: reduce ? "none" : "blur(3px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, y: reduce ? 0 : -4, filter: reduce ? "none" : "blur(3px)" }}
            transition={spring}
            className={cn("block font-mono text-xs leading-4 break-all", hidden ? "tracking-wider text-fg-subtle" : "text-fg select-all")}
          >
            {hidden ? (
              <>
                <span aria-hidden>{MASK}</span>
                <span className="sr-only">hidden</span>
              </>
            ) : (
              value
            )}
          </motion.span>
        </AnimatePresence>
      </dd>
      <div className="flex h-6 shrink-0 items-center">
        {extra}
        <CopyButton text={copy} what={label.toLowerCase()} />
      </div>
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

/** said: the reason the card shows already, not repeated here. */
function SourceRow({ s, run, said, onRun }: { s: SuperuserSourceView; run?: { ok: boolean; reason?: string }; said?: string; onRun: (s: SuperuserSourceView) => Promise<void> }) {
  const { busy, spinning, track } = useBusy();
  const status: SuperuserSourceView["status"] = run ? (run.ok ? "found" : "error") : s.status;
  const reason = run ? run.reason : s.reason;
  const Icon = TYPE_ICON[s.type] ?? Pin;
  return (
    <li className="flex items-start gap-1.5 pt-1 pl-1">
      <Icon size={12} aria-hidden className="mt-1.5 shrink-0 text-fg-subtle" />
      <div className="min-w-0 flex-1">
        <div className="flex min-h-6 flex-wrap items-center gap-x-1.5">
          <span className="min-w-0 text-xs leading-4 [overflow-wrap:anywhere] text-fg">{s.label}</span>
          <span className={cn("size-1.5 shrink-0 rounded-full transition-colors duration-300", STATUS_DOT[status])} />
          <span className="shrink-0 text-2xs text-fg-subtle">{STATUS_LABEL[status]}</span>
        </div>
        {reason && reason !== said && status !== "manual" && <p className="text-2xs text-fg-muted">{reason}</p>}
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
