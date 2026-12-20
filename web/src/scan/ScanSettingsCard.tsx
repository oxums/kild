// Settings › Image scanning (D203). At instance scope: the scanner's
// downloadable parts (Syft, Grype, the vulnerability database) as
// DownloadRows (web/src/ui/download-row.tsx, shared with GeoIP), with
// Download all. Nothing downloads until an admin clicks or turns on
// scan.enabled; that triggers the downloads and they show here. At project
// scope: the project's ignores, each with its reason and expiry, and Stop
// ignoring. Live: scan.tool on the instance topic carries one tool's state
// and the progress of its download.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Boxes, Database, Download, EyeOff, Radar, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { copy, errorText } from "@/panel/ops";
import { parseScope } from "@/settings/links";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DownloadRow, downloadable, type DownloadState } from "@/ui/download-row";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { REASONS, scanApi, scanKey, type ScanIgnore, type ScanTool, type ScanToolsView } from "./api";

export function ScanSettingsCard({ scope }: { scope?: string }) {
  const r = parseScope(scope);
  if (r?.scope === "project" && r.id) return <IgnoresCard projectId={r.id} />;
  if (r && r.scope !== "instance") return <p className="px-4 py-3 text-xs text-fg-muted">The policy and severity apply here; ignores are kept per project.</p>;
  return <ToolsCard />;
}

const ICONS = { syft: Boxes, grype: Radar, db: Database } as const;

const REMOVE: Record<ScanTool["name"], string> = {
  syft: "Images can't be scanned until Syft is back. Deployments go ahead; their reports say they were not scanned.",
  grype: "Images can't be matched against advisories until Grype is back. Deployments go ahead; their reports say they were not scanned.",
  db: "Scans and the daily re-check stop until the database is downloaded again (about 250 MB).",
};

export function toolState(t: ScanTool): DownloadState {
  switch (t.state) {
    case "downloading":
      return { kind: "downloading", done: t.progress?.done ?? 0, total: t.progress?.total || undefined, phase: t.progress?.phase };
    case "installed":
      return { kind: "installed", version: t.version ?? "", size: t.size, date: t.date };
    case "update":
      return { kind: "update", version: t.version ?? "", latest: t.latest ?? "", size: t.size, date: t.date };
    case "failed":
      return { kind: "failed", what: t.problem?.what ?? "The download failed", why: t.problem?.why, fix: t.problem?.fix };
    default:
      return { kind: "missing" };
  }
}

function ToolsCard() {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: scanKey.tools, queryFn: () => scanApi.tools() });
  useTopic("instance", (ev: Event) => {
    if (ev.kind !== "scan.tool" || ev.payload.case !== "json") return;
    const t = parseJsonBytes<ScanTool>(ev.payload.value);
    qc.setQueryData<ScanToolsView>(scanKey.tools, (v) => v && { ...v, tools: (v.tools ?? []).map((x) => (x.name === t.name ? t : x)) });
  });
  const act = (what: string, f: () => Promise<ScanToolsView | ScanTool>) => async () => {
    try {
      const v = await f();
      if ("tools" in v) qc.setQueryData(scanKey.tools, v);
      else qc.setQueryData<ScanToolsView>(scanKey.tools, (o) => o && { ...o, tools: (o.tools ?? []).map((x) => (x.name === v.name ? v : x)) });
    } catch (e) {
      toast({ title: `Couldn't ${what}`, description: errorText(e), tone: "danger" });
    }
  };
  if (q.error) return <p className="px-4 py-3 text-xs text-crashed">Couldn't load the scanner tools: {errorText(q.error)}</p>;
  const v = q.data;
  const tools = v?.tools ?? [];
  const states = tools.map(toolState);
  const n = downloadable(states);
  const ready = tools.length > 0 && tools.every((t) => t.state === "installed" || t.state === "update");
  return (
    <div className="flex flex-col gap-2 px-4 py-3">
      <div className="flex min-h-7 items-center gap-2">
        <p className="min-w-0 flex-1 text-xs text-fg-muted">
          {!v
            ? " "
            : !v.enabled
              ? "Scanning is off (scan.enabled). Turning it on downloads what's missing; nothing is fetched before."
              : ready
                ? "Every new image is scanned after it is built or pulled."
                : "Scanning is on, but images are not scanned until every part below is here."}
        </p>
        <Button size="sm" icon={Download} disabled={!n} title={n ? undefined : "Everything is downloaded and current"} onClick={act("download", () => scanApi.downloadAll())}>
          Download all{n > 1 ? ` (${n})` : ""}
        </Button>
      </div>
      {!v ? (
        [0, 1, 2].map((i) => <Skeleton key={i} className="h-[66px] rounded-lg" />)
      ) : (
        tools.map((t, i) => (
          <DownloadRow
            key={t.name}
            name={t.title}
            description={`${t.description} · ${t.platform}`}
            icon={ICONS[t.name]}
            state={states[i]!}
            path={t.path}
            downloadSize={t.downloadSize}
            onDownload={act("download", () => scanApi.download(t.name))}
            onRemove={act("remove", () => scanApi.removeTool(t.name))}
            onCheck={act("check for updates", () => scanApi.checkTool(t.name))}
            removeWarning={REMOVE[t.name]}
          />
        ))
      )}
      <p className="text-2xs text-fg-subtle">
        Syft and Grype by Anchore, Apache 2.0. Binaries are checked against pinned SHA-256 sums; the database refreshes every scan.db.interval.
      </p>
    </div>
  );
}

