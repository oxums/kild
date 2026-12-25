// The doctor page (docs/12-ui-ux.md catalogue #11, docs/18 P1): every check
// the server runs on the host, its network and its components, with what was
// found, why it matters and the exact fix; a DNS test for a domain; and the
// redacted diagnostic bundle to share with support.
//
// Research behind it:
// - `flutter doctor` / `brew doctor` / `patrol doctor`: a glyph per check, all
//   checks run even when one fails, the fix sits right under the problem, and a
//   one-line verdict on top. Filter chips (All / Problems) come from the same
//   idea as `flutter doctor`'s summary vs `-v`.
// - `tailscale bugreport` / Docker Desktop's "diagnose": one redacted bundle,
//   downloadable or copyable, with a note that secrets are stripped.
// - NN/g, "Skeleton Screens 101": skeleton rows in the rows' exact height. The
//   slow group (network: outbound lookups, a few seconds) runs after host and
//   components and sits last on the page, so its arrival moves nothing above it
//   (fix-layout-shift: late content goes below what's already read).
// - WCAG 2.2 SC 1.4.1: status is glyph + colour + word, never colour alone.
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Boxes, ClipboardCopy, Download, Globe, Network, RotateCw, Server, ShieldCheck, Stethoscope, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { ApiError } from "@/api/api";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Spinner } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { doctorBundle, downloadText, publicUrlQuery, runDoctor } from "./doctor-api";
import { domainOfUrl, isProblem, parseDomain, statusWord, summary, worst, type Check, type CheckGroup } from "./doctor-logic";
import { AllGood, checkMenu, FixLine, PartList, StatusGlyph, toneText, useDebounced } from "./doctor-parts";
import { problemOf } from "./fields";
import { SettingText } from "@/settings/SettingLink";
import { Truncated } from "@/ui/tooltip";


type Filter = "all" | "problems";

const SECTIONS: { group: CheckGroup; title: string; icon: LucideIcon; skeleton: number; blurb: string }[] = [
  { group: "host", title: "Host", icon: Server, skeleton: 9, blurb: "The machine Kild runs on." },
  { group: "components", title: "Components", icon: Boxes, skeleton: 4, blurb: "The pieces apps run on, and their health." },
  { group: "network", title: "Network", icon: Network, skeleton: 3, blurb: "Ingress ports, the public address and DNS. Makes outbound requests, so it comes last." },
];

