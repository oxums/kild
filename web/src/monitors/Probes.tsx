// Probes (D218, D285): `kild probe run` somewhere else runs the project's
// uptime checks from there and reports back; a check that fails only from
// Kild's own network then shows as one source, not an outage. The token is
// shown once, with the command; after that only "New token" brings one.
// Context menus carry every action; each is also a button.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Copy, KeyRound, Plus, RadioTower, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { call } from "@/imports/http";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import type { Monitor } from "./types";

export interface Probe {
  id: string;
  name: string;
  fallback: string[];
  monitors: string[];
  createdAt: string;
  lastSeenAt?: string;
  reporting: boolean;
  token?: string;
  command?: string;
}

const key = (projectId: string) => ["probes", projectId] as const;
const base = (projectId: string) => `/v1/projects/${encodeURIComponent(projectId)}/probes`;

export const useProbes = (projectId: string) =>
  useQuery({ queryKey: key(projectId), queryFn: async () => (await call<{ items: Probe[] | null }>(base(projectId))).items ?? [], retry: false, refetchInterval: 30_000 });

/** Fallback lines → https URLs; blank lines dropped. */
export function parseFallback(text: string): { urls: string[]; bad?: string } {
  const urls = text.split(/[\s,]+/).map((s) => s.trim()).filter(Boolean);
  const bad = urls.find((u) => !/^https:\/\/[^\s/]+\.[^\s/]+/.test(u));
  return { urls, bad: bad && `${bad} is not an https:// address. Fallbacks go out when this server is down, so they must not depend on it.` };
}

