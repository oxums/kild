// Keys: every access key of the bucket (never their secrets), New key (name,
// permission, optional expiry) whose secret is shown exactly once, Revoke
// (confirmed) and Rotate (a new key staged into the bucket's variables while
// the old one keeps working until revoked).
import { AlertTriangle, KeyRound, MoreHorizontal, Plus, RefreshCw, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy } from "@/panel/ops";
import { useOnSignal } from "@/panel/panel-store";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { createKey, reveal, revokeKey, rotateKeys, useRevealed } from "./ops";
import { useBucket, useKeys } from "./queries";
import { snippet } from "./snippets";
import type { BucketKey, KeyPermission } from "./types";

const ROW_H = 52;

const permLabel = (p: KeyPermission) => (p === "read" ? "read" : "read-write");

function PermChip({ p }: { p: KeyPermission }) {
  return <span className={cn("shrink-0 rounded-full px-1.5 text-2xs leading-4 font-medium", p === "read" ? "bg-white/[0.07] text-fg-muted" : "bg-accent/14 text-accent")}>{permLabel(p)}</span>;
}

function keyMenu(envId: string, bucketId: string, k: BucketKey): MenuEntry[] {
  return [
    { kind: "item", label: "Copy access key id", icon: KeyRound, onSelect: () => void copy(k.accessKeyId, "access key id") },
    { kind: "separator" },
    { kind: "item", label: "Revoke…", icon: Trash2, danger: true, disabled: k.current ? "In the bucket's variables: rotate first, deploy, then revoke" : false, onSelect: () => void revokeKey(envId, bucketId, k) },
  ];
}

