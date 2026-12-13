// The volume panel (docs/18-ui-design.md "Volume attachment", D46): opened by
// selecting a volume's tab under its service, or a volume card of its own.
// Name, where it is mounted (editable, unique per service), how full it is,
// grow-only resize, attach, detach and delete (both confirm). Browse files
// and Snapshot are shown, disabled, until P2. Every edit is staged.
import { useQuery } from "@tanstack/react-query";
import { Camera, FolderOpen, HardDrive, Link2, Trash2, Unlink, X } from "lucide-react";
import { motion } from "motion/react";
import { useRef, useState, type KeyboardEvent } from "react";
import { envQuery, useStagedIds } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { volumeIn } from "@/canvas/attach";
import { volumeMenu } from "@/canvas/menus";
import { NodeIcon } from "@/canvas/NodeIcon";
import * as ops from "@/canvas/ops";
import { sizeChoices } from "@/canvas/volume-sizes";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Tip } from "@/ui/tooltip";
import { useOnSignal } from "./panel-store";

const P2 = "Arrives in P2";

export function VolumePanel({ envId, volumeId, onClose }: { envId: string; volumeId: string; onClose(): void }) {
  const found = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => volumeIn(v, volumeId) }).data;
  const staged = useStagedIds(envId).has(volumeId);
  const sizes = useSetting("ui.add.volume_sizes");
  const spring = useSpring("bouncy");
  const sizeRef = useRef<HTMLDivElement>(null);
  const mountRef = useRef<HTMLInputElement>(null);
  const [grow, setGrow] = useState("");
  const [mount, setMount] = useState<string | null>(null);
  const [mountError, setMountError] = useState<string | undefined>();
  const [attachTo, setAttachTo] = useState("");
  const menu = useContextMenu(() => volumeMenu(volumeId));

  useOnSignal("volume.resize", () => sizeRef.current?.querySelector<HTMLElement>("button")?.focus());
  useOnSignal("volume.mount", () => {
    mountRef.current?.focus();
    mountRef.current?.select();
  });

  if (!found)
    return (
      <div className="flex h-full flex-col pt-4">
        <EmptyState icon={X} title="This volume is gone" body="It was deleted, or the draft that added it was discarded." action={<IconButton label="Close panel" icon={X} variant="outline" onClick={onClose} />} />
      </div>
    );

  const { volume, owner } = found;
  const pct = volume.sizeBytes ? Math.min(1, volume.usedBytes / volume.sizeBytes) : 0;
  const growItems = sizeChoices(sizes, volume.sizeBytes).map((b) => ({ value: String(b), label: `${+(b / 2 ** 30).toFixed(2)} GiB` }));
  const services = (ops.view(envId)?.resources ?? []).filter((r) => r.kind !== "volume" && r.kind !== "bucket").sort((a, b) => a.name.localeCompare(b.name));

  const saveMount = async () => {
    if (mount === null || mount === volume.mountPath) return setMount(null);
    const err = await ops.setMountPath(envId, volumeId, mount);
    setMountError(err);
    if (!err) setMount(null);
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || e.defaultPrevented) return;
    if ((e.target as HTMLElement).closest("input, textarea, [role=dialog]")) return;
    e.preventDefault();
    onClose();
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from anywhere inside it
    <section aria-label={`${volume.name} volume panel`} className="flex h-full flex-col gap-5 overflow-y-auto pt-4 pb-6 [scrollbar-width:thin]" onKeyDown={onKeyDown}>
      <header className="flex items-center gap-3" onContextMenu={menu}>
        <span className="grid size-11 shrink-0 place-items-center rounded-md bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
          <HardDrive size={22} strokeWidth={1.75} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <h2 className="truncate font-display text-[26px] leading-9 font-semibold tracking-[-0.01em] text-fg">{volume.name}</h2>
            {staged && (
              <Tip content="Has staged changes">
                <span className="size-1.5 shrink-0 rounded-full bg-staged" />
              </Tip>
            )}
          </div>
          <div className="truncate text-xs text-fg-subtle">
            {owner ? (
              <>
                Volume of <span className="text-fg-muted">{owner.name}</span>, mounted at <span className="font-mono text-fg-muted">{volume.mountPath}</span>
              </>
            ) : (
              "Volume, not attached to a service"
            )}
          </div>
        </div>
        <IconButton label="Close panel" shortcut={["escape"]} icon={X} onClick={onClose} />
      </header>

      {/* Usage: the bar fills with a spring; numbers keep fixed digits so they never jiggle. */}
      <div className="rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex items-baseline justify-between font-mono text-xs tabular">
          <span>
            <span className="text-fg">{bytes(volume.usedBytes)}</span>
            <span className="text-fg-subtle"> / {bytes(volume.sizeBytes)}</span>
          </span>
          <span className="text-fg-subtle">{Math.round(pct * 100)}%</span>
        </div>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated bar; <meter> can't be styled or animated this way */}
        <div className="mt-2 h-1.5 overflow-hidden rounded-full bg-surface-3" role="meter" aria-label="Space used" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(pct * 100)}>
          <motion.div className={pct > 0.9 ? "h-full origin-left rounded-full bg-danger" : "h-full origin-left rounded-full bg-ram"} initial={false} animate={{ scaleX: pct }} transition={spring} style={{ width: "100%" }} />
        </div>
      </div>

      <div className="grid grid-cols-2 gap-2">
        <Tip content={P2}>
          <span className="block">
            <Button className="w-full" icon={FolderOpen} disabled>
              Browse files
            </Button>
          </span>
        </Tip>
        <Tip content={P2}>
          <span className="block">
            <Button className="w-full" icon={Camera} disabled>
              Snapshot
            </Button>
          </span>
        </Tip>
      </div>

      <Field label="Size" hint={growItems.length ? "Volumes grow, never shrink: shrinking could lose data." : "Already at the largest size offered (ui.add.volume_sizes)."}>
        <div ref={sizeRef} className="flex gap-2">
          <Select aria-label="Grow to" placeholder={growItems.length ? "Grow to…" : "Largest size"} value={grow || null} items={growItems} disabled={!growItems.length} onChange={setGrow} className="flex-1" />
          <Button disabled={!grow} onClick={() => ops.resizeVolume(envId, volumeId, Number(grow)).then(() => setGrow(""))}>
            Resize
          </Button>
        </div>
      </Field>

      {owner ? (
        <Field label="Mount path" htmlFor="k-vol-mount" error={mountError} hint={mountError ? undefined : `Where ${owner.name} sees this volume. Unique in the service.`}>
          <Input
            id="k-vol-mount"
            ref={mountRef}
            mono
            spellCheck={false}
            autoComplete="off"
            value={mount ?? volume.mountPath}
            aria-invalid={!!mountError}
            onChange={(e) => {
              setMount(e.target.value);
              setMountError(undefined);
            }}
            onKeyDown={(e) => {
              if (e.key === "Enter") void saveMount();
              if (e.key === "Escape") {
                e.preventDefault();
                setMount(null);
                setMountError(undefined);
              }
            }}
            onBlur={() => void saveMount()}
          />
        </Field>
      ) : (
        <Field label="Attach to" hint={`Up to ${ops.volumeLimit(envId)} volumes a service. Or drag the card onto a service.`}>
          <div className="flex gap-2">
            <Select
              aria-label="Service"
              placeholder="Pick a service…"
              value={attachTo || null}
              onChange={setAttachTo}
              className="flex-1"
              items={services.map((r) => {
                const no = ops.cannotAttach(envId, r.id);
                return { value: r.id, label: r.name, icon: <NodeIcon icon={r.icon} name={r.name} size={16} />, description: no || `${r.volumes.length} attached`, badge: no ? "Full" : undefined, badgeTone: "warn" as const };
              })}
            />
            <Button icon={Link2} disabled={!attachTo || !!ops.cannotAttach(envId, attachTo)} onClick={() => ops.attachVolume(envId, attachTo, volumeId)}>
              Attach
            </Button>
          </div>
        </Field>
      )}

      <div className="mt-auto flex flex-col gap-2 border-t border-line pt-4">
        {owner && (
          <Button variant="outline" icon={Unlink} onClick={() => ops.detachVolume(envId, volumeId)}>
            Detach from {owner.name}
          </Button>
        )}
        <Button variant="danger" icon={Trash2} onClick={() => ops.deleteVolume(envId, volumeId)}>
          Delete volume
        </Button>
      </div>
    </section>
  );
}