function IgnoresCard({ projectId }: { projectId: string }) {
  const q = useQuery({ queryKey: scanKey.ignores(projectId), queryFn: () => scanApi.ignores(projectId) });
  if (q.error) return <p className="px-4 py-3 text-xs text-crashed">Couldn't load this project's ignores: {errorText(q.error)}</p>;
  const list = q.data;
  return (
    <div className="flex flex-col gap-1 px-4 py-3">
      <p className="pb-1 text-xs text-fg-muted">
        Vulnerabilities this project ignores until they expire. Add one from a deployment's Security tab; SPDX and CycloneDX exports are there too.
      </p>
      {!list ? (
        <Skeleton className="h-9 rounded-md" />
      ) : list.length === 0 ? (
        <p className="flex h-9 items-center gap-2 text-xs text-fg-subtle">
          <EyeOff className="size-3.5" /> Nothing ignored.
        </p>
      ) : (
        <AnimatePresence initial={false}>
          {list.map((ig) => (
            <IgnoreRow key={ig.id} ig={ig} projectId={projectId} />
          ))}
        </AnimatePresence>
      )}
    </div>
  );
}

function IgnoreRow({ ig, projectId }: { ig: ScanIgnore; projectId: string }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const [now] = useState(Date.now);
  const expired = new Date(ig.expires).getTime() <= now;
  const reason = REASONS.find((r) => r.value === ig.reason)?.label ?? ig.reason;
  const stop = async () => {
    if (!(await confirm({ title: `Stop ignoring ${ig.vuln}?`, body: "It counts against the policy again: a block policy holds the next deployment that has it.", confirmLabel: "Stop ignoring", danger: true }))) return;
    try {
      await scanApi.unignore(projectId, ig.id);
      await qc.invalidateQueries({ queryKey: ["scan"] });
    } catch (e) {
      toast({ title: "Couldn't stop ignoring it", description: errorText(e), tone: "danger" });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Stop ignoring", icon: Undo2, danger: true, onSelect: () => void stop() },
    { kind: "item", label: "Copy advisory id", onSelect: () => void copy(ig.vuln, "Advisory id") },
  ]);
  return (
    <motion.div
      layout="position"
      initial={{ opacity: 0, y: -4 }}
      animate={{ opacity: 1, y: 0 }}
      exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
      transition={spring}
      className="flex h-9 items-center gap-3 rounded-md px-2 text-xs hover:bg-tint/[0.04]"
      onContextMenu={menu}
    >
      <span className="w-40 shrink-0 truncate font-mono">{ig.vuln}</span>
      <span className="min-w-0 flex-1 truncate text-fg-muted" title={ig.note}>
        {reason}
        {ig.note ? ` · ${ig.note}` : ""}
      </span>
      <span className={expired ? "shrink-0 text-paused" : "shrink-0 text-fg-subtle tabular"} title={new Date(ig.expires).toLocaleString()}>
        {expired ? "Expired" : `Until ${new Date(ig.expires).toLocaleDateString()}`} · {ig.byName || ig.by}, {ago(ig.createdAt)}
      </span>
      <Button size="xs" variant="ghost" icon={Undo2} onClick={stop}>
        Stop
      </Button>
    </motion.div>
  );
}
