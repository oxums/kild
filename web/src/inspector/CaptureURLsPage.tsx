// /p/$projectId/capture-urls: an environment's capture URLs (D210). One
// step makes an unguessable address on Kild's own URL that records every
// request, answers at once, and forwards it to services or addresses with
// retries (Hookdeck's sources and destinations, Svix Play's capture URLs).
// The address shows once it is made and is copied for you; rotating gives a
// new one and stops the old at once, so both ask first. Pick one to see its
// recordings and each forward's state, with the same actions as a service's
// Webhooks tab.
import { useQuery } from "@tanstack/react-query";
import { Copy, Link2, MoreHorizontal, Pencil, Plus, RefreshCw, Trash2, TriangleAlert, Webhook } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type FormEvent } from "react";
import { projectsQuery, useEnvironmentView } from "@/api/queries";
import { capturesRoute } from "@/app/router";
import { setAppContext, useAppContext } from "@/app/context";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { useDebounced } from "@/templates/queries";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input, Textarea } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Captures, type Filter } from "./Captures";
import { parseTarget, targetLabel } from "./logic";
import { createURL, deleteURL, rotateURL, updateURL } from "./ops";
import { useCaptureURLs, useInspectorLive, useURLCaptures } from "./queries";
import { ReplayDialog } from "./ReplayDialog";
import type { CaptureForwardTarget, CaptureURL, CaptureURLInput } from "./types";

type Editing = { mode: "new" } | { mode: "edit"; u: CaptureURL } | null;

export function CaptureURLsPage() {
  const { projectId } = capturesRoute.useParams();
  const ctx = useAppContext();
  useEffect(() => setAppContext({ projectId, view: "settings", selection: [] }), [projectId]);
  const envs = useQuery({ ...projectsQuery, select: (d) => d.environments.filter((e) => e.projectId === projectId) }).data ?? [];
  const [pickedEnv, setEnv] = useState<string | null>(null);
  const envId = pickedEnv ?? (envs.some((e) => e.id === ctx.envId) ? ctx.envId! : (envs[0]?.id ?? ""));
  useInspectorLive(envId);
  const urls = useCaptureURLs(envId);
  const [picked, setPicked] = useState<string | null>(null);
  const [editing, setEditing] = useState<Editing>(null);
  const list = urls.data ?? [];
  const selected = list.find((u) => u.id === picked) ?? list[0] ?? null;
  const services = (useEnvironmentView(envId).data?.resources ?? []).filter((r) => r.kind === "service");
  const nameOf = (id: string) => services.find((s) => s.id === id)?.name ?? id;

  return (
    <div className="mx-auto flex h-full min-h-0 w-full max-w-6xl flex-col gap-4 px-2 pt-5 pb-6">
      <header className="flex items-end gap-3">
        <div className="min-w-0 flex-1">
          <h1 className="font-display text-2xl font-semibold">Capture URLs</h1>
          <p className="text-xs text-fg-muted">Addresses that record every webhook sent to them and forward it to your services, with retries. Point a provider at one to see exactly what it sends.</p>
        </div>
        {envs.length > 1 && (
          <Select aria-label="Environment" className="w-44" value={envId} onChange={(v) => {
              setEnv(v);
              setPicked(null);
            }} items={envs.map((e) => ({ value: e.id, label: e.name }))} />
        )}
        <Button variant="primary" icon={Plus} onClick={() => setEditing({ mode: "new" })} disabled={!envId}>
          New capture URL
        </Button>
      </header>
      {urls.isPending ? (
        <div className="grid min-h-0 flex-1 grid-cols-[280px_1fr] gap-4">
          <div className="flex flex-col gap-2">
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} className="h-[92px] rounded-[14px]" />
            ))}
          </div>
          <Skeleton className="rounded-[14px]" />
        </div>
      ) : urls.isError ? (
        <EmptyState icon={TriangleAlert} title="Couldn't load the capture URLs" body={errorText(urls.error)} action={<Button onClick={() => urls.refetch()}>Try again</Button>} />
      ) : !list.length ? (
        <EmptyState
          icon={Link2}
          title="No capture URLs yet"
          body="Make one, paste its address into Stripe, GitHub or any provider, and every event they send shows up here, forwarded to the service you pick."
          action={
            <Button variant="primary" icon={Plus} onClick={() => setEditing({ mode: "new" })}>
              New capture URL
            </Button>
          }
        />
      ) : (
        <div className="grid min-h-0 flex-1 grid-cols-[280px_1fr] gap-4">
          <ul className="flex min-h-0 flex-col gap-2 overflow-y-auto [scrollbar-width:thin]">
            <AnimatePresence initial={false}>
              {list.map((u) => (
                <URLCard key={u.id} envId={envId} u={u} active={u.id === selected?.id} nameOf={nameOf} onPick={() => setPicked(u.id)} onEdit={() => setEditing({ mode: "edit", u })} />
              ))}
            </AnimatePresence>
          </ul>
          {selected && <URLCaptures key={selected.id} envId={envId} u={selected} />}
        </div>
      )}
      <URLDialog envId={envId} editing={editing} services={services} nameOf={nameOf} onClose={() => setEditing(null)} onCreated={(u) => setPicked(u.id)} />
      <ReplayDialog />
    </div>
  );
}