export function ProbesPanel({ projectId, monitors }: { projectId: string; monitors: Monitor[] }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const probes = useProbes(projectId);
  const [creating, setCreating] = useState(false);
  const [shown, setShown] = useState<Probe | null>(null); // a fresh token, shown once
  const refresh = () => void qc.invalidateQueries({ queryKey: key(projectId) });
  const list = probes.data ?? [];
  return (
    <section className="rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <header className="mb-1 flex items-center gap-3">
        <h2 className="flex-1 font-display text-lg text-fg">Probes</h2>
        <Button size="sm" variant="primary" icon={Plus} onClick={() => setCreating(true)}>
          New probe
        </Button>
      </header>
      <p className="mb-3 max-w-prose text-xs text-pretty text-fg-subtle">
        A probe runs this project's uptime checks from another machine or network and reports back. Results are labelled by source, and a probe that stops reporting is shown as silent, never as down. If this server stops answering, each probe posts to its fallback webhooks by itself.
      </p>
      {probes.error ? (
        <p role="alert" className="text-xs text-danger">
          Couldn't load the probes: {errorText(probes.error)}
        </p>
      ) : !probes.data ? (
        <div className="flex flex-col gap-1" aria-busy aria-label="Loading probes">
          <Skeleton className="h-12" />
          <Skeleton className="h-12" />
        </div>
      ) : !list.length ? (
        <div className="flex flex-col items-center gap-2 rounded-md bg-tint/[0.03] px-4 py-6 text-center">
          <RadioTower size={18} className="text-fg-subtle" aria-hidden />
          <p className="text-[13px] text-fg">No probes yet</p>
          <p className="max-w-sm text-xs text-fg-subtle">
            Create one, then run the command it gives you on a server in another region, or a machine in your office: <code className="font-mono">kild probe run</code>.
          </p>
        </div>
      ) : (
        <ul className="flex flex-col gap-1">
          <AnimatePresence initial={false}>
            {list.map((p) => (
              <motion.li key={p.id} layout initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
                <ProbeRow p={p} projectId={projectId} monitors={monitors} onChanged={refresh} onToken={setShown} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
      <CreateDialog
        open={creating}
        projectId={projectId}
        monitors={monitors}
        onClose={() => setCreating(false)}
        onCreated={(p) => {
          setCreating(false);
          setShown(p);
          refresh();
        }}
      />
      <TokenDialog probe={shown} onClose={() => setShown(null)} />
    </section>
  );
}

function ProbeRow({ p, projectId, monitors, onChanged, onToken }: { p: Probe; projectId: string; monitors: Monitor[]; onChanged(): void; onToken(p: Probe): void }) {
  const renew = async () => {
    const ok = await confirm({ title: `New token for ${p.name}?`, body: "The probe running with the old token stops at its next poll and says why. Start it again with the new one.", confirmLabel: "New token", danger: true });
    if (!ok) return;
    try {
      onToken(await call<Probe>(`${base(projectId)}/${encodeURIComponent(p.id)}`, { method: "PUT", json: { newToken: true } }));
      onChanged();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't make a new token", description: errorText(e) });
    }
  };
  const remove = async () => {
    const ok = await confirm({ title: `Delete probe ${p.name}?`, body: "Its token stops working at once and its results are dropped. The machine running it stops at its next poll.", confirmLabel: "Delete", danger: true, typeToConfirm: p.name });
    if (!ok) return;
    try {
      await call(`${base(projectId)}/${encodeURIComponent(p.id)}?confirm=${encodeURIComponent(p.name)}`, { method: "DELETE" });
      onChanged();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't delete the probe", description: errorText(e) });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "New token…", icon: KeyRound, onSelect: () => void renew() },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(p.id, "the probe id") },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void remove() },
  ]);
  const names = p.monitors.length ? p.monitors.map((id) => monitors.find((m) => m.id === id)?.name ?? id).join(", ") : "every uptime monitor";
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; its actions are buttons too
    <div onContextMenu={menu} className="group flex min-h-12 items-center gap-3 rounded-sm px-2 py-1.5 transition-colors duration-150 hover:bg-tint/[0.04]">
      <span className={cn("size-2 shrink-0 rounded-full", p.reporting ? "bg-live" : "bg-fg-faint")} aria-hidden />
      <div className="min-w-0 flex-1">
        <p className="truncate text-[13px] text-fg">{p.name}</p>
        <p className="truncate text-xs text-fg-subtle">
          {p.reporting ? "Reporting" : p.lastSeenAt ? `Silent, last seen ${ago(p.lastSeenAt)}` : "Never started"} · {names}
          {p.fallback.length > 0 && ` · falls back to ${p.fallback.join(", ")}`}
        </p>
      </div>
      <span className="flex gap-1 opacity-0 transition-opacity duration-150 group-focus-within:opacity-100 group-hover:opacity-100">
        <Button size="xs" variant="ghost" icon={KeyRound} onClick={renew}>
          New token
        </Button>
        <Button size="xs" variant="ghost" icon={Trash2} onClick={remove} aria-label={`Delete ${p.name}`} />
      </span>
    </div>
  );
}

function CreateDialog({ open, projectId, monitors, onClose, onCreated }: { open: boolean; projectId: string; monitors: Monitor[]; onClose(): void; onCreated(p: Probe): void }) {
  const [name, setName] = useState("");
  const [fallback, setFallback] = useState("");
  const [picked, setPicked] = useState<string[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [seen, setSeen] = useState(open);
  if (open !== seen) {
    setSeen(open);
    if (open) {
      setName("");
      setFallback("");
      setPicked([]);
      setErr(null);
    }
  }
  const fb = parseFallback(fallback);
  const save = async () => {
    try {
      onCreated(await call<Probe>(base(projectId), { method: "POST", json: { name: name.trim(), fallback: fb.urls, monitors: picked } }));
    } catch (e) {
      setErr(errorText(e));
    }
  };
  const toggle = (id: string) => setPicked((a) => (a.includes(id) ? a.filter((x) => x !== id) : [...a, id]));
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="New probe"
      description="Name it after where it runs. You get a token and the command to start it, once."
      footer={
        <>
          {err && (
            <p role="alert" className="mr-auto line-clamp-3 max-w-[60%] text-2xs text-pretty text-danger">
              {err}
            </p>
          )}
          <Button variant="primary" disabled={!name.trim() || !!fb.bad} onClick={save}>
            Create probe
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <Field label="Name" htmlFor="probe-name">
          <Input id="probe-name" value={name} maxLength={60} onChange={(e) => setName(e.target.value)} placeholder="eu-west" />
        </Field>
        <Field label="Checks" hint={picked.length ? `${picked.length} chosen` : "None chosen: every enabled uptime monitor, including ones added later."}>
          <div className="flex max-h-28 flex-wrap gap-1.5 overflow-y-auto">
            {monitors.map((m) => {
              const on = picked.includes(m.id);
              return (
                <button
                  key={m.id}
                  type="button"
                  aria-pressed={on}
                  onClick={() => toggle(m.id)}
                  className={cn("k-ring h-7 rounded-full px-2.5 text-xs transition-[background-color,color,scale] duration-150 ease-out active:scale-[0.96]", on ? "bg-accent text-white" : "bg-tint/[0.06] text-fg-muted hover:text-fg")}
                >
                  {m.name}
                </button>
              );
            })}
            {!monitors.length && <span className="text-xs text-fg-subtle">No uptime monitors yet; the probe picks them up as you add them.</span>}
          </div>
        </Field>
        <Field label="Fallback webhooks" htmlFor="probe-fb" error={fb.bad} hint="Optional, one per line: Slack, Discord or any https:// URL. The probe posts there by itself when this server stops answering for probe.down_after.">
          <Textarea id="probe-fb" mono rows={2} value={fallback} onChange={(e) => setFallback(e.target.value)} placeholder="https://hooks.slack.com/services/…" />
        </Field>
      </div>
    </Dialog>
  );
}

/** The token and its command, shown once: copy, then close. */
function TokenDialog({ probe, onClose }: { probe: Probe | null; onClose(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const [copied, setCopied] = useState(false);
  const cmd = probe?.command ?? "";
  return (
    <Dialog
      open={!!probe}
      onOpenChange={(o) => !o && (setCopied(false), onClose())}
      title={probe ? `Start ${probe.name}` : ""}
      description="Run this where the probe should check from. The token is shown this once; it is stored only as a hash."
      footer={
        <Button variant="primary" onClick={() => (setCopied(false), onClose())}>
          Done
        </Button>
      }
    >
      <div className="flex flex-col gap-2">
        <pre className="max-h-32 overflow-auto rounded-md bg-surface-2 px-3 py-2 font-mono text-xs break-all whitespace-pre-wrap text-fg select-all">{cmd}</pre>
        <div className="flex items-center gap-2">
          <Button
            size="sm"
            icon={Copy}
            onClick={async () => {
              await copy(cmd, "the command");
              setCopied(true);
            }}
          >
            Copy command
          </Button>
          <AnimatePresence initial={false}>
            {copied && (
              <motion.span initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0 }} transition={spring} className="text-xs text-live">
                Copied. Keep it somewhere safe.
              </motion.span>
            )}
          </AnimatePresence>
        </div>
        <p className="text-xs text-fg-subtle">
          Needs the kild CLI on that machine. One-shot checks work without a server: <code className="font-mono">kild probe http https://example.com</code>. Exit codes: 0 up, 1 down, 2 bad input, 3 token revoked.
        </p>
      </div>
    </Dialog>
  );
}
