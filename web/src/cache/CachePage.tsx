// Settings › Build cache (D395): one page, six tabs. Map (what takes the
// space), Services (why was my build slow), Images (what the machines pulled),
// Clean up (what can go), Rules (how it is kept from now on) and Overview
// (saved caches, tool caches, the pull-through cache). Each tab has an address of its own.
import { useQuery } from "@tanstack/react-query";
import { useLocation, useNavigate, useSearch } from "@tanstack/react-router";
import { ArrowLeft, Scissors } from "lucide-react";
import { useEffect, useState } from "react";
import { projectsQuery } from "@/api/queries";
import { setAppContext } from "@/app/context";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { Button, IconButton } from "@/ui/button";
import { Segmented } from "@/ui/segmented";
import { inOrder } from "@/ui/in-order";
import { Select } from "@/ui/select";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { CleanupTab } from "./layers/CleanupTab";
import { ListDialog, MapTab } from "./layers/MapTab";
import type { Go } from "./layers/menus";
import { VIEW } from "./layers/ops";
import { useBox } from "./layers/parts";
import { useLayerMap, useLayersLive, useReadOnly } from "./layers/queries";
import { RulesTab } from "./layers/RulesTab";
import { ServicesTab } from "./layers/ServicesTab";
import type { Shown, Unsaved } from "./layers/types";
import { CacheOverview, PulledImages } from "./Overview";

type Tab = "map" | "services" | "images" | "cleanup" | "rules" | "overview";
const TABS: { value: Tab; label: string }[] = [
  { value: "map", label: "Map" },
  { value: "services", label: "Services" },
  { value: "images", label: "Images" },
  { value: "cleanup", label: "Clean up" },
  { value: "rules", label: "Rules" },
  { value: "overview", label: "Overview" },
];

export function CachePage() {
  const navigate = useNavigate({ from: "/settings/cache" });
  const search = useSearch({ from: "/app/settings/cache" });
  const hash = useLocation({ select: (l) => l.hash });
  // Links from before the tabs (/settings/cache#tools) mean what is under Overview now.
  const tab: Tab = search.tab ?? (hash ? "overview" : "map");
  const project = search.project ?? "";
  const projects = useQuery(projectsQuery).data?.projects ?? [];
  const { ref, w } = useBox();
  const narrow = w > 0 && w < 760;
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  const show = (t: Tab, more: { project?: string; service?: string } = {}) => void navigate({ search: { project: search.project, ...more, tab: t === "map" ? undefined : t }, hash: "" });
  const readOnly = useReadOnly();
  const [picked, setPicked] = useState<Shown | null>(null);
  const [list, setList] = useState<string | null>(null);
  // Rules that are not saved yet, by project ("" is the server's).
  const [unsaved, setUnsaved] = useState<Record<string, Unsaved | undefined>>({});
  const go: Go = {
    readOnly,
    project: (id) => (setPicked(null), show("map", { project: id || undefined })),
    layer: (l) => (setPicked(l), show("map", { project: project && l.users.some((u) => u.projectId === project) ? project : undefined })),
    service: (p, s) => show("services", { service: `${p}/${s}` }),
    tab: (t, p) => show(t, p ? { project: p } : {}),
    list: (p) => setList(project || p || ""),
  };
  const picker = tab === "map" || tab === "cleanup" || tab === "rules";
  return (
    <div ref={inOrder} className="h-full overflow-y-auto" style={{ scrollbarGutter: "stable" }}>
      {/* The app's frame is at least 800 px wide (D30). This page still fits a phone: it is never wider than the screen. */}
      <div ref={ref} className="mx-auto flex min-h-full max-w-[min(80rem,calc(100vw-2.5rem))] flex-col px-2 pt-4 pb-6 max-[800px]:mx-0">
        <header className="mb-3 flex shrink-0 flex-wrap items-center gap-x-3 gap-y-2">
          <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
          <h1 className="font-display text-2xl font-semibold">Build cache</h1>
          <Segmented className={cn(narrow && "order-last")} size={narrow ? "sm" : "md"} aria-label="View" value={tab} onChange={(t) => show(t)} items={Object.values(unsaved).some(Boolean) ? TABS.map((t) => (t.value === "rules" ? { ...t, dot: true, title: "Rules: changes are not saved" } : t)) : TABS} />
          <span className="flex-1" />
          <Status />
          {picker && <Select className={cn("w-40", narrow && "w-36 min-w-0")} aria-label={tab === "rules" ? "Rules of" : "Show"} value={project} onChange={(p) => show(tab, { project: p || undefined })} items={[{ value: "", label: tab === "rules" ? "Whole server" : "All projects" }, ...projects.map((p) => ({ value: p.id, label: p.name }))]} />}
          {tab === "map" && !narrow && (
            <Button icon={Scissors} onClick={() => go.tab("cleanup")}>
              Clean up…
            </Button>
          )}
        </header>
        {w > 0 && (
          <div key={tab} id={VIEW} tabIndex={-1} className="k-rise flex min-h-0 flex-1 flex-col outline-none">
            {tab === "map" && <MapTab key={project} project={project} go={go} narrow={narrow} picked={picked} onPick={setPicked} />}
            {tab === "services" && <ServicesTab service={search.service ?? ""} go={go} narrow={narrow} />}
            {tab === "images" && <div className="pt-2"><PulledImages /></div>}
            {tab === "cleanup" && <CleanupTab key={project} project={project} go={go} narrow={narrow} />}
            {tab === "rules" && <RulesTab project={project} narrow={narrow} unsaved={unsaved[project]} onUnsaved={(u) => setUnsaved({ ...unsaved, [project]: u })} />}
            {tab === "overview" && <CacheOverview />}
          </div>
        )}
        <ListDialog project={list} onClose={() => setList(null)} go={go} onPick={(l) => (setList(null), go.layer(l))} />
      </div>
    </div>
  );
}

/** What is going on right now, in a word: a clean-up, a build, or a BuildKit that is stopped or somebody else's. */
function Status() {
  const live = useLayersLive();
  const m = useLayerMap("").data;
  const run = live.cleanup?.running ? live.cleanup : m?.cleanup?.running ? m.cleanup : undefined;
  const chip = (text: string, tip: string, busy = false) => (
    <Tip content={tip}>
      <output className="flex h-6 items-center gap-1.5 rounded-full bg-tint/[0.06] px-2.5 text-2xs text-fg-muted tabular">
        {busy && <SpinnerClassic size={11} />}
        {text}
      </output>
    </Tip>
  );
  if (run) return chip(`Cleaning up ${run.layers ? Math.round((run.done / run.layers) * 100) : 0}%`, run.rules ? "The rules are applied" : `${run.done} of ${run.layers} layers`, true);
  if (live.building || m?.caches.some((c) => c.busy)) return chip("Building", "A build runs. The layers it uses stay until it has ended", true);
  const c = m?.caches[0];
  if (c?.outside) return chip("Read only", "This BuildKit is not Kild's (buildkitAddress), so nothing is deleted here. Use buildctl prune where it runs");
  if (c && !c.running) return chip("Stopped", `BuildKit starts with the next build. These are its layers as of ${c.readAt ? ago(c.readAt) : "its last run"}`);
  if (m?.problem && m.layers) return chip("Incomplete", m.problem);
  return null;
}
