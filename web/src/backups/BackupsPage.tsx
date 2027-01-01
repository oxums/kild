// Settings › Backups: destinations (add local or S3 with inline validation,
// test with a result card, default, delete), every resource's policy in an
// environment (one request), recent failures, restore-test health, instance
// export (options, progress, download, the import command) and the system
// database (engine, version, schema, size, and how to switch engines).
// Layout follows macOS System Settings like the rest of Settings: inset cards
// of rows; every row has a context menu with the same actions as its buttons.
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { AlertTriangle, ArrowLeft, Check, Cloud, Database, Download, FolderClosed, HardDriveDownload, MoreHorizontal, Pencil, Plus, ShieldCheck, Trash2, Wifi, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { setAppContext, useAppContext } from "@/app/context";
import { backupsSettingsRoute } from "@/app/router";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { ago, bytes, duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { openRecoveryKey } from "@/settings/security";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { backups } from "./api";
import { useBackupsLive } from "./live";
import { backupTone, explainSchedule, isStale, problemOf, retentionSummary, testRunning, type Subject } from "./logic";
import { destinationMenu, exportMenu } from "./menus";
import * as ops from "./ops";
import { ProblemCard, StateDot } from "./parts";
import { bk, useDestinations, useExports, useFailures, usePolicies, useSystemStore } from "./queries";
import { openBackups } from "./store";
import { queryClient } from "@/app/queryClient";
import type { BackupDestination, DestinationKind, DestinationTest, InstanceExport, PolicyRow, Problem } from "./types";

export function BackupsPage() {
  const search = backupsSettingsRoute.useSearch();
  const navigate = useNavigate({ from: backupsSettingsRoute.fullPath });
  const ctx = useAppContext();
  const projects = useQuery(projectsQuery).data;
  const [picked, setEnvId] = useState<string | null>(null);
  const envId = picked ?? search.env ?? ctx.envId ?? projects?.environments[0]?.id ?? "";
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  useBackupsLive(envId || undefined);
  const clearNew = () => void navigate({ search: (s) => ({ ...s, new: undefined }), replace: true });

  return (
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-6 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="font-display text-2xl font-semibold">Backups</h1>
        <span className="flex-1" />
        <span className="text-xs text-fg-subtle">Encrypted with the master key. Keep its recovery copy somewhere safe.</span>
      </div>
      <Destinations adding={search.new === "destination"} onAdded={clearNew} />
      <Policies envId={envId} onEnv={setEnvId} />
      <Failures />
      <Exports creating={search.new === "export"} onCreated={clearNew} />
      <SystemDb />
    </div>
  );
}

function Section({ title, icon: Icon, blurb, action, className, children }: { title: string; icon: typeof Database; blurb?: string; action?: ReactNode; className?: string; children: ReactNode }) {
  return (
    <section className={cn("mb-9", className)}>
      <header className="mb-2 flex items-center gap-2.5">
        <span className="grid size-6 place-items-center rounded-[7px] bg-surface-3 text-fg">
          <Icon size={13} strokeWidth={2} />
        </span>
        <h2 className="text-[15px] font-medium">{title}</h2>
        <span className="flex-1" />
        {action}
      </header>
      {blurb && <p className="mb-3 text-xs text-pretty text-fg-subtle">{blurb}</p>}
      <div className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">{children}</div>
    </section>
  );
}

const rowCls = "group flex min-h-13 items-center gap-3 px-4 py-2.5";
const Divider = () => <div className="mx-4 h-px bg-line" />;
const SkeletonRows = ({ n = 2 }: { n?: number }) => (
  <>
    {Array.from({ length: n }, (_, i) => (
      <div key={i} className={rowCls}>
        <Skeleton className="size-7 rounded-md" />
        <Skeleton className="h-4 flex-1" />
        <Skeleton className="h-4 w-20" />
      </div>
    ))}
  </>
);

// ---------------------------------------------------------------- destinations

function Destinations({ adding, onAdded }: { adding: boolean; onAdded(): void }) {
  const q = useDestinations();
  const [edit, setEditRaw] = useState<BackupDestination | "new" | null>(null);
  // Each open remounts the form (key), so it starts from the destination; closing keeps it for the exit animation.
  const [seq, setSeq] = useState(0);
  const setEdit = (v: BackupDestination | "new" | null) => {
    if (v) setSeq((n) => n + 1);
    setEditRaw(v);
  };
  const value = edit ?? (adding ? "new" : null);
  return (
    <Section
      title="Destinations"
      icon={Cloud}
      blurb="Where backups go. A local directory on this host, or any S3-compatible bucket (AWS, R2, MinIO, Backblaze). Keep one off this machine: a backup on the same disk dies with it."
      action={
        <Button size="sm" icon={Plus} onClick={() => setEdit("new")}>
          Add destination
        </Button>
      }
    >
      {q.isPending ? (
        <SkeletonRows />
      ) : q.isError ? (
        <div className="p-3">
          <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
        </div>
      ) : !q.data.length ? (
        <p className="px-4 py-6 text-center text-xs text-fg-subtle">No destinations yet. Add one to start backing up.</p>
      ) : (
        <AnimatePresence initial={false}>
          {q.data.map((d, i) => (
            <motion.div key={d.id} initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden">
              {i > 0 && <Divider />}
              <DestinationRow d={d} onEdit={() => setEdit(d)} />
            </motion.div>
          ))}
        </AnimatePresence>
      )}
      <DestinationDialog
        key={seq}
        value={value}
        onClose={() => {
          setEdit(null);
          onAdded();
        }}
      />
    </Section>
  );
}

function destWhere(d: BackupDestination) {
  if (d.kind === "local") return String(d.config.path || "backup.local.dir");
  if (d.kind === "s3") return `s3://${String(d.config.bucket ?? "")}/${String(d.config.prefix ?? "")} · ${String(d.config.endpoint ?? "")}`;
  return `bucket ${String(d.config.bucket ?? "")}/${String(d.config.prefix ?? "")} · ${String(d.config.instanceId ?? "")}`;
}

function DestinationRow({ d, onEdit }: { d: BackupDestination; onEdit(): void }) {
  const [test, setTest] = useState<DestinationTest | "running" | null>(null);
  const snappy = useSpring("snappy");
  const run = async () => {
    setTest("running");
    try {
      setTest(await backups.testDestination(d.id));
    } catch (err) {
      setTest({ ok: false, checks: [{ name: "Test", ok: false, durationMs: 0, error: problemOf(err) }] });
    }
  };
  const h = { test: () => void run(), edit: onEdit };
  const menu = useContextMenu(() => destinationMenu(d, h));
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div onContextMenu={menu}>
      <div className={rowCls}>
        <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">{d.kind === "local" ? <FolderClosed size={14} /> : <Cloud size={14} />}</span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2 text-[13px] text-fg">
            {d.name}
            {d.isDefault && <span className="rounded-full bg-accent/14 px-1.5 text-[10px] leading-4 font-medium text-accent">default</span>}
          </div>
          <div className="truncate font-mono text-2xs text-fg-subtle">{destWhere(d)}</div>
        </div>
        <span className="w-32 text-right font-mono text-xs text-fg-muted tabular">
          {bytes(d.usage.bytes)} <span className="text-fg-subtle">· {d.usage.count}</span>
        </span>
        <Button size="sm" icon={Wifi} pending={test === "running"} onClick={run}>
          Test
        </Button>
        <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, destinationMenu(d, h))} />
      </div>
      <AnimatePresence initial={false}>
        {test && test !== "running" && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden">
            <div className="px-4 pb-3">
              <TestCard result={test} onClose={() => setTest(null)} />
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function TestCard({ result, onClose }: { result: DestinationTest; onClose(): void }) {
  const checks = result.checks ?? [];
  const bad = checks.find((c) => !c.ok);
  if (bad) return <ProblemCard problem={bad.error ?? problemOf(new Error(`${bad.name} failed`))} actions={<Button size="xs" variant="ghost" onClick={onClose}>Dismiss</Button>} />;
  const ms = checks.reduce((n, c) => n + c.durationMs, 0);
  return (
    <div className="flex items-center gap-2.5 rounded-md bg-live/8 px-3 py-2 text-xs shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_28%,transparent)]">
      <Check size={14} className="text-live" />
      <span className="text-fg">Wrote, read, listed and deleted a test object; at least 1 GiB free.</span>
      <span className="font-mono text-fg-muted tabular" title={checks.map((c) => `${c.name} ${c.durationMs}ms`).join(" · ")}>
        {ms}ms in {checks.length} checks
      </span>
      <span className="flex-1" />
      <IconButton label="Dismiss" size="icon-sm" icon={X} onClick={onClose} />
    </div>
  );
}

const BUCKET_RE = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;

/** Inline validation for a destination form: a message per field, or none. */
export function validateDestination(kind: DestinationKind, name: string, c: Record<string, string>, creating: boolean): Record<string, string> {
  const e: Record<string, string> = {};
  if (!name.trim()) e.name = "Give it a short name, like offsite";
  else if (!/^[a-z0-9][a-z0-9_-]*$/i.test(name.trim())) e.name = "Letters, digits, - and _ only";
  if (kind === "local") {
    if (!c.path?.startsWith("/")) e.path = "An absolute path on this host, like /var/lib/kild/backups";
  } else if (kind === "s3") {
    try {
      const u = new URL(c.endpoint ?? "");
      if (u.protocol !== "https:" && u.protocol !== "http:") e.endpoint = "Use an http(s) URL";
    } catch {
      e.endpoint = "A URL like https://s3.eu-west-1.amazonaws.com";
    }
    if (!BUCKET_RE.test(c.bucket ?? "")) e.bucket = "3–63 lowercase letters, digits, dots or dashes";
    if (!c.accessKeyId?.trim()) e.accessKeyId = "Required";
    if (creating && !c.secretAccessKey?.trim()) e.secretAccessKey = "Required";
  }
  return e;
}

function DestinationDialog({ value, onClose }: { value: BackupDestination | "new" | null; onClose(): void }) {
  const editing = value && value !== "new" ? value : null;
  const [kind, setKind] = useState<DestinationKind>(editing?.kind ?? "local");
  const [name, setName] = useState(editing?.name ?? "");
  const [cfg, setCfg] = useState<Record<string, string>>(() =>
    editing ? Object.fromEntries(Object.entries(editing.config).map(([k, v]) => [k, k === "secretAccessKey" ? "" : String(v ?? "")])) : { path: "/var/lib/kild/backups" },
  );
  const [touched, setTouched] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);
  const [makeDefault, setMakeDefault] = useState(editing?.isDefault ?? false);
  const errors = validateDestination(kind, name, cfg, !editing);
  const field = (k: string, label: string, hint: string, o: { mono?: boolean; secret?: boolean; placeholder?: string } = {}) => (
    <Field label={label} htmlFor={`bd-${k}`} hint={hint} error={touched ? errors[k] : undefined}>
      <Input
        id={`bd-${k}`}
        mono={o.mono}
        type={o.secret ? "password" : "text"}
        autoComplete="off"
        spellCheck={false}
        placeholder={o.placeholder}
        value={cfg[k] ?? ""}
        aria-invalid={touched && !!errors[k]}
        onChange={(e) => setCfg((c) => ({ ...c, [k]: e.target.value }))}
        onBlur={() => setTouched(true)}
      />
    </Field>
  );
  const save = async () => {
    setTouched(true);
    if (Object.keys(errors).length) return;
    const config: Record<string, unknown> = { ...cfg };
    if (editing && !cfg.secretAccessKey) delete config.secretAccessKey; // empty = keep the stored secret
    try {
      const d = editing ? await backups.updateDestination(editing.id, { name: name.trim(), config, isDefault: makeDefault }) : await backups.createDestination({ name: name.trim(), kind, config, isDefault: makeDefault });
      queryClient.setQueryData<BackupDestination[]>(bk.destinations, (l) => {
        const rest = (l ?? []).filter((x) => x.id !== d.id).map((x) => (d.isDefault ? { ...x, isDefault: false } : x));
        return editing ? (l ?? []).map((x) => (x.id === d.id ? d : d.isDefault ? { ...x, isDefault: false } : x)) : [...rest, d];
      });
      onClose();
    } catch (err) {
      setProblem(problemOf(err));
    }
  };
  return (
    <Dialog
      open={!!value}
      onOpenChange={(o) => !o && onClose()}
      title={editing ? `Edit ${editing.name}` : "Add a destination"}
      description="Backups are encrypted before they leave this host; the destination only ever sees ciphertext."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save}>
            {editing ? "Save" : "Add destination"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        {!editing && (
          <Segmented<DestinationKind>
            aria-label="Kind"
            value={kind}
            onChange={(k) => {
              setKind(k);
              setTouched(false);
              setCfg(k === "local" ? { path: "/var/lib/kild/backups" } : { endpoint: "https://", region: "", bucket: "", prefix: "kild/" });
            }}
            items={[
              { value: "local", label: "Local directory", icon: FolderClosed },
              { value: "s3", label: "S3-compatible", icon: Cloud },
              { value: "bucket", label: "Kild bucket", disabled: "Arrives with bucket components (P2 storage)" },
            ]}
          />
        )}
        <Field label="Name" htmlFor="bd-name" hint="How policies and the timeline refer to it" error={touched ? errors.name : undefined}>
          <Input id="bd-name" mono autoComplete="off" spellCheck={false} value={name} placeholder="offsite" aria-invalid={touched && !!errors.name} onChange={(e) => setName(e.target.value)} onBlur={() => setTouched(true)} />
        </Field>
        {kind === "local" && field("path", "Directory", "On this host; Kild creates it, owned by the kild user. Needs room for the retention you keep.", { mono: true, placeholder: "/var/lib/kild/backups" })}
        {kind === "s3" && (
          <>
            <div className="grid grid-cols-[1fr_160px] gap-3">
              {field("endpoint", "Endpoint", "AWS, R2, MinIO, B2…", { mono: true, placeholder: "https://s3.eu-west-1.amazonaws.com" })}
              {field("region", "Region", "Empty for R2 and MinIO", { mono: true, placeholder: "eu-west-1" })}
            </div>
            <div className="grid grid-cols-2 gap-3">
              {field("bucket", "Bucket", "Must already exist", { mono: true, placeholder: "kild-backups" })}
              {field("prefix", "Prefix", "Folder inside the bucket", { mono: true, placeholder: "kild/" })}
            </div>
            <div className="grid grid-cols-2 gap-3">
              {field("accessKeyId", "Access key id", "Needs put, get, list and delete", { mono: true })}
              {field("secretAccessKey", "Secret access key", editing ? "Leave empty to keep the stored one" : "Stored encrypted; never shown again", { mono: true, secret: true })}
            </div>
          </>
        )}
        <div className="flex items-center justify-between gap-4 text-[13px]">
          <span>
            Default destination
            <span className="block text-2xs text-fg-subtle">New backup policies send their backups here.</span>
          </span>
          <Switch checked={makeDefault} onCheckedChange={setMakeDefault} aria-label="Default destination" />
        </div>
        {problem && <ProblemCard problem={problem} />}
      </div>
    </Dialog>
  );
}

// ---------------------------------------------------------------- policies

function Policies({ envId, onEnv }: { envId: string; onEnv(id: string): void }) {
  const projects = useQuery(projectsQuery).data;
  const q = usePolicies(envId);
  const dests = useDestinations().data;
  const staleMs = useSetting("ui.backups.stale_after");
  const envs = projects?.environments ?? [];
  const label = (id: string) => {
    const e = envs.find((x) => x.id === id);
    const p = projects?.projects.find((x) => x.id === e?.projectId);
    return e ? `${p?.name ?? ""} / ${e.name}` : id;
  };
  const tests = (q.data ?? []).filter((r) => r.policy.restoreTest.enabled);
  return (
    <>
      <Section
        title="Policies"
        icon={ShieldCheck}
        blurb="Every resource that keeps data, with its schedule, retention and last backup. Click one to open its backups."
        action={<Select aria-label="Environment" value={envId || null} onChange={onEnv} className="w-64" items={envs.map((e) => ({ value: e.id, label: label(e.id) }))} />}
      >
        {q.isPending ? (
          <SkeletonRows n={3} />
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : !q.data.length ? (
          <p className="px-4 py-6 text-center text-xs text-fg-subtle">Nothing in this environment keeps data. Databases and volumes show up here.</p>
        ) : (
          q.data.map((r, i) => (
            <div key={r.resourceId}>
              {i > 0 && <Divider />}
              <PolicyRowView envId={envId} row={r} dest={dests?.find((d) => d.id === r.policy.destinationId)?.name} stale={r.policy.enabled && isStale(r.lastBackup?.state === "succeeded" ? r.lastBackup.createdAt : undefined, staleMs)} />
            </div>
          ))
        )}
      </Section>
      {/* Shown once the list above has its height. */}
      <Section title="Restore tests" className={cn(q.isPending && "invisible")} icon={ShieldCheck} blurb="Resources whose newest backup is restored on a schedule into a throwaway workload to prove it works.">
        {q.isPending ? (
          <SkeletonRows n={1} />
        ) : !tests.length ? (
          <p className="px-4 py-5 text-center text-xs text-fg-subtle">No restore tests yet. Turn them on in a resource's backup policy.</p>
        ) : (
          tests.map((r, i) => {
            const t = r.lastBackup?.restoreTest;
            return (
              <div key={r.resourceId}>
                {i > 0 && <Divider />}
                <button type="button" onContextMenu={(e) => openContextMenu(e, [{ kind: "item", label: "Edit policy…", icon: Pencil, onSelect: () => openBackups(envId, subjectFromRow(envId, r), "policy") }, mentionItem(resourceMention(envId, r.resourceId, r.resourceName, r.kind))])} onClick={() => openBackups(envId, subjectFromRow(envId, r), "policy")} className={cn(rowCls, "w-full text-left hover:bg-tint/[0.02]")}>
                  <StateDot tone={!t ? "queued" : t.state === "passed" ? "live" : testRunning(t) ? "building" : "crashed"} />
                  <span className="flex-1 truncate text-[13px]">{r.resourceName}</span>
                  <span className="truncate text-xs text-fg-subtle">{t ? `${t.state === "passed" ? "Passed" : testRunning(t) ? (t.state === "queued" ? "Queued" : "Running") : "Failed"} ${ago(t.at)}${t.durationMs ? ` in ${duration(t.durationMs)}` : ""}: ${t.message}` : "No test yet"}</span>
                </button>
              </div>
            );
          })
        )}
      </Section>
    </>
  );
}

const subjectFromRow = (envId: string, r: PolicyRow): Subject => ({ envId, resourceId: r.resourceId, name: r.resourceName, kind: r.kind as Subject["kind"], engine: r.policy.detected.engine || undefined });

function PolicyRowView({ envId, row: r, dest, stale }: { envId: string; row: PolicyRow; dest?: string; stale: boolean }) {
  const p = r.policy;
  const sched = explainSchedule(p.schedule, p.timezone);
  const s = subjectFromRow(envId, r);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Back up now", icon: HardDriveDownload, onSelect: () => void ops.backUpNow(s) },
    { kind: "item", label: "Backups…", icon: Database, onSelect: () => openBackups(envId, s) },
    { kind: "item", label: "Edit policy…", icon: Pencil, onSelect: () => openBackups(envId, s, "policy") },
    mentionItem(resourceMention(envId, r.resourceId, r.resourceName, r.kind)),
  ]);
  const last = r.lastBackup;
  return (
    <button type="button" onContextMenu={menu} onClick={() => openBackups(envId, s)} className={cn(rowCls, "w-full text-left transition-colors duration-150 hover:bg-tint/[0.02]")}>
      <div className="w-40 min-w-0">
        <div className="truncate text-[13px] text-fg">{r.resourceName}</div>
        <div className="font-mono text-2xs text-fg-subtle">
          {r.kind}
          {p.detected?.engine ? ` · ${p.detected.engine}` : ""}
        </div>
      </div>
      <div className="min-w-0 flex-1 text-xs">
        <div className={cn("truncate", p.enabled ? "text-fg-muted" : "text-fg-subtle")}>
          {p.enabled ? (sched.ok ? sched.text : "Invalid schedule") : "Scheduled backups off"}
          {p.inherited && <span className="ml-1.5 rounded-full bg-tint/[0.07] px-1.5 text-[10px] text-fg-subtle">defaults</span>}
        </div>
        <div className="truncate text-2xs text-fg-subtle">
          {retentionSummary(p.retention)} · to {dest ?? p.destinationId ?? "the default"}
        </div>
      </div>
      <div className="flex w-36 items-center justify-end gap-2 text-xs">
        {stale && (
          <Tip content="No good backup within ui.backups.stale_after">
            <AlertTriangle size={12} className="text-warning" />
          </Tip>
        )}
        {last ? (
          <>
            <StateDot tone={backupTone[last.state]} />
            <span className="font-mono text-fg-muted tabular">{ago(last.createdAt)}</span>
          </>
        ) : (
          <span className="text-fg-subtle">never</span>
        )}
      </div>
    </button>
  );
}

