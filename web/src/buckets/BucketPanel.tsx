// The bucket panel: opens when a bucket is selected, like the service and
// volume panels. Header (icon and name, both editable, staged), icon tabs
// (Objects, Keys, Usage, Settings, Connect, Access; the tab is in the URL), a banner
// for deleted buckets with Restore, and the "secret shown once" dialog.
import { useQuery } from "@tanstack/react-query";
import { ArchiveRestore, FileX2, FolderOpen, Gauge, Globe, KeyRound, Plug, Rocket, Settings, ShieldCheck, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { runAction } from "@/actions/registry";
import { envQuery, useResource, useStagedIds } from "@/api/queries";
import type { EnvironmentView, Icon } from "@/api/types";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { IconPicker } from "@/panel/IconPicker";
import { stage } from "@/panel/ops";
import { setPanel, useOnSignal } from "@/panel/panel-store";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Skeleton } from "@/ui/skeleton";
import { IconTabs } from "@/ui/tabs";
import { Tip } from "@/ui/tooltip";
import { AccessTab } from "./AccessTab";
import { ConnectTab } from "./ConnectTab";
import { KeysTab, SecretDialog } from "./KeysTab";
import { bucketMenu } from "./menus";
import { ObjectsTab } from "./objects/ObjectsTab";
import { eraseBucket, restoreBucket } from "./ops";
import { useBucket } from "./queries";
import { BucketSettings } from "./SettingsTab";
import { ManagedNote } from "@/iac/ManagedNote";
import { UsageTab } from "./UsageTab";

export type BucketTab = "objects" | "keys" | "usage" | "settings" | "connect" | "access";

const tabs = [
  { value: "objects" as const, label: "Objects", icon: FolderOpen },
  { value: "keys" as const, label: "Keys", icon: KeyRound },
  { value: "usage" as const, label: "Usage", icon: Gauge },
  { value: "settings" as const, label: "Settings", icon: Settings },
  { value: "connect" as const, label: "Connect", icon: Plug },
  { value: "access" as const, label: "Access", icon: ShieldCheck },
];
/** Alt+Shift+1…5 run the service panel's tab actions; they map onto these by position. */
const SERVICE_TABS = ["deployments", "variables", "metrics", "shell", "settings"];

/** Whether the selected resource is a bucket (CanvasPage picks the panel with it). */
export function useIsBucket(envId: string, id: string | undefined): boolean {
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => !!id && v.resources.some((r) => r.id === id && r.kind === "bucket") }).data ?? false;
}

