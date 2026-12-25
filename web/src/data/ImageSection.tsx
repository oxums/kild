// A database's image, in its Settings (D113, core/api/ops_db_image.go): what
// it runs, the images of the same engine it can switch to (each with what it
// adds and what the switch means for the data), a custom image, and changing
// the type to another engine. Everything stages into the draft.
//
// What the confirmations say follows how others handle it: Railway refuses a
// manual major tag change on existing data and warns in its image settings;
// Coolify's image setting says "Do not change a production image without a
// migration plan"; Render and Neon move a major upgrade into a new database by
// dump and restore. So a risky switch says why, offers a backup, and starts on
// an empty volume by default, keeping the old one detached for rollback.
// A newer Postgres offers the guided upgrade of the data first (Upgrade.tsx,
// D364); the empty volume is the second choice there.
import { useQueryClient } from "@tanstack/react-query";
import { ArrowRightLeft, Box, Check, Copy, DatabaseBackup, Replace } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { runAction } from "@/actions/registry";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { Resource } from "@/api/types";
import { canvasHandle } from "@/canvas/handle";
import { Reveal } from "@/forms/widgets/common";
import { PlatformNote } from "@/images/PlatformNote";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { db } from "./api";
import { guessEngine } from "./logic";
import { freshByDefault, riskOf, riskText, tagOf, validImage } from "./image-switch";
import { Problem, StagedNote } from "./parts";
import { dk, useDatabaseImages } from "./queries";
import type { DatabaseImages, ImageChoice, ImageRisk, TypeChoice } from "./types";
import { UpgradeCard, UpgradeOffer } from "./Upgrade";
import { pgMajor, upgradeComesFirst } from "./upgrade-logic";
import { showUpgrade, useUpgrade, useUpgradesOn } from "./upgrade-ops";

const riskChip: Record<ImageRisk, { label: string; tone: string }> = {
  none: { label: "Keeps data", tone: "bg-live/12 text-live" },
  major: { label: "New major", tone: "bg-building/14 text-building" },
  product: { label: "Other product", tone: "bg-building/14 text-building" },
  unknown: { label: "Unknown", tone: "bg-tint/8 text-fg-muted" },
};

function RiskChip({ risk }: { risk: ImageRisk }) {
  const c = riskChip[risk];
  return <span className={cn("inline-flex h-4 shrink-0 items-center rounded-full px-1.5 text-[10px] leading-none font-medium", c.tone)}>{c.label}</span>;
}

/** The backup button inside a confirmation: a dump first is the rollback. */
function BackupFirst({ envId, id, children }: { envId: string; id: string; children: ReactNode }) {
  return (
    <div className="flex items-start gap-2.5 rounded-md bg-surface-2 p-2.5">
      <p className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">{children}</p>
      <Button size="xs" variant="secondary" icon={DatabaseBackup} onClick={() => runAction("backup.now", { targets: [id], envId }) as Promise<unknown>}>
        Back up now
      </Button>
    </div>
  );
}

const BACKUP_TEXT = "Kild's backups are a dump made with the engine's own tool (pg_dump, mysqldump, an RDB snapshot…), so they restore into another version or product; a copy of the data files would not.";