// ---------------------------------------------------------------- failures

function Failures() {
  const q = useFailures();
  const win = useSetting("ui.backups.failure_window");
  const list = q.data ?? [];
  return (
    <Section title="Recent failures" icon={AlertTriangle} blurb={`Failed backups from the last ${win % 86_400_000 ? duration(win).replace(/ 00m$/, "") : `${win / 86_400_000} ${win === 86_400_000 ? "day" : "days"}`}, across every environment.`}>
      {q.isPending ? (
        <SkeletonRows n={1} />
      ) : !list.length ? (
        <p className="flex items-center justify-center gap-2 px-4 py-5 text-xs text-fg-subtle">
          <Check size={13} className="text-live" /> No failures. Every backup in the window succeeded.
        </p>
      ) : (
        list.map((b, i) => (
          <div key={b.id}>
            {i > 0 && <Divider />}
            <button
              type="button"
              onClick={() => openBackups(b.environmentId, { envId: b.environmentId, resourceId: b.resourceId, name: b.resourceName, kind: b.method === "dump" || b.method === "base" ? "database" : "volume", engine: b.engine }, "timeline", b.id)}
              className={cn(rowCls, "w-full items-start text-left hover:bg-tint/[0.02]")}
            >
              <StateDot tone="crashed" className="mt-1.5" />
              <div className="min-w-0 flex-1">
                <div className="text-[13px] text-fg">
                  {b.resourceName} <span className="text-fg-subtle">· {ago(b.createdAt)}</span>
                </div>
                <div className="text-xs text-pretty text-fg-muted">{b.error ? `${b.error.what}. ${b.error.fix}` : "Failed"}</div>
              </div>
            </button>
          </div>
        ))
      )}
    </Section>
  );
}

