// Review staged changes (docs/11-platform-core.md "Staged changes"): grouped
// by resource, old → new with an inline diff, discard per change (with Undo),
// a commit message, and Apply or Apply & deploy. Modelled on Railway's staged
// changes details (https://docs.railway.com/guides/staged-changes) and
// GitHub's split diff colouring. Each change is a small YAML-like document
// (./diff.ts) diffed with @pierre/diffs (diffs.com), lazy-loaded with a
// same-size plain-text placeholder so nothing shifts when it arrives. Each
// change carries what applying it needs (D74) as a badge (Deploy, Restart,
// Instant), and the primary action follows the most of them.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Braces, Check, ClipboardCopy, Eye, EyeOff, RotateCw, Rocket, Route, Trash2, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { lazy, Suspense, useEffect, useState, type ComponentType } from "react";
import { api } from "@/api/api";
import { qk, useChangeset, useEnvironmentView } from "@/api/queries";
import type { EnvironmentView, Impact, JsonSchema, StagedChange } from "@/api/types";
import { mentionItem, resourceMention, variableMention } from "@/assistant/mention-menu";
import { PlatformWarning } from "@/images/PlatformNote";
import { RunEmulated } from "@/images/RunEmulated";
import { useEnvironmentImages } from "@/images/platforms";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { impactBadge, maxImpact } from "@/lib/impact";
import { useReduce, useSpring } from "@/lib/motion";
import { applyStaged, copy, discard, errorText, refreshEnv, restage, wholeChanges } from "@/panel/ops";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Sheet } from "@/ui/dialog";
import { Skeleton } from "@/ui/skeleton";
import { SwapLabel } from "@/ui/swap-label";
import { Tip } from "@/ui/tooltip";
import { EmptyState } from "@/ui/empty-state";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { toast } from "@/ui/toast";
import type { MenuEntry } from "@/ui/menu-types";
import { changeDocs, isSealed, lineDiff, rawValue, type DocOptions } from "./diff";
import type { DiffViewProps } from "./DiffView";

// If the chunk fails to load (offline, a deploy replaced it), the plain placeholder stays.
const DiffView = lazy<ComponentType<DiffViewProps>>(() => import("./DiffView").catch(() => ({ default: () => null })));

