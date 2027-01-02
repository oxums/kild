import { useQuery } from "@tanstack/react-query";
import { isNoteId } from "@/canvas/notes";
import { useNavigate } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { lazy, Suspense, useEffect, useState, type KeyboardEvent, type PointerEvent } from "react";
import { setAppContext } from "@/app/context";
import { seedSubTab, useSubTab } from "@/app/sub-tab";
import { rememberLocation } from "@/app/last";
import { canvasRoute, type PanelTab } from "@/app/router";
import { CanvasView } from "@/canvas/CanvasView";
import { useSpring, useReduce } from "@/lib/motion";
import { useEnvLive } from "@/live/LiveProvider";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { volumeIn } from "@/canvas/attach";
import { ServicePanel } from "@/panel/ServicePanel";
import { VolumePanel } from "@/panel/VolumePanel";
import { BucketPanel, useIsBucket } from "@/buckets/BucketPanel";
import { QueuePanel, useIsQueue } from "@/queues/QueuePanel";
import { KVPanel, useIsKV } from "@/kv/KVPanel";
import { useManaged } from "@/iac/api";
import { useIsVM } from "@/vm/queries";
import { VMPanel } from "@/vm/VMPanel";
import { FilePanel } from "@/panel/files/FilePanel";
import { fileIn } from "@/panel/files/ops";
import { getSetting, useSetting, useSettingDef } from "@/settings/store";
import { writeSetting } from "@/settings/screen-write";
import { SelectionPanel } from "./SelectionPanel";

const UndoBar = lazy(() => import("@/envs/travel/UndoBar").then((m) => ({ default: m.UndoBar })));

export function parseViewport(vp?: string) {
  if (!vp) return undefined;
  const [x, y, zoom] = vp.split(",").map(Number);
  if (![x, y, zoom].every((n) => Number.isFinite(n)) || zoom! <= 0) return undefined;
  return { x: x!, y: y!, zoom: zoom! };
}

export function formatViewport(v: { x: number; y: number; zoom: number }) {
  return `${Math.round(v.x)},${Math.round(v.y)},${Math.round(v.zoom * 100) / 100}`;
}

export function CanvasPage() {
  const { projectId, envId } = canvasRoute.useParams();
  const search = canvasRoute.useSearch();
  const navigate = useNavigate({ from: canvasRoute.fullPath });
  const fullSelection = search.sel ? search.sel.split(",") : [];
  // Canvas notes (P2b) are selectable on the canvas but have no panel and are not action targets.
  const selection = fullSelection.filter((id) => !isNoteId(id));
  const tab: PanelTab = search.tab ?? "deployments";
  const spring = useSpring("gentle");
  const reduce = useReduce();
  // The viewport is read once from the URL; later changes only write it back.
  const [initialVp] = useState(() => parseViewport(search.vp));

  useEnvLive(envId);
  useManaged(envId); // asked for with the canvas, so the note in a panel is there when it opens
  useEffect(() => rememberLocation(projectId, envId), [projectId, envId]);
  useEffect(() => {
    setAppContext({ projectId, envId, selection, tab, view: "canvas" });
  });

  // An open deployment belongs to the service: another one does not take it along.
  const setSearch = (patch: Partial<typeof search>) =>
    void navigate({
      search: (s) => ({ ...s, ...("sel" in patch || "tab" in patch ? { sub: undefined } : {}), ...("sel" in patch && patch.sel !== s.sel ? { dep: undefined, logs: undefined } : {}), ...patch }),
      replace: true,
    });

  const single = selection.length === 1 ? selection[0] : undefined;
  useState(() => single && search.sub && seedSubTab(single, tab, search.sub, true)); // Back from another page: what this address says
  if (single && search.sub) seedSubTab(single, tab, search.sub);
  const sub = useSubTab(single ?? "", tab);
  useEffect(() => {
    if (sub !== search.sub) void navigate({ search: (s) => ({ ...s, sub }), replace: true });
  }, [sub, search.sub, navigate]);
  // A volume (its tab under a service, or its own card) opens the volume panel (D46).
  const env = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => !!single && !!volumeIn(v, single) });
  const isVolume = env.data ?? false;
  // How often it became known what the selection is. isFetched, not isPending: an environment that failed is pending
  // again as soon as a new panel asks for it, and that would make the next panel, without end.
  const [known, setKnown] = useState({ n: 0, yet: env.isFetched });
  if (known.yet !== env.isFetched) setKnown({ n: known.n + (env.isFetched ? 1 : 0), yet: env.isFetched });
  const isBucket = useIsBucket(envId, single);
  const isQueue = useIsQueue(envId, single);
  const isKV = useIsKV(envId, single);
  const isVM = useIsVM(envId, single);
  // A mounted file's tab opens the file panel (D24, D46).
  const isFile = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => !!single && !!fileIn(v, single) }).data ?? false;

  return (
    <div className="flex h-full gap-4">
      <div className="relative min-w-0 flex-1">
        <CanvasView
          envId={envId}
          selection={fullSelection}
          onSelectionChange={(ids) => setSearch({ sel: ids.length ? ids.join(",") : undefined })}
          viewport={initialVp}
          onViewportChange={(vp) => getSetting("ui.canvas.viewport_in_url") && setSearch({ vp: formatViewport(vp) })}
          onOpenResource={(id, t) => setSearch({ sel: id, tab: (t as PanelTab | undefined) ?? search.tab })}
        />
        <Suspense fallback={null}>
          <UndoBar key={envId} envId={envId} />
        </Suspense>
      </div>
      {/* A new one once that is known: what loads is no service that leaves for a volume. */}
      <AnimatePresence key={known.n} initial={false} mode="popLayout">
        {selection.length > 0 && (
          <motion.aside
            key={single ? (isFile ? "file" : isVolume ? "volume" : "panel") : "multi"}
            initial={{ opacity: 0, x: reduce ? 0 : 24 }}
            animate={{ opacity: 1, x: 0 }}
            exit={{ opacity: 0, x: reduce ? 0 : 24, transition: { duration: 0.12 } }}
            transition={spring}
            className="relative h-full shrink-0"
            style={{ width: "var(--k-panel-w, 440px)" }}
          >
            <PanelResizer />
            {single && isFile ? <FilePanel key={single} envId={envId} fileId={single} onClose={() => setSearch({ sel: undefined })} /> : single && isBucket ? <BucketPanel key={single} envId={envId} bucketId={single} tab={tab} onTabChange={(t) => setSearch({ tab: t as PanelTab })} onClose={() => setSearch({ sel: undefined })} /> : single && isQueue ? <QueuePanel key={single} envId={envId} queueId={single} tab={tab} onTabChange={(t) => setSearch({ tab: t as PanelTab })} onClose={() => setSearch({ sel: undefined })} /> : single && isKV ? <KVPanel key={single} envId={envId} kvId={single} tab={tab} onTabChange={(t) => setSearch({ tab: t as PanelTab })} onClose={() => setSearch({ sel: undefined })} /> : single && isVM ? <VMPanel key={single} envId={envId} vmId={single} tab={search.tab ?? "console"} onTabChange={(t) => setSearch({ tab: t as PanelTab })} onClose={() => setSearch({ sel: undefined })} /> : single && isVolume ? (
              <VolumePanel key={single} envId={envId} volumeId={single} onClose={() => setSearch({ sel: undefined })} />
            ) : single ? (
              <ServicePanel
                key={single}
                envId={envId}
                resourceId={single}
                tab={tab}
                onTabChange={(t) => setSearch({ tab: t as PanelTab })}
                onClose={() => setSearch({ sel: undefined })}
              />
            ) : (
              <SelectionPanel envId={envId} ids={selection} onClear={() => setSearch({ sel: undefined })} />
            )}
          </motion.aside>
        )}
      </AnimatePresence>
    </div>
  );
}

