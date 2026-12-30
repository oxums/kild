// Settings › Templates: the templates your workspaces keep, and Add from file
// (choose, or drop on the card; several at once). It reads the hub's own list,
// so the hub and this card always show the same.
//
// Research: a drop zone is an extra to a real button (uxpatterns.dev, file
// input; keyboard and screen readers can't drop); each file of a batch gets its
// own result and one that fails stops no other (saasui.design, ui-tools.com);
// WCAG 3.3.1: an error names its item and says in words what is wrong.
import { Ellipsis, Download, FileUp, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useMemo, useRef, useState, type DragEvent } from "react";
import { useProjects } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { NodeIcon } from "@/canvas/NodeIcon";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { flash } from "@/settings/flash";
import { SettingText } from "@/settings/SettingLink";
import { Button, IconButton, useBusy } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { templateIcon } from "../logic";
import { addedText, addFiles, type FileResult } from "./files";
import { useHub } from "./HubPage";
import { hubSummary } from "./logic";
import { cardMenu, downloadTemplate, hk, lookOnly, openInHub, useTemplateWorkspaces, workspaceOf } from "./ops";
import { SourceDialog } from "./parts";
import type { HubEntry } from "./types";

const keyOf = (e: Pick<HubEntry, "id" | "workspaceId">) => `${e.workspaceId}/${e.id}`;
const NONE: HubEntry[] = [];

/** How tall the list was last time in this browser: the placeholder is as tall, so the list moves nothing when it comes. */
const HEIGHT = "kild.templates.height";
const ROW = 52; // px: min-h-13
const EMPTY = 60; // px: h-15, and one row
function lastHeight(): number {
  try {
    return Math.min(448, Math.max(EMPTY, Number(localStorage.getItem(HEIGHT)) || EMPTY)); // max-h-112
  } catch {
    return EMPTY; // storage blocked
  }
}