// ---------------------------------------------------------------- exports

function Exports({ creating, onCreated }: { creating: boolean; onCreated(): void }) {
  const q = useExports();
  const [want, setWant] = useState(false);
  const [seq, setSeq] = useState(0);
  const setOpen = (v: boolean) => {
    if (v) setSeq((n) => n + 1);
    setWant(v);
  };
  const open = want || creating;
  const list = q.data ?? [];
  return (
    <Section
      title="Instance export"
      icon={HardDriveDownload}
      blurb="Everything Kild knows (projects, environments, settings, deploy history) as one file, restorable onto a fresh host with one command. The master key is never in it: keep the recovery key with the file."
      action={
        <Button size="sm" icon={Download} onClick={() => setOpen(true)}>
          Export instance…
        </Button>
      }
    >
      {q.isPending ? (
        <SkeletonRows n={1} />
      ) : !list.length ? (
        <p className="px-4 py-5 text-center text-xs text-fg-subtle">No exports yet.</p>
      ) : (
        <AnimatePresence initial={false}>
          {list.map((e, i) => (
            <motion.div key={e.id} initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden">
              {i > 0 && <Divider />}
              <ExportRow e={e} />
            </motion.div>
          ))}
        </AnimatePresence>
      )}
      <ExportDialog
        key={seq}
        open={open}
        onClose={() => {
          setOpen(false);
          onCreated();
        }}
      />
    </Section>
  );
}