export function ReviewSheet({ envId, open, onOpenChange }: { envId: string; open: boolean; onOpenChange(open: boolean): void }) {
  const qc = useQueryClient();
  const changeset = useChangeset(envId);
  const view = useEnvironmentView(envId).data;
  const staged = changeset?.changes ?? [];
  // What is in staged files is loaded when they are shown (D455). The digests in the key are the texts, so it is never an old one.
  const texts = useQuery({ queryKey: ["staged-texts", envId, staged.filter((c) => c.partial)], queryFn: () => wholeChanges(envId, staged), enabled: open && staged.some((c) => c.partial), staleTime: Infinity, gcTime: 0 });
  const changes = staged.map((c) => (c.partial ? (texts.data?.find((x) => x.id === c.id) ?? c) : c));
  const [message, setMessage] = useState("");
  const [reveal, setReveal] = useState(false);

  const groups = new Map<string, StagedChange[]>();
  for (const c of changes) groups.set(c.resourceId, [...(groups.get(c.resourceId) ?? []), c]);
  const suggested = suggestMessage(changes);
  const impact = changeset?.impact ?? maxImpact(changes.map((c) => c.impact ?? "deploy"));
  const nameOf = (id: string) => view?.resources.find((x) => x.id === id)?.name;
  const cannotRun = useEnvironmentImages(envId, open || changes.length > 0).data?.warnings ?? []; // asked before it opens, so no row moves when a registry answers late

  // Start fetching the diff renderer as the sheet opens, so it's usually there before the rows are.
  useEffect(() => {
    if (open) void import("./DiffView");
  }, [open]);

  const discardGroup = async (name: string, list: StagedChange[]) => {
    const ok = await confirm({
      title: `Discard all ${list.length} changes to ${name}?`,
      body: "Every staged edit to this resource is dropped. You can undo from the toast for a few seconds.",
      confirmLabel: "Discard",
      danger: true,
    });
    if (!ok) return;
    try {
      const whole = await wholeChanges(envId, list); // before they are gone: Undo puts them back
      let cs = null;
      for (const c of list) cs = await api.discardChange(envId, c.id);
      qc.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? { ...v, changeset: cs?.state === "draft" && cs.changes.length ? cs : null } : v));
      void refreshEnv(envId);
      toast({
        title: `Discarded ${list.length} changes to ${name}`,
        undo: async () => {
          for (const c of whole) await restage(envId, c);
          await refreshEnv(envId);
        },
      });
    } catch (e) {
      toast({ title: "Couldn't discard", description: errorText(e), tone: "danger" });
    }
  };

  const apply = async (deploy: boolean) => {
    if (!changes.length) return;
    try {
      const r = await applyStaged(envId, { message: message.trim() || suggested, deploy });
      if (!r) return;
      qc.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? { ...v, changeset: null } : v));
      const n = `${r.deployments.length} ${r.deployments.length === 1 ? "service is" : "services are"}`;
      toast({
        title: !deploy || impact === "none" ? `Applied revision ${r.revision}` : impact === "restart" ? `Restarting revision ${r.revision}` : `Deploying revision ${r.revision}`,
        description: !deploy
          ? "Saved without redeploying. Deploy when you're ready."
          : impact === "none"
            ? "Nothing needed a restart."
            : impact === "restart"
              ? `${n} restarting with the new settings, no rebuild.`
              : `${n} building.`,
        tone: "success",
      });
      setMessage("");
      onOpenChange(false);
    } catch (e) {
      toast({ title: "Couldn't apply the changes", description: errorText(e), tone: "danger" });
    }
  };

  const discardAll = async () => {
    const ok = await confirm({
      title: `Discard all ${changes.length} changes?`,
      body: "Every staged edit in this environment is dropped. You can undo from the toast for a few seconds.",
      confirmLabel: "Discard all",
      danger: true,
    });
    if (!ok) return;
    try {
      const dropped = await wholeChanges(envId, changes);
      await api.discardAll(envId);
      qc.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? { ...v, changeset: null } : v));
      void refreshEnv(envId);
      toast({
        title: `Discarded ${dropped.length} changes`,
        undo: async () => {
          for (const c of dropped) await restage(envId, c);
          await refreshEnv(envId);
        },
      });
      onOpenChange(false);
    } catch (e) {
      toast({ title: "Couldn't discard", description: errorText(e), tone: "danger" });
    }
  };

  return (
    <Sheet
      open={open}
      onOpenChange={onOpenChange}
      title="Review changes"
      description={
        changes.length
          ? `${changes.length} staged ${changes.length === 1 ? "change" : "changes"} in ${view?.environment.name ?? "this environment"}`
          : undefined
      }
      footer={
        changes.length ? (
          <div
            className="flex w-full flex-col gap-2.5"
            onKeyDownCapture={(e) => {
              if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
                e.preventDefault();
                void apply(true);
              }
            }}
          >
            <Input value={message} onChange={(e) => setMessage(e.target.value)} placeholder={suggested} aria-label="Describe these changes" maxLength={200} />
            <div className="flex flex-wrap items-center justify-end gap-2">
              <Button variant="ghost" size="sm" icon={Trash2} onClick={discardAll}>
                Discard all
              </Button>
              <span className="flex-1" />
              <Button variant="secondary" size="sm" onClick={() => apply(false)} disabled={impact === "none"} title={impact === "none" ? "Nothing here needs a deploy" : undefined}>
                Apply without deploying
              </Button>
              <Button variant="primary" size="sm" onClick={() => apply(true)}>
                <SwapLabel
                  active={impact}
                  items={{
                    deploy: (
                      <>
                        <Rocket /> Apply & deploy
                      </>
                    ),
                    restart: (
                      <>
                        <RotateCw /> Apply & restart
                      </>
                    ),
                    none: (
                      <>
                        <Check /> Apply
                      </>
                    ),
                  }}
                />
                <Kbd keys={["mod", "enter"]} className="text-bg/60" />
              </Button>
            </div>
          </div>
        ) : undefined
      }
    >
      {changes.length === 0 ? (
        <EmptyState icon={Undo2} title="Nothing staged" body="Edits you make to services, variables and settings collect here until you deploy them." />
      ) : (
        <div data-review className="flex flex-col gap-5">
          <div className="-mb-2 flex justify-end">
            <Button size="xs" variant="ghost" icon={reveal ? EyeOff : Eye} onClick={() => setReveal((r) => !r)}>
              {reveal ? "Hide variable values" : "Show variable values"}
            </Button>
          </div>
          {[...groups].map(([rid, list]) => {
            const r = view?.resources.find((x) => x.id === rid);
            const name = r?.name ?? list[0]!.resourceName;
            const warning = cannotRun.find((w) => w.resourceId === rid);
            return (
              <section key={rid} className="flex flex-col gap-1.5">
                {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu is a shortcut: every change below has the entry too */}
                <h3 onContextMenu={(e) => rid && openContextMenu(e, [mentionItem(resourceMention(envId, rid, name))])} className="flex items-center gap-2 text-[13px] font-medium text-fg">
                  <ResourceIcon icon={r?.icon} size={16} />
                  {name}
                  <span className="text-2xs text-fg-subtle tabular">{list.length}</span>
                </h3>
                <Reveal show={!!warning}>
                  <PlatformWarning message={warning?.message ?? ""}>
                    <RunEmulated envId={envId} resource={r} platforms={warning?.platforms} />
                  </PlatformWarning>
                </Reveal>
                <ul className="flex flex-col gap-1">
                  <AnimatePresence initial={false}>
                    {list.map((c) => (
                      <ChangeRow
                        key={c.id}
                        c={c}
                        failed={texts.isError ? errorText(texts.error) : undefined}
                        onRetry={() => void texts.refetch()}
                        envId={envId}
                        schema={r?.configSchema}
                        doc={{ reveal, nameOf }}
                        onDiscard={() => discard(envId, c)}
                        onToggleReveal={() => setReveal((x) => !x)}
                        onDiscardGroup={list.length > 1 ? () => discardGroup(name, list) : undefined}
                        groupSize={list.length}
                      />
                    ))}
                  </AnimatePresence>
                </ul>
              </section>
            );
          })}
        </div>
      )}
    </Sheet>
  );
}

