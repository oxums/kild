// Share terminal (D402): who gets in, how often, for how long, then one link
// for browsers and for `kild join`, and below it everything that is shared now.
//
// Modelled on what is known to work: a share sheet's two audiences (Google
// Docs, Warp's session sharing), tmate's one line for each way in, and Primer's
// copy pattern (the tick springs in where the icon was, said politely to screen
// readers). A link is a bearer token, so it starts with the narrow choice, one
// use and one hour. A line stands here only when somebody needs it to decide or
// to act; the sentence behind a word is its tooltip (Say).
import { useQueryClient } from "@tanstack/react-query";
import { Check, Copy, Globe, Info, Link2, Plus, SquareTerminal, TriangleAlert, UsersRound, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState, type ReactNode } from "react";
import { ErrorNote } from "@/envs/parts";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { AutoHeight, Swap } from "@/screens/authorize-parts";
import { SettingText } from "@/settings/SettingLink";
import { getSetting, useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Input } from "@/ui/input";
import { rovingKeys } from "@/ui/roving";
import { Skeleton } from "@/ui/skeleton";
import { Say, Tip } from "@/ui/tooltip";
import { termShareApi, termShareKey, useTermShares, type TerminalShareLimits, type TerminalShareList, type TerminalShareView } from "./api";
import { commandOf, linkOf, parseTime, timeChoices, timeError, timeText, usesChoices, usesError } from "./logic";
import { PresetField } from "./PresetField";
import { SharedList } from "./SharedList";
import { closeTermShare, keepLink, useTermShareRequest, type TermShareRequest } from "./store";

/** Mounted once (RootLayout): keeps the last request so the dialog can animate out. */
export function TermShareHost() {
  const req = useTermShareRequest();
  const [last, setLast] = useState(req);
  if (req && req !== last) setLast(req);
  if (!last) return null;
  return <TermShareDialog key={last.n} req={last} open={!!req} />;
}

function TermShareDialog({ req, open }: { req: TermShareRequest; open: boolean }) {
  const q = useTermShares(req.envId, open);
  const limits = q.data?.limits;
  const [made, setMade] = useState<Made | null>(null);

  let view: { key: string; node: ReactNode };
  if (made) view = { key: "made", node: <Ready made={made} onAgain={() => setMade(null)} /> };
  else if (limits && !limits.enabled) view = { key: "off", node: <Off reason={limits.reason} /> };
  else if (limits) view = { key: "form", node: <Form req={req} limits={limits} onMade={setMade} /> };
  else if (q.isError) view = { key: "none", node: null }; // the list below says what is wrong
  else view = { key: "loading", node: <FormSkeleton /> };

  return (
    <Dialog open={open} onOpenChange={(o) => !o && closeTermShare()} title="Share terminal" description={<span className="wrap-anywhere">{req.name}</span>}>
      <div className="flex flex-col gap-4">
        <AutoHeight>
          <Swap k={view.key}>{view.node}</Swap>
        </AutoHeight>
        <SharedList resourceId={req.resourceId} q={q} />
      </div>
    </Dialog>
  );
}

// ---------------------------------------------------------------- who, how often, how long

type Audience = "workspace" | "everyone";
const AUDIENCES: { value: Audience; label: string; more: string; icon: LucideIcon }[] = [
  { value: "workspace", label: "Workspace", more: "Members only, signed in. In there they can read all secrets, whatever their role.", icon: UsersRound },
  { value: "everyone", label: "Everyone", more: "Whoever has the link. No account needed.", icon: Globe },
];