function ExportRow({ e }: { e: InstanceExport }) {
  const menu = useContextMenu(() => exportMenu(e));
  const running = e.state === "queued" || e.state === "running";
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div onContextMenu={menu} className="flex flex-col gap-2 px-4 py-3">
      <div className="flex items-center gap-3">
        <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">{running ? <SpinnerClassic size={14} /> : <HardDriveDownload size={14} />}</span>
        <div className="min-w-0 flex-1">
          <div className="truncate font-mono text-xs text-fg">{e.fileName}</div>
          <div className="text-2xs text-fg-subtle">
            {running ? (e.state === "queued" ? "Queued…" : `Exporting…${e.progress ? ` ${e.progress.phase}${e.progress.total ? ` ${e.progress.done ?? 0}/${e.progress.total}` : ""}` : ""}`) : e.state === "failed" ? "Failed" : `${ago(e.finishedAt ?? e.createdAt)} · ${e.includeVolumes ? "with volumes" : "without volumes"} · key ${e.keyId}`}
          </div>
        </div>
        <span className="w-16 text-right font-mono text-xs text-fg-muted tabular">{e.state === "succeeded" ? bytes(e.sizeBytes) : ""}</span>
        <Button size="sm" icon={Download} disabled={e.state !== "succeeded"} onClick={() => ops.downloadExport(e)}>
          Download
        </Button>
        <IconButton label="Delete…" size="icon-sm" icon={Trash2} disabled={running} onClick={() => ops.deleteExport(e)} />
      </div>
      {e.error && <ProblemCard problem={problemOf(e.error)} />}
      {e.state === "succeeded" && e.importCommand && (
        <div className="flex items-center gap-2 rounded-md bg-canvas px-2.5 py-1.5 shadow-[0_0_0_1px_var(--color-line)]">
          <span className="font-mono text-2xs text-fg-subtle select-none">$</span>
          <code className="min-w-0 flex-1 truncate font-mono text-2xs text-fg-muted select-all">{e.importCommand}</code>
          <CopyButton text={e.importCommand} what="import command" />
        </div>
      )}
    </div>
  );
}

