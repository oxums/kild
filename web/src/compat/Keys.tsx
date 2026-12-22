// The keys of a connection string: what each may do, which one the variables
// carry and when it was last used (so an unused one is safe to revoke), New
// key, Rotate (the old key keeps working until it is revoked, as Stripe's
// rolled keys do) and Revoke, which says who it cuts off.
import { useQuery } from "@tanstack/react-query";
import { CheckCircle2, Copy, Fingerprint, Globe, KeyRound, MoreHorizontal, Plus, RefreshCw, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import type { CompatKeyView, CompatRotation, CompatView } from "@/gen/api/types.gen";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { copyString, createKey, revokeKey, rotateKey } from "./ops";

const client = { kv: "Redis", queue: "SQS" } as const;
type Open = { kind: "new" | "rotate" } | { kind: "revoke"; key: CompatKeyView } | null;

export function Keys({ envId, v }: { envId: string; v: CompatView }) {
  const spring = useSpring("bouncy");
  const [open, setOpen] = useState<Open>(null);
  const full = v.keys.length >= v.maxKeys;
  const close = () => setOpen(null);
  const limit = `${v.name} has ${v.keys.length} keys, the limit (compat.keys.max). Revoke one that is not used, or raise the setting.`;
  const menu = (k: CompatKeyView): MenuEntry[] => [
    { kind: "item", label: "Copy connection string with this key", icon: Copy, onSelect: () => void copyString(envId, v.id, k) },
    ...(v.public ? [{ kind: "item" as const, label: "Copy it for a client outside", icon: Globe, onSelect: () => void copyString(envId, v.id, k, true) }] : []),
    { kind: "item", label: "Copy key id", icon: Fingerprint, onSelect: () => void copy(k.id, "key id") },
    { kind: "separator" },
    { kind: "item", label: "New key…", icon: Plus, disabled: full && limit, onSelect: () => setOpen({ kind: "new" }) },
    { kind: "item", label: "Rotate…", icon: RefreshCw, disabled: !k.primary ? "Only the primary key rotates. Make a new key, then revoke this one" : full && limit, onSelect: () => setOpen({ kind: "rotate" }) },
    { kind: "item", label: "Revoke…", icon: Trash2, danger: true, onSelect: () => setOpen({ kind: "revoke", key: k }) },
  ];

  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex h-7 items-center gap-1">
        <h4 className="flex-1 text-xs font-medium text-fg-muted">
          Keys <span className="font-mono text-2xs text-fg-subtle tabular">{v.keys.length}</span>
        </h4>
        <Tip content={full ? limit : "A new primary key for the variables. The old one works until you revoke it."}>
          <Button size="xs" variant="ghost" icon={RefreshCw} disabled={full} onClick={() => setOpen({ kind: "rotate" })}>
            Rotate…
          </Button>
        </Tip>
        <Tip content={full ? limit : "One key for each app, so you can revoke one without the others"}>
          <Button size="xs" variant="secondary" icon={Plus} disabled={full} onClick={() => setOpen({ kind: "new" })}>
            New key…
          </Button>
        </Tip>
      </div>
      {v.keys.length ? (
        <ul className="flex flex-col gap-1">
          <AnimatePresence initial={false}>
            {v.keys.map((k) => (
              <motion.li
                key={k.id}
                layout
                initial={{ opacity: 0, scale: 0.97 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0, scale: 0.97, transition: { duration: 0.14 } }}
                transition={spring}
                onContextMenu={(e) => openContextMenu(e, menu(k))}
                className="flex h-12 items-center gap-2.5 rounded-md bg-surface-2 pr-1.5 pl-3 shadow-[0_0_0_1px_var(--color-line)]"
              >
                <KeyRound size={14} className="shrink-0 text-fg-subtle" aria-hidden />
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-2 text-[13px]">
                    <span className="truncate text-fg" title={k.name}>
                      {k.name}
                    </span>
                    {v.kind === "kv" && (
                      <span className={cn("shrink-0 rounded-full px-1.5 text-2xs leading-4 font-medium", k.permission === "read" ? "bg-tint/[0.07] text-fg-muted" : "bg-accent/14 text-accent")}>{k.permission === "read" ? "read" : "read-write"}</span>
                    )}
                    {k.primary && (
                      <Tip content="The key in the variables: connected services use it">
                        <span className="shrink-0 rounded-full bg-live/14 px-1.5 text-2xs leading-4 font-medium text-live">primary</span>
                      </Tip>
                    )}
                  </div>
                  <div className="flex items-center gap-1.5 text-2xs text-fg-subtle tabular">
                    <span className="min-w-0 truncate font-mono" title={k.id}>
                      {k.id}
                    </span>
                    <span aria-hidden>·</span>
                    <span className="shrink-0" title={k.lastUsedAt ? new Date(k.lastUsedAt).toLocaleString() : undefined}>
                      {k.lastUsedAt ? `used ${ago(k.lastUsedAt)}` : "never used"}
                    </span>
                    <span aria-hidden>·</span>
                    <span className="shrink-0" title={new Date(k.createdAt).toLocaleString()}>
                      made {ago(k.createdAt)}
                    </span>
                  </div>
                </div>
                <DropdownMenu align="end" entries={menu(k)} trigger={<Button size="icon-sm" variant="ghost" aria-label={`More for ${k.name}`} icon={MoreHorizontal} />} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      ) : (
        <p className="flex h-12 items-center rounded-md bg-tint/[0.03] px-3 text-2xs text-fg-subtle">The first key is being made. It shows here in a moment.</p>
      )}
      <NewKey envId={envId} v={v} open={open?.kind === "new"} onClose={close} />
      <Rotate v={v} open={open?.kind === "rotate"} onClose={close} />
      <Revoke envId={envId} v={v} k={open?.kind === "revoke" ? open.key : null} onClose={close} />
    </div>
  );
}

function NewKey({ envId, v, open, onClose }: { envId: string; v: CompatView; open: boolean; onClose(): void }) {
  const id = useId();
  const [name, setName] = useState("");
  const [perm, setPerm] = useState<"read" | "readwrite">("readwrite");
  const [error, setError] = useState("");
  const [was, setWas] = useState(open);
  if (open !== was) {
    setWas(open);
    if (open) {
      setName("");
      setPerm("readwrite");
      setError("");
    }
  }
  const submit = async () => {
    if (!name.trim()) return setError("Name the key, so you know later what uses it (reports, a laptop).");
    const out = await createKey(v.id, name.trim(), perm);
    if (typeof out === "string") return setError(out);
    onClose();
    toast({ title: `Made the key ${out.key.name}`, description: "It works now, beside the others.", tone: "success", action: { label: "Copy string", onClick: () => void copyString(envId, v.id, out.key) } });
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      title="New key"
      description={`Another way into ${v.name} for one app or person. It works at once, without a deploy.`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit}>
            Make key
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <Field label="Name" htmlFor={id} error={error || undefined}>
          <Input id={id} autoFocus autoComplete="off" spellCheck={false} maxLength={100} placeholder="reports" value={name} onChange={(e) => (setName(e.target.value), setError(""))} />
        </Field>
        {v.kind === "kv" && (
          <Field label="Permission" hint={perm === "read" ? "Reads keys. Commands that write are refused." : "Reads, writes and deletes keys."}>
            <Segmented<"read" | "readwrite">
              aria-label="Permission"
              value={perm}
              onChange={setPerm}
              items={[
                { value: "read", label: "Read" },
                { value: "readwrite", label: "Read & write" },
              ]}
            />
          </Field>
        )}
        <button type="submit" hidden aria-label="Make key" />
      </form>
    </Dialog>
  );
}

function Redeploy({ on, onChange, children }: { on: boolean; onChange(on: boolean): void; children: string }) {
  const id = useId();
  return (
    <div className="flex items-center gap-3 text-xs">
      <Switch id={id} checked={on} onCheckedChange={onChange} />
      <label htmlFor={id} className="text-pretty text-fg-muted">
        {children}
      </label>
    </div>
  );
}

function Rotate({ v, open, onClose }: { v: CompatView; open: boolean; onClose(): void }) {
  const [redeploy, setRedeploy] = useState(true);
  const [done, setDone] = useState<CompatRotation | null>(null);
  const [was, setWas] = useState(open);
  if (open !== was) {
    setWas(open);
    if (open) setDone(null);
  }
  const go = async () => {
    const out = await rotateKey(v.id, v.name, redeploy);
    if (out) setDone(out);
  };
  const waiting = done?.connected.filter((c) => !done.redeployed.includes(c)) ?? [];
  const old = v.keys.find((k) => k.id === done?.old)?.name ?? "The old key";
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      title={done ? "New primary key" : `Rotate the key of ${v.name}?`}
      description={done ? undefined : "Makes a new primary key and puts it in the variables. The old key keeps working until you revoke it, so nothing breaks on the way."}
      footer={
        done ? (
          <Button variant="primary" onClick={onClose}>
            Done
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" icon={RefreshCw} onClick={go}>
              Rotate key
            </Button>
          </>
        )
      }
    >
      {/* The same height before and after, so the buttons stay under the pointer. */}
      <div className="flex min-h-20 flex-col gap-2 text-xs text-pretty text-fg-muted">
        {done ? (
          <>
            <p className="flex items-center gap-2 text-fg">
              <CheckCircle2 size={15} className="shrink-0 text-live" aria-hidden />
              {done.key.name}
            </p>
            {done.redeployed.length > 0 && <p>Redeploying with it: {done.redeployed.join(", ")}.</p>}
            {waiting.length > 0 && <p>Still on the old key until their next deploy: {waiting.join(", ")}.</p>}
            <p>{old} still works. Revoke it once its “used” time stops moving.</p>
          </>
        ) : (
          <Redeploy on={redeploy} onChange={setRedeploy}>
            Redeploy the services that read the connection string now. Off: they get the new key with their next deploy.
          </Redeploy>
        )}
      </div>
    </Dialog>
  );
}

function Revoke({ envId, v, k, onClose }: { envId: string; v: CompatView; k: CompatKeyView | null; onClose(): void }) {
  const [redeploy, setRedeploy] = useState(true);
  const [shown, setShown] = useState(k); // keeps its text while it fades out
  if (k && k !== shown) setShown(k);
  // By name, joined: a stable value, so the select does not re-render on every change of the environment.
  const wired = useQuery({ ...envQuery(envId), select: (e: EnvironmentView) => e.resources.filter((r) => r.references.includes(v.id)).map((r) => r.name).join(", ") }).data;
  if (!shown) return null;
  const go = async () => {
    if (await revokeKey(v.id, shown, shown.primary && redeploy)) onClose();
  };
  return (
    <Dialog
      open={!!k}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      title={`Revoke ${shown.name}?`}
      description={`Every ${client[v.kind]} client signed in with it is disconnected from ${v.name} at once and can't come back. This can't be undone.`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="danger" icon={Trash2} onClick={go}>
            Revoke key
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3 text-xs text-pretty text-fg-muted">
        <p>{shown.lastUsedAt ? `Last used ${ago(shown.lastUsedAt)}.` : "It has never been used."}</p>
        {shown.primary ? (
          <>
            <p>
              It is the primary key, the one in the variables{wired ? <>. Wired to {v.name} on the canvas: <span className="text-fg">{wired}</span></> : null}. {v.keys.some((x) => x.id !== shown.id && x.permission === "readwrite") ? "The newest other key that may write" : "A new key"} becomes primary.
            </p>
            <Redeploy on={redeploy} onChange={setRedeploy}>
              Redeploy the services that read the connection string, so they get the new primary key. Off: they are refused until their next deploy.
            </Redeploy>
          </>
        ) : (
          <p>Services on the canvas use the primary key, so they keep working unless you gave one this key by hand.</p>
        )}
      </div>
    </Dialog>
  );
}