// Drag the panel's left edge to resize it (ui.layout.panel_width, saved for you
// on release); double-click resets it; arrow keys step it when focused. While
// dragging only the CSS variable moves, so nothing re-renders.
function PanelResizer() {
  const def = useSettingDef("ui.layout.panel_width");
  const width = useSetting("ui.layout.panel_width");
  const [min, max] = [Number(def?.min ?? 320), Number(def?.max ?? 900)];
  const clamp = (w: number) => Math.round(Math.min(max, Math.max(min, w)));
  const show = (w: number) => document.documentElement.style.setProperty("--k-panel-w", `${w}px`);
  const save = (w: number) => void writeSetting("ui.layout.panel_width", w);
  const onPointerDown = (e: PointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const el = e.currentTarget;
    el.setPointerCapture(e.pointerId);
    const x0 = e.clientX;
    const w0 = getSetting("ui.layout.panel_width");
    let w = w0;
    const move = (ev: globalThis.PointerEvent) => show((w = clamp(w0 + x0 - ev.clientX)));
    const up = () => {
      el.removeEventListener("pointermove", move);
      el.removeEventListener("pointerup", up);
      el.removeEventListener("pointercancel", up);
      if (w !== w0) save(w);
    };
    el.addEventListener("pointermove", move);
    el.addEventListener("pointerup", up);
    el.addEventListener("pointercancel", up);
  };
  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    const step = e.shiftKey ? 64 : 16;
    const d = e.key === "ArrowLeft" ? step : e.key === "ArrowRight" ? -step : 0;
    if (!d) return;
    e.preventDefault();
    const w = clamp(getSetting("ui.layout.panel_width") + d);
    show(w);
    save(w);
  };
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a focusable window splitter (WAI-ARIA APG), which an <hr> cannot be
    <div role="separator"
      aria-orientation="vertical"
      aria-label="Resize the panel"
      aria-valuemin={min}
      aria-valuemax={max}
      aria-valuenow={width}
      tabIndex={0}
      title="Drag to resize · double-click to reset"
      onPointerDown={onPointerDown}
      onDoubleClick={() => {
        const w = Number(def?.default ?? 440);
        show(w);
        save(w);
      }}
      onKeyDown={onKeyDown}
      className="group k-ring absolute inset-y-0 -left-[14px] z-20 w-[12px] cursor-col-resize rounded-full outline-none"
    >
      <span className="absolute inset-y-6 left-[5px] w-[2px] rounded-full bg-transparent transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out group-hover:scale-y-105 group-hover:bg-accent/60 group-focus-visible:bg-accent group-active:bg-accent" />
    </div>
  );
}
