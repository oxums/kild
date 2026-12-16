// The setup wizard after the recovery key (docs/12-ui-ux.md "First run",
// adapted): Your host → Reachability → Storage & database → Summary → First
// project. Every step can be skipped ("Skip, I'll do this later" opens the
// dashboard; the doctor page covers the same checks later).
//
// Research behind it:
// - NN/g, "Wizards: Definition and Design Recommendations": wizards suit a
//   one-time setup by a novice; show where you are and how many steps are left,
//   let people go back without losing input, end with a review step.
// - `flutter doctor` / `patrol doctor`: one line per capability with a glyph,
//   and the fix printed with the problem (here: in the chip's popover, copyable).
// - Wroblewski, "Inline Validation in Web Forms" (A List Apart, 2009): validate
//   after a typing pause, not per keystroke; the DNS test waits for the pause.
// - NN/g, "Skeleton Screens 101": placeholders in the content's exact
//   footprint, so arrival moves nothing (the chip grid reserves its rows).
// - Microsoft Windows UX guide, "Wizards": a final page that says what happens
//   next with the most likely next action first (here: Deploy from GitHub).
import { useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { GitHubSetupCard } from "@/sources/SetupCard";
import { ArrowLeft, ArrowRight, Boxes, Check as CheckIcon, Cloud, Database, Download, GitBranch, Globe, HardDrive, LayoutDashboard, Network, RotateCw, Server, Waypoints, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { focusOnMount } from "@/panel/ops";
import { getSetting, useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Spinner } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { applyComponents, downloadText, proposalsQuery, publicUrlQuery, runDoctor, setInstanceSetting, type ComponentProposal, type ComponentResult } from "./doctor-api";
import {
  defaultPicks,
  dnsPhase,
  domainOfUrl,
  hostChips,
  instanceYaml,
  parseDomain,
  publicUrlFor,
  statusWord,
  summary,
  worst,
  type Check,
  type Report,
} from "./doctor-logic";
import { AllGood, CheckChip, ChipSkeletons, CopyButton, StatusGlyph, toneText, useDebounced } from "./doctor-parts";
import { problemOf } from "./fields";
import type { PostStep, WizardState } from "./setup-wizard";

/** ui.setup.doctor_stale, read when the query asks, so a changed setting applies at once. */
const doctorStale = () => getSetting("ui.setup.doctor_stale");

export const hostQuery = {
  queryKey: ["doctor", "host"] as const,
  queryFn: ({ signal }: { signal: AbortSignal }) => runDoctor(["host"], undefined, signal),
  staleTime: doctorStale,
  retry: false,
};

export interface StepProps {
  wiz: WizardState;
  setWiz(f: (w: WizardState) => WizardState): void;
  go(s: PostStep): void;
  /** Leaves the wizard: "/" opens the dashboard (with the welcome), "/new" the new-project screen. */
  finish(to: "/" | "/new", skipped?: boolean): void;
  onError(title: string, detail?: string): void;
}

// ---------------------------------------------------------------- shared bits

function Heading({ icon: Icon, title, children }: { icon: LucideIcon; title: string; children: ReactNode }) {
  return (
    <>
      <h2 className="mb-1 flex items-center gap-2 text-base font-medium">
        <Icon size={16} className="text-fg-muted" aria-hidden />
        {title}
      </h2>
      <p className="mb-4 text-[13px] text-pretty text-fg-muted">{children}</p>
    </>
  );
}

function Footer({ back, next, nextLabel = "Continue", nextDisabled, onSkip, children }: { back?: () => void; next?: () => void | Promise<unknown>; nextLabel?: string; nextDisabled?: boolean; onSkip?: () => void; children?: ReactNode }) {
  return (
    <div className="mt-5 flex flex-col gap-2">
      <div className="flex gap-2">
        {back && (
          <Button variant="ghost" size="lg" icon={ArrowLeft} onClick={back}>
            Back
          </Button>
        )}
        {children}
        {next && (
          <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="flex-1" disabled={nextDisabled} onClick={(e) => (e.preventDefault(), next())}>
            {nextLabel}
          </Button>
        )}
      </div>
      {onSkip && (
        <button type="button" onClick={onSkip} className="k-ring self-center rounded-xs px-1 text-xs text-fg-subtle transition-colors duration-150 hover:text-fg-muted">
          Skip, I'll do this later
        </button>
      )}
    </div>
  );
}

/** A failed doctor run, explained, with retry. Same footprint as what it replaces. */
function RunError({ error, retry, className }: { error: unknown; retry(): Promise<unknown>; className?: string }) {
  const p = problemOf(error);
  return (
    <div role="alert" className={cn("flex flex-col items-center justify-center gap-2 rounded-lg bg-canvas/70 px-4 py-4 text-center shadow-[inset_0_0_0_1px_var(--color-line)]", className)}>
      <span className="text-[13px] text-fg">{p.title}</span>
      {p.detail && <span className="max-w-80 text-xs text-pretty text-fg-muted">{p.detail}</span>}
      <Button size="sm" icon={RotateCw} onClick={() => retry()}>
        Try again
      </Button>
    </div>
  );
}

/** What the selected Tailscale check says, in one line. */
function tailscaleLine(check: Check | undefined, loading: boolean): string {
  if (!check) return loading ? "Checking this host's Tailscale…" : "Couldn't check this host's Tailscale";
  switch (check.status) {
    case "ok":
      return `On your tailnet as ${check.value ?? "this host"}. Publish apps in Networking › Through a tunnel`;
    case "skip":
      return "Optional: apps on your tailnet with no open port. Rerun the installer with --with tailscale";
    default:
      return `${check.value ?? check.title}: hover the chip for the fix`;
  }
}

/**
 * This host's own Tailscale (D109), next to the reach options: whether it is
 * installed and connected, with the fix and its command in the chip's
 * popover and context menu. Not a radio: Tailscale is picked per service
 * (Networking › Through a tunnel); n/ts and e/ts are offered in Components.
 * The chip slot keeps its width while loading, so nothing moves.
 */
function TailscaleRow({ check, loading, rerun }: { check?: Check; loading: boolean; rerun: () => void }) {
  return (
    <div className="mb-3 flex items-center gap-3 rounded-lg px-3 py-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <span className="grid size-8 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
        <Waypoints size={15} strokeWidth={1.8} aria-hidden />
      </span>
      <span className="min-w-0 flex-1">
        <span className="block text-[13px] text-fg">Tailscale</span>
        {/* Two lines reserved, so the loading line and the answer have one height. */}
        <span className="line-clamp-2 min-h-8 text-xs text-pretty text-fg-muted">{tailscaleLine(check, loading)}</span>
      </span>
      <span className="w-[148px] shrink-0">{check ? <CheckChip check={check} rerun={rerun} bare /> : <ChipSkeletons count={1} />}</span>
    </div>
  );
}

/** A choice row for a radio group: the native radio carries focus and arrow keys. Later options stay visible, disabled, with when. */
function Option({
  name,
  checked,
  onSelect,
  icon: Icon,
  title,
  sub,
  later,
}: {
  name: string;
  checked: boolean;
  onSelect?: () => void;
  icon: LucideIcon;
  title: string;
  sub: ReactNode;
  later?: boolean;
}) {
  const spring = useSpring("bouncy");
  return (
    <label
      className={cn(
        "group/opt relative flex items-center gap-3 rounded-lg px-3 py-2.5 transition-[background-color,box-shadow,scale] duration-200 ease-out select-none",
        "has-focus-visible:outline-2 has-focus-visible:outline-offset-2 has-focus-visible:outline-accent",
        checked ? "bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line-strong)]" : "shadow-[inset_0_0_0_1px_var(--color-line)]",
        later ? "cursor-not-allowed opacity-60" : "cursor-default active:scale-[0.99] hover:bg-tint/[0.03]",
      )}
    >
      <input type="radio" name={name} className="sr-only" checked={checked} disabled={later} onChange={() => onSelect?.()} />
      <span className="grid size-8 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
        <Icon size={15} strokeWidth={1.8} aria-hidden />
      </span>
      <span className="min-w-0 flex-1">
        <span className="flex items-center gap-2 text-[13px] text-fg">
          {title}
          {later && <span className="rounded-full bg-surface-3 px-1.5 text-2xs leading-4 text-fg-subtle">Later release</span>}
        </span>
        <span className="block truncate text-xs text-fg-muted">{sub}</span>
      </span>
      <span
        aria-hidden
        className={cn("grid size-4 shrink-0 place-items-center rounded-full transition-colors duration-200", checked ? "bg-live text-bg" : "shadow-[inset_0_0_0_1px_var(--color-line-strong)]")}
      >
        <motion.span initial={false} animate={checked ? { scale: 1, opacity: 1 } : { scale: 0.4, opacity: 0 }} transition={spring} className="grid place-items-center">
          <CheckIcon size={10} strokeWidth={3.4} />
        </motion.span>
      </span>
    </label>
  );
}

const fmtBytes = (n?: number) => {
  if (!n) return "unknown";
  const u = ["B", "KB", "MB", "GB", "TB"];
  const i = Math.min(u.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  return `${(n / 1024 ** i).toFixed(i >= 3 ? 1 : 0)} ${u[i]}`;
};

/** True once, the first time `ok` turns true while mounted: the "all green" moment. */
function useOnceTrue(ok: boolean): number {
  const [n, setN] = useState(0);
  const done = useRef(false);
  useEffect(() => {
    if (!ok || done.current) return;
    done.current = true;
    setN(1);
  }, [ok]);
  return n;
}

// ---------------------------------------------------------------- 1. host

/** Rows the chip grid reserves (a Linux host has up to 11 chips: 6 rows of 2). */
const HOST_ROWS = 6;

export function HostStep({ go, finish }: StepProps) {
  const q = useQuery(hostQuery);
  const chips = q.data ? hostChips(q.data.checks ?? []) : [];
  const overall = q.data ? worst(chips) : null;
  const celebrate = useOnceTrue(overall === "ok");
  return (
    <>
      <Heading icon={Server} title="Your host">
        What Kild found on this machine. Hover a chip for the details and the fix; anything amber or red says what it turns off.
      </Heading>
      <div className="mb-2 flex h-6 items-center justify-between gap-2 text-xs" aria-live="polite">
        {!q.data ? (
          <span className="text-fg-subtle">{q.error ? "Couldn't check this machine" : "Looking at this machine…"}</span>
        ) : overall === "ok" ? (
          <AllGood pulse={celebrate > 0}>Everything looks good</AllGood>
        ) : (
          <span className={cn("inline-flex items-center gap-1.5", toneText[overall!])}>
            <StatusGlyph status={overall!} />
            {summary(chips)}
          </span>
        )}
        <IconButton label="Check again" icon={RotateCw} size="icon-sm" disabled={q.isPending && !q.error} onClick={() => q.refetch()} />
      </div>
      <div className="grid min-h-[232px] grid-cols-2 content-start gap-2">
        {q.error && !q.data ? (
          <RunError error={q.error} retry={() => q.refetch()} className="col-span-2 h-[232px]" />
        ) : !q.data ? (
          <ChipSkeletons count={HOST_ROWS * 2} />
        ) : (
          chips.map((c, i) => <CheckChip key={c.id} check={c} index={i} rerun={() => void q.refetch()} celebrate={celebrate} />)
        )}
      </div>
      <Footer next={() => go("reach")} onSkip={() => finish("/", true)} />
    </>
  );
}

// ---------------------------------------------------------------- 2. reachability

export function ReachStep({ wiz, setWiz, go, finish }: StepProps) {
  const net = useQuery({
    queryKey: ["doctor", "network", ""],
    queryFn: ({ signal }) => runDoctor(["network"], undefined, signal),
    staleTime: doctorStale,
    retry: false,
  });
  // Prefilled from server.public_url when it already names a real domain, until the user types.
  const pub = useQuery(publicUrlQuery);
  const input = wiz.domainInput ?? domainOfUrl(pub.data) ?? "";
  const setInput = (v: string) => setWiz((w) => ({ ...w, domainInput: v }));
  const settled = useDebounced(input, useSetting("ui.setup.dns_check_delay"));
  const parsed = parseDomain(input);
  const settledDomain = (() => {
    const p = parseDomain(settled);
    return p && "domain" in p ? p.domain : "";
  })();
  const dns = useQuery({
    queryKey: ["doctor", "dns", settledDomain],
    queryFn: ({ signal }) => runDoctor(["network"], settledDomain, signal),
    enabled: settledDomain !== "",
    staleTime: doctorStale,
    retry: false,
  });
  const phase = dnsPhase({ input, settled, fetching: dns.isFetching, hasResult: !!dns.data, failed: !!dns.error && !dns.data });
  const domain = parsed && "domain" in parsed ? parsed.domain : "";
  const chosen = wiz.choices.domain;
  const netChips = (net.data?.checks ?? []).filter((c) => c.id === "network.public_ip" || c.id.startsWith("network.port."));
  const publicIp = net.data?.host.publicIp ?? dns.data?.host.publicIp;

  return (
    <>
      <Heading icon={Globe} title="Reachability">
        How people reach the apps you deploy. Add a domain now or later; nothing here is final.
      </Heading>
      <div role="radiogroup" aria-label="How Kild is reached" className="mb-3 flex flex-col gap-1.5">
        <Option name="reach" checked icon={Network} title="Public address" sub={publicIp ? `This host answers at ${publicIp}` : "Ports 80 and 443 on this host's address"} onSelect={() => {}} />
        <Option name="reach" checked={false} later icon={Cloud} title="Cloudflare Tunnel" sub="No open ports; Cloudflare carries the traffic" />
      </div>
      <TailscaleRow check={(net.data?.checks ?? []).find((c) => c.id === "network.tailscale")} loading={!net.data && !net.error} rerun={() => void net.refetch()} />
      {/* Ports size to their content; the public address takes the rest. */}
      <div className="mb-3 grid min-h-8 grid-cols-[auto_auto_minmax(0,1fr)] gap-2">
        {net.error && !net.data ? (
          <RunError error={net.error} retry={() => net.refetch()} className="col-span-3 py-3" />
        ) : !net.data ? (
          <ChipSkeletons count={3} className="min-w-[116px]" />
        ) : (
          netChips.map((c, i) => <CheckChip key={c.id} check={c} index={i} rerun={() => void net.refetch()} />)
        )}
      </div>
      <Field
        label="Domain (optional)"
        htmlFor="setup-domain"
        hint={chosen ? `Apps will live at <name>.${chosen}` : "A domain whose A record points here, like apps.example.com. A *.domain record gives every app its own address."}
        error={phase === "invalid" && parsed && "error" in parsed ? parsed.error : undefined}
      >
        <div className="flex gap-2">
          <div className="relative flex-1">
            <Globe size={14} className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-fg-subtle" />
            <Input
              ref={focusOnMount}
              id="setup-domain"
              inputMode="url"
              autoComplete="off"
              spellCheck={false}
              placeholder="apps.example.com"
              className="h-9 pr-9 pl-8"
              aria-invalid={phase === "invalid"}
              value={input}
              onChange={(e) => setInput(e.target.value)}
            />
            <DnsVerdict phase={phase} checks={dns.data?.checks ?? []} />
          </div>
          <Button
            size="lg"
            variant={chosen && chosen === domain ? "outline" : "secondary"}
            icon={chosen && chosen === domain ? CheckIcon : undefined}
            disabled={!domain}
            className={cn("w-[132px]", chosen && chosen === domain && "text-live")}
            onClick={() => setWiz((w) => ({ ...w, choices: { ...w.choices, domain: chosen === domain ? undefined : domain } }))}
          >
            {chosen && chosen === domain ? "Using it" : "Use this domain"}
          </Button>
        </div>
      </Field>
      <DnsResult phase={phase} report={dns.data} error={dns.error} retry={() => dns.refetch()} publicIp={publicIp} />
      <Footer back={() => go("host")} next={() => go("storage")} onSkip={() => finish("/", true)} />
    </>
  );
}

/** The verdict's fixed slot inside the domain field. */
function DnsVerdict({ phase, checks }: { phase: ReturnType<typeof dnsPhase>; checks: Check[] }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const main = checks.find((c) => c.id === "network.dns");
  const key = phase === "done" && main ? main.status : phase === "checking" ? "checking" : "none";
  const hide = { opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" };
  return (
    <span className="pointer-events-none absolute top-1/2 right-2.5 grid size-4 -translate-y-1/2 place-items-center">
      <AnimatePresence initial={false} mode="popLayout">
        {key !== "none" && (
          <motion.span key={key} initial={hide} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={hide} transition={spring} className="grid place-items-center">
            {key === "checking" ? <Spinner kind="fill" size={13} className="text-fg-subtle" /> : <StatusGlyph status={main!.status} />}
          </motion.span>
        )}
      </AnimatePresence>
    </span>
  );
}

/** Record found vs expected, and the fix. A fixed two-row block plus one fix line: nothing below moves. */
function DnsResult({ phase, report, error, retry, publicIp }: { phase: ReturnType<typeof dnsPhase>; report?: Report; error: unknown; retry(): void; publicIp?: string }) {
  const rows = (report?.checks ?? []).filter((c) => c.id === "network.dns" || c.id === "network.dns.wildcard");
  const fixing = rows.find((c) => c.status !== "ok" && (c.fix || c.command));
  const show = phase === "done" || (phase === "checking" && rows.length > 0);
  return (
    <div className="flex h-[88px] flex-col gap-1 text-xs" aria-live="polite">
      {phase === "error" ? (
        <div className="flex h-full items-center justify-between gap-2 rounded-md bg-canvas/70 px-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
          <span className="min-w-0 text-fg-muted">
            <span className="text-fg">{problemOf(error).title}.</span> {problemOf(error).detail}
          </span>
          <Button size="xs" icon={RotateCw} onClick={retry}>
            Retry
          </Button>
        </div>
      ) : show ? (
        <>
          {rows.map((c) => (
            <div key={c.id} className={cn("flex h-6 items-center gap-2 transition-opacity duration-200", phase === "checking" && "opacity-50")}>
              <StatusGlyph status={c.status} size={13} />
              <span className="w-24 shrink-0 text-fg">{c.title}</span>
              <span className="min-w-0 truncate font-mono text-[11px] text-fg-muted" title={c.detail}>
                {c.value ?? statusWord[c.status]}
                {c.status !== "ok" && publicIp && <span className="text-fg-subtle"> · expected {publicIp}</span>}
              </span>
            </div>
          ))}
          <div className="flex h-8 items-center">
            {fixing ? (
              <div className="flex w-full items-center gap-1.5 rounded-md bg-canvas/70 py-0.5 pr-0.5 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
                <span className="min-w-0 flex-1 truncate text-[11.5px] text-fg" title={fixing.fix}>
                  {fixing.fix}
                </span>
                {fixing.command && (
                  <>
                    <code className="max-w-[45%] shrink-0 truncate font-mono text-[11px] text-fg-muted" title={fixing.command}>
                      {fixing.command}
                    </code>
                    <CopyButton text={fixing.command} label="Copy the command" />
                  </>
                )}
              </div>
            ) : rows.length && rows.every((c) => c.status === "ok") ? (
              <span className="text-live">DNS is ready: this domain and every app under it reach this host.</span>
            ) : null}
          </div>
        </>
      ) : (
        <span className="pt-1 text-fg-subtle">
          {phase === "typing" || phase === "checking" ? "Checking DNS once you stop typing…" : "The DNS test runs as you type: the record found, the one expected, and the fix."}
        </span>
      )}
    </div>
  );
}

// ---------------------------------------------------------------- 3. storage

export function StorageStep({ go, finish }: StepProps) {
  const host = useQuery(hostQuery);
  const h = host.data?.host;
  return (
    <>
      <Heading icon={Database} title="Storage & database">
        Where Kild keeps its own data. The defaults suit a single server; both can be changed later in Settings › Components.
      </Heading>
      <div role="radiogroup" aria-label="Database" className="mb-3 flex flex-col gap-1.5">
        <div className="text-xs font-medium text-fg-muted">Database</div>
        <Option name="db" checked icon={Database} title="SQLite" sub="Recommended · one file on this host, nothing to run" onSelect={() => {}} />
        <Option name="db" checked={false} later icon={Database} title="PostgreSQL" sub="For several servers sharing one control plane" />
      </div>
      <div role="radiogroup" aria-label="Storage" className="flex flex-col gap-1.5">
        <div className="text-xs font-medium text-fg-muted">Storage</div>
        <Option
          name="storage"
          checked
          icon={HardDrive}
          title="Local disk"
          sub={h?.dataDir ? <span className="font-mono text-[11px]">{h.dataDir} · {fmtBytes(h.diskFree)} free</span> : host.error ? "In the data directory" : <span className="k-skeleton inline-block h-3 w-48 rounded-xs align-middle" />}
          onSelect={() => {}}
        />
        <Option name="storage" checked={false} later icon={Cloud} title="S3-compatible" sub="Images, backups and build caches in a bucket" />
      </div>
      <Footer back={() => go("reach")} next={() => go("summary")} onSkip={() => finish("/", true)} />
    </>
  );
}

// ---------------------------------------------------------------- 4. summary

function SummaryCard({ icon: Icon, title, children, onChange }: { icon: LucideIcon; title: string; children: ReactNode; onChange(): void }) {
  return (
    <div className="flex items-center gap-3 rounded-lg px-3 py-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
        <Icon size={14} strokeWidth={1.8} aria-hidden />
      </span>
      <div className="min-w-0 flex-1">
        <div className="text-[13px] text-fg">{title}</div>
        <div className="truncate text-xs text-fg-muted">{children}</div>
      </div>
      <Button size="xs" variant="ghost" onClick={onChange}>
        Change
      </Button>
    </div>
  );
}

/** Rows the list shows before it scrolls (each row is 44px), so the card never outgrows the screen. */
const COMPONENT_ROWS = 4;

/**
 * The proposed components: each kind's default, then its extras indented under it (D76), ticked
 * as the server recommends (extras too while component.setup.install_all is on; any can be
 * unticked). Ones that need credentials are listed with a link to set them up, never ticked.
 * After Apply each row's status slot shows what happened, crossfading in place: fixed row
 * height, fixed status width, nothing moves.
 */
function ComponentsCard({
  q,
  picks,
  results,
  locked,
  toggle,
}: {
  q: UseQueryResult<ComponentProposal[]>;
  picks: Set<string>;
  results: Record<string, ComponentResult>;
  locked: boolean;
  toggle(c: string): void;
}) {
  const list = q.data ?? [];
  const none = q.data && list.length > 0 && list.every((p) => !p.available && !p.existing);
  return (
    <div className="rounded-lg shadow-[inset_0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-3 px-3 py-2">
        <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
          <Boxes size={14} strokeWidth={1.8} aria-hidden />
        </span>
        <div className="min-w-0 flex-1">
          <div className="text-[13px] text-fg">Components</div>
          <div className="text-xs text-pretty text-fg-muted">
            {none
              ? "This host can't run them yet; Apply still saves your settings."
              : "What apps run on. Ticked ones are created with their defaults; each kind's extras let a project pick another."}
          </div>
        </div>
      </div>
      <ul className="overflow-y-auto border-t border-line" style={{ height: COMPONENT_ROWS * 44 }} aria-busy={q.isPending || undefined}>
        {q.error && !q.data ? (
          <li className="flex h-full flex-col items-center justify-center gap-2 px-4 text-center text-xs">
            <span className="text-fg">{problemOf(q.error).title}</span>
            <span className="text-fg-muted">{problemOf(q.error).detail}</span>
            <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
              Try again
            </Button>
          </li>
        ) : !q.data ? (
          Array.from({ length: COMPONENT_ROWS }, (_, i) => (
            <li key={i} className="flex h-11 items-center gap-3 px-3">
              <Skeleton className="size-4 rounded-[5px]" />
              <span className="flex flex-col gap-1.5">
                <Skeleton className="h-3 w-40" />
                <Skeleton className="h-2.5 w-56" />
              </span>
            </li>
          ))
        ) : (
          list.map((p) => <ComponentRow key={p.component} p={p} checked={picks.has(p.component)} result={results[p.component]} locked={locked} toggle={() => toggle(p.component)} />)
        )}
      </ul>
    </div>
  );
}

function ComponentRow({ p, checked, result, locked, toggle }: { p: ComponentProposal; checked: boolean; result?: ComponentResult; locked: boolean; toggle(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const disabled = locked || !p.available || !!p.existing || !!p.needsSetup;
  const extra = p.default === false;
  const status: { key: string; node: ReactNode } = result
    ? result.status === "created"
      ? { key: "created", node: <span className="inline-flex items-center gap-1 text-live"><CheckIcon size={12} strokeWidth={2.8} aria-hidden />Created</span> }
      : result.status === "existing"
        ? { key: "existing", node: <span className="text-fg-subtle">Already set up</span> }
        : { key: "failed", node: <span className="inline-flex items-center gap-1 text-danger"><StatusGlyph status="fail" size={12} />Failed</span> }
    : p.existing
      ? { key: "existing", node: <span className="text-fg-subtle">Already set up</span> }
      : !p.available
        ? { key: "na", node: <span className="text-fg-subtle">Not available</span> }
        : p.needsSetup
          ? { key: "setup", node: <span className="text-fg-subtle">Needs setup</span> }
          : { key: "none", node: null };
  const line2 = result?.status === "failed" ? (result.error ?? "Unknown error") : (!p.available || p.needsSetup) && !p.existing ? (p.reason ?? "") : p.why;
  const hide = { opacity: 0, scale: reduce ? 1 : 0.8, filter: reduce ? "none" : "blur(2px)" };
  return (
    <li className="border-b border-line last:border-b-0">
      <label className={cn("flex h-11 items-center gap-3 px-3 select-none", extra && "pl-9", disabled ? "cursor-default" : "cursor-default hover:bg-tint/[0.03]")}>
        <input type="checkbox" className="peer sr-only" checked={checked} disabled={disabled} onChange={toggle} />
        <span
          aria-hidden
          className={cn(
            "grid size-4 shrink-0 place-items-center rounded-[5px] transition-[background-color,box-shadow,opacity] duration-150 ease-out",
            "peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent",
            checked ? "bg-live text-bg" : "bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line-strong)]",
            disabled && !checked && "opacity-40",
          )}
        >
          <motion.span initial={false} animate={checked ? { scale: 1, opacity: 1 } : { scale: 0.4, opacity: 0 }} transition={spring} className="grid place-items-center">
            <CheckIcon size={11} strokeWidth={3.2} />
          </motion.span>
        </span>
        <span className="min-w-0 flex-1">
          <span className={cn("block truncate text-xs", (!p.available || p.needsSetup) && !p.existing ? "text-fg-muted" : "text-fg")}>
            {extra ? p.name : <>{p.kindTitle} <span className="text-fg-subtle">· {p.name}</span></>} <span className="font-mono text-[10.5px] text-fg-faint">{p.component}</span>
          </span>
          <span className="relative block h-4 overflow-hidden">
            <AnimatePresence initial={false} mode="popLayout">
              <motion.span
                key={line2}
                title={line2}
                initial={{ opacity: 0, y: reduce ? 0 : 6 }}
                animate={{ opacity: 1, y: 0 }}
                exit={{ opacity: 0, y: reduce ? 0 : -6 }}
                transition={spring}
                className={cn("block truncate text-2xs", result?.status === "failed" ? "text-danger" : "text-fg-subtle")}
              >
                {line2}
              </motion.span>
            </AnimatePresence>
          </span>
        </span>
        <span className="relative flex w-[92px] shrink-0 flex-col items-end text-2xs">
          <AnimatePresence initial={false} mode="popLayout">
            <motion.span key={status.key} initial={hide} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={hide} transition={spring}>
              {status.node}
            </motion.span>
          </AnimatePresence>
          {result?.status === "failed" && (
            <Link to="/components" className="k-ring rounded-xs text-fg-muted underline-offset-2 hover:text-fg hover:underline">
              Components ›
            </Link>
          )}
          {!result && p.needsSetup && p.available && !p.existing && (
            <Link to="/components" hash={`add=${p.component}`} className="k-ring rounded-xs text-fg-muted underline-offset-2 hover:text-fg hover:underline">
              Set up ›
            </Link>
          )}
        </span>
      </label>
    </li>
  );
}

export function SummaryStep({ wiz, go, finish, onError }: StepProps) {
  const qc = useQueryClient();
  const host = useQuery(hostQuery);
  const chips = host.data ? hostChips(host.data.checks ?? []) : [];
  const overall = host.data ? worst(chips) : null;
  const domain = wiz.choices.domain;
  const proposals = useQuery(proposalsQuery);
  // Ticked rows: the defaults until the user changes one.
  const [picked, setPicked] = useState<Set<string> | null>(null);
  const picks = picked ?? defaultPicks(proposals.data ?? []);
  const [results, setResults] = useState<Record<string, ComponentResult>>({});
  const [applied, setApplied] = useState(false);
  const toApply = !applied && (!!domain || picks.size > 0);

  const apply = async () => {
    if (!toApply) return go("first");
    if (domain) {
      try {
        await setInstanceSetting("server.public_url", publicUrlFor(domain));
      } catch (err) {
        const p = problemOf(err);
        // Locked by instance.yaml or KILD_PUBLIC_URL: say where it is set.
        if (err instanceof ApiError && err.status === 409) return onError(p.title, `${p.detail ?? ""} Change it where it is set, or export this config and use that file.`.trim());
        return onError(p.title, p.detail);
      }
    }
    if (picks.size === 0) {
      toast({ title: "Settings applied", description: `Public URL is ${publicUrlFor(domain!)}.`, tone: "success" });
      return go("first");
    }
    let rs: ComponentResult[];
    try {
      rs = await applyComponents([...picks]);
    } catch (err) {
      const p = problemOf(err);
      return onError(`Couldn't create the components: ${p.title}`, p.detail);
    }
    setResults(Object.fromEntries(rs.map((r) => [r.component, r])));
    setApplied(true);
    setPicked(new Set());
    // The created kinds now have defaults: coming back to this step shows them as already set up.
    void qc.invalidateQueries({ queryKey: ["components"] });
    void qc.invalidateQueries({ queryKey: proposalsQuery.queryKey });
    const failed = rs.filter((r) => r.status === "failed");
    if (failed.length)
      onError(
        `${failed.length} of ${rs.length} component${rs.length === 1 ? "" : "s"} couldn't be created`,
        `${failed.map((r) => `${r.component}: ${r.error ?? "unknown error"}`).join(" · ")} Fix it on the Components page; everything else is ready.`,
      );
    else toast({ title: "Applied", description: `${rs.filter((r) => r.status === "created").length} components created${domain ? `, public URL ${publicUrlFor(domain)}` : ""}.`, tone: "success" });
  };

  return (
    <>
      <Heading icon={CheckIcon} title="Summary">
        Check your choices, then Apply. Export saves the settings as an instance.yaml for another server.
      </Heading>
      <div className="flex flex-col gap-2">
        <SummaryCard icon={Server} title="Host" onChange={() => go("host")}>
          {overall ? (
            <span className={cn("inline-flex items-center gap-1", toneText[overall])}>
              <StatusGlyph status={overall} size={12} />
              {summary(chips)}
            </span>
          ) : host.error ? (
            "Not checked"
          ) : (
            <span className="k-skeleton inline-block h-3 w-32 rounded-xs align-middle" />
          )}
        </SummaryCard>
        <SummaryCard icon={Globe} title="Reachability" onChange={() => go("reach")}>
          Public address · {domain ? <span className="font-mono text-[11px] text-fg">{publicUrlFor(domain)}</span> : "no domain yet"}
        </SummaryCard>
        <SummaryCard icon={Database} title="Storage & database" onChange={() => go("storage")}>
          SQLite · local disk{host.data?.host.dataDir ? <span className="font-mono text-[11px]" title={host.data.host.dataDir}> at {host.data.host.dataDir}</span> : null}
        </SummaryCard>
        <ComponentsCard
          q={proposals}
          picks={picks}
          results={results}
          locked={applied}
          toggle={(c) =>
            setPicked(() => {
              const n = new Set(picks);
              if (n.has(c)) n.delete(c);
              else n.add(c);
              return n;
            })
          }
        />
        <GitHubSetupCard blocked={toApply && domain ? "Apply first, so GitHub gets this server's new public address." : undefined} />
      </div>
      {/* Until the proposals load the label can't know Apply from Continue: a click then would skip creating them. */}
      <Footer back={() => go("storage")} next={apply} nextLabel={toApply ? "Apply" : "Continue"} nextDisabled={proposals.isPending} onSkip={() => finish("/", true)}>
        {/* Short label: the footer must fit Back, this and the widest primary label ("Continue"). */}
        <Tip content="Export as config: downloads instance.yaml">
          <Button
            variant="secondary"
            size="lg"
            icon={Download}
            aria-label="Export as config"
            onClick={() => downloadText(instanceYaml({ ...wiz.choices, dataDir: host.data?.host.dataDir }, new Date()), "instance.yaml", "application/yaml;charset=utf-8")}
          >
            Export
          </Button>
        </Tip>
      </Footer>
    </>
  );
}

// ---------------------------------------------------------------- 5. first project

function BigChoice({ icon: Icon, title, sub, primary, onClick }: { icon: LucideIcon; title: string; sub: string; primary?: boolean; onClick(): void }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={cn(
        "k-ring group/big flex items-center gap-3 rounded-lg px-3.5 py-3 text-left transition-[background-color,box-shadow,scale] duration-200 ease-out active:scale-[0.98]",
        primary ? "bg-fg text-bg hover:bg-tint" : "shadow-[inset_0_0_0_1px_var(--color-line-strong)] hover:bg-tint/[0.04]",
      )}
    >
      <span className={cn("grid size-9 shrink-0 place-items-center rounded-md", primary ? "bg-bg/10" : "bg-surface-3 text-fg-muted")}>
        <Icon size={17} strokeWidth={1.8} aria-hidden />
      </span>
      <span className="min-w-0 flex-1">
        <span className="block text-[13px] font-medium">{title}</span>
        <span className={cn("block text-xs", primary ? "text-bg/60" : "text-fg-muted")}>{sub}</span>
      </span>
      <ArrowRight size={15} aria-hidden className="transition-transform duration-200 ease-out group-hover/big:translate-x-0.5" />
    </button>
  );
}

export function FirstStep({ go, finish }: StepProps) {
  return (
    <>
      <Heading icon={GitBranch} title="Your first project">
        Kild is ready. Paste a GitHub URL and it builds and deploys it, or look around first.
      </Heading>
      <div className="flex flex-col gap-2">
        <BigChoice primary icon={GitBranch} title="Deploy from GitHub" sub="Paste a repository URL; Kild detects how to build it" onClick={() => finish("/new")} />
        <BigChoice icon={LayoutDashboard} title="Open the dashboard" sub="The doctor page keeps these checks one ⌘K away" onClick={() => finish("/")} />
      </div>
      <Footer back={() => go("summary")} />
    </>
  );
}