function urlMenu(envId: string, u: CaptureURL, onEdit: () => void): MenuEntry[] {
  return [
    { kind: "item", label: "Copy address", icon: Copy, disabled: u.masked ? "The address is shown to people who can edit this environment" : false, onSelect: () => void copy(u.address, "capture URL") },
    { kind: "item", label: "Edit…", icon: Pencil, disabled: u.masked ? "Needs Edit on this environment" : false, onSelect: onEdit },
    { kind: "separator" },
    { kind: "item", label: "Rotate address…", icon: RefreshCw, disabled: u.masked ? "Needs Edit on this environment" : false, onSelect: () => void rotateURL(envId, u) },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: u.masked ? "Needs Edit on this environment" : false, onSelect: () => void deleteURL(envId, u) },
  ];
}

function URLCard({ envId, u, active, nameOf, onPick, onEdit }: { envId: string; u: CaptureURL; active: boolean; nameOf(id: string): string; onPick(): void; onEdit(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const menu = useContextMenu(() => urlMenu(envId, u, onEdit));
  return (
    <motion.li
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, y: reduce ? 0 : 8, scale: reduce ? 1 : 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.97, transition: { duration: 0.14 } }}
      transition={spring}
      onContextMenu={menu}
      className={cn(
        "relative flex flex-col gap-1.5 rounded-[14px] bg-surface-2 p-3 shadow-[0_0_0_1px_var(--color-line)] transition-[box-shadow] duration-[calc(160ms*var(--k-dur,1))] ease-out",
        active && "shadow-[0_0_0_1.5px_var(--color-accent)]",
      )}
    >
      <button type="button" onClick={onPick} className="absolute inset-0 rounded-[14px] outline-none focus-visible:ring-2 focus-visible:ring-accent/60" aria-label={`Show ${u.name || "capture URL"}`} />
      <div className="flex items-center gap-1.5">
        <Webhook size={14} className="shrink-0 text-accent" />
        <span className="min-w-0 flex-1 truncate text-sm font-medium">{u.name || "Unnamed"}</span>
        <IconButton label="More" icon={MoreHorizontal} size="icon-sm" className="relative" onClick={(e) => openContextMenu(e, urlMenu(envId, u, onEdit))} />
      </div>
      <div className="relative flex items-center gap-1">
        <code className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-muted" title={u.masked ? undefined : u.address}>
          {u.address}
        </code>
        {!u.masked && <IconButton label="Copy address" icon={Copy} size="icon-sm" onClick={() => copy(u.address, "capture URL")} />}
      </div>
      <div className="text-2xs text-pretty text-fg-subtle">
        {u.targets.length ? `Forwards to ${u.targets.map((t) => targetLabel(t, nameOf)).join(", ")}` : "Records only"} · answers {u.status}
        {u.rotatedAt ? ` · rotated ${ago(u.rotatedAt)}` : ` · made ${ago(u.createdAt)}`}
      </div>
      {u.warning && <div className="text-2xs text-pretty text-warning">{u.warning}</div>}
    </motion.li>
  );
}

function URLCaptures({ envId, u }: { envId: string; u: CaptureURL }) {
  const wait = useSetting("ui.inspector.filter_debounce");
  const [filter, setFilter] = useState<Filter>({ status: "", q: "" });
  const q = useDebounced(filter.q, wait);
  const list = useURLCaptures(envId, u.id, { status: filter.status, q });
  const base = u.masked ? `${location.origin}/v1/capture/TOKEN` : u.address;
  return (
    <Captures
      envId={envId}
      q={list}
      filter={filter}
      onFilter={setFilter}
      settling={filter.q !== q}
      canEdit={!u.masked}
      canSend={!u.masked}
      curlBase={base}
      empty={<EmptyState icon={Webhook} title="Nothing received yet" body="Send something to the address: curl -X POST it, or press Send test webhook in the provider's dashboard." />}
    />
  );
}

