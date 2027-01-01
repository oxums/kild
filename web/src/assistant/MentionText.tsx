// A message's text with its mentions as chips: icon, the name it has now, and a link to the thing (Slack and Notion
// draw a mention from its id, so a rename shows). What was deleted, or is no longer theirs to see, says so.
import { AtSign, BellRing, Box, Bug, ChartSpline, Copy, ExternalLink, FileCode2, FolderKanban, HardDrive, Layers, LayoutDashboard, TextSearch, Variable, Waypoints, Workflow, type LucideIcon } from "lucide-react";
import type { CSSProperties, MouseEvent } from "react";
import { useProjects } from "@/api/queries";
import { envHere } from "@/app/last";
import { router } from "@/app/router";
import { NEUTRAL, useBrandColor } from "@/canvas/brand";
import { cn } from "@/lib/cn";
import { requestFunctionFile, requestVariableFilter } from "@/panel/panel-store";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { copy } from "@/sandboxes/actions";
import { useContextMenu } from "@/ui/context-menu";
import { Tip } from "@/ui/tooltip";
import { iconOf, kindName, mentionHref, partsOf, shownName, type Mention, type MentionKind } from "./mentions";
import { mentionItem } from "./mention-menu";
import { showPage } from "./store";

export const kindIcon: Record<MentionKind, LucideIcon> = {
  service: Box,
  volume: HardDrive,
  environment: Layers,
  variable: Variable,
  file: FileCode2,
  project: FolderKanban,
  metric: ChartSpline,
  query: TextSearch,
  dashboard: LayoutDashboard,
  trace: Waypoints,
  error: Bug,
  monitor: BellRing,
  workflow: Workflow,
};

/** What stands for the @: a service's or project's own icon, else the kind's. */
function MentionIcon({ m, size }: { m: Mention; size: number }) {
  const Icon = kindIcon[m.kind] ?? AtSign;
  return m.icon ? <ResourceIcon icon={iconOf(m)} name={m.name} size={size} /> : <Icon aria-hidden size={size} className="shrink-0 text-(--m)" />;
}

/** The colour of that icon as --m, for the highlight. */
function useMentionColor(m: Mention): CSSProperties {
  const color = useBrandColor(iconOf(m), m.name ?? "");
  return { "--m": m.gone ? NEUTRAL : m.icon ? color : m.kind === "error" ? "var(--color-danger)" : "var(--color-accent)" } as CSSProperties;
}

const chip = "relative inline-flex h-[1.4em] max-w-full items-center gap-1 rounded-[6px] px-1.5 align-middle leading-none font-medium";

function MentionChip({ m }: { m: Mention }) {
  const name = shownName(m);
  const color = useMentionColor(m);
  const environments = useProjects().data?.environments;
  const href = mentionHref(m, (projectId) => envHere({ projectId }, environments));
  const open = () => {
    if (!href) return;
    if (m.kind === "variable" && m.resourceId) requestVariableFilter(m.resourceId, m.id ?? "");
    if (m.kind === "file" && m.resourceId) requestFunctionFile(m.resourceId, m.id ?? "");
    router.history.push(href);
    showPage();
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open", icon: ExternalLink, disabled: href ? false : m.gone ? "It was deleted, or you may not see it" : "It has no page to open", onSelect: open },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => copy(m.name || name, "Name") },
    ...(m.gone ? [] : [mentionItem({ ...m, name: m.name || name })]),
  ]);
  const place = [m.resource, m.environment, m.project].filter(Boolean).join(", ");
  const inside = (
    <>
      <MentionIcon m={m} size={13} />
      <span className="truncate leading-normal">{name}</span>
    </>
  );
  if (!href)
    return (
      <Tip content={m.gone ? `${kindName[m.kind]}: deleted, or you may not see it` : kindName[m.kind]}>
        <span onContextMenu={menu} style={color} className={cn(chip, "bg-tint/[0.04] text-fg-subtle", m.gone && "line-through decoration-fg-subtle/60")}>
          {inside}
          {m.gone && <span className="sr-only"> (gone)</span>}
        </span>
      </Tip>
    );
  const click = (e: MouseEvent) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.button) return; // a new tab
    e.preventDefault();
    open();
  };
  return (
    <Tip content={(name.includes("…") ? `${m.name}. ` : "") + (place ? `${kindName[m.kind]} in ${place}` : kindName[m.kind])}>
      <a href={href} onClick={click} onContextMenu={menu} style={color} className={cn(chip, "k-ring bg-[color-mix(in_oklab,var(--m)_16%,transparent)] text-fg transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-[color-mix(in_oklab,var(--m)_26%,transparent)] active:scale-[0.97]")}>
        {inside}
      </a>
    </Tip>
  );
}

export function MentionText({ text, mentions }: { text: string; mentions?: Mention[] }) {
  if (!mentions?.length) return text;
  return partsOf(text, mentions).map((p) => (p.mention ? <MentionChip key={p.start} m={p.mention} /> : p.text));
}

function Mark({ m, text }: { m: Mention; text: string }) {
  const color = useMentionColor(m);
  return (
    // Room around the words that moves none of them: what the padding adds, the margin takes back.
    <span style={color} className="-mx-[3px] rounded-[6px] bg-[color-mix(in_oklab,var(--m)_18%,transparent)] px-[3px] py-[2px]">
      <span className="relative">
        @
        <span className="absolute inset-x-0 -inset-y-[2px] flex items-center pl-px bg-[linear-gradient(color-mix(in_oklab,var(--m)_18%,transparent)),linear-gradient(var(--color-surface-2))]">
          <MentionIcon m={m} size={13} />
        </span>
      </span>
      {text.slice(1)}
    </span>
  );
}

/** Over the composer's textarea, letter for letter and see-through: a tint on each mention, and its icon in the place of the @. */
export function MentionMarks({ text, mentions }: { text: string; mentions: Mention[] }) {
  return (
    <>
      {partsOf(text, mentions).map((p) => (p.mention ? <Mark key={p.start} m={p.mention} text={p.text} /> : p.text))}
      {"\u200b" /* a last empty line has its height */}
    </>
  );
}