function ExportDialog({ open, onClose }: { open: boolean; onClose(): void }) {
  const volumesDefault = useSetting("ui.backups.export_volumes");
  const secretsDefault = useSetting("ui.backups.export_secrets");
  const [volumes, setVolumes] = useState(volumesDefault);
  const [secrets, setSecrets] = useState(secretsDefault);
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Export this instance"
      description="One file with the system database and config, encrypted. Import it on a fresh host with `kild import`."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={Download} onClick={async () => (await ops.createExport(volumes, secrets)) && onClose()}>
            Start export
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <Toggle label="Include volume data" hint="Every volume's files and database dumps. Much larger, but the new host starts with data, not just structure." checked={volumes} onChange={setVolumes} />
        <Toggle label="Include config secrets" hint="Component credentials (registry, S3, OAuth apps), still encrypted with the master key." checked={secrets} onChange={setSecrets} />
        <div className="flex items-start gap-2.5 rounded-md bg-warning/10 px-3 py-2.5 text-xs text-pretty text-warning">
          <AlertTriangle size={14} className="mt-0.5 shrink-0" />
          <span>
            The master key is never exported. Without its recovery copy the secrets in this file can't be read.{" "}
            <button type="button" className="underline underline-offset-2 hover:text-fg" onClick={openRecoveryKey}>
              Download the recovery key
            </button>
          </span>
        </div>
      </div>
    </Dialog>
  );
}

