// Settings › Status page: a live preview of the public page's verdict, its
// address, and the incidents (open, post an update, resolve, delete). The
// toggle, path and the rest are the statuspage.page.* settings listed under it.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, Copy, ExternalLink, MessageSquarePlus, Plus, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useSpring } from "@/lib/motion";
import { cn } from "@/lib/cn";
import { copy, errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { useSetting } from "@/settings/store";
import { call } from "@/imports/http";

type Health = "operational" | "degraded" | "partial_outage" | "major_outage";
type Status = "investigating" | "identified" | "monitoring" | "resolved";
type Impact = "none" | "minor" | "major" | "critical";
interface Incident {
  id: string;
  title: string;
  impact: Impact;
  status: Status;
  updates: { at: string; status: Status; body: string }[];
  createdAt: string;
}
interface Page {
  overall: Health;
  summary: string;
  items: { name: string; group: string; health: Health }[];
}

const tone: Record<Health, string> = { operational: "var(--color-success)", degraded: "var(--color-warning)", partial_outage: "var(--color-warning)", major_outage: "var(--color-danger)" };
const KEY = ["statuspage"] as const;
const STATUSES: Status[] = ["investigating", "identified", "monitoring", "resolved"];
const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

export function StatusPageCard() {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const page = useQuery({ queryKey: [...KEY, "page"], queryFn: () => call<Page>("/v1/status-page"), retry: false });
  const incidents = useQuery({ queryKey: [...KEY, "incidents"], queryFn: () => call<Incident[]>("/v1/status-page/incidents"), retry: false });
  const [editing, setEditing] = useState<Incident | "new" | null>(null);
  const refresh = () => void qc.invalidateQueries({ queryKey: KEY });
  const path = String(useSetting("statuspage.page.path" as never) ?? "/status");
  const url = `${location.origin}/${path.replace(/^\/+/, "")}`;
  const open = (incidents.data ?? []).filter((i) => i.status !== "resolved");
  return (
    <div className="flex flex-col gap-3 px-4 py-3.5">
      <div className="flex items-center gap-2.5">
        {page.data ? (
          <motion.span layout transition={spring} className="size-2.5 shrink-0 rounded-full" style={{ background: tone[page.data.overall] }} aria-hidden />
        ) : (
          <Skeleton className="size-2.5 rounded-full" />
        )}
        <span className="min-w-0 flex-1 truncate text-[13px] text-fg">
          {page.error ? <span className="text-danger">{errorText(page.error)}</span> : (page.data?.summary ?? <Skeleton className="inline-block h-3.5 w-40" />)}
        </span>
        <Button size="xs" variant="ghost" icon={Copy} onClick={() => void copy(url, "address")}>
          Copy address
        </Button>
        <Button size="xs" variant="ghost" icon={ExternalLink} onClick={() => void window.open(url, "_blank", "noopener")}>
          Open
        </Button>
        <Button size="xs" icon={Plus} onClick={() => setEditing("new")}>
          Incident
        </Button>
      </div>
      <ul className="flex flex-col gap-1">
        <AnimatePresence initial={false}>
          {(incidents.data ?? []).slice(0, 8).map((i) => (
            <motion.li key={i.id} layout initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
              <IncidentRow i={i} onEdit={() => setEditing(i)} onChanged={refresh} />
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
      {incidents.data && incidents.data.length === 0 && <p className="text-xs text-fg-subtle">No incidents. Open one when something is wrong; it shows on the public page at once.</p>}
      {open.length > 0 && <p className="text-xs text-fg-subtle">{open.length} open: the public page shows them first.</p>}
      <IncidentDialog editing={editing} onClose={() => setEditing(null)} onSaved={refresh} />
    </div>
  );
}

function IncidentRow({ i, onEdit, onChanged }: { i: Incident; onEdit(): void; onChanged(): void }) {
  const remove = async () => {
    if (!(await confirm({ title: `Delete “${i.title}”?`, body: "It disappears from the public page with its history. To close it, resolve it instead.", confirmLabel: "Delete", danger: true }))) return;
    try {
      await call(`/v1/status-page/incidents/${encodeURIComponent(i.id)}`, { method: "DELETE" });
      onChanged();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't delete the incident", description: errorText(e) });
    }
  };
  const resolve = async () => {
    try {
      await call(`/v1/status-page/incidents/${encodeURIComponent(i.id)}/updates`, { method: "POST", json: { status: "resolved", body: "This incident has been resolved." } });
      onChanged();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't resolve the incident", description: errorText(e) });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Post an update…", icon: MessageSquarePlus, onSelect: onEdit },
    { kind: "item", label: "Resolve", icon: CheckCircle2, disabled: i.status === "resolved" && "Already resolved", onSelect: () => void resolve() },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void remove() },
  ]);
  return (
    <button
      type="button"
      onClick={onEdit}
      onContextMenu={menu}
      className="flex h-9 w-full items-center gap-2.5 rounded-sm px-2 text-left text-[13px] transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.04] active:scale-[0.99] k-ring"
    >
      <span className={cn("size-2 shrink-0 rounded-full", i.status === "resolved" ? "bg-success" : i.impact === "critical" || i.impact === "major" ? "bg-danger" : "bg-warning")} aria-hidden />
      <span className={cn("min-w-0 flex-1 truncate", i.status === "resolved" ? "text-fg-muted" : "text-fg")}>{i.title}</span>
      <span className="text-xs text-fg-subtle">{cap(i.status)}</span>
    </button>
  );
}

function IncidentDialog({ editing, onClose, onSaved }: { editing: Incident | "new" | null; onClose(): void; onSaved(): void }) {
  const isNew = editing === "new";
  const inc = editing && editing !== "new" ? editing : null;
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [impact, setImpact] = useState<Impact>("minor");
  const [status, setStatus] = useState<Status>("investigating");
  const [seen, setSeen] = useState<typeof editing>(null);
  if (editing !== seen) {
    // reset the form when another incident opens (derived state, no effect)
    setSeen(editing);
    setTitle(inc?.title ?? "");
    setBody("");
    setImpact(inc?.impact ?? "minor");
    setStatus(inc ? (inc.status === "investigating" ? "identified" : inc.status) : "investigating");
  }
  const save = async () => {
    try {
      if (isNew) await call("/v1/status-page/incidents", { method: "POST", json: { title, body, impact, status } });
      else if (inc) await call(`/v1/status-page/incidents/${encodeURIComponent(inc.id)}/updates`, { method: "POST", json: { status, body, impact, title } });
      onSaved();
      onClose();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't save the incident", description: errorText(e) });
    }
  };
  return (
    <Dialog
      open={!!editing}
      onOpenChange={(o) => !o && onClose()}
      title={isNew ? "Open an incident" : "Post an update"}
      description="Shown on the public status page right away. Write for your users: what is affected and what you are doing."
      footer={
        <Button variant="primary" disabled={!title.trim() || !body.trim()} onClick={save}>
          {isNew ? "Publish" : "Post update"}
        </Button>
      }
    >
      <div className="flex flex-col gap-3">
        <Field label="Title" htmlFor="inc-title">
          <Input id="inc-title" value={title} onChange={(e) => setTitle(e.target.value)} placeholder="Deploys are slow" />
        </Field>
        <Field label="Status">
          <Segmented aria-label="Status" value={status} onChange={setStatus} items={STATUSES.map((s) => ({ value: s, label: cap(s) }))} />
        </Field>
        <Field label="Impact">
          <Segmented aria-label="Impact" value={impact} onChange={setImpact} items={(["none", "minor", "major", "critical"] as Impact[]).map((s) => ({ value: s, label: cap(s) }))} />
        </Field>
        <Field label="Update" htmlFor="inc-body">
          <Textarea id="inc-body" value={body} onChange={(e) => setBody(e.target.value)} placeholder="We are looking into slow builds on one node." />
        </Field>
        {inc && inc.updates.length > 0 && (
          <ol className="flex flex-col gap-1.5 border-l border-line pl-3 text-xs text-fg-muted">
            {inc.updates.map((u, i) => (
              <li key={i}>
                <b className="font-medium text-fg">{cap(u.status)}</b> · {u.body} <span className="text-fg-faint">{new Date(u.at).toLocaleString()}</span>
              </li>
            ))}
          </ol>
        )}
      </div>
    </Dialog>
  );
}
