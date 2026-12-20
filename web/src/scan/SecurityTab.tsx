// A deployment's Security tab (D203): the scan of the image it runs.
// - A scan that could not run says what, why and the fix, and offers to run
//   again; it never reads as clean (Harbor and Docker Scout show "not
//   scanned" the same way).
// - Severity chips filter the table; "Fixable only" keeps rows with a fixed
//   version (Docker Scout's default view). Counts are after the project's
//   active ignores; ignored rows stay listed, dimmed, with their expiry.
// - Each row's context menu (and its ⋯ button) has Ignore… (reason and
//   expiry required), Stop ignoring, Open advisory and Copy.
// - Fixed heights for the status line and rows, tabular numbers: nothing
//   moves when a scan finishes or a filter changes.
/* oxlint-disable jsx-a11y/prefer-tag-over-role -- an ARIA grid table: its rows are spring-animated motion.divs with context menus, which <tr> cannot be */
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { AlertTriangle, ArrowUpRight, Copy, Ellipsis, Eye, EyeOff, FileDown, RotateCw, ShieldAlert, ShieldCheck } from "lucide-react";
import { useState } from "react";
import { envQuery } from "@/api/queries";
import type { Deployment } from "@/api/types";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { useTopic } from "@/live/LiveProvider";
import { copy, errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { scanApi, scanKey, type SbomFormat, type ScanDeploymentScan, type ScanFinding, type Severity } from "./api";
import { IgnoreDialog } from "./IgnoreDialog";
import { SeverityChips, sevDot } from "./severity";

const RUNNING = new Set(["queued", "scanning"]);

export function useDeploymentScan(id: string, envId: string) {
  const poll = useSetting("ui.scan.poll_interval");
  const qc = useQueryClient();
  useTopic(`env.${envId}`, (ev) => {
    if (ev.kind === "scan.report") void qc.invalidateQueries({ queryKey: scanKey.deployment(id) });
  });
  return useQuery({
    queryKey: scanKey.deployment(id),
    queryFn: () => scanApi.deployment(id),
    refetchInterval: (q) => (q.state.data && RUNNING.has(q.state.data.state) ? poll : false),
  });
}

/** The tab's label: a count of what the policy flags, so it shows without opening the tab. */
export function securityLabel(v: ScanDeploymentScan | undefined): string {
  return v?.flagged ? `Security · ${v.flagged}` : "Security";
}

export function SecurityTab({ d }: { d: Deployment }) {
  const { data: v, error, isPending } = useDeploymentScan(d.id, d.environmentId);
  const projectId = useQuery({ ...envQuery(d.environmentId), select: (e) => e.environment.projectId }).data ?? "";
  const qc = useQueryClient();
  const rescan = async () => {
    try {
      qc.setQueryData(scanKey.deployment(d.id), await scanApi.rescan(d.id));
    } catch (e) {
      toast({ title: "The scan did not start", description: errorText(e), tone: "danger" });
    }
  };
  const report = v?.report;
  const exportAs = (f: SbomFormat) => () => {
    if (!report) return;
    scanApi.sbom(report.digest, report.platform, f).catch((e: unknown) => toast({ title: "Export failed", description: errorText(e), tone: "danger" }));
  };
  const canExport = report && report.packages > 0 ? false : "There is no bill of materials yet: the scan has not made one";
  const exportEntries: MenuEntry[] = [
    { kind: "item", label: "SPDX (JSON)", icon: FileDown, disabled: canExport, onSelect: exportAs("spdx") },
    { kind: "item", label: "CycloneDX (JSON)", icon: FileDown, disabled: canExport, onSelect: exportAs("cyclonedx") },
    { kind: "item", label: "Syft (JSON)", icon: FileDown, disabled: canExport, onSelect: exportAs("syft") },
  ];

  return (
    <div className="flex flex-col gap-3">
      <div className="flex min-h-7 items-center gap-2">
        <Status v={v} pending={isPending} error={error} />
        <span className="flex-1" />
        <DropdownMenu
          align="end"
          entries={exportEntries}
          trigger={
            <Button size="xs" variant="ghost" icon={FileDown}>
              Export
            </Button>
          }
        />
        <Button size="xs" variant="ghost" icon={RotateCw} disabled={!v?.enabled || (v && RUNNING.has(v.state))} onClick={rescan}>
          Scan again
        </Button>
      </div>
      {v && <Body v={v} projectId={projectId} />}
    </div>
  );
}

function Status({ v, pending, error }: { v?: ScanDeploymentScan; pending: boolean; error: unknown }) {
  let icon = <SpinnerClassic size={14} />;
  let text = "Reading the scan…";
  if (error) {
    icon = <AlertTriangle size={14} className="text-danger" aria-hidden />;
    text = errorText(error);
  } else if (!pending && v) {
    if (RUNNING.has(v.state)) text = v.state === "queued" ? "Waiting to scan…" : "Scanning the image…";
    else if (v.state === "done" && v.flagged > 0) {
      icon = <ShieldAlert size={14} className="text-danger" aria-hidden />;
      text = `${v.flagged} at or above ${v.severity} · policy ${v.policy}`;
    } else if (v.state === "done") {
      icon = <ShieldCheck size={14} className="text-live" aria-hidden />;
      text = v.effective.total ? `Nothing at or above ${v.severity}` : "No known vulnerabilities";
    } else {
      icon = <AlertTriangle size={14} className="text-warning" aria-hidden />;
      text = ({ none: "Not scanned", empty: "Nothing to scan", unavailable: "Scanner not available", skipped: "Scan skipped", failed: "Scan failed" } as Record<string, string>)[v.state] ?? v.state;
    }
  }
  return (
    <span className="flex min-w-0 items-center gap-2 text-[13px]" aria-live="polite">
      <span className="grid size-4 shrink-0 place-items-center">{icon}</span>
      <span className="truncate">{text}</span>
      {v?.report?.matchedAt && v.state === "done" && <span className="shrink-0 font-mono text-2xs text-fg-subtle">{ago(v.report.matchedAt)}</span>}
    </span>
  );
}

function Body({ v, projectId }: { v: ScanDeploymentScan; projectId: string }) {
  const [sev, setSev] = useState<Severity | null>(null);
  const [fixable, setFixable] = useState(false);
  const [all, setAll] = useState(false);
  const [ignoring, setIgnoring] = useState<ScanFinding | null>(null);
  const shown = useSetting("ui.scan.rows_shown");
  const findings = v.report?.findings ?? [];
  const rows = findings.filter((f) => (!sev || f.severity === sev) && (!fixable || (f.fixedIn?.length ?? 0) > 0)); // at most scan.report.max_findings
  const visible = all ? rows : rows.slice(0, shown);

  if (v.problem && v.state !== "done") {
    return (
      <div role="note" className="flex gap-2 rounded-md bg-warning/8 px-3 py-2.5 text-xs leading-[18px] text-pretty">
        <AlertTriangle aria-hidden size={14} className="mt-0.5 shrink-0 text-warning" />
        <div className="flex min-w-0 flex-col gap-1 select-text">
          <p className="font-medium text-fg first-letter:uppercase">{v.problem.what}</p>
          {v.problem.why && <p className="text-fg-muted first-letter:uppercase">{v.problem.why}</p>}
          {v.problem.fix && (
            <p className="text-fg-muted">
              <span className="text-fg-subtle">Fix: </span>
              {v.problem.fix}
            </p>
          )}
          {v.state !== "none" && <p className="text-fg-subtle">This image is not known to be clean.</p>}
        </div>
      </div>
    );
  }
  if (v.state !== "done") return null;
  return (
    <div className="flex flex-col gap-2.5">
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
        <SeverityChips counts={v.effective} active={sev} onToggle={setSev} />
        <label className="flex items-center gap-2 text-xs text-fg-muted">
          <Switch checked={fixable} onCheckedChange={setFixable} aria-label="Fixable only" />
          Fixable only <span className="font-mono tabular text-fg-subtle">{v.effective.fixable}</span>
        </label>
      </div>
      {v.dbStale && <p className="text-2xs text-warning">The vulnerability database is older than scan.db.max_age_warn: newer advisories may be missing.</p>}
      {findings.length === 0 ? (
        <p className="py-6 text-center text-xs text-fg-subtle">{v.report?.packages ?? 0} packages, no known vulnerabilities.</p>
      ) : (
        <div role="table" aria-label="Findings" className="flex flex-col text-xs">
          <div role="row" className="grid h-7 grid-cols-[minmax(0,1.3fr)_minmax(0,1.2fr)_minmax(0,0.9fr)_minmax(0,1fr)_28px] items-center gap-3 border-b border-line px-1 text-2xs text-fg-subtle">
            <span role="columnheader">Advisory</span>
            <span role="columnheader">Package</span>
            <span role="columnheader">Version</span>
            <span role="columnheader">Fixed in</span>
            <span />
          </div>
          <AnimatePresence initial={false}>
            {visible.map((f) => (
              <Row key={f.id + "|" + f.package + "|" + f.version} f={f} ignoredUntil={v.ignored[f.id]?.expires} ignoreId={v.ignored[f.id]?.id} projectId={projectId} onIgnore={() => setIgnoring(f)} />
            ))}
          </AnimatePresence>
          {rows.length === 0 && <p className="py-6 text-center text-xs text-fg-subtle">Nothing matches the filter.</p>}
          {rows.length > visible.length && (
            <Button size="xs" variant="ghost" className="mt-1 self-start" onClick={() => setAll(true)}>
              Show all {rows.length}
            </Button>
          )}
          {v.report?.truncated && (
            <p className="mt-1 text-2xs text-fg-subtle">
              Showing the {findings.length} most severe of {v.report.counts.total} findings (scan.report.max_findings); the counts cover them all.
            </p>
          )}
        </div>
      )}
      <IgnoreDialog projectId={projectId} finding={ignoring} open={!!ignoring} onClose={() => setIgnoring(null)} />
    </div>
  );
}

function Row({ f, ignoredUntil, ignoreId, projectId, onIgnore }: { f: ScanFinding; ignoredUntil?: string; ignoreId?: string; projectId: string; onIgnore: () => void }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const fix = f.fixedIn?.join(", ") ?? "";
  const entries = (): MenuEntry[] => [
    ignoreId
      ? {
          kind: "item",
          label: "Stop ignoring",
          icon: Eye,
          onSelect: () =>
            void scanApi
              .unignore(projectId, ignoreId)
              .then(() => qc.invalidateQueries({ queryKey: ["scan"] }))
              .catch((e: unknown) => toast({ title: "Could not stop ignoring", description: errorText(e), tone: "danger" })),
        }
      : { kind: "item", label: "Ignore…", icon: EyeOff, disabled: projectId ? false : "Loading the project…", onSelect: onIgnore },
    { kind: "separator" },
    { kind: "item", label: "Open advisory", icon: ArrowUpRight, disabled: f.url ? false : "The scanner gave no link for this advisory", onSelect: () => window.open(f.url, "_blank", "noopener") },
    { kind: "item", label: "Copy advisory id", icon: Copy, onSelect: () => void copy(f.id, "Advisory id") },
    { kind: "item", label: "Copy fixed version", icon: Copy, disabled: fix ? false : "No fixed version is known", onSelect: () => void copy(fix, "Fixed version") },
  ];
  const menu = useContextMenu(entries);
  return (
    <motion.div
      role="row"
      layout={reduce ? false : "position"}
      initial={reduce ? false : { opacity: 0 }}
      animate={{ opacity: 1 }}
      exit={{ opacity: 0, transition: { duration: 0.1 } }}
      transition={spring}
      onContextMenu={menu}
      className={cn(
        "group/row grid h-8 grid-cols-[minmax(0,1.3fr)_minmax(0,1.2fr)_minmax(0,0.9fr)_minmax(0,1fr)_28px] items-center gap-3 rounded-sm px-1 hover:bg-tint/[0.04]",
        ignoredUntil && "text-fg-subtle",
      )}
    >
      <span role="cell" className="flex min-w-0 items-center gap-2">
        <span aria-label={f.severity} title={f.severity} className={cn("size-1.5 shrink-0 rounded-full", ignoredUntil ? "bg-fg-faint" : sevDot[f.severity])} />
        {f.url ? (
          <a href={f.url} target="_blank" rel="noopener noreferrer" className="truncate font-mono hover:underline">
            {f.id}
          </a>
        ) : (
          <span className="truncate font-mono">{f.id}</span>
        )}
      </span>
      <span role="cell" className="truncate" title={f.location}>
        {f.package}
        {ignoredUntil && <span className="ml-1.5 text-2xs text-fg-faint">ignored until {new Date(ignoredUntil).toLocaleDateString()}</span>}
      </span>
      <span role="cell" className="truncate font-mono text-fg-muted">
        {f.version}
      </span>
      <span role="cell" className={cn("truncate font-mono", fix ? "text-live" : "text-fg-faint")}>
        {fix || "no fix"}
      </span>
      <span role="cell" className="flex justify-end opacity-0 transition-opacity group-hover/row:opacity-100 focus-within:opacity-100">
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label="More" size="icon-sm" icon={Ellipsis} />} />
      </span>
    </motion.div>
  );
}