export function DoctorPage() {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [filter, setFilter] = useState<Filter>("all");
  // Prefilled with server.public_url's domain until the user types.
  const pub = useQuery(publicUrlQuery);
  const [typed, setInput] = useState<string | null>(null);
  const input = typed ?? domainOfUrl(pub.data) ?? "";
  const settled = useDebounced(input, useSetting("ui.doctor.dns_check_delay"));
  const parsed = parseDomain(input);
  const settledParsed = parseDomain(settled);
  const domain = settledParsed && "domain" in settledParsed ? settledParsed.domain : "";

  const base = useQuery({
    queryKey: ["doctor", "page", "base"],
    queryFn: ({ signal }) => runDoctor(["host", "components"], undefined, signal),
    retry: false,
  });
  // After host and components: those answer instantly, network takes seconds.
  const net = useQuery({
    queryKey: ["doctor", "page", "network", domain],
    queryFn: ({ signal }) => runDoctor(["network"], domain || undefined, signal),
    enabled: !base.isPending,
    placeholderData: keepPreviousData,
    retry: false,
  });

  const checks = [...(base.data?.checks ?? []), ...(net.data?.checks ?? [])];
  const loaded = !!base.data && !!net.data && !net.isPlaceholderData;
  const overall = base.data ? worst(checks) : null;
  const problems = checks.filter(isProblem).length;
  // The "all green" moment, once per visit.
  const [celebrated, setCelebrated] = useState(false);
  if (loaded && overall === "ok" && !celebrated) setCelebrated(true);

  const runAgain = () => Promise.all([base.refetch(), qc.invalidateQueries({ queryKey: ["doctor", "page", "network"] })]);
  const rerun = (g: CheckGroup) => (g === "network" ? void net.refetch() : void base.refetch());

  const bundle = async (mode: "download" | "copy") => {
    let b: { text: string; fileName: string };
    try {
      b = await doctorBundle(domain || undefined);
    } catch (err) {
      const p = problemOf(err);
      toast({ title: `Couldn't build the bundle: ${p.title}`, description: p.detail, tone: "danger" });
      return;
    }
    if (mode === "download") return downloadText(b.text, b.fileName);
    try {
      await navigator.clipboard.writeText(b.text);
      toast({ title: "Bundle copied", description: `${b.text.split("\n").length} lines, secrets redacted. Read it before you paste it anywhere.`, tone: "success" });
    } catch {
      toast({ title: "Couldn't copy the bundle", description: "The browser blocked clipboard access. Download it instead.", tone: "danger", action: { label: "Download", onClick: () => downloadText(b.text, b.fileName) } });
    }
  };

  const headerMenu = useContextMenu(() => [
    { kind: "item", label: "Run again", icon: RotateCw, onSelect: () => void runAgain() },
    { kind: "item", label: filter === "all" ? "Show only problems" : "Show all checks", checked: filter === "problems", onSelect: () => setFilter((f) => (f === "all" ? "problems" : "all")) },
    { kind: "separator" },
    { kind: "item", label: "Download diagnostic bundle", icon: Download, onSelect: () => void bundle("download") },
    { kind: "item", label: "Copy bundle", icon: ClipboardCopy, onSelect: () => void bundle("copy") },
  ]);

  if (base.error && !base.data) {
    const e = base.error;
    const p = problemOf(e);
    const forbidden = e instanceof ApiError && e.status === 403;
    return (
      <div className="mx-auto flex h-full max-w-3xl flex-col justify-center px-2">
        <EmptyState
          icon={forbidden ? ShieldCheck : Stethoscope}
          title={p.title}
          body={p.detail ?? "The server answered with an error. Run the checks again; if it keeps failing, `kild doctor` on the host prints the same report."}
          action={
            <div className="flex gap-2">
              <Button size="sm" icon={RotateCw} onClick={() => base.refetch()}>
                Try again
              </Button>
              {forbidden && (
                <Button size="sm" variant="ghost" onClick={() => navigate({ to: "/" })}>
                  Open the dashboard
                </Button>
              )}
            </div>
          }
        />
      </div>
    );
  }

  return (
    <div className="mx-auto flex h-full max-w-3xl flex-col gap-6 overflow-y-auto px-2 pt-6 pb-16">
      <header onContextMenu={headerMenu} className="flex items-end justify-between gap-4">
        <div className="min-w-0">
          <h1 className="font-display text-2xl font-semibold">Doctor</h1>
          <div className="flex h-5 items-center text-[13px]" aria-live="polite">
            {!overall ? (
              <span className="text-fg-subtle">Checking this instance…</span>
            ) : overall === "ok" && loaded ? (
              <AllGood pulse={celebrated}>All checks pass</AllGood>
            ) : (
              <span className={cn("inline-flex items-center gap-1.5", overall === "ok" ? "text-fg-muted" : toneText[overall])}>
                <StatusGlyph status={overall} />
                {overall === "ok" ? "Host and components look good" : summary(checks)}
                {!loaded && <span className="text-fg-subtle"> · checking the network…</span>}
              </span>
            )}
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-3">
          <LastRun at={base.data?.at} />
          <Button icon={RotateCw} onClick={runAgain}>
            Run again
          </Button>
        </div>
      </header>

      <div className="flex flex-wrap items-start justify-between gap-3">
        <Segmented
          aria-label="Which checks to show"
          value={filter}
          onChange={setFilter}
          items={[
            { value: "all", label: "All" },
            // The count is in the verdict above: a label that changes width would shift the pill.
            { value: "problems", label: "Problems", title: problems ? `${problems} warning${problems === 1 ? "" : "s"} or problem${problems === 1 ? "" : "s"}` : "No problems" },
          ]}
        />
        <Field
          className="w-72"
          hint={domain ? `Checking ${domain} and *.${domain}` : "A domain to test its DNS against this host"}
          error={parsed && "error" in parsed ? parsed.error : undefined}
        >
          <div className="relative">
            <Globe size={14} className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-fg-subtle" />
            <Input
              aria-label="Domain for the DNS checks"
              inputMode="url"
              spellCheck={false}
              autoComplete="off"
              placeholder="apps.example.com"
              className="h-8 pr-8 pl-8"
              value={input}
              onChange={(e) => setInput(e.target.value)}
            />
            <span className="pointer-events-none absolute top-1/2 right-2.5 grid size-4 -translate-y-1/2 place-items-center">
              {net.isFetching && !!domain && <Spinner kind="fill" size={13} className="text-fg-subtle" />}
            </span>
          </div>
        </Field>
      </div>

      {SECTIONS.map((s) => {
        const q = s.group === "network" ? net : base;
        const rows = checks.filter((c) => c.group === s.group);
        const shown = filter === "problems" ? rows.filter(isProblem) : rows;
        const pending = s.group === "network" ? !net.data : !base.data;
        return (
          <section key={s.group} className="flex flex-col gap-2">
            <h2 className="flex items-center gap-2 text-xs font-medium text-fg-subtle">
              <s.icon size={13} aria-hidden />
              {s.title}
              <span className="font-normal text-fg-faint">{s.blurb}</span>
              {s.group === "network" && net.isFetching && !pending && <Spinner kind="fill" size={11} className="ml-auto" />}
            </h2>
            <div className="overflow-hidden rounded-lg bg-surface shadow-[inset_0_0_0_1px_var(--color-line)]">
              {pending && q.error ? (
                <div className="flex items-center justify-between gap-3 px-3 py-3 text-[13px]">
                  <span className="min-w-0">
                    <span className="text-fg">{problemOf(q.error).title}</span> <span className="text-xs text-fg-muted">{problemOf(q.error).detail}</span>
                  </span>
                  <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
                    Retry
                  </Button>
                </div>
              ) : pending ? (
                Array.from({ length: s.skeleton + (s.group === "network" && domain ? 2 : 0) }, (_, i) => <SkeletonRow key={i} />)
              ) : shown.length === 0 ? (
                <div className="flex h-10 items-center gap-2 px-3 text-[13px] text-fg-muted">
                  <StatusGlyph status="ok" size={13} />
                  {rows.length === 0 ? (s.group === "components" ? "No components are installed." : "Nothing to check here.") : "No problems here."}
                </div>
              ) : (
                <ul>
                  <AnimatePresence initial={false}>
                    {shown.map((c, i) => (
                      <Row key={c.id} check={c} index={i} rerun={() => rerun(s.group)} />
                    ))}
                  </AnimatePresence>
                </ul>
              )}
            </div>
          </section>
        );
      })}

      <section className="flex items-center justify-between gap-4 rounded-lg px-3 py-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <div className="min-w-0">
          <div className="text-[13px] text-fg">Diagnostic bundle</div>
          <div className="text-xs text-pretty text-fg-muted">
            Every check, host facts, changed settings and recent component logs in one text file. Secrets, tokens, passwords and keys are redacted; read it before sharing.
          </div>
        </div>
        <div className="flex shrink-0 gap-2">
          <Button icon={ClipboardCopy} onClick={() => bundle("copy")}>
            Copy bundle
          </Button>
          <Button icon={Download} variant="primary" onClick={() => bundle("download")}>
            Download
          </Button>
        </div>
      </section>
    </div>
  );
}