function suggestMessage(changes: StagedChange[]): string {
  if (!changes.length) return "";
  if (changes.length === 1) return changes[0]!.summary;
  const names = [...new Set(changes.map((c) => c.resourceName))];
  return `Update ${names.slice(0, 3).join(", ")}${names.length > 3 ? ` and ${names.length - 3} more` : ""}`;
}

const opStyle = {
  create: { label: "Add", cls: "bg-live/15 text-live" },
  update: { label: "Edit", cls: "bg-staged/15 text-staged" },
  delete: { label: "Remove", cls: "bg-danger/15 text-danger" },
} as const;

interface RowProps {
  c: StagedChange;
  /** Why the contents of its files could not be loaded. */
  failed?: string;
  onRetry(): void;
  schema?: JsonSchema;
  doc: Omit<DocOptions, "human">;
  onDiscard(): Promise<void>;
  onToggleReveal(): void;
  /** Set when the resource has other changes too. */
  onDiscardGroup?: () => Promise<void>;
  groupSize: number;
  envId: string;
}

function ChangeRow({ c, envId, failed, onRetry, schema, doc, onDiscard, onToggleReveal, onDiscardGroup, groupSize }: RowProps) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const human = useSetting("ui.diff.human_units");
  const { before, after } = changeDocs(c, schema, { ...doc, human });
  const isVar = c.path.startsWith("variables.") || c.op !== "update";
  const variable = /^variables\.([^.]+)$/.exec(c.path)?.[1];
  const yaml = () => {
    const d = changeDocs(c, schema, { ...doc, reveal: true, human: false });
    return (c.op === "delete" ? d.before : d.after) ?? "";
  };
  const menu = useContextMenu((): MenuEntry[] => [
    {
      kind: "item",
      label: c.op === "delete" ? "Copy removed value" : "Copy new value",
      icon: ClipboardCopy,
      disabled: c.partial ? "Its files are still loading" : isSealed(c.op === "delete" ? c.before : c.after) ? "Sealed values can't be read" : rawValue(c) ? false : "The value is unset",
      onSelect: () => void copy(rawValue(c), "value"),
    },
    { kind: "item", label: "Copy as YAML", icon: Braces, disabled: c.partial ? "Its files are still loading" : yaml() ? false : "Nothing to copy", onSelect: () => void copy(yaml(), "YAML") },
    ...(c.path ? [{ kind: "item" as const, label: "Copy path", icon: Route, onSelect: () => void copy(c.path, "path") }] : []),
    { kind: "separator" },
    {
      kind: "item",
      label: doc.reveal ? "Hide variable values" : "Show variable values",
      icon: doc.reveal ? EyeOff : Eye,
      disabled: isVar ? false : "This change has no variables",
      onSelect: onToggleReveal,
    },
    { kind: "separator" },
    ...(c.resourceId ? [mentionItem(variable ? variableMention(variable, envId, c.resourceId, c.resourceName) : resourceMention(envId, c.resourceId, c.resourceName))] : []), // without: the project's own
    { kind: "item", label: "Discard change", icon: Undo2, shortcut: ["backspace"], onSelect: () => void onDiscard() },
    ...(onDiscardGroup
      ? [{ kind: "item" as const, label: `Discard all ${groupSize} changes to ${c.resourceName}…`, icon: Trash2, danger: true, onSelect: () => void onDiscardGroup() }]
      : []),
  ]);
  return (
    <motion.li
      layout="position"
      initial={{ opacity: 0, y: reduce ? 0 : -4 }}
      animate={{ opacity: 1, y: 0 }}
      exit={{ opacity: 0, x: reduce ? 0 : 12, transition: { duration: 0.15 } }}
      transition={spring}
      tabIndex={0}
      aria-label={c.summary}
      onContextMenu={menu}
      onKeyDown={(e) => {
        if (e.target !== e.currentTarget) return;
        if (e.key === "Backspace" || e.key === "Delete") {
          e.preventDefault();
          void onDiscard();
        } else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
          // Move between changes, across resource groups.
          e.preventDefault();
          const rows = [...(e.currentTarget.closest("[data-review]")?.querySelectorAll<HTMLElement>("[data-change]") ?? [])];
          rows[rows.indexOf(e.currentTarget) + (e.key === "ArrowDown" ? 1 : -1)]?.focus();
        }
      }}
      data-change
      className="group flex items-start gap-3 rounded-md bg-surface-2/60 px-3 py-2 shadow-[inset_0_0_0_1px_var(--color-line)] outline-none focus-visible:shadow-[inset_0_0_0_1px_var(--color-line),0_0_0_2px_var(--color-accent)]"
    >
      <span className={cn("mt-0.5 shrink-0 rounded-full px-1.5 text-[10px] leading-4 font-medium", opStyle[c.op].cls)}>{opStyle[c.op].label}</span>
      <div className="min-w-0 flex-1">
        <div className="flex items-baseline gap-2">
          {c.path && <span className="truncate font-mono text-xs text-fg">{c.path}</span>}
          <span className="min-w-0 flex-1 truncate text-2xs text-fg-subtle">{c.summary}</span>
          {c.impact && <ImpactBadge impact={c.impact} />}
        </div>
        {!c.partial ? (
          <ChangeDiff before={before} after={after} name={`${c.id}.yaml`} />
        ) : failed ? (
          <p role="alert" className="mt-1 text-xs text-pretty text-danger">
            Couldn't load what is in these files: {failed}{" "}
            <button type="button" className="k-ring rounded-xs underline underline-offset-2" onClick={onRetry}>
              Try again
            </button>
          </p>
        ) : (
          <Skeleton className="mt-1.5 h-24 w-full" />
        )}
      </div>
      <IconButton label="Discard this change" icon={Undo2} size="icon-sm" className="opacity-60 group-hover:opacity-100" onClick={onDiscard} />
    </motion.li>
  );
}

