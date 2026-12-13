// Settings: max size (grow or shrink, never below what it holds), public read
// (asks first), the storage instance it lives on, and the danger zone. Spec
// edits are staged like every other change.
import { Eraser, Globe, HardDrive, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useResource } from "@/api/queries";
import { gib, parseSize } from "@/canvas/VolumeSize";
import { useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Switch } from "@/ui/switch";
import { deleteBucket, emptyBucket, setMaxBytes, setPublic } from "./ops";
import { useBucket } from "./queries";

/** Why a typed max can't be used, or undefined. */
export function maxProblem(n: number | null, used: number): string | undefined {
  if (n === null || !Number.isFinite(n)) return "Type a size like 10 (GiB), 500 MB or 2 TB.";
  if (n <= 0) return "Turn the limit off instead of setting 0.";
  if (n < used) return `It holds ${gib(used)} already: a smaller max would refuse every upload. Set at least ${gib(used)}, or delete objects first.`;
  return undefined;
}

export function BucketSettings({ envId, bucketId }: { envId: string; bucketId: string }) {
  const r = useResource(envId, bucketId);
  const b = useBucket(envId, bucketId).data;
  const snappy = useSpring("snappy");
  const cfg = (r?.config ?? {}) as { maxBytes?: number; publicRead?: boolean };
  const max = cfg.maxBytes ?? 0;
  const used = b?.usage?.bytes ?? 0;
  const [text, setText] = useState<string | null>(null);
  const [limitOn, setLimitOn] = useState<boolean | null>(null);
  const limited = limitOn ?? max > 0;
  const parsed = text === null ? max : parseSize(text);
  const problem = text !== null && text.trim() ? maxProblem(parsed, used) : undefined;

  const save = async () => {
    if (text === null || problem || !parsed || parsed === max) return setText(null);
    await setMaxBytes(envId, bucketId, parsed);
    setText(null);
  };
  const toggleLimit = async (on: boolean) => {
    setLimitOn(on);
    if (!on && max > 0) await setMaxBytes(envId, bucketId, 0);
    if (on && max === 0) {
      const start = Math.max(10 * 2 ** 30, Math.ceil((used * 2) / 2 ** 30) * 2 ** 30);
      await setMaxBytes(envId, bucketId, start);
    }
    setLimitOn(null);
  };

  return (
    <div className="flex flex-col gap-5">
      <section className="flex flex-col gap-2">
        <div className="flex h-6 items-center justify-between">
          <label htmlFor="k-bkt-limit" className="text-xs font-medium text-fg-muted">
            Max size
          </label>
          <Switch id="k-bkt-limit" aria-label="Limit the bucket's size" checked={limited} onCheckedChange={(v) => void toggleLimit(v)} />
        </div>
        <AnimatePresence initial={false}>
          {limited && (
            <motion.div key="max" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden">
              <div className="flex items-start gap-2 pt-1">
                <Field className="flex-1" error={problem} hint={problem ? undefined : `Uploads past it are refused with QuotaExceeded. It holds ${gib(used)} now. Grow or shrink any time.`}>
                  <Input
                    aria-label="Max size"
                    mono
                    spellCheck={false}
                    autoComplete="off"
                    value={text ?? (max ? gib(max) : "")}
                    aria-invalid={!!problem}
                    onChange={(e) => setText(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") void save();
                      if (e.key === "Escape") {
                        e.preventDefault();
                        setText(null);
                      }
                    }}
                    onBlur={() => void save()}
                  />
                </Field>
                <Button disabled={text === null || !!problem || parsed === max} onClick={save}>
                  Save
                </Button>
              </div>
            </motion.div>
          )}
        </AnimatePresence>
      </section>

      <section className="flex items-start gap-3 rounded-lg bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]">
        <Globe size={16} className="mt-0.5 shrink-0 text-fg-subtle" aria-hidden />
        <div className="min-w-0 flex-1">
          <label htmlFor="k-bkt-public" className="text-[13px] text-fg">
            Public read
          </label>
          <p className="text-2xs text-pretty text-fg-subtle">Anyone with an object's URL can download it without a key. Listing and writes still need a key.</p>
        </div>
        <Switch id="k-bkt-public" aria-label="Public read" checked={!!cfg.publicRead} onCheckedChange={(v) => void setPublic(envId, bucketId, v)} />
      </section>

      <section className="flex flex-col gap-1.5">
        <span className="text-xs font-medium text-fg-muted">Storage</span>
        <div className="flex items-center gap-2">
          <span className="inline-flex h-7 items-center gap-1.5 rounded-full bg-surface-2 px-2.5 font-mono text-2xs text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
            <HardDrive size={12} aria-hidden />
            {b?.storageInstance ?? "the default storage instance (s3.instance)"}
          </span>
        </div>
        <p className="text-2xs text-pretty text-fg-subtle">Where its objects live. Set when the bucket is created (its storage binding, else the s3.instance setting); moving a bucket means copying its objects to a new one.</p>
      </section>

      <section className="flex flex-col gap-2 border-t border-line pt-4">
        <span className="text-xs font-medium text-danger">Danger zone</span>
        <div className="grid grid-cols-2 gap-2">
          <Button variant="outline" icon={Eraser} disabled={!b || !!b.deletedAt} onClick={() => emptyBucket(envId, bucketId)}>
            Empty bucket…
          </Button>
          <Button variant="danger" icon={Trash2} disabled={!!b?.deletedAt} onClick={() => deleteBucket(envId, bucketId)}>
            Delete bucket…
          </Button>
        </div>
        <p className="text-2xs text-pretty text-fg-subtle">Empty erases every object now. Delete is staged; after you deploy, the data is kept for the grace period (s3.buckets.delete_grace) so you can restore it.</p>
      </section>
    </div>
  );
}