export function KeysTab({ envId, bucketId }: { envId: string; bucketId: string }) {
  const q = useKeys(envId, bucketId);
  const [creating, setCreating] = useState(false);
  const spring = useSpring("bouncy");
  useOnSignal("bucket.newKey", () => setCreating(true));
  const keys = q.data ?? [];

  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-center gap-2">
        <span className="text-xs font-medium text-fg-muted">
          Access keys <span className="font-mono text-fg-subtle tabular">{q.data ? keys.length : ""}</span>
        </span>
        <span className="flex-1" />
        <Tip content="A new key goes into the bucket's variables (staged). The old one keeps working until you revoke it.">
          <Button size="sm" variant="ghost" icon={RefreshCw} onClick={() => rotateKeys(envId, bucketId)}>
            Rotate
          </Button>
        </Tip>
        <Button size="sm" icon={Plus} onClick={() => setCreating(true)}>
          New key
        </Button>
      </div>

      {q.isPending ? (
        <div className="flex flex-col gap-1">
          {[0, 1].map((i) => (
            <Skeleton key={i} className="h-[52px] w-full rounded-md" />
          ))}
        </div>
      ) : q.isError ? (
        <EmptyState icon={AlertTriangle} title="Couldn't load the keys" body={q.error instanceof Error ? q.error.message : "The server didn't answer."} action={<Button onClick={() => q.refetch()}>Try again</Button>} />
      ) : !keys.length ? (
        <EmptyState icon={KeyRound} title="No keys" body="Nothing can reach this bucket over S3. Make a key for each app or person, so you can revoke one without the others." action={<Button icon={Plus} onClick={() => setCreating(true)}>New key</Button>} />
      ) : (
        <ul className="flex flex-col gap-1">
          <AnimatePresence initial={false}>
            {keys.map((k) => (
              <motion.li
                key={k.id}
                layout
                initial={{ opacity: 0, scale: 0.97 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0, scale: 0.97, transition: { duration: 0.14 } }}
                transition={spring}
                onContextMenu={(e) => openContextMenu(e, keyMenu(envId, bucketId, k))}
                className="flex items-center gap-3 rounded-md bg-surface px-3 shadow-[0_0_0_1px_var(--color-line)]"
                style={{ height: ROW_H }}
              >
                <KeyRound size={15} className="shrink-0 text-fg-subtle" aria-hidden />
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-2 text-[13px]">
                    <span className="truncate text-fg">{k.name}</span>
                    <PermChip p={k.permission} />
                    {k.current && (
                      <Tip content="This key is in the bucket's variables (ACCESS_KEY_ID…): services use it">
                        <span className="shrink-0 rounded-full bg-live/14 px-1.5 text-2xs leading-4 font-medium text-live">in variables</span>
                      </Tip>
                    )}
                  </div>
                  <div className="flex items-center gap-1.5 truncate font-mono text-2xs text-fg-subtle tabular">
                    <span className="truncate">{k.accessKeyId}</span>
                    <span>·</span>
                    <span title={new Date(k.createdAt).toLocaleString()}>made {ago(k.createdAt)}</span>
                    <span>·</span>
                    <span title={k.lastUsedAt ? new Date(k.lastUsedAt).toLocaleString() : undefined}>{k.lastUsedAt ? `used ${ago(k.lastUsedAt)}` : "never used"}</span>
                    {k.expiresAt && (
                      <>
                        <span>·</span>
                        <span className={expiresSoon(k.expiresAt) ? "text-warning" : undefined}>expires {new Date(k.expiresAt).toLocaleDateString()}</span>
                      </>
                    )}
                  </div>
                </div>
                <CopyButton text={k.accessKeyId} what="access key id" />
                <DropdownMenu entries={keyMenu(envId, bucketId, k)} trigger={<Button size="icon-sm" variant="ghost" aria-label={`More for ${k.name}`} icon={MoreHorizontal} />} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
      <p className="text-2xs text-pretty text-fg-subtle">Secrets are shown once, when a key is made, and never stored readable. Lost one? Make a new key and revoke the old.</p>
      <CreateKeyDialog envId={envId} bucketId={bucketId} open={creating} onOpenChange={setCreating} />
    </div>
  );
}

const DAY = 864e5;
const expiresSoon = (iso: string) => Date.parse(iso) - Date.now() < 7 * DAY;
const tomorrow = () => new Date(Date.now() + DAY).toISOString().slice(0, 10);
/** The ISO expiry for a choice: never, N days from now, or the end of a picked date. */
function expiryOf(choice: string, date: string): string | undefined {
  if (choice === "never") return undefined;
  if (choice === "date") return date ? new Date(`${date}T23:59:59`).toISOString() : undefined;
  return new Date(Date.now() + Number(choice) * DAY).toISOString();
}

const EXPIRIES = [
  { value: "never", label: "Never" },
  { value: "7", label: "In 7 days" },
  { value: "30", label: "In 30 days" },
  { value: "90", label: "In 90 days" },
  { value: "365", label: "In a year" },
  { value: "date", label: "On a date…" },
];

function CreateKeyDialog({ envId, bucketId, open, onOpenChange }: { envId: string; bucketId: string; open: boolean; onOpenChange(o: boolean): void }) {
  const [name, setName] = useState("");
  const [perm, setPerm] = useState<KeyPermission>("readwrite");
  const [expiry, setExpiry] = useState("never");
  const [date, setDate] = useState("");
  const [error, setError] = useState<string | undefined>();
  const [was, setWas] = useState(open);
  if (open !== was) {
    setWas(open);
    if (open) {
      setName("");
      setPerm("readwrite");
      setExpiry("never");
      setDate("");
      setError(undefined);
    }
  }
  const expiresAt = expiryOf(expiry, date);
  const submit = async () => {
    if (!name.trim()) return setError("Name the key, so you know later what uses it (e.g. “cdn” or “backup-job”).");
    if (expiry === "date" && !date) return setError("Pick the date it expires, or choose Never.");
    const err = await createKey(envId, bucketId, { name: name.trim(), permission: perm, expiresAt });
    if (err) setError(err);
    else onOpenChange(false);
  };
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title="New key"
      description="An access key for one app or person. Its secret is shown once."
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit}>
            Create key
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
        <Field label="Name" htmlFor="k-key-name" error={error}>
          <Input id="k-key-name" autoFocus mono spellCheck={false} autoComplete="off" placeholder="cdn" value={name} onChange={(e) => (setName(e.target.value), setError(undefined))} />
        </Field>
        <Field label="Permission" hint={perm === "read" ? "List and download objects only." : "List, download, upload and delete objects."}>
          <Segmented<KeyPermission>
            aria-label="Permission"
            value={perm}
            onChange={setPerm}
            items={[
              { value: "read", label: "Read" },
              { value: "readwrite", label: "Read & write" },
            ]}
          />
        </Field>
        <Field label="Expires" hint={expiresAt ? `Stops working ${new Date(expiresAt).toLocaleString()}.` : "Works until you revoke it."}>
          <div className="flex gap-2">
            <Select aria-label="Expiry" value={expiry} onChange={setExpiry} items={EXPIRIES} className="flex-1" />
            {expiry === "date" && <Input type="date" aria-label="Expiry date" min={tomorrow()} value={date} onChange={(e) => setDate(e.target.value)} className="w-40" />}
          </div>
        </Field>
        <button type="submit" hidden aria-label="Create key" />
      </form>
    </Dialog>
  );
}

/** The new key's secret, once, with copy buttons and a ready .env. */
export function SecretDialog() {
  const r = useRevealed();
  const b = useBucket(r?.envId ?? "", r?.bucketId ?? "").data;
  const [last, setLast] = useState(r);
  if (r && r !== last) setLast(r);
  const shown = r ?? last;
  if (!shown) return null;
  const k = shown.key;
  const env = b ? snippet("env", { endpoint: b.endpoint, region: b.region, bucket: b.s3Name, accessKeyId: k.accessKeyId, secretAccessKey: k.secretAccessKey }) : "";
  return (
    <Dialog
      open={!!r}
      onOpenChange={(o) => !o && reveal(null)}
      title={shown.rotated ? "New key, staged into the variables" : `Key “${k.name}” created`}
      description="Copy the secret now: it is shown only this once."
      footer={
        <Button variant="primary" onClick={() => reveal(null)}>
          I saved it
        </Button>
      }
    >
      <div className="flex flex-col gap-3">
        <Secret label="Access key id" value={k.accessKeyId} />
        <Secret label="Secret access key" value={k.secretAccessKey} />
        {env && (
          <div>
            <div className="mb-1 flex items-center justify-between text-xs font-medium text-fg-muted">
              .env
              <CopyButton text={env} what=".env snippet" />
            </div>
            <pre className="overflow-x-auto rounded-md bg-canvas p-3 font-mono text-2xs leading-5 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]">{env}</pre>
          </div>
        )}
        {shown.rotated && (
          <p className="text-xs text-pretty text-fg-muted">
            ACCESS_KEY_ID and SECRET_ACCESS_KEY (and their AWS_ twins) now point at this key in your draft. Deploy to switch services over; the old key keeps working until you revoke it in this tab.
          </p>
        )}
      </div>
    </Dialog>
  );
}

function Secret({ label, value }: { label: string; value: string }) {
  return (
    <div>
      <div className="mb-1 text-xs font-medium text-fg-muted">{label}</div>
      <div className="flex h-8 items-center gap-2 rounded-sm bg-canvas pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg select-all">{value}</span>
        <CopyButton text={value} what={label.toLowerCase()} />
      </div>
    </div>
  );
}