export function ImageSection({ envId, resource: r }: { envId: string; resource: Resource }) {
  const qc = useQueryClient();
  const q = useDatabaseImages(r.id);
  const freshSetting = useSetting("ui.data.fresh_volume_on_risky");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const [typed, setTyped] = useState<string | null>(null); // null: nothing picked
  const [freshPick, setFreshPick] = useState<boolean | null>(null); // null: the default for the risk
  const [error, setError] = useState<unknown>(null);
  const [staged, setStaged] = useState<string | null>(null);
  const [typeOpen, setTypeOpen] = useState(false);
  const v = q.data;
  const pg = guessEngine(r) === "postgres";
  const target = { envId, id: r.id };
  const up = useUpgrade(target, pg);
  const upgradesOn = useUpgradesOn();

  if (q.isError && !v) return <Problem error={q.error} onRetry={() => q.refetch()} />;
  if (!v || (pg && up.isPending))
    return (
      <div className="flex flex-col gap-2">
        <Skeleton className="h-11 w-full rounded-md" />
        <Skeleton className="h-24 w-full rounded-md" />
      </div>
    );

  const image = typed ?? v.image;
  const changed = image.trim() !== v.image;
  const valid = validImage(image);
  const risk: ImageRisk = changed ? riskOf(v, image) : "none";
  const fresh = freshPick ?? freshByDefault(risk, freshSetting, v.volumes.length);
  const upgradeFirst = changed && valid && upgradesOn && !!up.data && upgradeComesFirst(pg, v.image, image);

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: dk.all(r.id) });
    void qc.invalidateQueries({ queryKey: qk.env(envId) });
  };

  const send = async (img: string, risky: ImageRisk, startFresh: boolean, confirmed: boolean): Promise<void> => {
    try {
      const out = await db.switchImage(r.id, { image: img, freshVolume: startFresh || undefined, confirm: confirmed ? r.name : undefined });
      setError(null);
      setTyped(null);
      setFreshPick(null);
      setStaged(out.detached.length ? `${img} staged on an empty volume; ${out.detached.join(", ")} stays detached with the old data. Deploy, then restore a backup into it.` : `${img} staged. ${r.name} restarts on it when you deploy.`);
      refresh();
    } catch (err) {
      // The server knows images the form doesn't: it asks, and says why.
      if (err instanceof ApiError && err.code === "confirmation_required" && !confirmed) {
        const ok = await confirm({ title: err.message, body: <BackupFirst envId={envId} id={r.id}>{err.detail}</BackupFirst>, confirmLabel: "Stage switch", danger: true });
        if (ok) return send(img, risky, startFresh, true);
        return;
      }
      setError(err);
    }
  };

  const stage = async (img: string, risky = riskOf(v, img), startFresh = fresh) => {
    if (risky !== "none") {
      const ok = await confirm({
        title: `Switch ${r.name} to ${img}?`,
        body: (
          <div className="flex flex-col gap-2.5">
            <span>{riskText[risky]}</span>
            <span>
              {startFresh && v.volumes.length
                ? `It starts on an empty volume; ${v.volumes.join(", ")} stays in the environment, detached, with the current data. After the deploy, restore the backup into it from Backups.`
                : v.volumes.length
                  ? `It keeps ${v.volumes.join(", ")}: if the new image can't read it, it won't start. Switch back to ${v.image} to recover.`
                  : `${r.name} mounts no volume, so nothing of its data is kept.`}
            </span>
            <BackupFirst envId={envId} id={r.id}>
              Take a backup first. {BACKUP_TEXT}
            </BackupFirst>
          </div>
        ),
        confirmLabel: "Stage switch",
        danger: true,
      });
      if (!ok) return;
    }
    return send(img, risky, startFresh && v.volumes.length > 0, risky !== "none");
  };

  return (
    <div className="mb-3 flex flex-col gap-3">
      {up.data && <UpgradeCard target={target} s={up.data} on={upgradesOn} />}
      <Current v={v} />
      <ul className="flex flex-col gap-0.5" aria-label="Images of the same engine">
        {v.images.map((c) => (
          <ChoiceRow
            key={c.repo}
            c={c}
            selected={changed ? image.trim() === c.image || (!v.images.some((x) => x.image === image.trim()) && image.trim().startsWith(c.repo + ":")) : !!c.current}
            onPick={() => {
              setTyped(c.current ? null : c.image);
              setFreshPick(null);
              setError(null);
            }}
            onStage={() => void stage(c.image, c.current ? "none" : c.risk, freshByDefault(c.risk, freshSetting, v.volumes.length))}
          />
        ))}
      </ul>
      <Field label="Image" htmlFor={`db-image-${r.id}`} error={image.trim() && !valid ? "Write it as repository:tag, like postgres:17 or ghcr.io/owner/image:tag." : null}>
        <Input
          id={`db-image-${r.id}`}
          mono
          value={image}
          spellCheck={false}
          autoComplete="off"
          placeholder="repository:tag"
          onChange={(e) => {
            setTyped(e.target.value);
            setError(null);
          }}
          onKeyDown={(e) => {
            if (e.key === "Enter" && changed && valid) {
              e.preventDefault();
              if (upgradeFirst) showUpgrade(target, image.trim());
              else void stage(image.trim(), risk);
            }
          }}
        />
      </Field>
      {/* Always two lines tall, so the switch and buttons below never move while typing. */}
      <p className="-mt-1 min-h-8 text-2xs text-pretty text-fg-subtle">{upgradeFirst ? "A newer major version can't read the current data files as they are: upgrade the data, or start empty." : changed && valid ? riskText[risk] : "Pick one above, or type any image of the same engine. Keep the tag's major version to keep the data."}</p>
      <Reveal show={upgradeFirst}>
        <UpgradeOffer s={up.data} to={pgMajor(image)} onStart={() => showUpgrade(target, image.trim())} />
      </Reveal>
      <Reveal show={changed && valid && risk !== "none" && v.volumes.length > 0}>
        <label htmlFor="db-image-fresh" className="flex items-start gap-3 rounded-md bg-surface p-2.5 shadow-[0_0_0_1px_var(--color-line)]">
          <span className="min-w-0 flex-1">
            <span className="block text-xs font-medium text-fg">{upgradeFirst ? "Or start on an empty volume" : "Start on an empty volume"}</span>
            <span className="block text-2xs text-pretty text-fg-subtle">
              {v.volumes.join(", ")} stays in the environment, detached, with the current data; restore a backup into the new one after the deploy.
            </span>
          </span>
          <Switch id="db-image-fresh" aria-label="Start on an empty volume" checked={fresh} onCheckedChange={setFreshPick} />
        </label>
      </Reveal>
      <div className="flex items-center gap-2">
        <Button size="sm" variant={upgradeFirst ? "secondary" : "primary"} icon={ArrowRightLeft} disabled={!changed || !valid} onClick={() => stage(image.trim(), risk)}>
          Stage switch
        </Button>
        <AnimatePresence initial={false}>
          {changed && (
            <motion.span key="revert" initial={{ opacity: 0, x: reduce ? 0 : -4 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring}>
              <Button size="sm" variant="ghost" onClick={() => {
                  setTyped(null);
                  setFreshPick(null);
                  setError(null);
                }}>
                Revert
              </Button>
            </motion.span>
          )}
        </AnimatePresence>
        <span className="flex-1" />
        <Button size="sm" variant="ghost" icon={Replace} disabled={!v.types.length} onClick={() => setTypeOpen(true)}>
          Change type…
        </Button>
      </div>
      {/* Reserved: the registry's late answer, the staged note or an error appears here without moving what's above. */}
      <div className="min-h-[44px]">
        <PlatformNote envId={envId} image={valid ? image.trim() : ""} architecture="" />
        <AnimatePresence mode="popLayout" initial={false}>
          {error ? <Problem key="err" error={error} onRetry={() => setError(null)} /> : staged ? <StagedNote key="staged" envId={envId}>{staged}</StagedNote> : null}
        </AnimatePresence>
      </div>
      <ChangeType open={typeOpen} onOpenChange={setTypeOpen} envId={envId} r={r} v={v} onDone={refresh} />
    </div>
  );
}