function Toggle({ label, hint, checked, onChange }: { label: string; hint: string; checked: boolean; onChange(v: boolean): void }) {
  return (
    <div className="flex items-center justify-between gap-4 text-[13px]">
      <span>
        {label}
        <span className="block text-2xs text-pretty text-fg-subtle">{hint}</span>
      </span>
      <Switch checked={checked} onCheckedChange={onChange} aria-label={label} />
    </div>
  );
}

// ---------------------------------------------------------------- system database

const ENGINE_LABEL = { sqlite: "SQLite", postgres: "PostgreSQL", mariadb: "MariaDB" } as const;

function SystemDb() {
  const q = useSystemStore();
  const s = q.data;
  return (
    <Section title="System database" icon={Database} blurb="Where Kild keeps its own state. Changing engine is an export and an import (docs/08 › System database).">
      <div className="grid grid-cols-4 divide-x divide-line">
        {[
          ["Engine", s && ENGINE_LABEL[s.engine]],
          ["Version", s?.serverVersion],
          ["Schema", s && String(s.schemaVersion)],
          ["Size", s && (s.sizeBytes < 0 ? "unknown" : bytes(s.sizeBytes))],
        ].map(([k, v]) => (
          <div key={k} className="flex flex-col gap-0.5 px-4 py-3">
            <span className="text-2xs text-fg-subtle">{k}</span>
            <span className="h-5 font-mono text-[13px] text-fg tabular">{v ?? (q.isError ? "—" : <Skeleton className="h-4 w-16" />)}</span>
          </div>
        ))}
      </div>
      {q.isError && (
        <div className="px-4 pb-3">
          <ProblemCard problem={problemOf(q.error)} />
        </div>
      )}
      <div className="border-t border-line px-4 py-3 text-xs text-fg-muted">
        <p className="mb-2 text-fg">Switch engine</p>
        <ol className="flex list-decimal flex-col gap-1.5 pl-4 marker:text-fg-subtle">
          <li>Create an empty database and a user for Kild on the new server (PostgreSQL 14+ or MariaDB 10.6+).</li>
          <li>
            Copy everything across while Kild keeps running read-only:
            <Cmd text="kild store copy --to postgres --url 'postgres://kild:PASSWORD@db.internal:5432/kild'" />
          </li>
          <li>
            Point Kild at it in config.toml (<code className="font-mono text-fg">[store] engine = "postgres"</code> and <code className="font-mono text-fg">dsn</code>), then restart:
            <Cmd text="sudo systemctl restart kild" />
          </li>
        </ol>
        <p className="mt-2 text-2xs text-fg-subtle">The old database is left untouched, so switching back is just the config change.</p>
      </div>
    </Section>
  );
}

function Cmd({ text }: { text: string }) {
  return (
    <span className="mt-1 flex items-center gap-2 rounded-md bg-canvas px-2.5 py-1.5 shadow-[0_0_0_1px_var(--color-line)]">
      <span className="font-mono text-2xs text-fg-subtle select-none">$</span>
      <code className="min-w-0 flex-1 truncate font-mono text-2xs text-fg-muted select-all">{text}</code>
      <CopyButton text={text} what="command" />
    </span>
  );
}