const impactTone = {
  deploy: "text-fg-subtle shadow-[inset_0_0_0_1px_var(--color-line)]",
  restart: "text-accent shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent),transparent_70%)]",
  none: "text-live shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-live),transparent_70%)]",
} as const;

/** What applying a change needs (D74), with the reason on hover. */
function ImpactBadge({ impact }: { impact: Impact }) {
  const b = impactBadge[impact];
  return (
    <Tip content={b.hint}>
      <span tabIndex={-1} className={cn("shrink-0 self-center rounded-full px-1.5 text-[10px] leading-4 font-medium", impactTone[impact])}>
        {b.label}
      </span>
    </Tip>
  );
}

const rowTone = {
  context: "text-fg-muted",
  removed: "bg-danger/[0.12] text-fg-muted",
  added: "bg-live/[0.12] text-fg-muted",
} as const;

/**
 * The lazy diff, over a plain-text placeholder of the same lines at the same metrics, so the
 * row has its final height before the library arrives (no layout shift); the swap is instant.
 */
export function ChangeDiff({ before, after, name }: { before: string | null; after: string | null; name: string }) {
  const [ready, setReady] = useState(false);
  const fontSize = useSetting("ui.diff.font_size");
  const lineHeight = useSetting("ui.diff.line_height");
  const wrap = useSetting("ui.diff.wrap");
  const rows = lineDiff(before, after);
  return (
    <div className="mt-1.5 grid overflow-hidden rounded-xs bg-surface">
      {!ready && (
        <div aria-hidden className="font-mono [grid-area:1/1]" style={{ fontSize, lineHeight: `${lineHeight}px` }}>
          {rows.map((r, i) => (
            <div key={i} className={cn("pl-3", wrap ? "break-all whitespace-pre-wrap" : "overflow-hidden whitespace-pre", rowTone[r.type])} style={{ minHeight: lineHeight }}>
              {r.text}
            </div>
          ))}
        </div>
      )}
      <div className={cn("min-w-0 [grid-area:1/1]", !ready && "invisible")}>
        <Suspense fallback={null}>
          <DiffView before={before} after={after} name={name} onReady={() => setReady(true)} />
        </Suspense>
      </div>
    </div>
  );
}