/** What it runs now: repository and tag, copyable. */
function Current({ v }: { v: DatabaseImages }) {
  const tag = v.tag || tagOf(v.image) || "latest";
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy image reference", icon: Copy, onSelect: () => void copyText(v.image, "image") },
    { kind: "item", label: "Copy repository", icon: Copy, onSelect: () => void copyText(v.repo, "repository") },
  ]);
  return (
    <div onContextMenu={menu} className="flex min-h-11 items-center gap-2.5 rounded-md bg-surface px-2.5 py-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="grid size-7 shrink-0 place-items-center rounded-sm bg-surface-3 text-fg-muted">
        <Box size={15} strokeWidth={1.8} />
      </div>
      <div className="min-w-0 flex-1">
        <div className="text-2xs text-fg-subtle">Runs</div>
        <div className="flex min-w-0 items-center gap-1.5">
          <span className="truncate font-mono text-xs text-fg" title={v.image}>
            {v.repo}
          </span>
          <span className="shrink-0 rounded-full bg-accent/12 px-1.5 font-mono text-[10px] leading-4 text-accent">{tag}</span>
          {v.major && v.major !== tag && <span className="shrink-0 text-2xs text-fg-subtle tabular-nums">major {v.major}</span>}
        </div>
      </div>
      <CopyButton text={v.image} what="image" />
    </div>
  );
}

function ChoiceRow({ c, selected, onPick, onStage }: { c: ImageChoice; selected: boolean; onPick(): void; onStage(): void }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => [
    { kind: "item", label: c.current ? "Already running" : `Stage switch to ${c.image}`, icon: ArrowRightLeft, disabled: c.current ? "It runs this image now" : false, onSelect: onStage },
    { kind: "item", label: "Copy image reference", icon: Copy, onSelect: () => void copyText(c.image, "image") },
  ]);
  return (
    <li>
      <button
        type="button"
        onClick={onPick}
        onContextMenu={menu}
        aria-pressed={selected}
        className="k-ring relative flex w-full items-start gap-2.5 rounded-md px-2.5 py-2 text-left transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/5 active:scale-[0.99]"
      >
        {selected && <motion.span layoutId="db-image-pick" transition={spring} className="absolute inset-0 rounded-md bg-accent/[0.07] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,transparent)]" />}
        <span className="relative mt-0.5 grid size-3.5 shrink-0 place-items-center">{c.current && <Check size={13} strokeWidth={2.4} className="text-live" aria-label="Running now" />}</span>
        <span className="relative min-w-0 flex-1">
          <span className="flex items-center gap-1.5">
            <span className="truncate font-mono text-xs text-fg">{c.repo}</span>
            {!c.current && <RiskChip risk={c.risk} />}
          </span>
          {c.note && <span className="mt-0.5 block text-2xs text-pretty text-fg-subtle">{c.risk === "product" ? `${c.title}: ${c.note}` : c.note}</span>}
        </span>
      </button>
    </li>
  );
}

