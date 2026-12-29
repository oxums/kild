// Quotas of a workspace: a meter per dimension (used / limit, tabular, colour
// backed by text), each expandable into its projects, and a dialog to edit
// limits. Limits are settings (quota.workspace.* / quota.project.*), written
// through the settings API at workspace or project scope.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ChevronRight, Gauge, Pencil, RotateCcw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { projectsQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import { useSpring } from "@/lib/motion";
import { ProblemCard, problemOf } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { teamApi, type LimitScope, type QuotaReport } from "./api";
import { formatDim, limitKey, meter, parseDim } from "./logic";
import { fail } from "./ops";
import { card, MeterBar, Section } from "./parts";
import { tm, useQuota } from "./queries";

const grid = "grid grid-cols-[20px_150px_minmax(0,1fr)_140px_44px] items-center gap-3 max-[800px]:grid-cols-[20px_minmax(0,1fr)_130px] max-[800px]:grid-rows-2 max-[800px]:gap-y-0";
// On a phone the meter and its percentage are a second line.
const meterCell = "max-[800px]:col-start-2 max-[800px]:row-start-2";
const amountCell = "max-[800px]:col-start-3 max-[800px]:row-start-1";
const pctCell = "max-[800px]:col-start-3 max-[800px]:row-start-2";

const amount = (used: number, limit: number, unit?: string) => (limit > 0 ? `${formatDim(used, unit)} / ${formatDim(limit, unit)}` : `${formatDim(used, unit)} · no limit`);