export function BucketPanel({ envId, bucketId, tab, onTabChange, onClose }: { envId: string; bucketId: string; tab: string; onTabChange(tab: string): void; onClose(): void }) {
  const r = useResource(envId, bucketId);
  const q = useBucket(envId, bucketId);
  const b = q.data;
  const current: BucketTab = tabs.some((t) => t.value === tab) ? (tab as BucketTab) : "objects";
  const reduce = useReduce();
  const fade = useSpring("snappy");

  const handle = useRef({ setTab: onTabChange, close: onClose });
  useEffect(() => {
    handle.current = { setTab: onTabChange, close: onClose };
  });
  useEffect(() => {
    setPanel({
      envId,
      resourceId: bucketId,
      setTab: (t) => {
        const i = SERVICE_TABS.indexOf(t);
        handle.current.setTab(i >= 0 ? tabs[i]!.value : t);
      },
      close: () => handle.current.close(),
    });
    return () => setPanel(null);
  }, [envId, bucketId]);

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || e.defaultPrevented) return;
    if ((e.target as HTMLElement).closest("input, textarea, [contenteditable], [role=dialog], [role=listbox], [role=grid]")) return;
    e.preventDefault();
    onClose();
  };

  if (!r)
    return (
      <div className="flex h-full flex-col pt-4">
        <EmptyState icon={X} title="This bucket is gone" body="It was deleted, or the draft that added it was discarded. Deleted buckets can be restored from the palette: “Restore a deleted bucket…”." action={<IconButton label="Close panel" icon={X} variant="outline" onClick={onClose} />} />
      </div>
    );

  // Not created on the storage yet: only Settings works (it is staged with the bucket).
  const notDeployed = !q.isPending && !q.isError && !b;
  const needsBucket = current !== "settings";

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from anywhere inside it
    <section ref={inOrder} aria-label={`${r.name} bucket panel`} className="flex h-full flex-col gap-4 pt-4" onKeyDown={onKeyDown}>
      <Header envId={envId} id={bucketId} tab={current} onTabChange={onTabChange} onClose={onClose} />
      <AnimatePresence initial={false}>
        {b?.deletedAt && (
          <motion.div key="deleted" initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} transition={fade} className="-mt-1 overflow-hidden">
            <div className="flex items-center gap-3 rounded-lg bg-danger/10 px-3 py-2.5 text-xs shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]">
              <span className="min-w-0 flex-1 text-pretty text-fg-muted">
                Deleted {ago(b.deletedAt)}. Its objects and keys are kept until <span className="text-fg">{b.restoreUntil ? new Date(b.restoreUntil).toLocaleString() : "the grace period ends"}</span>, then erased.
              </span>
              <Button size="sm" variant="ghost" icon={FileX2} onClick={() => eraseBucket(envId, bucketId)}>
                Erase now…
              </Button>
              <Button size="sm" variant="secondary" icon={ArchiveRestore} onClick={() => restoreBucket(envId, bucketId)}>
                Restore
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      <div className="relative min-h-0 flex-1">
        <AnimatePresence initial={false}>
          <motion.div
            key={current}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: "blur(2px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, filter: "blur(2px)", transition: { duration: 0.1 } }}
            transition={fade}
            className={cn(
              "absolute -inset-x-1 -top-1 bottom-0 px-1 pt-1",
              current === "objects" && !notDeployed ? "flex flex-col overflow-hidden" : "overflow-x-hidden overflow-y-auto pb-6 [scrollbar-width:thin]",
            )}
            style={current === "objects" ? undefined : { scrollbarGutter: "stable" }}
          >
            {needsBucket && !q.isFetched ? ( // not isPending: a list that failed is pending again as soon as the tab asks for it
              <TabSkeleton />
            ) : needsBucket && notDeployed ? (
              <NotDeployed name={r.name} />
            ) : (
              <>
                {current === "objects" && <ObjectsTab envId={envId} bucketId={bucketId} />}
                {current === "keys" && <KeysTab envId={envId} bucketId={bucketId} />}
                {current === "usage" && <UsageTab envId={envId} bucketId={bucketId} />}
                {current === "settings" && (
                  <div>
                    <ManagedNote envId={envId} id={bucketId} className="pb-4" />
                    <BucketSettings envId={envId} bucketId={bucketId} />
                  </div>
                )}
                {current === "connect" && <ConnectTab envId={envId} bucketId={bucketId} />}
                {current === "access" && <AccessTab envId={envId} bucketId={bucketId} />}
              </>
            )}
          </motion.div>
        </AnimatePresence>
      </div>
      <SecretDialog />
    </section>
  );
}

function TabSkeleton() {
  return (
    <div className="flex flex-col gap-2" aria-busy aria-label="Loading">
      {[0, 1, 2, 3].map((i) => (
        <Skeleton key={i} className="h-9 w-full" />
      ))}
    </div>
  );
}

function NotDeployed({ name }: { name: string }) {
  return (
    <EmptyState
      icon={Rocket}
      title="Not created yet"
      body={`${name} is staged in your draft. Deploy to create it on the storage, with its first key and its variables. Max size can be set now in Settings, public access and CORS in Access.`}
      action={
        <Button variant="primary" icon={Rocket} onClick={() => runAction("canvas.review")}>
          Review and deploy
        </Button>
      }
    />
  );
}