/** Another engine: a fresh database in its place; the data doesn't carry over. */
function ChangeType({ open, onOpenChange, envId, r, v, onDone }: { open: boolean; onOpenChange(o: boolean): void; envId: string; r: Resource; v: DatabaseImages; onDone(): void }) {
  const [pick, setPick] = useState<TypeChoice | null>(null);
  const [name, setName] = useState(r.name);
  const [error, setError] = useState<unknown>(null);
  const spring = useSpring("snappy");
  const t = pick ?? v.types[0] ?? null;

  const go = async () => {
    if (!t) return;
    const keep = v.volumes.length ? `The old volume${v.volumes.length > 1 ? "s" : ""} ${v.volumes.join(", ")} stay${v.volumes.length > 1 ? "" : "s"} in the environment, detached, with the data: delete ${v.volumes.length > 1 ? "them" : "it"} yourself once you're sure.` : `${r.name} mounts no volume, so nothing of its data is kept.`;
    const ok = await confirm({
      title: `Change ${r.name} to ${t.title}?`,
      body: (
        <div className="flex flex-col gap-2.5">
          <span>
            {r.name} becomes an <b className="font-medium text-fg">empty</b> {t.title} database: its data is not converted. {keep}
          </span>
          {t.breaks.length > 0 && (
            <span>
              These references stop resolving:{" "}
              {t.breaks.map((b, i) => (
                <span key={b.resourceId + b.variable}>
                  {i > 0 && ", "}
                  <span className="font-mono text-fg">
                    {b.resource}.{b.variable}
                  </span>{" "}
                  (reads {b.key})
                </span>
              ))}
              . Point them at the new variables after the change.
            </span>
          )}
          <BackupFirst envId={envId} id={r.id}>
            Back up first if you may want the data back. {BACKUP_TEXT}
          </BackupFirst>
        </div>
      ),
      confirmLabel: "Change type",
      danger: true,
      typeToConfirm: r.name,
    });
    if (!ok) return;
    try {
      const out = await db.replace(r.id, { templateId: t.templateId, name: name.trim() || undefined, confirm: r.name });
      setError(null);
      onOpenChange(false);
      onDone();
      toast({ title: `${t.title} staged in place of ${r.name}`, description: out.breaks.length ? `Deploy to apply. ${out.breaks.length} reference${out.breaks.length > 1 ? "s" : ""} to fix.` : "Deploy to apply.", tone: "success" });
      canvasHandle.get()?.openResource(out.resourceId);
    } catch (err) {
      setError(err);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={`Change ${r.name}'s type`}
      description="Another engine can't read this one's data: the new database starts empty, in the same place and under the same name."
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button variant="danger" icon={Replace} disabled={!t || !name.trim()} onClick={go}>
            Change type…
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <ul className="grid grid-cols-2 gap-1" aria-label="Database types">
          {v.types.map((c) => (
            <li key={c.templateId}>
              <button
                type="button"
                aria-pressed={t?.templateId === c.templateId}
                onClick={() => setPick(c)}
                className="k-ring relative flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-left transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/5 active:scale-[0.98]"
              >
                {t?.templateId === c.templateId && <motion.span layoutId="db-type-pick" transition={spring} className="absolute inset-0 rounded-md bg-accent/[0.07] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,transparent)]" />}
                <ResourceIcon icon={c.icon as Resource["icon"]} name={c.title} size={16} className="relative" />
                <span className="relative min-w-0 flex-1 truncate text-xs text-fg">{c.title}</span>
                {c.breaks.length > 0 && <span className="relative shrink-0 rounded-full bg-building/14 px-1.5 text-[10px] leading-4 text-building tabular-nums">{c.breaks.length} break</span>}
              </button>
            </li>
          ))}
        </ul>
        <p className="min-h-10 text-xs text-pretty text-fg-muted">
          {t ? (t.breaks.length ? `${t.breaks.map((b) => `${b.resource}.${b.variable}`).join(", ")} read${t.breaks.length > 1 ? "" : "s"} ${[...new Set(t.breaks.map((b) => b.key))].join(", ")}, which ${t.title} doesn't have: point ${t.breaks.length > 1 ? "them" : "it"} at the new variables after the change.` : v.references.length ? `The ${v.references.length} reference${v.references.length > 1 ? "s" : ""} to ${r.name} keep resolving, but to a ${t.title} database now: the apps must speak it.` : `No service reads ${r.name}'s variables.`) : null}
        </p>
        <Field label="Name" htmlFor={`db-type-name-${r.id}`} hint="Keep it so ${{ name.KEY }} references keep resolving.">
          <Input id={`db-type-name-${r.id}`} value={name} onChange={(e) => setName(e.target.value)} maxLength={100} />
        </Field>
        <AnimatePresence initial={false}>{error ? <Problem key="err" error={error} /> : null}</AnimatePresence>
      </div>
    </Dialog>
  );
}
