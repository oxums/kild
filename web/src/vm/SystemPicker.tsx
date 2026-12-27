// Which system a machine is made from: tiles with the systems' logos, then
// the release as a second choice (DigitalOcean's and Hetzner's create pages).
// The systems that take SSH keys and cloud-init come first; the others fold
// away behind More systems. Also the vmImage widget of a machine's settings,
// read only once the machine exists.
import { Copy, Lock, PackageSearch, RefreshCw } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { motion } from "motion/react";
import { useId, useState } from "react";
import { router } from "@/app/router";
import { NodeIcon } from "@/canvas/NodeIcon";
import { copyText } from "@/canvas/ops";
import { requirementsApi } from "@/components/requirements-api";
import { RequirementsPanel } from "@/components/RequirementsPanel";
import { Problem } from "@/data/parts";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { rovingKeys } from "@/ui/roving";
import { FitSegmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import type { VmImageView } from "./api";
import { groupSystems, GUIDE, osOf, systemName, usual, vmIcon, VM_COMPONENT, type Release, type System } from "./logic";
import { Reveal } from "./parts";
import { isUnavailable, useVMImages } from "./queries";

const openComponents = (add?: string) => void router.navigate({ to: "/components", hash: add ? `add=${add}` : undefined });

export function SystemPicker({ envId, value, onChange }: { envId: string; value: string; onChange(image: VmImageView): void }) {
  const q = useVMImages(envId);
  const { cloud, other } = groupSystems(q.data ?? []);
  const inOther = !!value && other.some((s) => s.releases.some((r) => r.alias === value));
  const [more, setMore] = useState<boolean | null>(null);
  const open = more ?? inOther;
  const ring = useId();
  const spring = useSpring("snappy");

  if (q.isPending)
    return (
      <div aria-busy aria-label="Reading the list of systems">
        <div className={grid}>
          {Array.from({ length: 10 }, (_, i) => (
            <Skeleton key={i} className="h-[74px] rounded-lg" />
          ))}
        </div>
        <Skeleton className="mt-3 h-8 rounded-md" />
        <div className="h-8" />
      </div>
    );
  if (isUnavailable(q.error)) return <Unavailable error={q.error as Error & { detail?: string }} again={async () => !(await q.refetch()).isError} />;
  if (q.isError && !q.data) return <Problem error={q.error} onRetry={() => q.refetch()} />; // a list from before is good enough
  if (!cloud.length && !other.length)
    return (
      <EmptyState
        icon={PackageSearch}
        title="No systems to choose from"
        body="The image server answered with an empty list for this server's processor. Its address is the setting Image server of the component Virtual machines; Test connection in its settings says whether it answers."
        action={
          <Button size="sm" onClick={() => openComponents()}>
            Open components
          </Button>
        }
      />
    );

  const pick = (alias: string) => {
    const i = q.data.find((x) => x.alias === alias);
    if (i) onChange(i);
  };
  const cur = [...cloud, ...other].find((s) => s.releases.some((r) => r.alias === value) && (inOther ? other : cloud).includes(s));
  const releases = cur?.releases ?? [];

  return (
    <div>
      <Tiles label="System" systems={cloud} value={value} onPick={pick} ring={ring} first />
      {/* The row keeps its height whatever is picked. */}
      <div className="mt-3 flex h-8 items-center gap-3">
        <span className="shrink-0 text-xs font-medium text-fg-muted">Version</span>
        <span className="min-w-0 flex-1">{cur && <FitSegmented aria-label={`Version of ${cur.name}`} value={value} onChange={pick} items={releases.map((r) => ({ value: r.alias, label: releaseLabel(r), title: r.codename }))} />}</span>
        <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">{sizeOfImage(releases, value)}</span>
      </div>
      {other.length > 0 && (
        <>
          <button
            type="button"
            aria-expanded={open}
            onClick={() => setMore(!open)}
            className="k-ring mt-2 -ml-1 flex h-6 items-center gap-1.5 rounded-sm px-1 text-xs text-fg-muted transition-colors duration-150 hover:text-fg"
          >
            <motion.span aria-hidden animate={{ rotate: open ? 90 : 0 }} transition={spring} className="inline-block text-fg-subtle">
              ›
            </motion.span>
            More systems
            <span className="text-fg-subtle max-sm:hidden">· these take no SSH keys and no cloud-init</span>
          </button>
          <Reveal show={open} className="-mx-1 px-1">
            <div className="pt-2 pb-1">
              <Tiles label="More systems" systems={other} value={value} onPick={pick} ring={ring} />
            </div>
          </Reveal>
        </>
      )}
    </div>
  );
}

const grid = "grid grid-cols-[repeat(auto-fill,minmax(96px,1fr))] gap-2";
const releaseLabel = (r: Release) => [r.version, r.variant].filter(Boolean).join(" ");
const sizeOfImage = (list: Release[], alias: string) => {
  const n = list.find((r) => r.alias === alias)?.sizeBytes;
  return n ? `${bytes(n)} to download` : "";
};

function tileMenu(s: System, value: string, onPick: (alias: string) => void): MenuEntry[] {
  return [
    ...s.releases.map((r): MenuEntry => ({ kind: "item", label: `Use ${s.name} ${releaseLabel(r)}`, checked: r.alias === value, onSelect: () => onPick(r.alias) })),
    { kind: "separator" },
    { kind: "item", label: "Copy image name", icon: Copy, onSelect: () => copyText(s.releases.find((r) => r.alias === value)?.alias ?? usual(s).alias, "image name") },
  ];
}

function Tiles({ label, systems, value, onPick, ring, first }: { label: string; systems: System[]; value: string; onPick(alias: string): void; ring: string; first?: boolean }) {
  const spring = useSpring("bouncy");
  const has = (s: System) => s.releases.some((r) => r.alias === value);
  const newest = systems.map((s) => ({ value: has(s) ? value : usual(s).alias }));
  const none = !systems.some(has);
  return (
    <div role="radiogroup" tabIndex={-1} aria-label={label} className={grid} onKeyDown={(e) => rovingKeys(e, newest, value, onPick)}>
      {systems.map((s, i) => {
        const on = has(s);
        return (
          <button
            key={s.key}
            type="button"
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a button with role=radio is the APG radio-group pattern
            role="radio"
            aria-checked={on}
            tabIndex={on || (none && i === 0) ? 0 : -1}
            {...(first && { "data-back": "" })}
            onClick={() => !on && onPick(usual(s).alias)}
            onKeyDown={(e) => {
              // Enter on what is picked already adds the machine, as in the picker's other fields.
              if (e.key !== "Enter" || !on) return;
              const form = e.currentTarget.closest("form");
              if (!form) return;
              e.preventDefault();
              form.requestSubmit();
            }}
            onContextMenu={(e) => openContextMenu(e, tileMenu(s, value, onPick))}
            className={cn(
              "k-ring group/tile relative flex h-[74px] min-w-0 flex-col items-center justify-center gap-2 rounded-lg px-1.5 text-xs outline-none",
              "shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.96]",
              on ? "bg-accent/[0.07] text-fg" : "text-fg-muted hover:bg-tint/[0.04] hover:text-fg",
            )}
          >
            {on && <motion.span aria-hidden layoutId={`${ring}-sys`} transition={spring} className="absolute inset-0 rounded-lg shadow-[0_0_0_1.5px_var(--color-accent)]" />}
            <span className="transition-[scale] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)] group-hover/tile:scale-[1.06]">
              <NodeIcon icon={vmIcon(s.key)} name={s.name} size={28} />
            </span>
            <span className="max-w-full truncate">{s.name}</span>
          </button>
        );
      })}
    </div>
  );
}

/** What to install when nothing here runs machines: the server's words, each missing thing with its command, and where to turn it on. */
function Unavailable({ error, again }: { error: Error & { detail?: string }; again(): Promise<boolean> }) {
  // Only admins may ask what a component needs; for others the server's words are the answer.
  const report = useQuery({ queryKey: ["requirements", VM_COMPONENT], queryFn: () => requirementsApi.check(VM_COMPONENT), retry: false }).data;
  return (
    <div className="flex flex-col gap-3">
      <div className="rounded-xl bg-surface-2 px-3.5 py-3 shadow-[0_0_0_1px_var(--color-line)]">
        <p className="text-[13px] font-medium text-fg">{error.message}</p>
        <p className="mt-1 text-xs text-pretty text-fg-muted">
          <SettingText text={error.detail} /> <DocsLink href={`${GUIDE}#what-the-machine-needs`}>What it needs</DocsLink>
        </p>
        <div className="mt-3 flex flex-wrap items-center gap-2">
          <Button size="sm" variant="primary" data-back="" onClick={() => openComponents(VM_COMPONENT)}>
            Add Virtual machines
          </Button>
          <CheckButton icon={RefreshCw} run={again}>
            Check again
          </CheckButton>
        </div>
      </div>
      {report && <RequirementsPanel report={report} />}
    </div>
  );
}

/** The vmImage widget: the system in words while it can't change, the picker before the machine is made. */
export function SystemField({ envId, value, readOnly, onChange }: { envId: string | undefined; value: string; readOnly?: boolean; onChange(alias: string): void }) {
  if (!readOnly && envId)
    return (
      // A pixel each side: the form clips its groups, and the tiles' edge with them.
      <div className="px-px">
        <SystemPicker envId={envId} value={value} onChange={(i) => onChange(i.alias)} />
      </div>
    );
  return (
    <div className="flex h-11 items-center gap-2.5 rounded-md px-3 shadow-[0_0_0_1px_var(--color-line)]">
      <NodeIcon icon={vmIcon(osOf(value))} name={systemName(value) || "?"} size={22} />
      <span className="min-w-0 flex-1 truncate text-[13px] text-fg">{systemName(value) || "No system"}</span>
      <span className="truncate font-mono text-2xs text-fg-subtle">{value}</span>
      <Lock size={12} aria-label="Fixed once the machine is made" className="shrink-0 text-fg-faint" />
    </div>
  );
}