function AudienceSwitch({ value, onChange, everyone }: { value: Audience; onChange(a: Audience): void; everyone: boolean }) {
  const id = useId();
  const spring = useSpring("bouncy");
  const items = AUDIENCES.map((a) => ({ ...a, disabled: a.value === "everyone" && !everyone ? "Links for everyone are off here (terminal.share.everyone). An admin can turn them on." : undefined }));
  return (
    <div role="radiogroup" tabIndex={-1} aria-label="Who can open it" onKeyDown={(e) => rovingKeys(e, items, value, onChange)} className="grid grid-cols-2 rounded-lg bg-surface-2 p-1 shadow-[inset_0_0_0_1px_var(--color-line)]">
      {items.map((a) => {
        const on = a.value === value;
        return (
          <Tip key={a.value} content={a.disabled ?? a.more}>
            <button
              type="button"
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a button with role=radio is the APG radio-group pattern
              role="radio"
              aria-checked={on}
              aria-disabled={!!a.disabled || undefined}
              tabIndex={on ? 0 : -1}
              onClick={() => !a.disabled && onChange(a.value)}
              className={cn("k-ring relative isolate flex h-9 min-w-0 items-center justify-center gap-2 rounded-md px-3 text-[13px] font-medium outline-none transition-[color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:not-aria-disabled:scale-[0.98]", on ? "text-fg" : "text-fg-muted hover:not-aria-disabled:text-fg", a.disabled && "cursor-not-allowed opacity-45")}
            >
              {on && <motion.span layoutId={`aud-${id}`} transition={spring} className="absolute inset-0 -z-10 rounded-md bg-surface-3 shadow-[0_1px_0_#ffffff10_inset,0_1px_3px_color-mix(in_oklab,var(--color-shadow)_30%,transparent)]" />}
              <motion.span animate={{ scale: on ? 1.1 : 1 }} transition={spring} className={cn("shrink-0 transition-colors duration-150", on && "text-accent")}>
                <a.icon size={16} strokeWidth={1.8} aria-hidden />
              </motion.span>
              {a.label}
              <span className="sr-only">. {a.disabled ?? a.more}</span>
            </button>
          </Tip>
        );
      })}
    </div>
  );
}

/** A number with presets: the preset picked, or what is typed. */
function useChoice(initial: number, choices: { value: number }[], show: (n: number) => string) {
  const [value, setValue] = useState(initial);
  const [text, setText] = useState(() => (choices.some((c) => c.value === initial) ? "" : show(initial)));
  return { value, text, pick: (v: number) => (setValue(v), setText("")), type: setText };
}