export function TemplatesCard() {
  const hub = useHub();
  const places = useTemplateWorkspaces();
  const projects = useProjects().data;
  const ctx = useAppContext();
  const spring = useSpring("snappy");
  const { busy, spinning, track } = useBusy();
  const input = useRef<HTMLInputElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  const list = useRef<HTMLUListElement>(null);
  const depth = useRef(0);
  const [over, setOver] = useState(false);
  const hint = useId();
  const [picked, setPicked] = useState("");
  const [problems, setProblems] = useState<(FileResult & { problem: string })[]>([]);
  const [fresh, setFresh] = useState<string[]>([]);
  const [source, setSource] = useState<HubEntry | null>(null);
  const [sourceOpen, setSourceOpen] = useState(false);

  const mine = useMemo(() => hub.data?.filter((e) => e.private).sort((a, b) => a.title.localeCompare(b.title)) ?? NONE, [hub.data]);
  const [waiting] = useState(lastHeight);
  useEffect(() => {
    if (!hub.data) return;
    try {
      localStorage.setItem(HEIGHT, String(mine.length ? (list.current?.offsetHeight ?? EMPTY) : EMPTY));
    } catch {
      // storage full or blocked: the placeholder is one row
    }
  }, [hub.data, mine]);
  const all = places.data ?? [];
  const here = workspaceOf(projects, ctx);
  const to = all.find((w) => w.id === picked) ?? all.find((w) => w.id === here && w.canEdit) ?? all.find((w) => w.canEdit) ?? all[0];
  const several = all.length > 1;
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => void (alive.current = false);
  }, []);
  const denied = places.isError ? errorText(places.error) : !places.data ? "Not loaded yet" : !to ? "You are in no workspace yet. Create a project first." : !to.canEdit && lookOnly(to.name);

  // The new rows light up once the list has them.
  useEffect(() => {
    if (!fresh.length) return;
    const rows = [...(list.current?.querySelectorAll<HTMLElement>("[data-template]") ?? [])].filter((r) => fresh.includes(r.dataset.template!));
    rows[0]?.scrollIntoView({ block: "nearest" });
    for (const r of rows) flash(r);
  }, [fresh]);

  const add = async (files: File[]) => {
    if (denied || busy || !files.length || !to) return;
    setProblems([]);
    const results = await addFiles(files, to);
    const added = results.flatMap((r) => ("added" in r ? [r.added] : []));
    if (added.length) {
      for (const e of added) queryClient.removeQueries({ queryKey: hk.source(e) }); // a replaced one has another file now
      await queryClient.invalidateQueries({ queryKey: hk.hub });
      setFresh(added.map(keyOf));
      toast({ tone: "success", title: addedText(results), action: added.length === 1 ? { label: "Open", onClick: () => openInHub(added[0]!) } : undefined });
    }
    const bad = results.flatMap((r) => ("problem" in r ? [r] : []));
    if (alive.current) setProblems(bad);
    else if (bad.some((r) => !("kept" in r && r.kept))) toast({ tone: "danger", title: "Some templates were not added", description: bad.map((r) => `${r.name}: ${r.problem}`).join(" ") }); // Settings was left meanwhile
  };

  const hasFiles = (e: DragEvent) => [...e.dataTransfer.types].includes("Files");
  const dismiss = (p: (typeof problems)[number]) => {
    setProblems((l) => l.filter((x) => x !== p));
    button.current?.focus({ preventScroll: true }); // the X that had it is gone
  };
  const failed = hub.error ?? places.error;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- a drop target; Add from file does the same
    <div
      className="relative flex flex-col"
      onDragEnter={(e) => hasFiles(e) && (depth.current++, setOver(true))}
      onDragLeave={(e) => hasFiles(e) && --depth.current <= 0 && ((depth.current = 0), setOver(false))}
      onDragOver={(e) => {
        if (!hasFiles(e)) return;
        e.preventDefault(); // also when it is not allowed: the browser would open the file and leave Kild
        e.dataTransfer.dropEffect = denied || busy ? "none" : "copy";
      }}
      onDrop={(e) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        depth.current = 0;
        setOver(false);
        void track(add([...e.dataTransfer.files]));
      }}
    >
      {hub.isPending ? (
        <div aria-busy aria-label="Loading your templates" className="flex flex-col overflow-hidden py-1" style={{ height: waiting }}>
          {Array.from({ length: Math.ceil((waiting - 8) / ROW) }, (_, i) => (
            <div key={i} className="flex h-13 shrink-0 items-center gap-3 px-4">
              <Skeleton className="size-7 rounded-md" />
              <span className="flex flex-1 flex-col gap-1.5">
                <Skeleton className="h-3 w-32" />
                <Skeleton className="h-2.5 w-48" />
              </span>
            </div>
          ))}
        </div>
      ) : mine.length > 0 ? (
        <ul ref={list} aria-label="Your templates" className="flex max-h-112 flex-col overflow-y-auto py-1">
          <AnimatePresence initial={false}>
            {mine.map((e) => (
              <motion.li key={keyOf(e)} layout="position" initial={{ opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
                <Row e={e} where={several ? e.workspaceName : undefined} onSource={() => (setSource(e), setSourceOpen(true))} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      ) : (
        !hub.isError && <p className="flex h-15 items-center px-4 text-xs text-fg-subtle">No templates of your own yet.</p>
      )}
      {failed && (
        <div role="alert" className="flex items-center gap-3 px-4 py-2">
          <p className="min-w-0 flex-1 text-2xs leading-4 text-pretty text-danger">
            <SettingText text={errorText(failed)} />
          </p>
          <Button size="xs" variant="ghost" onClick={() => Promise.all([hub.isError && hub.refetch(), places.isError && places.refetch()])}>
            Try again
          </Button>
        </div>
      )}
      <Reveal show={problems.length > 0}>
        <div role="alert">
        <ul aria-label="Files that were not added" className="flex flex-col gap-1.5 border-t border-line px-4 py-2.5">
          {problems.map((p, i) => (
            <li key={i} className="flex items-start gap-2 text-2xs leading-4">
              <span className="min-w-0 flex-1 text-pretty break-words">
                <span className="font-medium text-fg">{p.name}</span> <span className={"kept" in p && p.kept ? "text-fg-subtle" : "text-danger"}><SettingText text={p.problem} /></span>
              </span>
              <button type="button" aria-label={`Dismiss ${p.name}`} onClick={() => dismiss(p)} className="k-ring -mt-0.5 grid size-5 shrink-0 place-items-center rounded-full text-fg-subtle transition-[background-color,color,scale] duration-150 hover:bg-tint/[0.08] hover:text-fg active:scale-90">
                <X size={11} aria-hidden />
              </button>
            </li>
          ))}
        </ul>
        </div>
      </Reveal>
      <div className="flex min-h-11 flex-wrap items-center gap-x-2 gap-y-1 border-t border-line px-4 py-2">
        <Button ref={button} size="xs" icon={FileUp} pending={spinning} disabled={!!denied} aria-describedby={hint} onClick={() => input.current?.click()}>
          Add from file
        </Button>
        {several && (
          <Select
            variant="bare"
            aria-label="Workspace new templates go to"
            className="max-w-44 text-xs"
            value={to?.id}
            onChange={setPicked}
            items={all.map((w) => ({ value: w.id, label: w.name, disabled: !w.canEdit, description: w.canEdit ? undefined : "You can only look here" }))}
          />
        )}
        <span id={hint} className="min-w-0 flex-1 text-right text-2xs text-pretty text-fg-subtle">{places.data && denied ? denied : "Kild, Compose or Coolify YAML"}</span>
        <input
          ref={input}
          type="file"
          accept=".yaml,.yml,application/yaml,text/yaml"
          multiple
          hidden
          onChange={(e) => {
            const files = [...(e.currentTarget.files ?? [])];
            e.currentTarget.value = "";
            void track(add(files));
          }}
        />
      </div>
      <div aria-hidden className={cn("pointer-events-none absolute inset-1 z-10 grid place-items-center rounded-md border border-dashed bg-surface/90 px-4 text-center text-xs text-balance transition-[opacity,scale] duration-150 ease-out", denied || busy ? "border-line-strong text-fg-muted" : "border-accent text-accent", over ? "opacity-100" : "scale-[0.985] opacity-0")}>
        <span className="flex items-center gap-1.5">
          {!denied && !busy && <FileUp size={14} aria-hidden />}
          {denied || (busy ? "Still adding the last files" : `Drop to add${several ? ` to ${to?.name}` : ""}`)}
        </span>
      </div>
      <SourceDialog entry={source} open={sourceOpen} onClose={() => setSourceOpen(false)} />
    </div>
  );
}

function Row({ e, where, onSource }: { e: HubEntry; where?: string; onSource(): void }) {
  const entries = () => cardMenu(e, { sheet: () => openInHub(e), source: onSource });
  const menu = useContextMenu(entries);
  const line = [where, e.broken ? undefined : hubSummary(e), e.updatedAt && ago(e.updatedAt)].filter(Boolean).join(" · ");
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; the More button opens it too
    <div data-template={keyOf(e)} className="group flex min-h-13 items-center gap-1 pr-4 pl-2 transition-colors duration-150 hover:bg-tint/[0.03]" onContextMenu={menu}>
      <button type="button" onClick={() => openInHub(e)} className="k-ring flex min-w-0 flex-1 cursor-pointer items-center gap-3 rounded-md px-2 py-2 text-left">
        <span className="grid size-7 shrink-0 place-items-center">
          <NodeIcon icon={templateIcon(e)} name={e.title} size={22} />
        </span>
        <span className="flex min-w-0 flex-1 flex-col">
          <span className="truncate text-[13px] leading-4.5 text-fg" title={e.title}>{e.title}</span>
          <span className="truncate text-2xs leading-4 text-fg-subtle">{line}</span>
          {e.broken && (
            <span className="line-clamp-2 text-2xs leading-4 break-words text-warning" title={e.broken.fix}>
              Doesn't load: {e.broken.why}
            </span>
          )}
        </span>
      </button>
      <span className="flex shrink-0 gap-0.5 opacity-0 transition-opacity duration-150 group-focus-within:opacity-100 group-hover:opacity-100 [@media(hover:none)]:opacity-100">
        <IconButton label={`Download ${e.title}`} size="icon-sm" icon={Download} onClick={() => downloadTemplate(e)} />
        <IconButton label={`More for ${e.title}`} size="icon-sm" icon={Ellipsis} aria-haspopup="menu" onClick={(ev) => openContextMenu(ev, entries)} />
      </span>
    </div>
  );
}