/** "Checked 2m ago", kept fresh. Fixed width so the button beside it never moves. */
function LastRun({ at }: { at?: string }) {
  const [now, setNow] = useState(Date.now);
  const tick = useSetting("ui.doctor.clock_tick");
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), tick);
    return () => clearInterval(t);
  }, [tick]);
  return (
    <span className="w-28 text-right text-xs text-fg-subtle tabular-nums" title={at ? new Date(at).toLocaleString() : undefined}>
      {at ? `Checked ${ago(at, Math.max(now, Date.parse(at)))}` : ""}
    </span>
  );
}

function SkeletonRow() {
  return (
    <div className="flex h-10 items-center gap-3 border-b border-line px-3 last:border-b-0">
      <Skeleton className="size-3.5 rounded-full" />
      <Skeleton className="h-3 w-28" />
      <Skeleton className="ml-auto h-3 w-20" />
    </div>
  );
}

/** One check: glyph, title, value; problems also show the detail and the fix. */
function Row({ check: c, index, rerun }: { check: Check; index: number; rerun(): void }) {
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const menu = useContextMenu(() => checkMenu(c, rerun));
  const open = c.parts || (c.status !== "ok" && (c.detail || c.fix || c.command));
  return (
    <motion.li
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, y: reduce ? 0 : 4 }}
      animate={{ opacity: 1, y: 0, transition: { ...spring, delay: Math.min(index, 12) * 0.02 } }}
      exit={{ opacity: 0, transition: { duration: 0.12 } }}
      onContextMenu={menu}
      className="border-b border-line last:border-b-0"
    >
      <div className="flex min-h-10 items-center gap-3 px-3">
        <StatusGlyph status={c.status} size={14} />
        <span className="shrink-0 text-[13px] text-fg">{c.title}</span>
        <span className="ml-auto min-w-0 truncate text-right font-mono text-[11.5px] text-fg-muted" title={c.value}>
          {c.value ?? <span className="font-sans text-fg-subtle">{statusWord[c.status]}</span>}
        </span>
      </div>
      {open ? (
        <div className="-mt-1 flex flex-col gap-2 pr-3 pb-3 pl-[38px]">
          {c.detail && (
            <p className="text-xs text-pretty text-fg-muted">
              <SettingText text={c.detail} />
            </p>
          )}
          {c.parts && <PartList parts={c.parts} className="py-1" />}
          <FixLine fix={c.fix} command={c.command} />
        </div>
      ) : c.detail && c.status === "ok" ? (
        <Truncated as="p" className="-mt-2 pr-3 pb-2 pl-[38px] text-2xs text-fg-subtle">{c.detail}</Truncated>
      ) : null}
    </motion.li>
  );
}