function URLDialog({
  envId,
  editing,
  services,
  nameOf,
  onClose,
  onCreated,
}: {
  envId: string;
  editing: Editing;
  services: { id: string; name: string }[];
  nameOf(id: string): string;
  onClose(): void;
  onCreated(u: CaptureURL): void;
}) {
  // Keep the last form while the dialog animates out.
  const [shown, setShown] = useState(editing);
  if (editing && editing !== shown) setShown(editing);
  const e = editing ?? shown;
  const u = e?.mode === "edit" ? e.u : null;
  return (
    <Dialog
      open={!!editing}
      onOpenChange={(o) => !o && onClose()}
      title={u ? `Edit ${u.name || "capture URL"}` : "New capture URL"}
      description={u ? "The address stays the same; Rotate address gives a new one." : "The address is made at once and copied for you."}
      size="md"
    >
      {e && <URLForm key={u?.id ?? "new"} envId={envId} u={u} services={services} nameOf={nameOf} onClose={onClose} onCreated={onCreated} />}
    </Dialog>
  );
}

function URLForm({
  envId,
  u,
  services,
  nameOf,
  onClose,
  onCreated,
}: {
  envId: string;
  u: CaptureURL | null;
  services: { id: string; name: string }[];
  nameOf(id: string): string;
  onClose(): void;
  onCreated(u: CaptureURL): void;
}) {
  const [name, setName] = useState(u?.name ?? "");
  const [targets, setTargets] = useState(() => (u?.targets ?? []).map((t) => (t.url ? t.url : `service:${nameOf(t.service ?? "")}${t.path ?? ""}`)).join("\n"));
  const [status, setStatus] = useState(String(u?.status ?? 200));
  const parsed = ((): { targets: CaptureForwardTarget[] } | { error: string } => {
    const out: CaptureForwardTarget[] = [];
    for (const [i, line] of targets.split("\n").map((l) => l.trim()).filter(Boolean).entries()) {
      const t = parseTarget(line);
      if ("error" in t) return { error: `Line ${i + 1}: ${t.error}` };
      if (t.service) {
        const s = services.find((x) => x.name === t.service || x.id === t.service);
        if (!s) return { error: `Line ${i + 1}: no service named ${t.service} here. Services: ${services.map((x) => x.name).join(", ") || "none"}.` };
        out.push({ ...t, service: s.id });
      } else out.push(t);
    }
    return { targets: out };
  })();
  const code = Number(status);
  const problem = "error" in parsed ? parsed.error : !Number.isInteger(code) || code < 100 || code > 599 ? "The answer's status is a number from 100 to 599." : null;
  const submit = async (ev: FormEvent) => {
    ev.preventDefault();
    if (problem || "error" in parsed) return;
    const input: CaptureURLInput = { name: name.trim(), targets: parsed.targets, status: code };
    if (u) {
      if (await updateURL(envId, u.id, input)) onClose();
      return;
    }
    const made = await createURL(envId, input);
    if (made) {
      onCreated(made);
      onClose();
    }
  };
  return (
    <form onSubmit={submit} className="flex flex-col gap-4 px-5 pb-5">
        <Field label="Name">
          <Input placeholder="Stripe (live)" value={name} maxLength={100} onChange={(e) => setName(e.target.value)} autoFocus />
        </Field>
        <Field label="Forward to" hint="One per line: https://… for an address, service:name/path for a service of this environment. Empty: record only.">
          <Textarea mono rows={3} placeholder={"service:api/webhooks/stripe\nhttps://example.com/hooks"} value={targets} onChange={(e) => setTargets(e.target.value)} />
        </Field>
        <Field label="Answer with status" hint="What the sender gets back at once, before any forward.">
          <Input mono inputMode="numeric" className="w-24" value={status} onChange={(e) => setStatus(e.target.value)} />
        </Field>
        <div className="flex items-center gap-2">
          <span className="min-h-4 min-w-0 flex-1 text-xs text-pretty text-danger">{problem}</span>
          <Button type="button" variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" disabled={!!problem}>
            {u ? "Save" : "Create"}
          </Button>
        </div>
    </form>
  );
}