function Form({ req, limits, onMade }: { req: TermShareRequest; limits: TerminalShareLimits; onMade(m: Made): void }) {
  const qc = useQueryClient();
  const usesList = usesChoices(useSetting("ui.terminal_share.uses_presets"), limits.maxUses);
  const lifeList = timeChoices(useSetting("ui.terminal_share.lifetime_presets"), "15m,1h,1d", limits.maxLifetimeSeconds);
  const sessList = timeChoices(useSetting("ui.terminal_share.session_presets"), "30m,1h,4h", limits.maxSessionSeconds);
  const [audience, setAudience] = useState<Audience>(limits.defaultAudience === "everyone" && limits.everyone ? "everyone" : "workspace");
  const uses = useChoice(limits.defaultUses, usesList, String);
  const life = useChoice(limits.defaultLifetimeSeconds, lifeList, timeText);
  const sess = useChoice(limits.defaultSessionSeconds, sessList, timeText);
  const [label, setLabel] = useState("");
  const [error, setError] = useState<string | null>(null);

  const n = uses.text ? Number(uses.text) : uses.value;
  const lifeS = life.text ? parseTime(life.text) : life.value;
  const sessS = sess.text ? parseTime(sess.text) : sess.value;
  const usesErr = usesError(n, limits.maxUses);
  const lifeErr = timeError(lifeS, limits.maxLifetimeSeconds, "terminal.share.max_lifetime");
  const sessErr = timeError(sessS, limits.maxSessionSeconds, "the shorter of terminal.share.max_session_lifetime and terminal.max_duration");

  const create = async () => {
    setError(null);
    try {
      const r = await termShareApi.create(req.resourceId, { audience, maxUses: n, lifetimeSeconds: lifeS, sessionSeconds: sessS, label: label.trim() || undefined });
      const link = r.url ?? linkOf(r.path);
      keepLink(r.share.id, link);
      qc.setQueryData<TerminalShareList>(termShareKey(req.envId), (l) => l && { ...l, shares: [r.share, ...l.shares.filter((s) => s.id !== r.share.id)] });
      void qc.invalidateQueries({ queryKey: termShareKey(req.envId) });
      // The click's permission may have lapsed while the request ran: then the row's copy still works.
      const copied = await navigator.clipboard.writeText(link).then(
        () => true,
        () => false,
      );
      onMade({ share: r.share, link, copied });
    } catch (e) {
      setError(errText(e));
    }
  };

  return (
    <form className="flex flex-col gap-2.5" onSubmit={(e) => e.preventDefault()}>
      <div aria-live="polite">
        <AudienceSwitch value={audience} onChange={setAudience} everyone={limits.everyone} />
        <Reveal show={audience === "everyone"}>
          <div className="pt-2">
            <Warn>
              Whoever has the link can read all secrets of <span className="wrap-anywhere">{req.name}</span>.
            </Warn>
          </div>
        </Reveal>
      </div>
      <div className="flex flex-col gap-1.5">
        <PresetField numeric label="Max uses" more="How many sessions the link gives. Opening the page costs none." choices={usesList} value={uses.value} onChange={uses.pick} text={uses.text} onText={uses.type} placeholder="Other" error={usesErr} />
        <PresetField label="Link works for" more="How long it can be opened. A session that is open by then goes on." choices={lifeList} value={life.value} onChange={life.pick} text={life.text} onText={life.type} placeholder="Other" error={lifeErr} />
        <PresetField label="Session lasts" more="Each one, from when it is opened. Then its shell is stopped." choices={sessList} value={sess.value} onChange={sess.pick} text={sess.text} onText={sess.type} placeholder="Other" error={sessErr} />
      </div>
      <Input aria-label="Note" placeholder="Note for your team (optional)" maxLength={200} value={label} onChange={(e) => setLabel(e.target.value)} />
      <ErrorNote text={error} />
      <Button type="submit" size="lg" variant="primary" icon={Link2} className="w-full" disabled={!!(usesErr || lifeErr || sessErr)} onClick={create}>
        Create link
      </Button>
    </form>
  );
}

/** What to know before the link goes out. The plain warning colour is only 3.9:1 on the light theme's white. */
const Warn = ({ children }: { children: ReactNode }) => (
  <p className="flex gap-1.5 px-1 text-xs text-pretty text-[color-mix(in_oklab,var(--color-warning)_80%,var(--color-fg))]">
    <TriangleAlert size={13} className="mt-px shrink-0" aria-hidden />
    <span className="min-w-0">{children}</span>
  </p>
);

/** As tall as the form, so nothing moves when it arrives. */
function FormSkeleton() {
  return (
    <div className="flex flex-col gap-2.5" aria-busy>
      <Skeleton className="h-11 w-full rounded-lg" />
      <div className="flex flex-col gap-1.5">
        {[0, 1, 2].map((i) => (
          <div key={i} className="flex h-8 items-center justify-between">
            <Skeleton className="h-4 w-24" />
            <Skeleton className="h-8 w-48 rounded-full" />
          </div>
        ))}
      </div>
      <Skeleton className="h-8 w-full" />
      <Skeleton className="h-9 w-full" />
    </div>
  );
}

