// The volume panel (docs/18-ui-design.md "Volume attachment", D46): opened by
// selecting a volume's tab under its service, or a volume card of its own.
// Name, where it is mounted (editable, unique per service), how full it is,
// grow-only resize (offered sizes or a custom one), its size group (D48: join,
// change, leave, edit the group's max, delete the group), attach, detach and
// delete (both confirm). Fix permissions… (D71, confirms). Browse files
// (the file browser sheet, src/files) and its snapshots (one Take snapshot,
// in that section). Usage is measured by the volume driver: "Not deployed
// yet" before its first deployment, a shimmer while measuring. Every edit is staged.
import { useQuery } from "@tanstack/react-query";
import { FolderOpen, HardDrive, Info, Link2, LogOut, Trash2, Unlink, UserCog, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type KeyboardEvent } from "react";
import { envQuery, useStagedIds } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { volumeIn } from "@/canvas/attach";
import { volumeMenu } from "@/canvas/menus";
import { NodeIcon } from "@/canvas/NodeIcon";
import * as ops from "@/canvas/ops";
import { sizeChoices } from "@/canvas/volume-sizes";
import { GroupSelect, quotaNote, SizeField } from "@/canvas/VolumeSize";
import { GroupVolumeNote } from "@/data/ha/PartBanner";
import { ManagedNote } from "@/iac/ManagedNote";
import { isPart, whole } from "@/data/ha/parts";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Tip } from "@/ui/tooltip";
import { SnapshotsSection } from "@/buckets/snapshots/SnapshotsSection";
import { VolumeBackups } from "@/backups/VolumeBackups";
import { useOnSignal } from "./panel-store";
import { openFileBrowser } from "@/files/store";
import { Skeleton } from "@/ui/skeleton";
import { fixPermissions, ownerTip, useVolumeOwner } from "./volume-perms";
import { LostNode } from "@/nodes/LostNode";
import { usePlaces } from "@/nodes/placement-queries";
import { VolumeNode } from "@/nodes/VolumeNode";