function Header({ envId, id, tab, onTabChange, onClose }: { envId: string; id: string; tab: BucketTab; onTabChange(t: string): void; onClose(): void }) {
  const r = useResource(envId, id)!;
  const b = useBucket(envId, id).data;
  const staged = useStagedIds(envId).has(id);
  const [renaming, setRenaming] = useState(false);
  const [picking, setPicking] = useState(false);
  useOnSignal("panel.rename", () => setRenaming(true));
  useOnSignal("panel.icon", () => setPicking(true));
  const menu = useContextMenu(() => bucketMenu(envId, id));
  const setIcon = (icon: Icon | null) => void stage(envId, id, { icon: icon ?? { kind: "lucide", value: "archive" } }, "icon");

  return (
    <header className="flex items-center gap-3" onContextMenu={menu}>
      <IconPicker value={r.icon} onChange={setIcon} open={picking} onOpenChange={setPicking}>
        <button
          type="button"
          aria-label="Change icon"
          className="grid size-11 shrink-0 place-items-center rounded-md transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] active:scale-[0.94] data-popup-open:bg-tint/[0.07]"
        >
          <ResourceIcon icon={r.icon} size={34} />
        </button>
      </IconPicker>
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2">
          <NameField name={r.name} editing={renaming} onEditingChange={setRenaming} onSave={(name) => void stage(envId, id, { name }, "name")} />
          {b?.public && !b.deletedAt && (
            <Tip content={b.publicBlocked ? "Public, but public buckets are off on this Kild" : "Public: anyone with a URL can read objects without a key"}>
              <button
                type="button"
                onClick={() => onTabChange("access")}
                className="inline-flex h-5 shrink-0 items-center gap-1 rounded-full bg-warning/15 px-2 text-2xs font-medium text-warning transition-[scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.95]"
              >
                <Globe size={11} strokeWidth={2.2} aria-hidden />
                Public
              </button>
            </Tip>
          )}
          {staged && (
            <Tip content="Has staged changes">
              <span className="size-1.5 shrink-0 rounded-full bg-staged" />
            </Tip>
          )}
        </div>
        <div className="h-4 truncate font-mono text-2xs leading-4 text-fg-subtle">{b ? b.s3Name : "Bucket · not deployed yet"}</div>
      </div>
      <div className="shrink-0 rounded-[14px] bg-surface p-1 shadow-[0_0_0_1px_var(--color-line)]">
        <IconTabs<BucketTab> aria-label="Bucket sections" value={tab} onChange={(t) => onTabChange(t)} items={tabs} />
      </div>
      <IconButton label="Close panel" shortcut={["escape"]} icon={X} variant="ghost" size="icon-sm" onClick={onClose} />
    </header>
  );
}

const selectOnMount = (el: HTMLInputElement | null) => el?.select();

/** The name in Cal Sans; click to rename in place (Enter saves, Escape cancels). Staged. */
function NameField({ name, editing, onEditingChange, onSave }: { name: string; editing: boolean; onEditingChange(v: boolean): void; onSave(name: string): void }) {
  const [draft, setDraft] = useState(name);
  const [was, setWas] = useState(editing);
  const spring = useSpring("bouncy");
  const text = "font-display text-[24px] leading-8 font-semibold tracking-[-0.01em]";
  if (editing !== was) {
    setWas(editing);
    if (editing) setDraft(name);
  }
  const commit = () => {
    const n = draft.trim();
    onEditingChange(false);
    if (n && n !== name) onSave(n);
  };
  let field: ReactNode;
  if (editing)
    field = (
      <input
        ref={selectOnMount}
        aria-label="Bucket name"
        value={draft}
        maxLength={64}
        spellCheck={false}
        onChange={(e) => setDraft(e.target.value)}
        onBlur={commit}
        onKeyDown={(e) => {
          if (e.key === "Enter") commit();
          if (e.key === "Escape") {
            e.preventDefault();
            e.stopPropagation();
            onEditingChange(false);
          }
        }}
        className={cn(text, "relative block max-w-full min-w-[4ch] bg-transparent text-fg outline-none [field-sizing:content]")}
      />
    );
  else
    field = (
      <button type="button" title="Rename (the S3 name stays the same)" onClick={() => onEditingChange(true)} className={cn(text, "k-ring relative block max-w-full truncate rounded-xs text-left text-fg outline-none")}>
        {name}
      </button>
    );
  return (
    <div className="relative min-w-0">
      <AnimatePresence>
        {editing && (
          <motion.span
            aria-hidden
            initial={{ opacity: 0, scale: 0.94 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.97 }}
            transition={spring}
            className="absolute -inset-x-2 -inset-y-0.5 rounded-md bg-surface-2 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_60%,transparent),0_0_0_4px_color-mix(in_oklab,var(--color-accent)_18%,transparent)]"
          />
        )}
      </AnimatePresence>
      {field}
    </div>
  );
}