export function QuotasTab({ workspaceId, workspaceName, isAdmin }: { workspaceId: string; workspaceName: string; isAdmin: boolean }) {
  const q = useQuota(workspaceId);
  const [open, setOpen] = useState<string | null>(null);
  const [editing, setEditing] = useState(false);
  const [seq, setSeq] = useState(0);
  const dims = q.data?.dims ?? [];

  return (
    <Section
      title="Quotas"
      icon={Gauge}
      blurb="What this workspace and its projects may use together. Both the workspace and the project limit apply; deploys that would go over are refused with the limit and the setting to raise. Services without limits count quota.unset.cpu and quota.unset.memory."
      action={
        <Button
          size="sm"
          icon={Pencil}
          disabled={!isAdmin || !q.data}
          title={isAdmin ? undefined : "Only instance admins change quotas"}
          onClick={() => {
            setSeq((n) => n + 1);
            setEditing(true);
          }}
        >
          Edit limits
        </Button>
      }
    >
      <div className={card}>
        {q.isPending ? (
          Array.from({ length: 6 }, (_, i) => (
            <div key={i} className={cn(grid, "h-12 px-4", i > 0 && "border-t border-line")}>
              <span />
              <Skeleton className="h-4 w-24" />
              <Skeleton className={cn("h-1.5 w-full rounded-full", meterCell)} />
              <Skeleton className={cn("h-4 w-24", amountCell)} />
              <span />
            </div>
          ))
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : (
          dims.map((d, i) => (
            <DimRow key={d.dim} report={q.data} dim={d.dim} title={d.title} unit={d.unit} first={i === 0} open={open === d.dim} onToggle={() => setOpen(open === d.dim ? null : d.dim)} />
          ))
        )}
      </div>
      {q.data && <EditLimits key={seq} open={editing} onClose={() => setEditing(false)} report={q.data} workspaceId={workspaceId} workspaceName={workspaceName} />}
    </Section>
  );
}

function DimRow({ report, dim, title, unit, first, open, onToggle }: { report: QuotaReport; dim: string; title: string; unit?: string; first: boolean; open: boolean; onToggle(): void }) {
  const spring = useSpring("snappy");
  const used = report.usage[dim] ?? 0;
  const limit = report.limits[dim] ?? 0;
  const warnAt = useSetting("ui.team.quota_warn") / 100;
  const m = meter(used, limit, warnAt);
  const unmeasured = report.unmeasured?.includes(dim) ?? false; // database sizes arrive every db.size.interval
  const projects = useQuery(projectsQuery).data?.projects ?? [];
  const rows = Object.entries(report.projects ?? {}).map(([pid, p]) => ({ pid, name: projects.find((x) => x.id === pid)?.name ?? pid, used: p.usage[dim] ?? 0, limit: p.limits[dim] ?? 0 }));
  return (
    <div className={cn(!first && "border-t border-line")}>
      <button type="button" onClick={onToggle} aria-expanded={open} className={cn(grid, "k-ring h-12 w-full px-4 text-left transition-colors duration-150 hover:bg-tint/[0.02]")}>
        <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="grid place-items-center text-fg-subtle">
          <ChevronRight size={14} />
        </motion.span>
        <span className="truncate text-[13px] text-fg">{title}</span>
        <MeterBar fill={m.fill} tone={m.tone} label={`${title} used`} className={meterCell} />
        <span className={cn("truncate text-right font-mono text-xs text-fg-muted tabular", amountCell)}>{unmeasured ? <Tip content="Database sizes are measured every db.size.interval; the first measurement hasn't run yet.">
          <span>not measured yet</span>
        </Tip> : amount(used, limit, unit)}</span>
        <span className={cn("text-right font-mono text-2xs tabular", pctCell, m.tone === "over" ? "text-crashed" : m.tone === "warn" ? "text-warning" : "text-fg-subtle")}>{m.tone === "unlimited" || unmeasured ? "" : `${m.pct}%`}</span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden bg-canvas/40">
            {rows.length === 0 ? (
              <p className="px-4 py-3 pl-12 text-xs text-fg-subtle">No projects use this yet.</p>
            ) : (
              rows.map((r) => {
                const pm = meter(r.used, r.limit, warnAt);
                return (
                  <div key={r.pid} className={cn(grid, "h-9 px-4 max-[800px]:h-11")}>
                    <span />
                    <span className="truncate text-xs text-fg-muted">{r.name}</span>
                    <MeterBar fill={pm.fill} tone={pm.tone} label={`${title} used by ${r.name}`} className={cn("h-1", meterCell)} />
                    <span className={cn("truncate text-right font-mono text-2xs text-fg-subtle tabular", amountCell)}>{amount(r.used, r.limit, unit)}</span>
                    <span className={cn("text-right font-mono text-2xs text-fg-subtle tabular", pctCell)}>{pm.tone === "unlimited" ? "" : `${pm.pct}%`}</span>
                  </div>
                );
              })
            )}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** Where a limit is written: the workspace total, every project's default in it, or one project. */
type Target = { scope: LimitScope; id: string; level: "workspace" | "project" };

function EditLimits({ open, onClose, report, workspaceId, workspaceName }: { open: boolean; onClose(): void; report: QuotaReport; workspaceId: string; workspaceName: string }) {
  const qc = useQueryClient();
  const projects = (useQuery(projectsQuery).data?.projects ?? []).filter((p) => p.workspaceId === workspaceId);
  const [target, setTarget] = useState("ws");
  const t: Target = target === "ws" ? { scope: "workspace", id: workspaceId, level: "workspace" } : target === "each" ? { scope: "workspace", id: workspaceId, level: "project" } : { scope: "project", id: target, level: "project" };
  const current = (dim: string): number | undefined => (target === "ws" ? report.limits[dim] : target === "each" ? undefined : report.projects?.[target]?.limits[dim]);
  const [text, setText] = useState<Record<string, string>>({});
  const dims = report.dims ?? [];
  const parsed = Object.fromEntries(dims.map((d) => [d.dim, text[`${target}|${d.dim}`] === undefined ? undefined : parseDim(text[`${target}|${d.dim}`]!, d.unit)]));
  const bad = dims.some((d) => parsed[d.dim] === null);
  const changed = dims.filter((d) => parsed[d.dim] != null && parsed[d.dim] !== current(d.dim));
  const refresh = () => qc.invalidateQueries({ queryKey: tm.quota(workspaceId) });

  const save = async () => {
    try {
      for (const d of changed) await teamApi.setLimit(t.scope, t.id, limitKey(t.level, d.dim), parsed[d.dim]!);
      await refresh();
      toast({ title: `Saved ${changed.length} ${changed.length === 1 ? "limit" : "limits"}`, tone: "success" });
      onClose();
    } catch (err) {
      void refresh();
      fail("Couldn't save the limits", err);
    }
  };

  const reset = async (dim: string, title: string) => {
    try {
      await teamApi.resetLimit(t.scope, t.id, limitKey(t.level, dim));
      setText((s) => Object.fromEntries(Object.entries(s).filter(([x]) => x !== `${target}|${dim}`)));
      await refresh();
      toast({ title: `${title}: back to the inherited limit`, tone: "success", duration: 2400 });
    } catch (err) {
      fail(`Couldn't reset ${title}`, err);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title="Edit limits"
      description="Empty or 0 means unlimited. Sizes take units (10gb, 512mb; a bare number is GB), CPU takes cores or millicores (1.5, 500m). Reset goes back to what's inherited from the instance or workspace."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save} disabled={bad || !changed.length}>
            {changed.length ? `Save ${changed.length}` : "Save"}
          </Button>
        </>
      }
    >
      <Field label="Limit for">
        <Select
          value={target}
          onChange={setTarget}
          aria-label="Limit for"
          items={[
            { value: "ws", label: `${workspaceName} in total`, description: "quota.workspace.* at workspace scope" },
            { value: "each", label: "Each project (default)", description: "quota.project.* at workspace scope; a project's own limit wins" },
            ...projects.map((p) => ({ value: p.id, label: p.name, description: "quota.project.* for this project" })),
          ]}
        />
      </Field>
      <div className="mt-1 grid grid-cols-2 gap-x-4">
        {dims.map((d) => {
          const k = `${target}|${d.dim}`;
          const cur = current(d.dim);
          const err = parsed[d.dim] === null ? (d.unit === "bytes" ? "Use a size like 10gb or 512mb" : d.unit === "vCPU" ? "Use cores (1.5) or millicores (500m)" : "Use a whole number") : undefined;
          return (
            <Field key={k} label={d.title} htmlFor={`lim-${d.dim}`} error={err} hint={cur === undefined ? "Inherited unless you set it" : `Now ${cur > 0 ? formatDim(cur, d.unit) : "unlimited"} · ${limitKey(t.level, d.dim)}`}>
              <div className="flex items-center gap-1">
                <Input
                  id={`lim-${d.dim}`}
                  mono
                  inputMode="decimal"
                  spellCheck={false}
                  placeholder={cur ? formatDim(cur, d.unit) : "unlimited"}
                  value={text[k] ?? ""}
                  aria-invalid={!!err || undefined}
                  onChange={(e) => setText((s) => ({ ...s, [k]: e.target.value }))}
                />
                <IconButton label="Reset to inherited" icon={RotateCcw} size="icon-sm" onClick={() => reset(d.dim, d.title)} />
              </div>
            </Field>
          );
        })}
      </div>
    </Dialog>
  );
}