export function VolumePanel({ envId, volumeId, onClose }: { envId: string; volumeId: string; onClose(): void }) {
  const found = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => volumeIn(v, volumeId) }).data;
  const staged = useStagedIds(envId).has(volumeId);
  const sizes = useSetting("ui.add.volume_sizes");
  const spring = useSpring("bouncy");
  const snappy = useSpring("snappy");
  const sizeRef = useRef<HTMLDivElement>(null);
  const mountRef = useRef<HTMLInputElement>(null);
  const [grow, setGrow] = useState(0);
  const [growProblem, setGrowProblem] = useState("");
  // Shared mode picked but no group chosen yet: nothing is staged until a group is.
  const [wantGroup, setWantGroup] = useState(false);
  const [pick, setPick] = useState("");
  const [newName, setNewName] = useState("");
  const [newMax, setNewMax] = useState(0);
  const [groupError, setGroupError] = useState<string | undefined>();
  const [max, setMax] = useState(0);
  const [maxError, setMaxError] = useState<string | undefined>();
  const groupRef = useRef<HTMLDivElement>(null);
  const maxRef = useRef<HTMLDivElement>(null);
  const groups = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.sizeGroups }).data;
  const softQuota = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => quotaNote(v.limits?.sharedQuota) }).data;
  const env = useQuery(envQuery(envId)).data; // services and their volume counts as they change
  const defaultMax = useSetting("ui.add.size_group_max") * 2 ** 30;
  const [mount, setMount] = useState<string | null>(null);
  const [mountError, setMountError] = useState<string | undefined>();
  const [attachTo, setAttachTo] = useState("");
  const menu = useContextMenu(() => volumeMenu(volumeId));
  const perms = useVolumeOwner(envId, volumeId, !staged).data;
  const places = usePlaces(envId, found?.owner?.id ?? "", [volumeId]);

  useOnSignal("volume.resize", () => sizeRef.current?.querySelector<HTMLElement>("button, input")?.focus());
  useOnSignal("volume.group", () => {
    setWantGroup(true);
    setPick("new");
    requestAnimationFrame(() => groupRef.current?.querySelector<HTMLElement>("input, button")?.focus());
  });
  useOnSignal("volume.groupMax", () => maxRef.current?.querySelector<HTMLElement>("button, input")?.focus());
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
  const group = groups?.find((g) => g.id === volume.sizeGroup);
  const grouped = !!volume.sizeGroup || wantGroup;
  // In a group the bar is the group's: its volumes share one max.
  const used = group ? group.usedBytes : volume.usedBytes;
  const limit = group ? group.maxBytes : volume.sizeBytes;
  const state = volume.usage ?? "measured";
  // Its own numbers only when measured; in a group the bar is the group's sum of what is measured.
  const known = !!group || state === "measured";
  const pct = known && limit ? Math.min(1, used / limit) : 0;
  const canGrow = sizeChoices(sizes, volume.sizeBytes).length > 0;

  const choose = async (id: string) => {
    setGroupError(undefined);
    setPick(id);
    if (id === "new") return;
    await ops.joinSizeGroup(envId, volumeId, id);
    setWantGroup(false);
    setPick("");
  };
  const createAndJoin = async () => {
    const r = await ops.createSizeGroup(envId, newName, newMax || defaultMax);
    if ("error" in r) return setGroupError(r.error);
    setNewName("");
    setNewMax(0);
    await choose(r.id);
  };
  const saveMax = async () => {
    if (!group || !max || max === group.maxBytes) return;
    const err = await ops.setSizeGroupMax(envId, group.id, max);
    setMaxError(err);
    if (!err) setMax(0);
  };
  const setMode = (m: "own" | "group") => {
    setGroupError(undefined);
    if (m === "group") {
      setWantGroup(true);
      setPick(groups?.length ? "" : "new");
    } else {
      setWantGroup(false);
      setPick("");
      if (volume.sizeGroup) void ops.leaveSizeGroup(envId, volumeId, ops.sizeToHold(volume.usedBytes));
    }
  };
  const services = whole(env?.resources ?? []).filter((r) => r.kind !== "volume" && r.kind !== "bucket" && r.kind !== "vm").sort((a, b) => a.name.localeCompare(b.name));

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
    <section aria-label={`${volume.name} volume panel`} ref={inOrder} className="-mx-1 flex h-full flex-col gap-5 overflow-y-auto px-1 pt-4 pb-6" onKeyDown={onKeyDown}>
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
      {/* The margin takes back the gap while there is no note. */}
      <div className="-mt-5">
        <ManagedNote envId={envId} id={volumeId} className="pt-5" />
      </div>
      {owner?.ha ? <GroupVolumeNote envId={envId} owner={owner} /> : <LostNode envId={envId} places={places} />}

      {/* Usage: the bar fills with a spring; numbers keep fixed digits so they never jiggle. */}
      <div className="rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex items-baseline justify-between font-mono text-xs tabular">
          <span className="flex items-baseline">
            {known ? (
              <span className="text-fg">{bytes(used)}</span>
            ) : state === "notDeployed" ? (
              <span className="font-sans text-fg-muted" title={`No data on disk yet: the volume is created when ${owner?.name ?? "its service"} is first deployed.`}>
                Not deployed yet
              </span>
            ) : (
              <span className="self-center" title="The volume driver hasn't reported this volume's usage yet">
                <Skeleton fixed className="h-3 w-12" />
              </span>
            )}
            <span className="whitespace-pre text-fg-subtle">{known ? ` / ${bytes(limit)}` : ` · ${bytes(limit)} limit`}</span>
            {group && <span className="whitespace-pre font-sans text-fg-subtle"> in {group.name}</span>}
          </span>
          <span className="text-fg-subtle">{known ? `${Math.round(pct * 100)}%` : state === "unknown" ? "Measuring…" : ""}</span>
        </div>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated bar; <meter> can't be styled or animated this way */}
        <div className="mt-2 h-1.5 overflow-hidden rounded-full bg-surface-3" role="meter" aria-label={group ? `Space ${group.name} uses` : "Space used"} aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(pct * 100)} aria-valuetext={known ? undefined : state === "notDeployed" ? "Not deployed yet" : "Measuring"}>
          <motion.div className={pct > 0.9 ? "h-full origin-left rounded-full bg-danger" : "h-full origin-left rounded-full bg-ram"} initial={false} animate={{ scaleX: pct }} transition={spring} style={{ width: "100%" }} />
        </div>
        {group && (
          <div className="mt-2 truncate text-2xs text-fg-subtle">
            {state === "notDeployed" ? (
              "This volume isn't deployed yet"
            ) : state === "unknown" ? (
              "This volume is being measured"
            ) : (
              <>
                This volume uses <span className="font-mono text-fg-muted">{bytes(volume.usedBytes)}</span>
              </>
            )}
            ; {group.volumes.length === 1 ? "it's the only one" : `${group.volumes.length} volumes share it`} in {group.name}
          </div>
        )}
      </div>

      {!owner?.ha && <VolumeNode envId={envId} volumeId={volumeId} />}
      <Button className="w-full" icon={FolderOpen} onClick={() => openFileBrowser(volumeId, volume.name)}>
        Browse files
      </Button>
      {/* The copies of a group are made again from the primary: what is kept is the database's. */}
      {!isPart(owner) && <SnapshotsSection envId={envId} volumeId={volumeId} notDeployed={state === "notDeployed"} />}
      {!isPart(owner) && <VolumeBackups envId={envId} volumeId={volumeId} />}

      <div className={owner?.ha ? "hidden" : "flex flex-col gap-2"}>
        <div className="flex min-h-7 items-center justify-between">
          <span className="text-xs font-medium text-fg-muted">Size</span>
          <Segmented
            size="sm"
            aria-label="Size mode"
            value={grouped ? "group" : "own"}
            onChange={setMode}
            items={[
              { value: "own", label: "Own size" },
              { value: "group", label: "Shared group", disabled: groups ? undefined : "This server doesn't support size groups yet. Update Kild." },
            ]}
          />
        </div>
        {grouped ? (
          <div ref={groupRef}>
            <Field error={groupError} hint={groupError ? undefined : group ? "Its volumes share the group's max; none has a size of its own." : "Pick a group to join, or make one."}>
              <GroupSelect groups={groups ?? []} value={pick || volume.sizeGroup || ""} onChange={(id) => void choose(id)} />
            </Field>
          </div>
        ) : (
          <div ref={sizeRef} className="flex items-start gap-2">
            <div className="flex-1">
              <SizeField
                id="k-vol-size"
                hint={growProblem ? "" : canGrow ? "Volumes grow, never shrink: shrinking could lose data." : "Above the sizes offered: type a custom one."}
                value={grow || null}
                placeholder="Grow to…"
                above={volume.sizeBytes}
                onChange={setGrow}
                onProblem={setGrowProblem}
              />
            </div>
            <Button disabled={!grow || !!growProblem} onClick={() => ops.resizeVolume(envId, volumeId, grow).then(() => setGrow(0))}>
              Resize
            </Button>
          </div>
        )}
      </div>

      <AnimatePresence initial={false}>
        {grouped && pick === "new" && (
          <motion.div key="new" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="-mt-3 overflow-hidden">
            <div className="grid grid-cols-[1fr_1fr_auto] items-start gap-2 pt-3">
              <Field label="Group name" htmlFor="k-vol-group-name" hint="Others join it by name">
                <Input
                  id="k-vol-group-name"
                  mono
                  spellCheck={false}
                  autoComplete="off"
                  placeholder="media"
                  value={newName}
                  onChange={(e) => {
                    setNewName(e.target.value);
                    setGroupError(undefined);
                  }}
                  onKeyDown={(e) => e.key === "Enter" && void createAndJoin()}
                />
              </Field>
              <SizeField id="k-vol-group-max" label="Max" hint="All its volumes together" value={newMax || defaultMax} onChange={setNewMax} />
              <Button className="mt-[22px]" disabled={!newName.trim()} onClick={() => void createAndJoin()}>
                Create
              </Button>
            </div>
          </motion.div>
        )}
        {group && (
          <motion.div key="group" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="-mt-3 overflow-hidden">
            <div ref={maxRef} className="flex items-start gap-2 pt-3">
              <div className="flex-1">
                <SizeField
                  id="k-vol-group-max-edit"
                  label={`Max of ${group.name}`}
                  hint={maxError ? "" : `Uses ${group.measured ? "" : "about "}${bytes(group.usedBytes)}; can't go below that.`}
                  value={max || group.maxBytes}
                  onChange={(b) => {
                    setMax(b);
                    setMaxError(undefined);
                  }}
                />
                <AnimatePresence initial={false}>
                  {maxError && (
                    <motion.p key="err" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} role="alert" className="overflow-hidden text-2xs text-danger">
                      {maxError}
                    </motion.p>
                  )}
                </AnimatePresence>
              </div>
              <Button className="mt-[22px]" disabled={!max || max === group.maxBytes} onClick={() => void saveMax()}>
                Save
              </Button>
            </div>
            {(group.measured ? (group.enforced ? null : (group.enforcementDetail ?? quotaNote(false))) : softQuota) && (
              <p className="mt-1 flex items-center gap-2 text-xs text-fg-subtle">
                <Info size={12} aria-hidden className="shrink-0" />
                {group.measured ? (group.enforcementDetail ?? quotaNote(false)) : softQuota}
              </p>
            )}
            <div className="mt-2 grid grid-cols-2 gap-2">
              <Button variant="outline" icon={LogOut} onClick={() => setMode("own")}>
                Leave group
              </Button>
              <Button variant="outline" icon={Trash2} onClick={() => ops.deleteSizeGroup(envId, group.id)}>
                Delete group
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      {owner?.ha ? null : owner ? (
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
        <Field label="Attach to" hint={`Up to ${ops.volumeLimit(envId, env)} volumes a service. Or drag the card onto a service.`}>
          <div className="flex gap-2">
            <Select
              aria-label="Service"
              placeholder="Pick a service…"
              value={attachTo || null}
              onChange={setAttachTo}
              className="flex-1"
              items={services.map((r) => {
                const no = ops.cannotAttach(envId, r.id, env);
                return { value: r.id, label: r.name, icon: <NodeIcon icon={r.icon} name={r.name} size={16} />, description: no || `${r.volumes.length} attached`, badge: no ? "Full" : undefined, badgeTone: "warn" as const };
              })}
            />
            <Button icon={Link2} disabled={!attachTo || !!ops.cannotAttach(envId, attachTo, env)} onClick={() => ops.attachVolume(envId, attachTo, volumeId)}>
              Attach
            </Button>
          </div>
        </Field>
      )}

      <div className="mt-auto flex flex-col gap-2 border-t border-line pt-4">
        {/* D71: for volumes made before Kild initialised new ones for their image's user. */}
        <Tip content={ownerTip(perms)}>
          <span className="block">
            <Button className="w-full" variant="outline" icon={UserCog} disabled={perms ? !perms.supported : false} onClick={() => void fixPermissions(envId, volumeId)}>
              Fix permissions…
            </Button>
          </span>
        </Tip>
        {owner && !owner.ha && (
          <Button variant="outline" icon={Unlink} onClick={() => ops.detachVolume(envId, volumeId)}>
            Detach from {owner.name}
          </Button>
        )}
        {!owner?.ha && (
          <Button variant="danger" icon={Trash2} onClick={() => ops.deleteVolume(envId, volumeId)}>
            Delete volume
          </Button>
        )}
      </div>
    </section>
  );
}