function Off({ reason }: { reason?: string }) {
  return (
    <div role="status" className="flex gap-2.5 rounded-lg bg-surface-2 px-3.5 py-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <Info size={15} className="mt-0.5 shrink-0 text-fg-subtle" aria-hidden />
      <div>
        <p className="font-medium text-fg">Sharing terminals is off here</p>
        <p className="mt-0.5 text-pretty text-fg-muted">
          <SettingText text={reason ?? "An admin can turn it on: terminal.share.enabled."} />
        </p>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- the link

interface Made {
  share: TerminalShareView;
  link: string;
  copied: boolean;
}

function Ready({ made: { link, copied }, onAgain }: { made: Made; onAgain(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="flex flex-col gap-2.5">
      <div className="flex items-center gap-2.5" aria-live="polite">
        <motion.span initial={{ scale: reduce ? 1 : 0.5, rotate: reduce ? 0 : -25 }} animate={{ scale: 1, rotate: 0 }} transition={spring} className="grid size-7 shrink-0 place-items-center rounded-full bg-live/15 text-live">
          <Check size={15} strokeWidth={2.6} aria-hidden />
        </motion.span>
        <Say more="Kild keeps no copy of it. Once this page is reloaded, only a new link helps." className="font-medium text-fg">
          {copied ? "Link copied, ready to send" : "The link is ready"}
        </Say>
      </div>
      <CopyLine icon={Globe} title="Web terminal" text={link} what="the link" done={copied} focus />
      <CopyLine icon={SquareTerminal} title="Kild CLI" text={commandOf(link)} what="the command" />
      {/^(localhost|127\.|\[::1\])/.test(new URL(link).hostname) && (
        <Warn>
          <SettingText text="This link opens on this computer only. Set server.public_url to the address others reach this Kild at, then make a new link." />
        </Warn>
      )}
      <Button size="lg" icon={Plus} className="w-full" onClick={onAgain}>
        Make another link
      </Button>
    </div>
  );
}

/** A line that copies wherever it is clicked. */
function CopyLine({ icon: Icon, title, text, what, done = false, focus }: { icon: LucideIcon; title: string; text: string; what: string; done?: boolean; focus?: boolean }) {
  const [copied, setCopied] = useState(done ? 1 : 0); // a counter, so a second click restarts the timer
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  useEffect(() => {
    if (!copied) return;
    const t = setTimeout(() => setCopied(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [copied]);
  return (
    <button
      type="button"
      autoFocus={focus} // the button that was pressed is gone
      aria-label={`Copy ${what}`}
      title={text}
      onClick={() => void copyText(text, what).then((ok) => ok && setCopied((n) => n + 1))}
      className={cn(
        "k-ring group/copy flex w-full items-center gap-3 rounded-lg bg-surface-2 py-2 pr-2.5 pl-3.5 text-left outline-none shadow-[0_0_0_1px_var(--color-line)]",
        "transition-[background-color,box-shadow,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-surface-3 active:scale-[0.985]",
        copied > 0 && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_45%,transparent)]",
      )}
    >
      <Icon size={17} strokeWidth={1.8} className="shrink-0 text-fg-muted" aria-hidden />
      <span className="min-w-0 flex-1">
        <span className="block text-[13px] leading-5 font-medium text-fg">{title}</span>
        <span className="block truncate font-mono text-2xs text-fg-subtle">{text}</span>
      </span>
      <span className={cn("relative grid h-7 w-[74px] shrink-0 place-items-center rounded-full text-xs font-medium transition-colors duration-150", copied ? "bg-live/15 text-live" : "bg-tint/[0.06] text-fg-muted group-hover/copy:text-fg")}>
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span
            key={copied ? "y" : "n"}
            initial={{ opacity: 0, scale: reduce ? 1 : 0.6, filter: "blur(2px)" }}
            animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
            exit={{ opacity: 0, scale: reduce ? 1 : 0.6, filter: "blur(2px)", transition: { duration: 0.1 } }}
            transition={spring}
            className="inline-flex items-center gap-1"
          >
            {copied ? <Check size={13} strokeWidth={2.6} aria-hidden /> : <Copy size={13} aria-hidden />}
            {copied ? "Copied" : "Copy"}
          </motion.span>
        </AnimatePresence>
        <span aria-live="polite" className="sr-only">
          {copied ? `Copied ${what}` : ""}
        </span>
      </span>
    </button>
  );
}
